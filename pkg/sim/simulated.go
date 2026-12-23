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

// costs uses the same laptop measurements from kind for every scenario.
var costs = struct {
	WatchDelay, APIWrite, Login, Query, CreateDB, FailLogin, Refused, StartProvider time.Duration
	Cores                                                                           int
}{
	// On kind, the watch event arrived 0.3 ms after the write response.
	// An immediate retry can read the old version. That extra attempt
	// moves the retry wait up one step.
	WatchDelay:    300 * time.Microsecond,
	APIWrite:      8 * time.Millisecond,   // The worker waits for the write.
	Login:         5 * time.Millisecond,   // One login per session, even for a transaction.
	Query:         1 * time.Millisecond,   // Once per session, including ExecTx.
	CreateDB:      18 * time.Millisecond,  // Extra time for CREATE DATABASE in Exec.
	FailLogin:     4 * time.Millisecond,   // Time until PostgreSQL reports FATAL.
	Refused:       1 * time.Millisecond,   // Time until the connection fails.
	StartProvider: 330 * time.Millisecond, // Delay before controller setup.
	Cores:         6,                      // API writes and PostgreSQL share these cores.
}

// simulated runs the provider's controllers with a simulated API server
// and PostgreSQL. Use synctest.Test so waits advance virtual time.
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

// setupAll passes simulated clients to the controller settings copied
// in each sim_seam.go. Update those copies by hand when Setup changes.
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
