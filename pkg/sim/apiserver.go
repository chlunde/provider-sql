//go:build simtest

package sim

import (
	"context"
	"reflect"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

// apiServer uses controller-runtime's fake client to store objects.
// It delays provider writes and watch events for client-go informers.
type apiServer struct {
	cpu    chan struct{} // Shared by API writes and PostgreSQL. See useCPU.
	scheme *runtime.Scheme
	mapper meta.RESTMapper
	store  client.WithWatch // current objects
}

func newScheme() *runtime.Scheme {
	// Keep the scheme small. newAPIServer maps every registered type.
	s := runtime.NewScheme()
	if err := pgv1.SchemeBuilder.AddToScheme(s); err != nil {
		panic(err)
	}
	s.AddKnownTypes(corev1.SchemeGroupVersion, &corev1.Secret{}, &corev1.SecretList{})
	metav1.AddToGroupVersion(s, corev1.SchemeGroupVersion)
	return s
}

func newAPIServer(cpu chan struct{}) *apiServer {
	scheme := newScheme()
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk := range scheme.AllKnownTypes() {
		scope := meta.RESTScopeRoot
		if gvk.Group == corev1.GroupName {
			scope = meta.RESTScopeNamespace
		}
		mapper.Add(gvk, scope)
	}
	return &apiServer{cpu: cpu, scheme: scheme, mapper: mapper, store: fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&pgv1.Role{}, &pgv1.Database{}, &pgv1.Grant{}, &pgv1.Schema{},
			&pgv1.ProviderConfig{}).Build()}
}

// client returns a client that reads from the provider's informer cache
// and writes to the store.
func (s *apiServer) client(cache client.Reader) client.Client {
	return interceptor.NewClient(s.store, interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			return cache.Get(ctx, k, o, opts...)
		},
		List: func(ctx context.Context, _ client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			return cache.List(ctx, l, opts...)
		},
		Create:            s.create,
		Update:            s.update,
		Patch:             s.patch,
		Delete:            s.delete,
		SubResourceUpdate: s.subUpdate,
		SubResourcePatch:  s.subPatch,
	})
}

// informer builds a client-go informer that lists and watches the store.
// Even metadata-only informers receive full objects. The Secret handler
// uses only the key.
func (s *apiServer) informer(_ toolscache.ListerWatcher, o runtime.Object, resync time.Duration, ix toolscache.Indexers) toolscache.SharedIndexInformer {
	gvk, err := apiutil.GVKForObject(o, s.scheme)
	if err != nil {
		panic(err)
	}
	create := func(kind string) runtime.Object {
		o, err := s.scheme.New(gvk.GroupVersion().WithKind(kind))
		if err != nil {
			panic(err)
		}
		return o
	}
	// Start the watch before listing objects to avoid missing events.
	var events watch.Interface
	lw := &toolscache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			l := create(gvk.Kind + "List").(client.ObjectList)
			var err error
			if events, err = s.watch(ctx, l); err != nil {
				return nil, err
			}
			return l, s.store.List(ctx, l)
		},
		WatchFuncWithContext: func(context.Context, metav1.ListOptions) (watch.Interface, error) {
			return events, nil
		},
	}
	return toolscache.NewSharedIndexInformer(toolscache.ToListWatcherWithWatchListSemantics(lw, s), create(gvk.Kind), resync, ix)
}

// IsWatchListSemanticsUnSupported tells informers to request a separate
// list and watch. The fake client cannot stream a list.
func (s *apiServer) IsWatchListSemanticsUnSupported() bool { return true }

