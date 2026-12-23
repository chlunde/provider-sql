//go:build simtest

package sim

import (
	"context"
	"testing/synctest"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// costs uses the same laptop measurements from kind for every scenario.
var costs = struct {
	WatchDelay, APIWrite, Login, CreateDB, FailLogin, Refused time.Duration
	Cores                                                     int
}{
	// On kind, the watch event arrived 0.3 ms after the write response.
	// An immediate retry can read the old version. That extra attempt
	// moves the retry wait up one step.
	WatchDelay: 300 * time.Microsecond,
	APIWrite:   7 * time.Millisecond,  // The worker waits for the write.
	Login:      6 * time.Millisecond,  // A successful login and its statements.
	CreateDB:   18 * time.Millisecond, // Extra time for CREATE DATABASE.
	FailLogin:  4 * time.Millisecond,  // Delay for a failed login.
	Refused:    1 * time.Millisecond,  // Delay for a refused connection.
	Cores:      6,                     // API writes and PostgreSQL share these cores.
}

// simulated runs the provider's controllers in the test process.
// They use a simulated API server and PostgreSQL in Docker.
// Run scenarios inside synctest.Test so waits advance virtual time.
type simulated struct {
	ctx    context.Context
	cancel context.CancelFunc
	rec    *record
	api    *apiServer
	pg     *pgServer
	p      *provider
}

func newSimulated(ctx context.Context, rec *record, port int) *simulated {
	ctx, cancel := context.WithCancel(ctx)
	cpu := make(chan struct{}, costs.Cores)
	s := &simulated{ctx: ctx, cancel: cancel, rec: rec, api: newAPIServer(cpu),
		pg: &pgServer{rec: rec, cpu: cpu, port: port}}
	servers.Store(s.pg.addr(), s.pg)
	for _, l := range lists() {
		go watchReady(ctx, s.api.store, l, rec)
	}
	synctest.Wait() // Let the watches start before the first write.
	return s
}

func (s *simulated) put(ctx context.Context, o client.Object) error { return s.api.put(ctx, o) }

func (s *simulated) pgPort() int        { return s.pg.port }
func (s *simulated) startServer() error { s.pg.up.Store(true); return nil }
func (s *simulated) stopServer() error  { s.pg.up.Store(false); return nil }

func (s *simulated) startProvider(poll time.Duration) error {
	p, err := start(s.ctx, s.api, poll, s.rec)
	s.p = p
	return err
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
	servers.Delete(s.pg.addr())
}
