//go:build simtest

package sim

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

const (
	goodPW = "rootpass"
	badPW  = "WRONG"

	pcName = "sim" // Shared name of the ProviderConfig and its Secret.
)

// world defines the operations that simulated runs and kind runs share.
type world interface {
	put(ctx context.Context, o client.Object) error // Create or update the object.
	pgPort() int                                    // Host port for PostgreSQL on 127.0.0.1.
	startServer() error                             // PostgreSQL keeps its data across restarts.
	stopServer() error
	startProvider(poll time.Duration) error
	stopProvider()
	close()
}

// run provides the steps in scenarios.go. A step that calls must with an
// error stops the scenario.
type run struct {
	t    *testing.T
	w    world
	rec  *record
	poll time.Duration
}

func (r *run) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

func play(t *testing.T, sc scenario, w world, rec *record) map[string]float64 {
	r := &run{t: t, w: w, rec: rec, poll: cmp.Or(sc.poll, 10*time.Minute)}
	func() {
		defer w.close()
		sc.run(r)
		rec.phase("end")
	}()
	r.must(rec.failed()) // Check for errors recorded during cleanup too.
	return rec.metrics()
}

func (r *run) phase(name string) { r.rec.phase(name) }
func (r *run) startServer()      { r.must(r.w.startServer()) }
func (r *run) stopServer()       { r.must(r.w.stopServer()) }
func (r *run) startProvider()    { r.must(r.w.startProvider(r.poll)) }
func (r *run) stopProvider()     { r.w.stopProvider() }

// hold adds SIM_SHIFT to the wait. For example, SIM_SHIFT=17s moves
// the next step to a different point in the retry cycle.
func (r *run) hold(d time.Duration) {
	shift, err := time.ParseDuration(cmp.Or(os.Getenv("SIM_SHIFT"), "0s"))
	r.must(err)
	time.Sleep(d + shift)
	r.must(r.rec.failed())
}

// apply sends objects one at a time to approximate kubectl apply.
// It spaces the requests over d unless writes take longer.
func (r *run) apply(d time.Duration, objs ...client.Object) {
	start := time.Now()
	for i, o := range objs {
		time.Sleep(time.Until(start.Add(d * time.Duration(i) / time.Duration(len(objs)))))
		r.must(r.w.put(r.t.Context(), o))
	}
}

// waitReady waits up to d for n resources to be both Ready and Synced.
// A timeout lets the scenario continue. Check not_ready for resources
// the watch saw that were still unready at the end of the phase.
func (r *run) waitReady(n int, d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end) && r.rec.countReady() < n; {
		r.must(r.rec.failed())
		time.Sleep(100 * time.Millisecond)
	}
}

// providerConfig writes the Secret first so the provider can read it
// when the ProviderConfig appears.
func (r *run) providerConfig(password string) {
	pc := &pgv1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: pcName}}
	pc.Spec.SSLMode = ptr.To("disable")
	pc.Spec.DefaultDatabase = "postgres"
	pc.Spec.Credentials.Source = pgv1.CredentialsSourcePostgreSQLConnectionSecret
	pc.Spec.Credentials.ConnectionSecretRef = &xpv2.SecretReference{Namespace: "default", Name: pcName}
	r.must(r.w.put(r.t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: pcName, Namespace: "default"},
		Data: map[string][]byte{
			xpv2.CredentialsSecretUserKey:     []byte("postgres"),
			xpv2.CredentialsSecretPasswordKey: []byte(password),
			xpv2.CredentialsSecretEndpointKey: []byte("127.0.0.1"),
			xpv2.CredentialsSecretPortKey:     []byte(strconv.Itoa(r.w.pgPort())),
		}}))
	r.must(r.w.put(r.t.Context(), pc))
}

// upsert tries to create the object first. On update it keeps the stored
// resource version, UID and finalizers.
func upsert(ctx context.Context, c client.Client, o client.Object) error {
	err := c.Create(ctx, o)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	old := o.DeepCopyObject().(client.Object)
	if err := c.Get(ctx, client.ObjectKeyFromObject(o), old); err != nil {
		return err
	}
	o.SetResourceVersion(old.GetResourceVersion())
	o.SetUID(old.GetUID())
	o.SetFinalizers(old.GetFinalizers())
	return c.Update(ctx, o)
}

// lists returns the resource types in cleanup order. The kind cluster
// must have no objects of these types at startup.
func lists() []client.ObjectList {
	return []client.ObjectList{&pgv1.GrantList{}, &pgv1.SchemaList{}, &pgv1.DatabaseList{}, &pgv1.RoleList{},
		&pgv1.ProviderConfigUsageList{}, &pgv1.ProviderConfigList{}}
}

// watchReady tracks the Ready and Synced conditions. If the watch ends,
// it starts another watch without requesting a fresh list.
func watchReady(ctx context.Context, c client.WithWatch, l client.ObjectList, rec *record) {
	wait.Until(func() {
		w, err := c.Watch(ctx, l)
		if err != nil {
			return
		}
		defer context.AfterFunc(ctx, w.Stop)() // The fake client's watch ignores ctx.
		for ev := range w.ResultChan() {
			if o, ok := ev.Object.(client.Object); ok && ev.Type != watch.Deleted {
				rec.seen(o)
			}
		}
	}, 100*time.Millisecond, ctx.Done())
}

func ref(name string) *xpv2.Reference { return &xpv2.Reference{Name: name} }

func named(format string, i int) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: fmt.Sprintf(format, i)}
}

func roles(n int) (out []client.Object) {
	for i := range n {
		o := &pgv1.Role{ObjectMeta: named("r-%04d", i)}
		o.Spec.ProviderConfigReference = ref(pcName)
		out = append(out, o)
	}
	return out
}

// chains builds n sets of references (Role <- Database <- Schema <- Grant).
// Apply all Grants first, then Schemas, Databases and Roles. Each Grant
// also refers directly to its Database and Role.
func chains(n int) []client.Object {
	var ro, db, sc, gr []client.Object
	for i := range n {
		r := &pgv1.Role{ObjectMeta: named("c%02d-role", i)}
		r.Spec.ProviderConfigReference = ref(pcName)
		d := &pgv1.Database{ObjectMeta: named("c%02d-db", i)}
		d.Spec.ProviderConfigReference = ref(pcName)
		d.Spec.ForProvider.OwnerRef = ref(r.Name)
		s := &pgv1.Schema{ObjectMeta: named("c%02d-schema", i)}
		s.Spec.ProviderConfigReference = ref(pcName)
		s.Spec.ForProvider.DatabaseRef = ref(d.Name)
		g := &pgv1.Grant{ObjectMeta: named("c%02d-grant", i)}
		g.Spec.ProviderConfigReference = ref(pcName)
		g.Spec.ForProvider.Privileges = pgv1.GrantPrivileges{"USAGE"}
		g.Spec.ForProvider.RoleRef = ref(r.Name)
		g.Spec.ForProvider.DatabaseRef = ref(d.Name)
		g.Spec.ForProvider.SchemaRef = ref(s.Name)
		ro, db, sc, gr = append(ro, r), append(db, d), append(sc, s), append(gr, g)
	}
	return slices.Concat(gr, sc, db, ro)
}