// watch delays each event from the store by costs.WatchDelay.
func (s *apiServer) watch(ctx context.Context, l client.ObjectList) (watch.Interface, error) {
	src, err := s.store.Watch(ctx, l)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, src.Stop)
	type late struct {
		at time.Time
		ev watch.Event
	}
	q, out := make(chan late, 100_000), make(chan watch.Event)
	go func() { // Drain the store's buffer promptly. It holds 100 events.
		defer close(q)
		for ev := range src.ResultChan() {
			q <- late{time.Now().Add(costs.WatchDelay), ev}
		}
	}()
	go func() {
		defer close(out)
		for e := range q {
			time.Sleep(time.Until(e.at))
			select {
			case out <- e.ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return watch.NewProxyWatcher(out), nil
}

// useCPU holds a simulated core for d. The API server, etcd and PostgreSQL
// share CPU time on the laptop running kind. When all cores are busy,
// requests wait in order of arrival.
func useCPU(cpu chan struct{}, d time.Duration) {
	cpu <- struct{}{}
	time.Sleep(d)
	<-cpu
}

// write charges the API delay before it checks for cancellation.
func (s *apiServer) write(ctx context.Context, do func() error) error {
	useCPU(s.cpu, costs.APIWrite)
	if err := ctx.Err(); err != nil {
		return err
	}
	return do()
}

// replace skips updates and patches if the object looks unchanged.
// For a patch, the caller must also change the object, as Crossplane's
// reference resolver does.
func (s *apiServer) replace(ctx context.Context, obj client.Object, status bool, do func() error) error {
	return s.write(ctx, func() error {
		if cur, same := s.noop(ctx, obj, status); same {
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(cur).Elem())
			return nil
		}
		return do()
	})
}

func (s *apiServer) create(ctx context.Context, c client.WithWatch, obj client.Object, o ...client.CreateOption) error {
	return s.write(ctx, func() error { return c.Create(ctx, obj, o...) })
}

func (s *apiServer) update(ctx context.Context, c client.WithWatch, obj client.Object, o ...client.UpdateOption) error {
	return s.replace(ctx, obj, false, func() error { return c.Update(ctx, obj, o...) })
}

func (s *apiServer) subUpdate(ctx context.Context, c client.Client, sub string, obj client.Object, o ...client.SubResourceUpdateOption) error {
	return s.replace(ctx, obj, true, func() error { return c.SubResource(sub).Update(ctx, obj, o...) })
}

// Crossplane sends a merge patch as a server-side apply request when it
// resolves references. Use a merge patch here because the simulated client
// requires apiVersion and kind for apply.
func (s *apiServer) patch(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, o ...client.PatchOption) error {
	if p.Type() == types.ApplyPatchType {
		body, err := p.Data(obj)
		if err != nil {
			return err
		}
		p, o = client.RawPatch(types.MergePatchType, body), nil
	}
	return s.replace(ctx, obj, false, func() error { return c.Patch(ctx, obj, p, o...) })
}

func (s *apiServer) delete(ctx context.Context, c client.WithWatch, obj client.Object, o ...client.DeleteOption) error {
	return s.write(ctx, func() error { return c.Delete(ctx, obj, o...) })
}

func (s *apiServer) subPatch(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, o ...client.SubResourcePatchOption) error {
	return s.write(ctx, func() error { return c.SubResource(sub).Patch(ctx, obj, p, o...) })
}

// noop compares the supplied object with the stored object. It ignores
// the patch body. For a status write, only status matters.
// An unchanged update should return 200 without a new resourceVersion
// or watch event.
func (s *apiServer) noop(ctx context.Context, obj client.Object, status bool) (client.Object, bool) {
	cur := obj.DeepCopyObject().(client.Object)
	if err := s.store.Get(ctx, client.ObjectKeyFromObject(obj), cur); err != nil {
		return nil, false
	}
	if cur.GetResourceVersion() != obj.GetResourceVersion() {
		return nil, false // Let the store check for a conflict (409).
	}
	a, b := fields(cur), fields(obj)
	if status {
		return cur, equality.Semantic.DeepEqual(a["status"], b["status"])
	}
	delete(a, "status")
	delete(b, "status")
	return cur, equality.Semantic.DeepEqual(a, b)
}

// fields omits type information and server metadata that should not
// affect the comparison.
func fields(o client.Object) map[string]any {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		panic(err)
	}
	delete(m, "kind")
	delete(m, "apiVersion")
	for _, f := range []string{"resourceVersion", "managedFields", "generation"} {
		unstructured.RemoveNestedField(m, "metadata", f)
	}
	return m
}

func (s *apiServer) put(ctx context.Context, o client.Object) error {
	// The simulated client leaves the UID empty. The provider uses the
	// resource UID as the name of its ProviderConfigUsage.
	if o.GetUID() == "" {
		o.SetUID(uuid.NewUUID())
	}
	if mr, ok := o.(resource.Managed); ok { // Supply the CRD default.
		mr.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
	}
	return upsert(ctx, s.store, o)
}
