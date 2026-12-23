//go:build simtest

package sim

import (
	"slices"
	"strings"
	"sync"
	"time"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

// Login outcomes form the suffixes of the logins_ metrics.
const (
	okLogin  = "ok"
	failPW   = "wrong_password"
	failNoDB = "no_database"
)

// record uses the same metric definitions for simulated time and real time.
// On kind it timestamps events when the test receives them.
type record struct {
	mu     sync.Mutex
	t0     time.Time
	phases []phase
	logins map[string][]time.Duration // Login times by outcome.
	recs   map[string][]time.Duration // "role/r-0001" -> reconcile starts
	ready  map[string][]readyEv       // "role/r-0001" -> changes in readiness (Ready and Synced)
	peak   int                        // Peak across all phases.
	err    error                      // First error that invalidates the run.
}

type phase struct {
	name string
	at   time.Duration
}

type readyEv struct {
	at time.Duration
	ok bool
}

func newRecord() *record {
	return &record{t0: time.Now(), logins: map[string][]time.Duration{},
		recs: map[string][]time.Duration{}, ready: map[string][]readyEv{}}
}

func (r *record) lock() func() { r.mu.Lock(); return r.mu.Unlock }

func (r *record) phase(name string) {
	defer r.lock()()
	r.phases = append(r.phases, phase{name, time.Since(r.t0)})
}

func (r *record) login(kind string) {
	defer r.lock()()
	r.logins[kind] = append(r.logins[kind], time.Since(r.t0))
}

func (r *record) sessions(open int) {
	defer r.lock()()
	r.peak = max(r.peak, open)
}

func (r *record) reconcile(key string) {
	defer r.lock()()
	r.recs[key] = append(r.recs[key], time.Since(r.t0))
}

func (r *record) sawReady(key string, ok bool) {
	defer r.lock()()
	r.ready[key] = append(r.ready[key], readyEv{time.Since(r.t0), ok})
}

func (r *record) fail(err error) {
	defer r.lock()()
	if r.err == nil {
		r.err = err
	}
}

func (r *record) failed() error {
	defer r.lock()()
	return r.err
}

func (r *record) countReady() int {
	defer r.lock()()
	n := 0
	for _, ev := range r.ready {
		if ev[len(ev)-1].ok {
			n++
		}
	}
	return n
}

// metrics measures time in seconds from the start of each phase.
// A resource is ready when both Ready and Synced are true.
//
//	<phase>.logins_ok, .logins_<failure>  logins by outcome
//	<phase>.failed_logins_peak_1s         most failures in any second
//	<phase>.reconciles                    reconcile starts
//	<phase>.reconciled_all_s              time until each resource starts a reconcile
//	<phase>.ready_p50_s, .ready_p99_s     time to stay ready through phase end
//	<phase>.not_ready                     observed resources still unready
//
// Check not_ready first. The percentiles exclude those resources.
// open_sessions_max covers the whole run.
func (r *record) metrics() map[string]float64 {
	defer r.lock()()
	S := map[string]float64{"open_sessions_max": float64(r.peak)}
	for i, p := range r.phases[:len(r.phases)-1] { // The final mark ends the last phase.
		a, b := p.at, r.phases[i+1].at
		put := func(k string, v float64) { S[p.name+"."+k] = v }

		var failed []time.Duration
		for kind, all := range r.logins {
			ts := between(all, a, b)
			put("logins_"+kind, float64(len(ts)))
			if kind != okLogin {
				failed = append(failed, ts...)
			}
		}
		put("failed_logins_peak_1s", float64(peak(failed, time.Second)))

		n, first := 0, []time.Duration{}
		for _, all := range r.recs {
			if ts := between(all, a, b); len(ts) > 0 {
				n += len(ts)
				first = append(first, ts[0]-a)
			}
		}
		put("reconciles", float64(n))
		if len(first) > 0 && len(first) == len(r.ready) {
			put("reconciled_all_s", slices.Max(first).Seconds())
		}

		var took []time.Duration
		missing := 0
		for _, ev := range r.ready {
			at, seen, ok := readyBy(ev, b)
			switch {
			case ok:
				took = append(took, max(0, at-a))
			case seen:
				missing++
			}
		}
		put("not_ready", float64(missing))
		if len(took) > 0 && slices.Max(took) > 0 {
			put("ready_p50_s", quantile(took, .5).Seconds())
			put("ready_p99_s", quantile(took, .99).Seconds())
		}
	}
	return S
}

// readyBy reports whether the watch saw the resource by end and whether
// it was ready then. If so, at marks the start of its last uninterrupted
// period of readiness.
func readyBy(ev []readyEv, end time.Duration) (at time.Duration, seen, ok bool) {
	for _, e := range ev {
		if e.at > end {
			break
		}
		if e.ok && !ok {
			at = e.at
		}
		seen, ok = true, e.ok
	}
	return at, seen, ok
}

func between(ts []time.Duration, a, b time.Duration) (out []time.Duration) {
	for _, t := range ts {
		if t >= a && t < b {
			out = append(out, t)
		}
	}
	return out
}

// peak counts the most events in any sliding window of length w.
func peak(ts []time.Duration, w time.Duration) int {
	slices.Sort(ts)
	first, most := 0, 0
	for i := range ts {
		for ts[i]-ts[first] >= w {
			first++
		}
		most = max(most, i-first+1)
	}
	return most
}

func quantile(ts []time.Duration, p float64) time.Duration {
	slices.Sort(ts)
	return ts[int(float64(len(ts)-1)*p+.5)]
}

// seen requires both conditions because Ready alone can stay true after
// a reconcile fails.
func (r *record) seen(o client.Object) {
	mr, ok := o.(interface {
		GetCondition(ct xpv2.ConditionType) xpv2.Condition
	})
	if k := keyOf(o); ok && k != "" {
		r.sawReady(k, mr.GetCondition(xpv2.TypeReady).Status == corev1.ConditionTrue &&
			mr.GetCondition(xpv2.TypeSynced).Status == corev1.ConditionTrue)
	}
}

// keyOf identifies a resource by type and name, for example "role/r-0001".
func keyOf(o client.Object) string {
	switch o.(type) {
	case *pgv1.Role:
		return "role/" + o.GetName()
	case *pgv1.Database:
		return "database/" + o.GetName()
	case *pgv1.Schema:
		return "schema/" + o.GetName()
	case *pgv1.Grant:
		return "grant/" + o.GetName()
	}
	return ""
}

// kindOf extracts the type from a managed PostgreSQL controller name.
// For example, "managed/role.postgresql.sql.crossplane.io" gives "role".
// It ignores namespaced controllers and the ProviderConfig controller.
func kindOf(controller string) string {
	name, managed := strings.CutPrefix(controller, "managed/")
	kind, group, _ := strings.Cut(name, ".")
	if !managed || group != "postgresql.sql.crossplane.io" {
		return ""
	}
	return kind
}
