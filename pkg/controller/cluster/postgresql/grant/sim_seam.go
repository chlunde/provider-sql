//go:build simtest

package grant

import (
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
	"github.com/crossplane-contrib/provider-sql/pkg/clients/xsql"
	"github.com/crossplane-contrib/provider-sql/pkg/controller/setup"
)

// SimConfig is a copy of the config in Setup with kube and newDB injected, for
// the simulator in pkg/sim. If you change one, change both.
func SimConfig(kube client.Client, newDB func(map[string][]byte, string, string, xsql.PasswordProvider) xsql.DB) setup.ControllerConfig {
	t := resource.NewLegacyProviderConfigUsageTracker(kube, &v1alpha1.ProviderConfigUsage{})
	return setup.ControllerConfig{
		GVK:      v1alpha1.GrantGroupVersionKind,
		Resource: &v1alpha1.Grant{},
		List:     &v1alpha1.GrantList{},
		Connector: managed.WithTypedExternalConnector(&connector{
			kube: kube,

			log:   logging.NewNopLogger(),
			track: t.Track,
			newDB: newDB,
		}),
		ExtraOpts: []managed.ReconcilerOption{
			managed.WithProviderConfigUsageCleaner(t),
		},
	}
}
