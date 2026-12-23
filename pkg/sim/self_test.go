//go:build simtest

package sim

import (
	"context"
	"errors"
	"maps"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lib/pq"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
	"github.com/crossplane-contrib/provider-sql/pkg/clients/xsql"
)

// Tests of the simulator itself.

// TestKindOf: only managed resources count. The ProviderConfig controller
// also logs "Reconciling", for every resource that starts to use one.
func TestKindOf(t *testing.T) {
	for controller, want := range map[string]string{
		"managed/role.postgresql.sql.crossplane.io":                  "role",
		"managed/role.postgresql.sql.m.crossplane.io":                "",
		"providerconfig/providerconfig.postgresql.sql.crossplane.io": "",
	} {
		if got := kindOf(controller); got != want {
			t.Errorf("kindOf(%q) = %q, want %q", controller, got, want)
		}
	}
}

// TestStatements: the fake server answers with PostgreSQL's error codes, and
// each login ends up in the record.
func TestStatements(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := newRecord()
		h := newPGServer(rec, make(chan struct{}, 1))
		defer h.rows.Close() //nolint:errcheck
		h.setUp(true)
		for _, c := range []struct{ pw, db, q, code string }{
			{badPW, "postgres", `CREATE ROLE "r"`, "28P01"},
			{goodPW, "d", `CREATE ROLE "r"`, "3D000"},
			{goodPW, "postgres", `GRANT CONNECT ON DATABASE "d" TO "r"`, "42704"},
			{goodPW, "postgres", `CREATE ROLE "r"`, ""},
			{goodPW, "postgres", `CREATE ROLE "r"`, "42710"},
			{goodPW, "postgres", `GRANT CONNECT ON DATABASE "d" TO "r"`, "3D000"},
			{goodPW, "postgres", `CREATE DATABASE "d" OWNER "nobody"`, "42704"},
			{goodPW, "postgres", `CREATE DATABASE "d" OWNER "r"`, ""},
			{goodPW, "d", `GRANT CONNECT ON DATABASE "d" TO "r"`, ""},
		} {
			got := ""
			var e *pq.Error
			if err := login(h, c.pw, c.db).Exec(t.Context(), xsql.Query{String: c.q}); errors.As(err, &e) {
				got = string(e.Code)
			}
			if got != c.code {
				t.Errorf("%s: code %q, want %q", c.q, got, c.code)
			}
		}
		h.setUp(false)
		if err := login(h, goodPW, "postgres").Exec(t.Context(), xsql.Query{String: `CREATE ROLE "x"`}); !errors.Is(err, errRefused) {
			t.Errorf("server down: %v", err)
		}
		h.setUp(true)
		n := map[string]int{}
		for k, ts := range rec.logins {
			n[k] = len(ts)
		}
		if want := map[string]int{okLogin: 7, failPW: 1, failNoDB: 1}; !maps.Equal(n, want) || rec.failed() != nil {
			t.Errorf("logins %v, want %v; %v", n, want, rec.failed())
		}
		if err := login(h, goodPW, "postgres").Exec(t.Context(), xsql.Query{String: "VACUUM"}); err == nil || rec.failed() == nil {
			t.Error("a statement the fake does not model must end the run")
		}
	})
}

func login(h *pgServer, pw, db string) xsql.DB {
	return &fakeDB{h: h, db: db, creds: map[string][]byte{"password": []byte(pw)}}
}

