//go:build simtest

package sim

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

// The ProviderConfig controller also logs "Reconciling" when resources
// start using a config. Only count cluster-scoped managed resources.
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

// TestOutcome checks sample login replies from PostgreSQL 17.
func TestOutcome(t *testing.T) {
	for in, want := range map[string]string{
		"R\x00\x00\x00\x17\x00\x00\x00\x0aSCRAM-SHA-256\x00\x00":                            "",
		"E\x00\x00\x00\x40SFATAL\x00VFATAL\x00C28P01\x00Mpassword":                          failPW,
		"R\x00\x00\x00\x08\x00\x00\x00\x00E\x00\x00\x00\x40SFATAL\x00VFATAL\x00C3D000\x00M": failNoDB,
		"R\x00\x00\x00\x08\x00\x00\x00\x00Z\x00\x00\x00\x05I":                               okLogin,
	} {
		if got := outcome([]byte(in)); got != want {
			t.Errorf("outcome(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWrites checks that unchanged updates produce no watch event, stale
// updates conflict and canceled requests fail.
func TestWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := newAPIServer(make(chan struct{}, 1))
		w, err := s.watch(ctx, &pgv1.RoleList{})
		if err != nil {
			t.Fatal(err)
		}
		events := 0
		go func() {
			for range w.ResultChan() {
				events++
			}
		}()
		step := func(what string, err error, want int) {
			time.Sleep(time.Second)
			synctest.Wait()
			if err != nil || events != want {
				t.Errorf("%s: got error %v and %d events, want no error and %d events", what, err, events, want)
			}
		}
		kube := s.client(s.store)
		step("create", s.put(ctx, roles(1)[0]), 1)
		o := &pgv1.Role{}
		if err := kube.Get(ctx, client.ObjectKey{Name: "r-0000"}, o); err != nil {
			t.Fatal(err)
		}
		stale := o.DeepCopy()
		step("update unchanged object", kube.Update(ctx, o), 1)
		step("update unchanged status", kube.Status().Update(ctx, o), 1)
		o.Spec.ProviderConfigReference.Name = "b"
		step("change ProviderConfig reference", kube.Update(ctx, o), 2)
		stale.Spec.ProviderConfigReference.Name = "c"
		if err := kube.Update(ctx, stale); !apierrors.IsConflict(err) {
			t.Errorf("stale resourceVersion: got %v, want conflict", err)
		}

		dead, kill := context.WithCancel(ctx)
		kill()
		o.Spec.ProviderConfigReference.Name = "c"
		if err := kube.Update(dead, o); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled write: got %v, want context.Canceled", err)
		}
		step("delete", kube.Delete(ctx, o), 3)
	})
}

// Role x loses readiness and recovers. Role y never becomes ready.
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
		t.Error("unexpected b.reconciled_all_s because role/y had no reconcile in phase b")
	}
}

// TestPgLine uses PostgreSQL 17 log entries.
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
		t.Errorf("got logins %v and peak %d, want one login per outcome and two open sessions at peak", rec.logins, rec.peak)
	}
}

// An early exit from the provider or docker logs can leave counts too low.
// TestLostOutput checks that only an unexpected exit fails the run.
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
			t.Errorf("expected exit = %v, run failed = %v, want opposite values", ending, failed)
		}
	}
}

// TestStart starts the provider many times. If controllers run before Setup
// is done, one waits for its cache with a lock that Setup needs. Virtual time
// then stops and the test hangs.
func TestStart(t *testing.T) {
	for range 200 {
		synctest.Test(t, func(t *testing.T) {
			w := newSimulated(t.Context(), newRecord(), 0)
			if err := w.startProvider(time.Minute); err != nil {
				t.Error(err)
			}
			time.Sleep(time.Second)
			w.close()
		})
	}
}
