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
	"database/sql/driver"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
)

type fakeConn struct{ driver.Conn }

func (fakeConn) Close() error { return nil }

// fakeServer counts logins. Each takes time and returns err.
type fakeServer struct {
	driver.Connector
	takes  time.Duration
	err    error
	logins int
}

func (f *fakeServer) Connect(ctx context.Context) (driver.Conn, error) {
	f.logins++
	err := f.err
	select {
	case <-time.After(f.takes):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return fakeConn{}, nil
}

var runs atomic.Int32

// newServer returns a unique name because server slots persist across
// tests, including repeated runs with -count=2.
func newServer() string { return fmt.Sprint("server", runs.Add(1)) }

// login opens and closes a session for c.
func login(ctx context.Context, c *Caller, server, login string, srv *fakeServer) error {
	db := Open(server, login, srv)
	defer db.Close() //nolint:errcheck
	_, err := db.Conn(WithCaller(ctx, c))
	return err
}

// try starts a Role reconcile, attempts a login and ends the reconcile.
func try(ctx context.Context, server, key string, srv *fakeServer) (*Caller, error) {
	c := &Caller{Kind: "Role"}
	defer c.Free()
	return c, login(ctx, c, server, key, srv)
}

// fill takes every slot on server. A single kind cannot take them all.
func fill(t *testing.T, server string) []*Caller {
	t.Helper()
	all := make([]*Caller, 0, MaxSessions)
	for i := range MaxSessions {
		c := &Caller{Kind: fmt.Sprint("Kind", i)}
		if err := login(t.Context(), c, server, "a", &fakeServer{}); err != nil {
			t.Fatal(err)
		}
		all = append(all, c)
	}
	return all
}

func TestFullServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		srv := &fakeServer{}
		open := fill(t, name)
		retries := map[time.Duration]bool{}
		for range MaxSessions { // A rejected reconcile holds no slots.
			c, _ := try(t.Context(), name, "a", srv)
			retries[c.Retry] = true
		}
		if len(retries) < 2 {
			t.Error("all retries have the same delay")
		}
		c, err := try(t.Context(), name, "a", srv)
		if !kerrors.IsConflict(err) || srv.logins != 0 {
			t.Fatalf("got %v and %d logins, want a conflict and no logins", err, srv.logins)
		}
		if c.Retry < 200*time.Millisecond || c.Retry > 500*time.Millisecond {
			t.Errorf("retry delay %v, want 0.2 to 0.5 s", c.Retry)
		}
		if _, err := try(t.Context(), newServer(), "a", srv); err != nil {
			t.Errorf("login to another server failed: %v", err)
		}
		open[0].Free()
		for range 2 * MaxSessions { // Each reconcile releases its slot.
			if _, err := try(t.Context(), name, "a", srv); err != nil {
				t.Fatalf("login failed after Free: %v", err)
			}
		}
	})
}

// TestHalfDoneIsNotStopped checks that a Create can continue after
// CREATE ROLE. Stopping there would lose the generated password.
func TestHalfDoneIsNotStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		srv := &fakeServer{}
		c := fill(t, name)[0]
		_ = login(t.Context(), &Caller{Kind: "Role"}, name, "a", srv) // Another Role requests a slot.
		if err := login(t.Context(), c, name, "a", srv); err != nil {
			t.Errorf("login failed on a full server despite holding a slot: %v", err)
		}
		// Another resource's login fails.
		settle(sha256.Sum256([]byte(name+" a")), time.Now(), errors.New("reset"))
		if err := login(t.Context(), c, name, "a", srv); err != nil {
			t.Errorf("expected an independent login after another resource failed: %v", err)
		}
	})
}

// TestOneKindLeavesRoom checks that Grants waiting for a lock
// leave a slot for Roles.
func TestOneKindLeavesRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		n := 0
		for login(t.Context(), &Caller{Kind: "Grant"}, name, "a", &fakeServer{}) == nil {
			n++
		}
		if n != MaxSessions-2 {
			t.Errorf("one kind holds %d sessions, want %d", n, MaxSessions-2)
		}
		if _, err := try(t.Context(), name, "a", &fakeServer{}); err != nil {
			t.Errorf("Role login failed: %v", err)
		}
	})
}

// TestTwoKindsLeaveRoom checks that Roles can connect when Grants
// and Extensions wait for locks and each kind outnumbers the slots.
func TestTwoKindsLeaveRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		for _, kind := range []string{"Grant", "Extension"} {
			for range MaxSessions {
				_ = login(t.Context(), &Caller{Kind: kind}, name, "a", &fakeServer{})
			}
		}
		if _, err := try(t.Context(), name, "a", &fakeServer{}); err != nil {
			t.Errorf("Role login failed: %v", err)
		}
	})
}

func TestSharedFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		srv := &fakeServer{err: errors.New("wrong password")}
		retries := map[time.Duration]bool{}
		for range 100 {
			c, err := try(t.Context(), name, "old", srv)
			if !errors.Is(err, srv.err) {
				t.Fatalf("got %v", err)
			}
			retries[c.Retry] = true
		}
		if len(retries) < 50 {
			t.Errorf("100 resources have %d distinct retry delays, want more variation", len(retries))
		}
		c := &Caller{Kind: "Role"}
		if _ = login(t.Context(), c, name, "old", srv); c.held != nil {
			t.Error("reconcile kept a slot without logging in")
		}
		if srv.logins != 1 {
			t.Fatalf("%d logins for 100 resources, want 1", srv.logins)
		}

		// Each resource waits for its retry delay. Eventually one resource
		// attempts a login each minute.
		srv.err = errors.New("no such database")
		start := time.Now()
		for time.Since(start) < 2*time.Hour {
			c, err := try(t.Context(), name, "old", srv)
			if c.Retry > time.Minute+5*time.Second {
				t.Fatalf("retry delay %v, want at most 65 s", c.Retry)
			}
			if time.Since(start) > 10*time.Second && !errors.Is(err, srv.err) {
				t.Fatalf("got %v, want the latest error", err)
			}
			time.Sleep(max(c.Retry, time.Second))
		}
		if srv.logins < 100 || srv.logins > 126 {
			t.Errorf("%d logins in 2 hours, want 100 to 126", srv.logins)
		}

		srv.err = nil
		if _, err := try(t.Context(), name, "new", srv); err != nil {
			t.Errorf("expected an immediate login with the new password: %v", err)
		}
		c, _ = try(t.Context(), name, "old", srv)
		time.Sleep(c.Retry)
		if _, err := try(t.Context(), name, "old", srv); err != nil {
			t.Errorf("login failed after the fix and retry delay: %v", err)
		}
	})
}

// TestFailedLoginStays checks that a login error lasts for the reconcile.
// A Grant continues after GetServerVersion fails. If the next login
// succeeded, it would observe the server as if it ran the latest version.
func TestFailedLoginStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, c := newServer(), &Caller{Kind: "Grant"}
		srv := &fakeServer{err: errors.New("wrong password")}
		if err := login(t.Context(), c, name, "a", srv); !errors.Is(err, srv.err) {
			t.Fatalf("got %v", err)
		}
		srv.err = nil
		time.Sleep(time.Minute) // The next reconcile can now retry.
		if err := login(t.Context(), c, name, "a", srv); err == nil {
			t.Error("login succeeded after a failure in the same reconcile")
		}
		if srv.logins != 1 || c.held != nil {
			t.Errorf("%d logins, slot held %v, want 1 and false", srv.logins, c.held != nil)
		}
		if _, err := try(t.Context(), name, "a", srv); err != nil {
			t.Errorf("login failed in the next reconcile: %v", err)
		}
	})
}

// TestOneTriesAgain checks that only one resource waits for a server
// that never replies.
func TestOneTriesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		srv := &fakeServer{takes: time.Hour}
		if _, err := try(t.Context(), name, "a", srv); err == nil {
			t.Fatal("want an error")
		}
		time.Sleep(2 * time.Second)
		start := time.Now()
		go func() { _, _ = try(t.Context(), name, "a", srv) }()
		synctest.Wait()
		if _, err := try(t.Context(), name, "a", srv); err == nil || time.Since(start) > 0 {
			t.Errorf("got %v after %v, want the previous error immediately", err, time.Since(start))
		}
		if srv.logins != 2 {
			t.Errorf("%d logins, want 2", srv.logins)
		}
		time.Sleep(loginTimeout) // Wait for the goroutine to finish.
	})
}

// TestCancelIsNoFailure checks that ending a reconcile, for example
// during shutdown, does not count as a login failure.
func TestCancelIsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := try(ctx, name, "a", &fakeServer{takes: 5 * time.Second}); err == nil {
			t.Fatal("want an error")
		}
		if _, err := try(t.Context(), name, "a", &fakeServer{}); err != nil {
			t.Errorf("login failed for the next resource: %v", err)
		}
	})
}

// TestOldSuccess checks that an earlier login cannot clear a failure
// by succeeding later.
func TestOldSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		go func() { _, _ = try(t.Context(), name, "a", &fakeServer{takes: 100 * time.Millisecond}) }()
		time.Sleep(time.Millisecond)
		_, _ = try(t.Context(), name, "a", &fakeServer{err: errors.New("too many clients")})
		time.Sleep(200 * time.Millisecond)
		srv := &fakeServer{}
		if _, err := try(t.Context(), name, "a", srv); err == nil || srv.logins != 0 {
			t.Errorf("got %v and %d logins, want the previous error and no logins", err, srv.logins)
		}
	})
}

