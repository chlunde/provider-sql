//go:build simtest

package sim

import (
	"context"
	"sync"
	"time"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	toolscache "k8s.io/client-go/tools/cache"
	k8srecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// provider runs controllers in the test process. It implements only the
// manager methods that setup.Setup and the controller builder use.
// Other calls panic because the embedded manager is nil.
type provider struct {
	manager.Manager
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	api    *apiServer
}

// start uses setup.Setup to run the provider's queue, workers and
// reconciler wrappers. Update the copies in options and each sim_seam.go
// by hand when the provider changes.
func start(ctx context.Context, api *apiServer, pg *pgServer, poll time.Duration, rec *record) *provider {
	p := &provider{api: api}
	p.ctx, p.cancel = context.WithCancel(ctx)
	if err := setupAll(p, options(poll, rec), api.kube, pg); err != nil {
		panic(err)
	}
	return p
}

// options copies selected defaults from cmd/provider/main.go. Update it by
// hand. The default --max-reconcile-rate sets both the worker count per
// controller and the global rate limit. The scenario sets --poll.
func options(poll time.Duration, rec *record) xpcontroller.Options {
	flags := &feature.Flags{}
	flags.Enable(feature.EnableBetaManagementPolicies)
	return xpcontroller.Options{
		Logger:                  &recLog{rec: rec},
		MaxConcurrentReconciles: 10,
		PollInterval:            poll,
		GlobalRateLimiter:       ratelimiter.NewGlobal(10),
		Features:                flags,
		MetricOptions: &xpcontroller.MetricOptions{
			PollStateMetricInterval: time.Hour, // Avoid frequent lists by the state recorder.
			MRStateMetrics:          statemetrics.NewMRStateMetrics(),
		},
	}
}

// stop cancels work in progress and waits for the controllers to exit.
func (p *provider) stop() {
	p.api.forget()
	p.cancel()
	p.wg.Wait()
}

func (p *provider) GetClient() client.Client             { return p.api.kube }
func (p *provider) GetScheme() *runtime.Scheme           { return p.api.scheme }
func (p *provider) GetCache() cache.Cache                { return &procCache{api: p.api} }
func (p *provider) GetFieldIndexer() client.FieldIndexer { return &procCache{api: p.api} }
func (p *provider) GetLogger() logr.Logger               { return logr.Discard() }
func (p *provider) GetEventRecorderFor(string) k8srecord.EventRecorder {
	return &k8srecord.FakeRecorder{} // Without a channel, the recorder drops Events. The provider sends them asynchronously.
}
func (p *provider) GetControllerOptions() config.Controller {
	return config.Controller{SkipNameValidation: ptr.To(true)}
}

func (p *provider) Add(r manager.Runnable) error {
	p.wg.Go(func() {
		if err := r.Start(p.ctx); err != nil && p.ctx.Err() == nil {
			panic(err) // A missing controller would invalidate the results.
		}
	})
	return nil
}

// procCache supplies watches and indexes. Controllers read through GetClient.
// The simulated Secret watch sends full objects even though the handler
// only needs the Secret key.
type procCache struct {
	cache.Cache
	api *apiServer
}

func (c *procCache) GetInformer(_ context.Context, o client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	return &informer{api: c.api, gk: c.api.gk(o)}, nil
}

func (c *procCache) WaitForCacheSync(context.Context) bool { return true }

func (c *procCache) IndexField(_ context.Context, o client.Object, field string, fn client.IndexerFunc) error {
	return c.api.addIndex(c.api.gk(o), field, fn)
}

type informer struct {
	cache.Informer
	api *apiServer
	gk  schema.GroupKind
}

func (i *informer) AddEventHandlerWithOptions(h toolscache.ResourceEventHandler, _ toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.api.handle(i.gk, h)
	return synced{}, nil
}

type synced struct {
	toolscache.ResourceEventHandlerRegistration
}

func (synced) HasSynced() bool { return true }

// recLog counts reconcile starts from the managed reconciler's "Reconciling"
// message. WithValues supplies the controller at setup and the request
// at the start of each reconcile.
type recLog struct {
	rec  *record
	kind string
	name string
}

func (l *recLog) Info(string, ...any) {}

func (l *recLog) Debug(msg string, _ ...any) {
	if msg == "Reconciling" && l.kind != "" {
		l.rec.reconcile(l.kind + "/" + l.name)
	}
}

func (l *recLog) WithValues(kv ...any) logging.Logger {
	n := *l
	for i := 0; i+1 < len(kv); i += 2 {
		switch v := kv[i+1].(type) {
		case string:
			if kv[i] == "controller" {
				n.kind = kindOf(v)
			}
		case reconcile.Request:
			n.name = v.Name
		}
	}
	return &n
}
