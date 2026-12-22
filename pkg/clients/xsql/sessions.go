/*
Copyright 2025 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package xsql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// MaxSessions limits concurrent reconciles per server (host:port).
// By default a single kind can use 5 of the 7 slots. See take.
// During a rollout without leader election, each of two replicas
// has its own limit.
var MaxSessions = 7

// loginTimeout limits the time to connect and receive a login response.
const loginTimeout = 10 * time.Second

// Caller represents one reconcile. Its first login takes a server slot.
// It holds the slot until Free, including between sessions and while
// rows remain open.
type Caller struct {
	Kind  string
	Retry time.Duration // A nonzero delay overrides the usual backoff.
	held  []chan struct{}
	full  bool  // The server had no free slot.
	err   error // A login error prevents further logins in this reconcile.
}

// Free releases the server slot.
func (c *Caller) Free() {
	for _, ch := range c.held {
		<-ch
	}
	c.held = nil
}

type callerKey struct{}

// WithCaller returns a context that identifies c for each session.
func WithCaller(ctx context.Context, c *Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// Free releases the server slot held by the reconcile in ctx.
func Free(ctx context.Context) {
	if c, ok := ctx.Value(callerKey{}).(*Caller); ok {
		c.Free()
	}
}

// FoundNoSlot reports whether the reconcile in ctx found no free slot
// on its server.
func FoundNoSlot(ctx context.Context) bool {
	c, ok := ctx.Value(callerKey{}).(*Caller)
	return ok && c.full
}

// Open is sql.OpenDB for one session, under limits shared by all resources:
//
//	first login --> free slot on the server? --> known to fail? --> log in
//	                 no: retry in < 1 s           yes: the same error,
//	                                              retry when it is due
//
// login contains all settings that determine whether a login succeeds.
func Open(server, login string, c driver.Connector) *sql.DB {
	return sql.OpenDB(&limited{Connector: c, server: server, login: sha256.Sum256([]byte(server + " " + login))})
}

type limited struct {
	driver.Connector
	server string
	login  [sha256.Size]byte
}

// Connect implements driver.Connector.
func (l *limited) Connect(ctx context.Context) (driver.Conn, error) {
	c, ok := ctx.Value(callerKey{}).(*Caller)
	if !ok {
		return l.Connector.Connect(ctx)
	}
	start := time.Now()
	if c.held == nil && c.err == nil { // Stopping a Create midway loses its generated password.
		if c.err = c.take(l.server); c.err == nil {
			c.err = failing(l.login, c, start)
		}
	}
	if c.err != nil {
		// Keep the error for this reconcile. A Grant ignores errors when
		// checking the version and must not assume the latest server version.
		c.Free()
		return nil, c.err
	}
	login, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	conn, err := l.Connector.Connect(login)
	if ctx.Err() == nil { // An ended reconcile tells us nothing about the login.
		if noDatabase(err) {
			settle(l.login, start, nil)
		} else {
			settle(l.login, start, err)
		}
	}
	if err != nil {
		c.err = err
		c.Free()
	}
	return conn, err
}

// noDatabase reports whether PostgreSQL returned 3D000.
// The password worked. Controllers treat this error as evidence that
// the resource is gone, so they need a fresh response.
func noDatabase(err error) bool {
	var pg interface{ SQLState() string }
	return errors.As(err, &pg) && pg.SQLState() == "3D000"
}

var places sync.Map // Maps a server or a server and kind to chan struct{}.

func placesFor(key string, n int) chan struct{} {
	ch, _ := places.LoadOrStore(key, make(chan struct{}, max(n, 1)))
	return ch.(chan struct{})
}

// take waits briefly for a slot so a slow server cannot keep workers
// that other servers need. In Connect and Observe, the managed reconciler
// handles a conflict without an event or status update. By the next
// stage, the reconcile already holds a slot.
func (c *Caller) take(server string) error {
	late := time.After(100 * time.Millisecond)
	for _, ch := range [][2]chan struct{}{
		// Each kind has a first slot of its own and shares the rest, so two
		// kinds that wait for locks leave a slot for the others. Three do not.
		{placesFor(server+" "+c.Kind, 1), placesFor(server+" shared", MaxSessions-3)},
		{placesFor(server, MaxSessions)},
	} {
		select {
		case ch[0] <- struct{}{}:
			c.held = append(c.held, ch[0])
		case ch[1] <- struct{}{}: // A nil channel disables this case in the second round.
			c.held = append(c.held, ch[1])
		case <-late:
			c.Free()
			c.full = true
			c.Retry = 200*time.Millisecond + rand.N(300*time.Millisecond) //nolint:gosec // not security
			return kerrors.NewConflict(schema.GroupResource{Resource: "sessions"}, server, errors.New("all session slots are in use"))
		}
	}
	return nil
}

// failure records a failed login. Only one resource retries it at a time.
type failure struct {
	err   error
	n     int
	since time.Time // Time of failure or start of the next attempt.
	next  time.Time // Earliest time to retry.
}

var (
	mu       sync.Mutex
	failures = map[[sha256.Size]byte]*failure{}
)

// failing returns the last login error and sets the retry delay for c.
// If it returns nil, log in and call settle.
func failing(login [sha256.Size]byte, c *Caller, start time.Time) error {
	mu.Lock()
	defer mu.Unlock()
	f := failures[login]
	if f == nil {
		return nil
	}
	if start.Before(f.next) {
		c.Retry = f.next.Sub(start) + rand.N(5*time.Second) //nolint:gosec // not security
		return f.err
	}
	// Other resources wait for this attempt. Login starts up to 0.1 s after start.
	f.since, f.next = start, start.Add(loginTimeout+time.Second)
	return nil
}

// settle records the login result. After repeated failures, the retry
// delay grows from 2 s to 4 s, 8 s and so on, up to 1 min.
// start is when the login began. Only the designated retry counts.
// On a full server, one other successful login does not mean that
// every resource can connect.
func settle(login [sha256.Size]byte, start time.Time, err error) {
	mu.Lock()
	defer mu.Unlock()
	f := failures[login]
	if f != nil && !start.Equal(f.since) {
		return
	}
	if err == nil {
		delete(failures, login)
		return
	}
	if f == nil {
		f = &failure{}
		failures[login] = f
	}
	f.err, f.since = err, time.Now()
	f.next = f.since.Add(min(2*time.Second<<f.n, time.Minute))
	f.n = min(f.n+1, 5)
}
