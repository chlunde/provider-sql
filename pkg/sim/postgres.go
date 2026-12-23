//go:build simtest

package sim

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/lib/pq"

	"github.com/crossplane-contrib/provider-sql/pkg/clients/xsql"
)

// pgServer simulates PostgreSQL logins and catalog entries. It refuses
// connections while down. A wrong password or missing database causes
// a FATAL error. A successful session can run several statements.
type pgServer struct {
	rec  *record
	cpu  chan struct{} // Shares cores with API writes. See useCPU.
	rows *sql.DB       // Use database/sql to convert simulated rows.
	open atomic.Int32  // Sessions that passed the password check.

	mu    sync.Mutex
	up    bool
	objs  map[string]bool   // "role:x", "db:x", "schema:db:x", "grant:..."
	owner map[string]string // Database and schema owners default to postgres.
}

func newPGServer(rec *record, cpu chan struct{}) *pgServer {
	return &pgServer{rec: rec, cpu: cpu, rows: sql.OpenDB(rowsDriver{}),
		objs: map[string]bool{"role:postgres": true, "db:postgres": true}, owner: map[string]string{}}
}

func (h *pgServer) setUp(up bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.up = up
}

// fakeDB opens a session for each Exec, ExecTx or Scan call.
// All statements in ExecTx share a login.
type fakeDB struct {
	h     *pgServer
	db    string
	creds map[string][]byte
}

// Match the dial error that lib/pq returns for a closed port.
var errRefused = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

func (d *fakeDB) session(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil { // Like database/sql, skip the connection if the caller already canceled.
		return err
	}
	if !d.h.isUp() {
		time.Sleep(costs.Refused)
		return errRefused
	}
	if string(d.creds[xpv2.CredentialsSecretPasswordKey]) != goodPW {
		return d.fatal(failPW, "28P01", `password authentication failed for user "postgres"`)
	}
	d.h.rec.sessions(int(d.h.open.Add(1)))
	defer d.h.open.Add(-1)
	if !d.h.has("db:" + d.db) {
		return d.fatal(failNoDB, "3D000", fmt.Sprintf(`database "%s" does not exist`, d.db))
	}
	useCPU(d.h.cpu, costs.Login)
	d.h.rec.login(okLogin)
	useCPU(d.h.cpu, costs.Query)
	return fn()
}

func (h *pgServer) isUp() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.up
}

func (h *pgServer) has(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.objs[key]
}

// fatal records a failed login and returns the PostgreSQL error.
func (d *fakeDB) fatal(kind string, code pq.ErrorCode, msg string) error {
	useCPU(d.h.cpu, costs.FailLogin)
	d.h.rec.login(kind)
	return &pq.Error{Severity: "FATAL", Code: code, Message: msg}
}

func (d *fakeDB) Exec(ctx context.Context, q xsql.Query) error {
	return d.session(ctx, func() error {
		if strings.HasPrefix(q.String, "CREATE DATABASE") {
			useCPU(d.h.cpu, costs.CreateDB)
		}
		return d.h.exec(d.db, q.String)
	})
}

func (d *fakeDB) ExecTx(ctx context.Context, ql []xsql.Query) error {
	return d.session(ctx, func() error {
		for _, q := range ql {
			if err := d.h.exec(d.db, q.String); err != nil {
				return err
			}
		}
		return nil
	})
}

// Scan uses database/sql so it converts column values in the same way
// as it would for rows from lib/pq.
func (d *fakeDB) Scan(ctx context.Context, q xsql.Query, dest ...interface{}) error {
	var rows [][]driver.Value
	err := d.session(ctx, func() error {
		rows = d.h.query(d.db, q.String, q.Parameters)
		return nil
	})
	if err != nil {
		return err
	}
	return d.h.rows.QueryRowContext(context.Background(), "", &fakeRows{rows: rows}).Scan(dest...)
}

// Query rejects requests for rows. The current scenarios only use Scan.
func (d *fakeDB) Query(_ context.Context, q xsql.Query) (*sql.Rows, error) {
	return nil, d.h.unknown(q.String)
}

func (d *fakeDB) GetConnectionDetails(u, p string) managed.ConnectionDetails {
	return managed.ConnectionDetails{
		xpv2.CredentialsSecretUserKey:     []byte(u),
		xpv2.CredentialsSecretPasswordKey: []byte(p),
		xpv2.CredentialsSecretEndpointKey: d.creds[xpv2.CredentialsSecretEndpointKey],
		xpv2.CredentialsSecretPortKey:     d.creds[xpv2.CredentialsSecretPortKey],
	}
}

func (d *fakeDB) GetServerVersion(ctx context.Context) (int, error) {
	var v int
	err := d.Scan(ctx, xsql.Query{String: "SELECT current_setting('server_version_num')::int"}, &v)
	return v, err
}

var (
	reCreate = regexp.MustCompile(`^CREATE (ROLE|DATABASE) "([^"]+)"(?: OWNER "([^"]+)")?`)
	reGrant  = regexp.MustCompile(`^(GRANT|REVOKE) .* ON (DATABASE|SCHEMA) "?([^" ]+)"? (?:TO|FROM) "?([^" ]+)"?`)
	reSchema = regexp.MustCompile(`^CREATE SCHEMA IF NOT EXISTS "([^"]+)"(?: AUTHORIZATION "([^"]+)")?`)
)

