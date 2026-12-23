//go:build simtest

package sim

import (
	"context"
	"errors"
	"sync"
	"time"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	k8srecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/database"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/grant"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/role"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/cluster/postgresql/schema"
)

// provider runs controllers in the test process. It uses controller-runtime's
// informer cache and implements the manager methods the controllers need.
// Calls to other manager methods panic because the embedded manager is nil.
type provider struct {
	manager.Manager
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	api    *apiServer
	cache  cache.Cache
	kube   client.Client
	added  []manager.Runnable
}

// start calls the provider's setup functions for the simulated controllers.
func start(ctx context.Context, api *apiServer, poll time.Duration, rec *record) (*provider, error) {
	c, err := cache.New(&rest.Config{}, cache.Options{Scheme: api.scheme, Mapper: api.mapper, NewInformer: api.informer})
	if err != nil {
		return nil, err
	}
	p := &provider{api: api, cache: c, kube: api.client(c)}
	p.ctx, p.cancel = context.WithCancel(ctx)
	o := options(poll, rec)
	if err := errors.Join(p.Add(c), role.Setup(p, o), database.Setup(p, o), grant.Setup(p, o), schema.Setup(p, o)); err != nil {
		return nil, err
	}
	// Start nothing before Setup is done. A controller holds a lock while it
	// waits for its cache. If Setup needs that lock, virtual time stops.
	for _, r := range p.added {
		p.wg.Go(func() {
			if err := r.Start(p.ctx); err != nil && p.ctx.Err() == nil {
				panic(err) // A missing controller would invalidate the results.
			}
		})
	}
	return p, nil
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
	p.cancel()
	p.wg.Wait()
}

func (p *provider) GetClient() client.Client             { return p.kube }
func (p *provider) GetAPIReader() client.Reader          { return p.api.store }
func (p *provider) GetScheme() *runtime.Scheme           { return p.api.scheme }
func (p *provider) GetCache() cache.Cache                { return p.cache }
func (p *provider) GetFieldIndexer() client.FieldIndexer { return p.cache }
func (p *provider) GetLogger() logr.Logger               { return logr.Discard() }
func (p *provider) GetEventRecorderFor(string) k8srecord.EventRecorder {
	return &k8srecord.FakeRecorder{} // Without a channel, the recorder drops Events. The provider sends them asynchronously.
}
func (p *provider) GetControllerOptions() config.Controller {
	return config.Controller{SkipNameValidation: ptr.To(true)}
}

func (p *provider) Add(r manager.Runnable) error {
	p.added = append(p.added, r)
	return nil
}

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
