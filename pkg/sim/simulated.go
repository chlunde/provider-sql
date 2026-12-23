//go:build simtest

package sim

import (
	"context"
	"errors"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"

	"github.com/crossplane-contrib/provider-sql/pkg/clients/xsql"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/database"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/grant"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/role"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/schema"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/setup"
)

// costs are measured on kind on a laptop, the same for all scenarios.
var costs = struct {
	WatchDelay, APIWrite, Login, Query, CreateDB, FailLogin, Refused, StartProvider time.Duration
	Cores                                                                           int
}{
	// The event of a write follows its response, so a retry at once reads the
	// version before its own last write: one extra attempt, one backoff step.
	WatchDelay:    300 * time.Microsecond,
	APIWrite:      8 * time.Millisecond,   // blocks the worker
	Login:         5 * time.Millisecond,   // the provider logs in for every statement
	Query:         1 * time.Millisecond,   // one statement
	CreateDB:      18 * time.Millisecond,  // CREATE DATABASE on top of Query
	FailLogin:     4 * time.Millisecond,   // until a FATAL
	Refused:       1 * time.Millisecond,   // connection refused
	StartProvider: 330 * time.Millisecond, // until its controllers start
	Cores:         6,                      // shared by logins and API writes
}

// simulated is the world of fakes. Run it in a synctest bubble.
type simulated struct {
	ctx    context.Context
	cancel context.CancelFunc
	rec    *record
	api    *apiServer
	pg     *pgServer
	p      *provider
}

func newSimulated(ctx context.Context, rec *record) *simulated {
	ctx, cancel := context.WithCancel(ctx)
	cpu := make(chan struct{}, costs.Cores)
	s := &simulated{ctx: ctx, cancel: cancel, rec: rec, api: newAPIServer(cpu), pg: newPGServer(rec, cpu)}
	s.api.seen = rec.seen
	go s.api.inform(ctx)
	return s
}

func (s *simulated) put(ctx context.Context, o client.Object) error { return s.api.put(ctx, o) }

func (s *simulated) startServer() error { s.pg.setUp(true); return nil }
func (s *simulated) stopServer() error  { s.pg.setUp(false); return nil }

func (s *simulated) startProvider(poll time.Duration) error {
	time.Sleep(costs.StartProvider)
	s.p = start(s.ctx, s.api, s.pg, poll, s.rec)
	return nil
}

func (s *simulated) stopProvider() {
	if s.p != nil {
		s.p.stop()
		s.p = nil
	}
}

func (s *simulated) close() {
	s.stopProvider()
	s.cancel()
	_ = s.pg.rows.Close()
}

// setupAll registers the controllers through their own setup, with the fake
// API server and PostgreSQL injected (sim_seam.go in each package).
func setupAll(m ctrl.Manager, o xpcontroller.Options, kube client.Client, pg *pgServer) error {
	newDB := func(creds map[string][]byte, database, _ string, _ xsql.PasswordProvider) xsql.DB {
		return &fakeDB{h: pg, db: database, creds: creds}
	}
	return errors.Join(
		setup.Setup(m, o, role.SimConfig(kube, newDB)),
		setup.Setup(m, o, database.SimConfig(kube, newDB)),
		setup.Setup(m, o, grant.SimConfig(kube, newDB)),
		setup.Setup(m, o, schema.SimConfig(kube, newDB)),
	)
}
