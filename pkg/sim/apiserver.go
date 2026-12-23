//go:build simtest

package sim

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

// event is one watch event waiting for delivery.
type event struct {
	at  time.Time
	obj client.Object
}

// apiServer is the API server, the informer cache and the event fan-out.
type apiServer struct {
	cpu    chan struct{} // shared cores, see useCPU
	scheme *runtime.Scheme
	store  client.WithWatch // the API server's truth
	kube   client.Client    // what the provider sees: cached reads, slow writes

	mu       sync.Mutex
	cache    map[schema.GroupKind]toolscache.Indexer // see index.go
	handlers map[schema.GroupKind][]toolscache.ResourceEventHandler
	events   chan event
	seen     func(o client.Object) // sees every delivered event
}

func newScheme() *runtime.Scheme {
	// Only the types a scenario uses: the fake tracker rebuilds a RESTMapper
	// over every registered kind on each write.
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
	s := &apiServer{
		cpu:    cpu,
		scheme: scheme,
		cache:  map[schema.GroupKind]toolscache.Indexer{},
		events: make(chan event, 100_000),
	}
	s.forget()
	s.store = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&pgv1.Role{}, &pgv1.Database{}, &pgv1.Grant{}, &pgv1.Schema{},
			&pgv1.ProviderConfig{}).Build()
	s.kube = interceptor.NewClient(s.store, interceptor.Funcs{
		Get:               s.get,
		List:              s.list,
		Create:            s.create,
		Update:            s.update,
		Patch:             s.patch,
		Delete:            s.delete,
		SubResourceUpdate: s.subUpdate,
		SubResourcePatch:  s.subPatch,
	})
	return s
}

// gk is the kind of o, or of the items of a list.
func (s *apiServer) gk(o runtime.Object) schema.GroupKind {
	gvk, err := apiutil.GVKForObject(o, s.scheme)
	if err != nil {
		panic(err)
	}
	return schema.GroupKind{Group: gvk.Group, Kind: strings.TrimSuffix(gvk.Kind, "List")}
}

// get reads the informer cache, as the manager's client does.
func (s *apiServer) get(_ context.Context, _ client.WithWatch, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gk := s.gk(obj)
	c, found, _ := s.indexer(gk).GetByKey(toolscache.NewObjectName(k.Namespace, k.Name).String())
	if !found {
		return apierrors.NewNotFound(schema.GroupResource{Group: gk.Group, Resource: gk.Kind}, k.Name)
	}
	reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(c.(client.Object).DeepCopyObject()).Elem())
	return nil
}

// useCPU spends d of service time on one of the shared cores (kind's
// Docker VM and the laptop: API server, etcd, PostgreSQL backends). With
// all cores busy, work queues FIFO, so latency grows with concurrency.
func useCPU(cpu chan struct{}, d time.Duration) {
	cpu <- struct{}{}
	time.Sleep(d)
	<-cpu
}

// write is one API request. do commits it and reports whether the object
// changed; only then does a watch event follow. A cancelled context fails
// the request before it is sent, as client-go does.
func (s *apiServer) write(ctx context.Context, obj client.Object, do func() (bool, error)) error {
	useCPU(s.cpu, costs.APIWrite)
	if err := ctx.Err(); err != nil {
		return err
	}
	changed, err := do()
	if err == nil && changed {
		s.emit(ctx, obj)
	}
	return err
}

// replace is an Update or Patch of the object or, with status, of its status.
func (s *apiServer) replace(ctx context.Context, obj client.Object, status bool, do func() error) error {
	return s.write(ctx, obj, func() (bool, error) {
		if cur, same := s.noop(ctx, obj, status); same {
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(cur).Elem())
			return false, nil
		}
		return true, do()
	})
}

func (s *apiServer) create(ctx context.Context, c client.WithWatch, obj client.Object, o ...client.CreateOption) error {
	return s.write(ctx, obj, func() (bool, error) { return true, c.Create(ctx, obj, o...) })
}