// TestWrites: as with a real API server, a write that changes nothing causes
// no watch event, a stale resourceVersion is a conflict, and a stopped
// provider's write fails.
func TestWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := newAPIServer(make(chan struct{}, 1))
		events := 0
		w.seen = func(client.Object) { events++ }
		go w.inform(ctx)
		step := func(what string, err error, want int) {
			time.Sleep(time.Second)
			synctest.Wait()
			if err != nil || events != want {
				t.Errorf("%s: %v, %d events so far, want %d", what, err, events, want)
			}
		}
		step("create", w.put(ctx, roles(1)[0]), 1)
		o := &pgv1.Role{}
		if err := w.kube.Get(ctx, client.ObjectKey{Name: "r-0000"}, o); err != nil {
			t.Fatal(err)
		}
		stale := o.DeepCopy()
		step("same again", w.kube.Update(ctx, o), 1)
		step("same status", w.kube.Status().Update(ctx, o), 1)
		o.Spec.ProviderConfigReference.Name = "b"
		step("change", w.kube.Update(ctx, o), 2)
		stale.Spec.ProviderConfigReference.Name = "c"
		if err := w.kube.Update(ctx, stale); !apierrors.IsConflict(err) {
			t.Errorf("write with a stale resourceVersion: %v", err)
		}

		dead, kill := context.WithCancel(ctx)
		kill()
		o.Spec.ProviderConfigReference.Name = "c"
		if err := w.kube.Update(dead, o); !errors.Is(err, context.Canceled) {
			t.Errorf("write by a stopped provider: %v", err)
		}
	})
}

// TestMetrics: two resources, one Ready, lost and Ready again, one never.
func TestMetrics(t *testing.T) {
	const s = time.Second
	rec := newRecord()
	rec.phases = []phase{{"a", 10 * s}, {"b", 20 * s}, {"end", 30 * s}}
	rec.ready["role/x"] = []readyEv{{11 * s, true}, {21 * s, false}, {25 * s, true}, {26 * s, true}}
	rec.ready["role/y"] = []readyEv{{11 * s, false}}
	rec.recs["role/x"] = []time.Duration{11 * s, 21 * s}
	rec.recs["role/y"] = []time.Duration{12 * s, 13 * s}
	rec.logins[okLogin] = []time.Duration{11 * s}
	rec.logins[failPW] = []time.Duration{12 * s, 12*s + 500*time.Millisecond, 13 * s, 22 * s}
	got := rec.metrics()
	for k, want := range map[string]float64{
		"a.ready_p50_s": 1, "a.not_ready": 1, "b.ready_p50_s": 5, "b.not_ready": 1,
		"a.reconciles": 3, "a.reconciled_all_s": 2, "b.reconciles": 1,
		"a.logins_ok": 1, "a.logins_wrong_password": 3, "a.failed_logins_peak_1s": 2,
	} {
		if v, ok := got[k]; !ok || v != want {
			t.Errorf("%s = %v, want %v", k, v, want)
		}
	}
	if _, ok := got["b.reconciled_all_s"]; ok {
		t.Error("b.reconciled_all_s, but y was not reconciled in b")
	}
}

// TestPgLine reads a server log as PostgreSQL 17 writes it.
func TestPgLine(t *testing.T) {
	rec := newRecord()
	f := (&kind{rec: rec}).pgLine()
	for _, l := range []string{
		"[1] LOG:  connection received: host=172.17.0.1 port=5",
		"[1] LOG:  connection authorized: user=postgres database=postgres",
		"[2] FATAL:  password authentication failed for user \"postgres\"",
		"[3] LOG:  connection authorized: user=postgres database=x",
		"[3] FATAL:  database \"x\" does not exist",
		"[1] LOG:  disconnection: session time: 0:00:00.004 user=postgres",
		"[4] FATAL:  the database system is starting up",
	} {
		f(l)
	}
	if len(rec.logins[okLogin]) != 1 || len(rec.logins[failPW]) != 1 || len(rec.logins[failNoDB]) != 1 || rec.peak != 2 {
		t.Errorf("logins %v, peak %d", rec.logins, rec.peak)
	}
}

// TestLostOutput: a provider or a docker logs that ends before it may ends
// the run, or its numbers would only be too low.
func TestLostOutput(t *testing.T) {
	for _, ending := range []bool{false, true} {
		k := &kind{ctx: t.Context(), rec: newRecord()}
		p, err := k.start(exec.Command("cat"), func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		p.ending.Store(ending)
		_ = p.Process.Kill()
		<-p.done
		if failed := k.rec.failed() != nil; failed == ending {
			t.Errorf("ending %v: failed %v", ending, failed)
		}
	}
}