// TestLateTry checks that a late login result cannot override
// the result of a newer attempt.
func TestLateTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		key := sha256.Sum256([]byte(name + " a"))
		_, _ = try(t.Context(), name, "a", &fakeServer{err: errors.New("down")})
		time.Sleep(2 * time.Second)
		late := time.Now() // The driver ignores the context.
		_ = failing(key, &Caller{}, late)
		time.Sleep(loginTimeout + time.Second)
		go func() { _, _ = try(t.Context(), name, "a", &fakeServer{takes: 2 * time.Second}) }()
		time.Sleep(time.Second)
		settle(key, late, errors.New("timeout"))
		time.Sleep(2 * time.Second)
		if _, err := try(t.Context(), name, "a", &fakeServer{}); err != nil {
			t.Errorf("login failed after the newer attempt succeeded: %v", err)
		}
	})
}

// TestOldSuccessAfterCancel checks that cancelling a retry still
// prevents an earlier login from clearing the failure.
func TestOldSuccessAfterCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := newServer()
		go func() { _, _ = try(t.Context(), name, "a", &fakeServer{takes: 5 * time.Second}) }()
		synctest.Wait()
		_, _ = try(t.Context(), name, "a", &fakeServer{err: errors.New("too many clients")})
		time.Sleep(2 * time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _ = try(ctx, name, "a", &fakeServer{takes: 5 * time.Second})
		time.Sleep(2*time.Second + time.Millisecond)
		srv := &fakeServer{}
		if _, err := try(t.Context(), name, "a", srv); err == nil || srv.logins != 0 {
			t.Errorf("got %v and %d logins, want the previous error and no logins", err, srv.logins)
		}
	})
}

// TestOneSuccessOnFullServer checks that only the designated retry
// can end the wait. One successful login on a full server does not
// mean that every resource can connect.
func TestOneSuccessOnFullServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, c := newServer(), &Caller{Kind: "Role"}
		defer c.Free()
		_ = login(t.Context(), c, name, "a", &fakeServer{})
		_, _ = try(t.Context(), name, "a", &fakeServer{err: errors.New("too many clients")})
		time.Sleep(time.Millisecond)
		_ = login(t.Context(), c, name, "a", &fakeServer{})
		srv := &fakeServer{}
		if _, err := try(t.Context(), name, "a", srv); err == nil || srv.logins != 0 {
			t.Errorf("got %v and %d logins, want the previous error and no logins", err, srv.logins)
		}
	})
}

type stateErr string

func (e stateErr) Error() string    { return string(e) }
func (e stateErr) SQLState() string { return string(e) }

// TestMissingDatabaseIsNotShared checks that a Grant gets a fresh
// response. It treats "no such database" as evidence that it is gone.
// A stale response could cause deletion without REVOKE after a restore.
func TestMissingDatabaseIsNotShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, name := &fakeServer{err: stateErr("3D000")}, newServer()
		if c, err := try(t.Context(), name, "app", srv); err == nil || c.Retry != 0 {
			t.Errorf("got %v, retry in %s, want 3D000 and the resource's backoff", err, c.Retry)
		}
		srv.err = nil // The database has been restored.
		if _, err := try(t.Context(), name, "app", srv); err != nil {
			t.Errorf("login failed after the database was restored: %v", err)
		}
	})
}

// TestHungTryCounts checks that a login timeout counts as a failure
// even after a wait for a slot. Otherwise, an unresponsive server
// would receive a login attempt every 10 s indefinitely.
func TestHungTryCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, name := &fakeServer{err: errors.New("down")}, newServer()
		try(t.Context(), name, "u", srv) //nolint:errcheck
		time.Sleep(3 * time.Second)
		held := fill(t, name)
		srv.takes = time.Hour
		go func() { time.Sleep(50 * time.Millisecond); held[0].Free() }()
		go try(t.Context(), name, "u", srv) //nolint:errcheck
		time.Sleep(10*time.Second + 20*time.Millisecond)
		for _, c := range held[1:] {
			c.Free()
		}
		synctest.Wait()
		if try(t.Context(), name, "u", srv); srv.logins != 2 { //nolint:errcheck
			t.Errorf("%d logins, want 2 while the first retry is still running", srv.logins)
		}
		time.Sleep(3 * time.Second)
		if c, _ := try(t.Context(), name, "u", srv); srv.logins != 2 {
			t.Errorf("%d logins, want 2 with a 4 s delay after the timeout, got retry in %s", srv.logins, c.Retry)
		}
	})
}
