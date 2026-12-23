//go:build simtest

package role

import (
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
		GVK:       v1alpha1.RoleGroupVersionKind,
		Resource:  &v1alpha1.Role{},
		List:      &v1alpha1.RoleList{},
		SecretRef: passwordSecretRef,
		Connector: managed.WithTypedExternalConnector(&connector{
			kube:      kube,
			apiReader: kube, // cached and free here, an API request in production

			track: t.Track,
			newDB: newDB,
		}),
		ExtraOpts: []managed.ReconcilerOption{
			managed.WithProviderConfigUsageCleaner(t),
		},
	}
}
