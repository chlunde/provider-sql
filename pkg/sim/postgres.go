//go:build simtest

package sim

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/crossplane-contrib/provider-sql/pkg/clients/postgresql"
)

// startPostgres starts a new container and waits for PostgreSQL to accept
// TCP connections. Docker uses publish as the value of -p.
func startPostgres(ctx context.Context, name, publish string) error {
	removePostgres(name) // Remove any container with this name.
	if _, err := sh(ctx, "docker", "run", "-d", "--name", name, "-p", publish,
		"-e", "POSTGRES_PASSWORD="+goodPW, "postgres:17", "-c", "max_connections=500",
		"-c", "log_connections=on", "-c", "log_disconnections=on", "-c", "log_line_prefix=[%p] "); err != nil {
		return err
	}
	return waitPostgres(ctx, name)
}

func waitPostgres(ctx context.Context, name string) error {
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		// Use TCP to skip the temporary server that initializes the database.
		// That server accepts only Unix socket connections.
		_, err := sh(ctx, "docker", "exec", name, "pg_isready", "-U", "postgres", "-h", "127.0.0.1")
		if err == nil || time.Since(start) > time.Minute {
			return err
		}
	}
}

func removePostgres(name string) { _, _ = sh(context.Background(), "docker", "rm", "-fv", name) }

// publishedPort returns the host port that Docker chose for the container.
func publishedPort(ctx context.Context, name string) (port int, err error) {
	out, err := sh(ctx, "docker", "port", name, "5432/tcp")
	if err == nil {
		_, err = fmt.Sscanf(strings.TrimSpace(out), "127.0.0.1:%d", &port)
	}
	return port, err
}

// pgServer counts logins and simulates login delays for the provider's
// PostgreSQL client. During a simulated outage, the dialer refuses new
// connections to the container.
//
//	provider ─▶ lib/pq ─▶ dialer ─▶ pgConn ─▶ PostgreSQL container
//	                                  └▶ record: logins, open sessions
//
// Virtual time stops while a connection waits for PostgreSQL.
// The provider leaves no reads pending between calls.
type pgServer struct {
	rec  *record
	cpu  chan struct{} // Shares cores with API writes. See useCPU.
	port int
	up   atomic.Bool
	open atomic.Int32 // Sessions that passed the password check.
}

func (s *pgServer) addr() string { return fmt.Sprintf("127.0.0.1:%d", s.port) }

// servers maps each address to a pgServer. Parallel scenarios share a dialer.
var servers sync.Map // "127.0.0.1:49153" -> *pgServer

func init() { postgresql.SetDialer(dialer{}) }

type dialer struct{}

func (d dialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d dialer) DialTimeout(network, addr string, _ time.Duration) (net.Conn, error) {
	return d.Dial(network, addr)
}

func (dialer) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	v, ok := servers.Load(addr)
	if !ok {
		return nil, fmt.Errorf("no PostgreSQL server registered for %s", addr)
	}
	s := v.(*pgServer)
	if !s.up.Load() {
		time.Sleep(costs.Refused)
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	}
	c, err := reach(network, addr)
	if err != nil {
		s.rec.fail(err) // A container failure invalidates the run.
		return nil, err
	}
	return &pgConn{Conn: c, s: s}, nil
}

// realTick ticks in real time because it starts outside a synctest bubble.
// Virtual time stops while a scenario waits for it.
var realTick = time.Tick(20 * time.Millisecond)

// reach connects to PostgreSQL. The provider opens a connection for each
// call, so Docker and the host can run out of ports for a while. Docker then
// accepts a connection and drops it (EOF). Try again until a server answers.
func reach(network, addr string) (c net.Conn, err error) {
	for range 3000 {
		if c, err = net.Dial(network, addr); err == nil {
			// Free the port at once. macOS otherwise keeps it for 30 s.
			_ = c.(*net.TCPConn).SetLinger(0)
			// SSLRequest: the server answers N (no) and waits for the login.
			_, _ = c.Write([]byte{0, 0, 0, 8, 4, 210, 22, 47})
			if _, err = io.ReadFull(c, make([]byte, 1)); err == nil {
				return c, nil
			}
			_ = c.Close()
		}
		<-realTick
	}
	return nil, fmt.Errorf("cannot reach PostgreSQL at %s: %w", addr, err)
}

// pgConn checks the server's first replies to determine the login outcome.
type pgConn struct {
	net.Conn
	s     *pgServer
	start []byte // Server replies until the login outcome is known.
	login string // Login outcome, empty until known.
	once  sync.Once
}

// Ignore virtual deadlines because the connection uses real time.
func (c *pgConn) SetDeadline(time.Time) error      { return nil }
func (c *pgConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pgConn) SetWriteDeadline(time.Time) error { return nil }

func (c *pgConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.login != "" {
		return n, err
	}
	c.start = append(c.start, b[:n]...)
	c.login = outcome(c.start)
	switch c.login {
	case "":
		return n, err
	case okLogin, failNoDB: // PostgreSQL checks the password before the database.
		c.s.rec.sessions(int(c.s.open.Add(1)))
	}
	cost := costs.Login
	if c.login != okLogin {
		cost = costs.FailLogin
	}
	useCPU(c.s.cpu, cost)
	c.s.rec.login(c.login)
	return n, err
}

func (c *pgConn) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("CREATE DATABASE")) {
		useCPU(c.s.cpu, costs.CreateDB)
	}
	return c.Conn.Write(b)
}

func (c *pgConn) Close() error {
	c.once.Do(func() {
		if c.login == okLogin || c.login == failNoDB {
			c.s.open.Add(-1)
		}
	})
	return c.Conn.Close()
}

// outcome looks for an error code in field C of a PostgreSQL error reply.
// ReadyForQuery (Z, length 5) signals a successful login.
func outcome(b []byte) string {
	switch {
	case bytes.Contains(b, []byte("C28P01\x00")):
		return failPW
	case bytes.Contains(b, []byte("C3D000\x00")):
		return failNoDB
	case bytes.Contains(b, []byte("Z\x00\x00\x00\x05")):
		return okLogin
	}
	return ""
}