func (s *apiServer) update(ctx context.Context, c client.WithWatch, obj client.Object, o ...client.UpdateOption) error {
	return s.replace(ctx, obj, false, func() error { return c.Update(ctx, obj, o...) })
}

func (s *apiServer) subUpdate(ctx context.Context, c client.Client, sub string, obj client.Object, o ...client.SubResourceUpdateOption) error {
	return s.replace(ctx, obj, true, func() error { return c.SubResource(sub).Update(ctx, obj, o...) })
}

// patch serves crossplane's reference resolver, which sends a merge-patch
// body as a server-side apply; the fake client's apply wants apiVersion and
// kind in the body.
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

// Nothing in the scenarios deletes or patches a status. If your branch does,
// model it here rather than pass it on without a watch event.
func (s *apiServer) delete(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
	return errors.New("apiserver.go: Delete is not modelled")
}

func (s *apiServer) subPatch(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return errors.New("apiserver.go: a status Patch is not modelled")
}

// noop reports whether writing obj would leave the stored object unchanged,
// in which case the API server answers 200 without a new resourceVersion or
// a watch event. status picks which half of the object the write may change.
func (s *apiServer) noop(ctx context.Context, obj client.Object, status bool) (client.Object, bool) {
	cur := obj.DeepCopyObject().(client.Object)
	if err := s.store.Get(ctx, client.ObjectKeyFromObject(obj), cur); err != nil {
		return nil, false
	}
	if cur.GetResourceVersion() != obj.GetResourceVersion() {
		return nil, false // let the store answer 409
	}
	a, b := fields(cur), fields(obj)
	if status {
		return cur, equality.Semantic.DeepEqual(a["status"], b["status"])
	}
	delete(a, "status")
	delete(b, "status")
	return cur, equality.Semantic.DeepEqual(a, b)
}

// fields is an object as the API server compares it: decoded JSON without
// what the server itself maintains.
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

// emit queues the stored state of obj for delivery after WatchDelay.
// It reads the store back so the event carries what the API server keeps.
func (s *apiServer) emit(ctx context.Context, obj client.Object) {
	cur := obj.DeepCopyObject().(client.Object)
	if err := s.store.Get(ctx, client.ObjectKeyFromObject(obj), cur); err != nil {
		return
	}
	s.events <- event{at: time.Now().Add(costs.WatchDelay), obj: cur}
}

// inform delivers watch events in order: cache first, then the handlers of
// the running provider, as client-go's shared informer does.
func (s *apiServer) inform(ctx context.Context) {
	for {
		var e event
		select {
		case <-ctx.Done():
			return
		case e = <-s.events:
		}
		time.Sleep(time.Until(e.at))
		// Cache and index first: a handler that lists sees the object that fired.
		gk := s.gk(e.obj)
		ix := s.indexer(gk)
		old, had, _ := ix.Get(e.obj)
		_ = ix.Update(e.obj)
		s.seen(e.obj)
		s.mu.Lock()
		hs := slices.Clone(s.handlers[gk])
		s.mu.Unlock()
		for _, h := range hs {
			if !had {
				h.OnAdd(e.obj, false)
				continue
			}
			h.OnUpdate(old, e.obj)
		}
	}
}

// handle registers a handler of the running provider and replays the cached
// objects as its initial list (low priority in the work queue).
func (s *apiServer) handle(gk schema.GroupKind, h toolscache.ResourceEventHandler) {
	s.mu.Lock()
	s.handlers[gk] = append(s.handlers[gk], h)
	s.mu.Unlock()
	for _, o := range s.indexer(gk).List() {
		h.OnAdd(o, true)
	}
}

// put creates or replaces an object, as kubectl apply does.
func (s *apiServer) put(ctx context.Context, o client.Object) error {
	// The fake client assigns no UID, and ProviderConfigUsages are named
	// after their resource's.
	if o.GetUID() == "" {
		o.SetUID(uuid.NewUUID())
	}
	if mr, ok := o.(resource.Managed); ok { // the CRD's default
		mr.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
	}
	if err := upsert(ctx, s.store, o); err != nil {
		return err
	}
	s.emit(ctx, o)
	return nil
}
