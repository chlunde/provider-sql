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

// pgServer is a fake PostgreSQL: auth and catalogs.
//
//	open session: refused if down; FATAL if wrong password or
//	missing database; else run one statement and close.
type pgServer struct {
	rec  *record
	cpu  chan struct{} // shared cores, see useCPU
	rows *sql.DB       // converts fake rows with database/sql's Scan, see fakeRows
	open atomic.Int32  // sessions

	mu    sync.Mutex
	up    bool
	objs  map[string]bool   // "role:x", "db:x", "schema:db:x", "grant:..."
	owner map[string]string // of a db or schema in objs; default postgres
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

// fakeDB implements xsql.DB as postgresDB does: every call opens a new
// session (one login), runs its statements, closes.
type fakeDB struct {
	h     *pgServer
	db    string
	creds map[string][]byte
}

// errRefused is what lib/pq returns for a closed port: a dial *net.OpError.
var errRefused = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

// session logs in, runs fn and closes.
func (d *fakeDB) session(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil { // database/sql does not dial then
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

// fatal is a login PostgreSQL answers with a FATAL.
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

// Scan passes the row through database/sql, so that it is converted as
// lib/pq's are.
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

// Query: none of the four controllers reads more than one row.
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

// exec applies the statements the scenarios issue.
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
			h.owner["db:"+m[2]] = m[3]
		}
		return h.create("db:"+m[2], "42P04")
	}
	// The provider sends REVOKE before GRANT in one transaction; it fails
	// too when the role or object is missing.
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

// create adds a role or database; a second CREATE fails with code.
func (h *pgServer) create(key string, code pq.ErrorCode) error {
	if h.objs[key] {
		return &pq.Error{Severity: "ERROR", Code: code, Message: key + " already exists"}
	}
	h.objs[key] = true
	return nil
}

// need returns PostgreSQL's error if an object is missing.
func (h *pgServer) need(kind, name string) error {
	if h.objs[kind+":"+name] || name == "PUBLIC" || strings.HasSuffix(name, ":public") {
		return nil
	}
	code := map[string]pq.ErrorCode{"role": "42704", "db": "3D000", "schema": "3F000"}[kind]
	return &pq.Error{Severity: "ERROR", Code: code, Message: fmt.Sprintf("%s %q does not exist", kind, name)}
}

// unknown ends the run: a statement the fake does not model must never pass
// for a success.
func (h *pgServer) unknown(s string) error {
	err := errors.New("postgres.go does not model this statement, add it to exec or query: " + s)
	h.rec.fail(err)
	return err
}

// query answers the catalog reads of Role, Database, Schema and Grant
// with what PostgreSQL 17 returns for objects created with defaults.
func (h *pgServer) query(db, s string, p []any) [][]driver.Value {
	h.mu.Lock()
	defer h.mu.Unlock()
	row := func(key string, v ...driver.Value) [][]driver.Value {
		if !h.objs[key] {
			return nil
		}
		return [][]driver.Value{v}
	}
	arg := func(i int) string { // pointers resolved, as database/sql does
		v, _ := driver.DefaultParameterConverter.ConvertValue(p[i])
		return fmt.Sprint(v)
	}
	switch {
	case strings.Contains(s, "server_version_num"):
		return [][]driver.Value{{int64(170000)}}
	case strings.Contains(s, "FROM pg_roles WHERE rolname"):
		// rolsuper, rolinherit, createdb, createrole, canlogin, replication, bypassrls, connlimit, rolconfig
		return row("role:"+arg(0), false, true, false, false, false, false, false, int64(-1), nil)
	case strings.Contains(s, "FROM pg_database AS db, pg_tablespace"):
		own := cmp.Or(h.owner["db:"+arg(0)], "postgres")
		return row("db:"+arg(0), own, "UTF8", "en_US.utf8", "en_US.utf8", true, int64(-1), false, "pg_default")
	case strings.Contains(s, "SELECT rolname FROM pg_catalog.pg_namespace"):
		return row("schema:"+db+":"+arg(0), h.owner["schema:"+db+":"+arg(0)])
	case strings.Contains(s, "SELECT EXISTS") && strings.Contains(s, "pg_database db"):
		return [][]driver.Value{{h.objs["grant:db:"+arg(0)+":"+arg(1)]}}
	case strings.Contains(s, "SELECT EXISTS") && strings.Contains(s, "pg_namespace n"):
		return [][]driver.Value{{h.objs["grant:schema:"+db+":"+arg(0)+":"+arg(1)]}}
	}
	_ = h.unknown(s)
	return [][]driver.Value{{"sim: query not modelled"}} // wrong shape: Scan fails loudly
}

// fakeRows are precomputed rows on their way through database/sql: the
// argument of the query to rowsDriver, and its result.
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

// rowsDriver is the least database/sql takes for a driver.
type rowsDriver struct{}

func (d rowsDriver) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d rowsDriver) Driver() driver.Driver                        { return nil }
func (rowsDriver) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("no prepare") }
func (rowsDriver) Close() error                                   { return nil }
func (rowsDriver) Begin() (driver.Tx, error)                      { return nil, errors.New("no tx") }
func (rowsDriver) CheckNamedValue(*driver.NamedValue) error       { return nil }
func (rowsDriver) QueryContext(_ context.Context, _ string, args []driver.NamedValue) (driver.Rows, error) {
	return args[0].Value.(*fakeRows), nil
}
