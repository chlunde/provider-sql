/*
Copyright 2026 The Crossplane Authors.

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

package setup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/crossplane-contrib/provider-sql/pkg/clients/mssql"
	"github.com/crossplane-contrib/provider-sql/pkg/clients/mysql"
	"github.com/crossplane-contrib/provider-sql/pkg/clients/postgresql"
	"github.com/crossplane-contrib/provider-sql/pkg/clients/xsql"
)

// fakeServer tracks the current and peak numbers of open sessions.
type fakeServer struct {
	mu         sync.Mutex
	open, most int
}

func (s *fakeServer) add(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open += n
	s.most = max(s.most, s.open)
}

func (s *fakeServer) Driver() driver.Driver { return nil }

func (s *fakeServer) Connect(context.Context) (driver.Conn, error) {
	s.add(1)
	return &fakeConn{s: s}, nil
}

type fakeConn struct {
	driver.Conn
	s *fakeServer
}

func (c *fakeConn) Close() error { c.s.add(-1); return nil }

func (c *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return noRows{}, nil
}

type noRows struct{}

func (noRows) Columns() []string         { return nil }
func (noRows) Close() error              { return nil }
func (noRows) Next([]driver.Value) error { return io.EOF }

var runs atomic.Int32

// server returns a unique name because server slots persist across
// tests, including repeated runs with -count=2.
func server() string { return fmt.Sprint("server", runs.Add(1)) }

// query follows the clients' sequence. It opens the database, runs
// a query, closes the database and returns the rows.
func query(ctx context.Context, server string, s *fakeServer) (*sql.Rows, error) {
	db := xsql.Open(server, "login", s)
	defer db.Close() //nolint:errcheck
	return db.QueryContext(ctx, "SELECT")
}

// start runs n concurrent reconciles of kind.
func start(ctx context.Context, n int, kind string, fn reconcile.Func) {
	for range n {
		go func() { _, _ = limited(kind, fn).Reconcile(ctx, reconcile.Request{}) }()
	}
	synctest.Wait()
}

// TestLimitHoldsWithOpenRows checks that the limit still applies
// when rows keep a session open after sql.DB closes.
func TestLimitHoldsWithOpenRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, s := server(), &fakeServer{}
		fn := func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			rows, err := query(ctx, name, s)
			if err != nil {
				return reconcile.Result{}, err
			}
			time.Sleep(time.Second)
			return reconcile.Result{}, errors.Join(rows.Err(), rows.Close())
		}
		for _, kind := range []string{"Role", "Grant", "Database"} {
			start(t.Context(), 32, kind, fn)
		}
		time.Sleep(2 * time.Second)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.most != xsql.MaxSessions {
			t.Errorf("%d sessions at once, want %d", s.most, xsql.MaxSessions)
		}
	})
}

// TestCreateKeepsItsPlace checks that a create holds a slot before
// writing external-create-pending and through CREATE ROLE and ALTER ROLE.
// Waiting after that write would leave resources blocked after a restart.
// Stopping before ALTER ROLE would lose the generated password.
func TestCreateKeepsItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, s := server(), &fakeServer{}
		var pending, mostPending, created, late atomic.Int32
		statement := func(ctx context.Context) error {
			rows, err := query(ctx, name, s)
			if err != nil {
				return err
			}
			return errors.Join(rows.Err(), rows.Close())
		}
		create := func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			if err := statement(ctx); err != nil { // Observe
				return reconcile.Result{}, err
			}
			mostPending.Store(max(mostPending.Load(), pending.Add(1))) // Creates start one at a time.
			time.Sleep(20 * time.Millisecond)                          // Simulate the API server write.
			for range 2 {                                              // CREATE ROLE, ALTER ROLE
				if err := statement(ctx); err != nil {
					late.Add(1)
				}
				time.Sleep(20 * time.Second)
			}
			pending.Add(-1)
			created.Add(1)
			return reconcile.Result{}, nil
		}
		for range 100 {
			start(t.Context(), 32, "Role", create)
			time.Sleep(time.Second)
		}
		time.Sleep(time.Minute)
		if late.Load() != 0 || created.Load() == 0 {
			t.Errorf("%d creates interrupted, %d completed, want 0 interrupted and some completed", late.Load(), created.Load())
		}
		if want := int32(xsql.MaxSessions - 2); mostPending.Load() != want {
			t.Errorf("%d creates pending at once, want %d", mostPending.Load(), want)
		}
	})
}

func TestLimitedComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, s := server(), &fakeServer{}
		block := func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			_, _ = query(ctx, name, s)
			time.Sleep(time.Minute)
			return reconcile.Result{}, nil
		}
		start(t.Context(), xsql.MaxSessions, "Role", block)
		// The managed reconciler handles the conflict and schedules a much later retry.
		r := limited("Role", reconcile.Func(func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			if _, err := query(ctx, name, s); !kerrors.IsConflict(err) {
				t.Errorf("got %v, want a conflict", err)
			}
			return reconcile.Result{RequeueAfter: time.Minute}, nil
		}))
		res, err := r.Reconcile(t.Context(), reconcile.Request{})
		if err != nil || res.RequeueAfter < 200*time.Millisecond || res.RequeueAfter > 500*time.Millisecond {
			t.Errorf("got %v, %v, want a retry in 0.2 to 0.5 s", res, err)
		}
		time.Sleep(2 * time.Minute)
	})
}

// tokens is a rate limiter that counts requests and never delays them.
type tokens struct {
	fixedDelay
	n int
}

func (l *tokens) When(string) time.Duration { l.n++; return 0 }

// TestFullServerUsesOneToken checks that a resource uses only one token
// from the global rate limiter while waiting for a slot.
func TestFullServerUsesOneToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, s, l := server(), &fakeServer{}, &tokens{}
		start(t.Context(), xsql.MaxSessions, "Role", func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			_, _ = query(ctx, name, s)
			time.Sleep(time.Minute)
			return reconcile.Result{}, nil
		})
		var last error
		r := rated("Role", reconcile.Func(func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			_, last = query(ctx, name, s)
			return reconcile.Result{}, nil
		}), l)
		a, b := reconcile.Request{}, reconcile.Request{}
		a.Name, b.Name = "a", "b"
		check := func(step string, req reconcile.Request, conflict bool, want int) {
			t.Helper()
			if _, err := r.Reconcile(t.Context(), req); err != nil || kerrors.IsConflict(last) != conflict || l.n != want {
				t.Errorf("%s: errors %v and %v, %d tokens, want conflict %v and %d tokens", step, err, last, l.n, conflict, want)
			}
		}
		check("full", a, true, 1)
		check("still full", a, true, 1)
		check("another resource", b, true, 2)
		time.Sleep(2 * time.Minute)
		check("free", a, false, 2)
		check("next poll", a, false, 3)
	})
}

// TestStatusWriteFreesPlace checks that a slow API server cannot
// hold a slot during status.update, the last write.
func TestStatusWriteFreesPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name, s := server(), &fakeServer{}
		slow := freeing{interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				time.Sleep(time.Minute)
				return nil
			},
		})}
		start(t.Context(), xsql.MaxSessions-2, "Role", func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			_, err := query(ctx, name, s)
			return reconcile.Result{}, errors.Join(err, slow.Status().Update(ctx, &corev1.Secret{}))
		})
		start(t.Context(), 1, "Role", func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			if _, err := query(ctx, name, s); err != nil {
				t.Errorf("query failed while other resources wrote status: %v", err)
			}
			return reconcile.Result{}, nil
		})
		time.Sleep(2 * time.Minute)
	})
}

// TestIAMFailsAlone checks that an IAM token failure does not affect
// a password login. The two logins can fail for different reasons.
func TestIAMFailsAlone(t *testing.T) {
	creds := map[string][]byte{
		xpv2.CredentialsSecretEndpointKey: []byte("127.0.0.1"),
		xpv2.CredentialsSecretPortKey:     []byte("2"),
	}
	noToken := io.ErrUnexpectedEOF
	token := func(context.Context) (string, error) { return "", noToken }
	exec := func(db xsql.DB) error {
		c := &xsql.Caller{Kind: "Role"}
		defer c.Free()
		return db.Exec(xsql.WithCaller(t.Context(), c), xsql.Query{String: "SELECT 1"})
	}
	if err := exec(postgresql.NewWithPasswordProvider(creds, "postgres", "disable", token)); !errors.Is(err, noToken) {
		t.Fatalf("IAM login returned %v, want the token error", err)
	}
	if err := exec(postgresql.New(creds, "postgres", "disable")); errors.Is(err, noToken) {
		t.Errorf("password login returned the IAM login error")
	}
}

// TestClientsAreLimited checks that each client respects the session
// limit, including when it reads the server version.
func TestClientsAreLimited(t *testing.T) {
	creds := map[string][]byte{
		xpv2.CredentialsSecretEndpointKey: []byte("127.0.0.1"),
		xpv2.CredentialsSecretPortKey:     []byte("1"),
	}
	token := func(context.Context) (string, error) { return "token", nil }
	for name, db := range map[string]xsql.DB{
		"PostgreSQL":    postgresql.New(creds, "postgres", "disable"),
		"PostgreSQLIAM": postgresql.NewWithPasswordProvider(creds, "postgres", "disable", token),
		"MySQL":         mysql.New(creds, nil, nil, false),
		"MySQLIAM":      mysql.NewWithPasswordProvider(creds, nil, nil, true, token),
		"MSSQL":         mssql.New(creds, "master"),
	} {
		t.Run(name, func(t *testing.T) {
			for range xsql.MaxSessions - 2 {
				c := &xsql.Caller{Kind: "Role"}
				defer c.Free()
				if _, err := query(xsql.WithCaller(t.Context(), c), "127.0.0.1:1", &fakeServer{}); err != nil {
					t.Fatal(err)
				}
			}
			ctx := xsql.WithCaller(t.Context(), &xsql.Caller{Kind: "Role"})
			if err := db.Exec(ctx, xsql.Query{String: "SELECT 1"}); !kerrors.IsConflict(err) {
				t.Errorf("Exec: got %v, want a conflict", err)
			}
			if _, err := db.GetServerVersion(ctx); !kerrors.IsConflict(err) {
				t.Errorf("GetServerVersion: got %v, want a conflict", err)
			}
			if err := db.Scan(ctx, xsql.Query{String: "SELECT 1"}, new(int)); !kerrors.IsConflict(err) {
				t.Errorf("Scan: got %v, want a conflict", err)
			}
			if rows, err := db.Query(ctx, xsql.Query{String: "SELECT 1"}); !kerrors.IsConflict(err) {
				t.Errorf("Query: got %v, want a conflict", err)
				_ = rows.Close()
			}
		})
	}
}