func (h *pgServer) exec(db, s string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := reSchema.FindStringSubmatch(s); m != nil {
		o := cmp.Or(m[2], "postgres")
		if err := h.need("role", o); err != nil {
			return err
		}
		h.objs["schema:"+db+":"+m[1]] = true
		h.owner["schema:"+db+":"+m[1]] = o
		return nil
	}
	if m := reCreate.FindStringSubmatch(s); m != nil {
		if m[1] == "ROLE" {
			return h.create("role:"+m[2], "42710")
		}
		if m[3] != "" {
			if err := h.need("role", m[3]); err != nil {
				return err
			}
		}
		if err := h.create("db:"+m[2], "42P04"); err != nil {
			return err
		}
		h.owner["db:"+m[2]] = cmp.Or(m[3], "postgres")
		return nil
	}
	// The provider sends REVOKE before GRANT in one transaction.
	// Both require the role and the target object to exist.
	if m := reGrant.FindStringSubmatch(s); m != nil {
		if err := h.need("role", m[4]); err != nil {
			return err
		}
		k, n := "db", m[3]
		if m[2] == "SCHEMA" {
			k, n = "schema", db+":"+m[3]
		}
		if err := h.need(k, n); err != nil || m[1] == "REVOKE" {
			return err
		}
		h.objs["grant:"+k+":"+n+":"+m[4]] = true
		return nil
	}
	return h.unknown(s)
}

// create uses the caller's PostgreSQL error code for a duplicate.
func (h *pgServer) create(key string, code pq.ErrorCode) error {
	if h.objs[key] {
		return &pq.Error{Severity: "ERROR", Code: code, Message: key + " already exists"}
	}
	h.objs[key] = true
	return nil
}

func (h *pgServer) need(kind, name string) error {
	if h.objs[kind+":"+name] || name == "PUBLIC" || strings.HasSuffix(name, ":public") {
		return nil
	}
	code := map[string]pq.ErrorCode{"role": "42704", "db": "3D000", "schema": "3F000"}[kind]
	return &pq.Error{Severity: "ERROR", Code: code, Message: fmt.Sprintf("%s %q does not exist", kind, name)}
}

// unknown records a run failure so a retry cannot hide unsupported SQL.
func (h *pgServer) unknown(s string) error {
	err := errors.New("unsupported SQL in simulated PostgreSQL. Add support in postgres.go: " + s)
	h.rec.fail(err)
	return err
}

// query simulates PostgreSQL 17 catalog reads for the default settings
// used by these scenarios.
func (h *pgServer) query(db, s string, p []any) [][]driver.Value {
	h.mu.Lock()
	defer h.mu.Unlock()
	row := func(key string, v ...driver.Value) [][]driver.Value {
		if !h.objs[key] {
			return nil
		}
		return [][]driver.Value{v}
	}
	arg := func(i int) string { // Resolve pointers as database/sql does.
		v, _ := driver.DefaultParameterConverter.ConvertValue(p[i])
		return fmt.Sprint(v)
	}
	switch {
	case strings.Contains(s, "server_version_num"):
		return [][]driver.Value{{int64(170000)}}
	case strings.Contains(s, "FROM pg_roles WHERE rolname"):
		// rolsuper, rolinherit, rolcreatedb, rolcreaterole, rolcanlogin,
		// rolreplication, rolbypassrls, rolconnlimit, rolconfig
		return row("role:"+arg(0), false, true, false, false, false, false, false, int64(-1), nil)
	case strings.Contains(s, "FROM pg_database AS db, pg_tablespace"):
		return row("db:"+arg(0), cmp.Or(h.owner["db:"+arg(0)], "postgres"), "UTF8", "en_US.utf8", "en_US.utf8", true, int64(-1), false, "pg_default")
	case strings.Contains(s, "SELECT rolname FROM pg_catalog.pg_namespace"):
		return row("schema:"+db+":"+arg(0), h.owner["schema:"+db+":"+arg(0)])
	case strings.Contains(s, "SELECT EXISTS") && strings.Contains(s, "pg_database db"):
		return [][]driver.Value{{h.objs["grant:db:"+arg(0)+":"+arg(1)]}}
	case strings.Contains(s, "SELECT EXISTS") && strings.Contains(s, "pg_namespace n"):
		return [][]driver.Value{{h.objs["grant:schema:"+db+":"+arg(0)+":"+arg(1)]}}
	}
	_ = h.unknown(s)
	return [][]driver.Value{{"sim: unsupported query"}} // Scan may accept a string. The recorded error still fails the run.
}

// fakeRows holds the result that rowsDriver receives as a query argument
// and returns to database/sql.
type fakeRows struct {
	rows [][]driver.Value
	i    int
}

func (r *fakeRows) Columns() []string {
	if len(r.rows) == 0 {
		return nil
	}
	return make([]string, len(r.rows[0]))
}
func (r *fakeRows) Close() error { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

// rowsDriver lets Scan use database/sql without a PostgreSQL connection.
type rowsDriver struct{}

func (d rowsDriver) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d rowsDriver) Driver() driver.Driver                        { return nil }
func (rowsDriver) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("Prepare unsupported") }
func (rowsDriver) Close() error                                   { return nil }
func (rowsDriver) Begin() (driver.Tx, error)                      { return nil, errors.New("Begin unsupported") }
func (rowsDriver) CheckNamedValue(*driver.NamedValue) error       { return nil }
func (rowsDriver) QueryContext(_ context.Context, _ string, args []driver.NamedValue) (driver.Rows, error) {
	return args[0].Value.(*fakeRows), nil
}
