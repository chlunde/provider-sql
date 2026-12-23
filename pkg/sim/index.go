//go:build simtest

package sim

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Like controller-runtime, the simulated client lists objects from the cache.
// A field lookup fails if the provider has not registered an index for it.

func (s *apiServer) indexer(gk schema.GroupKind) toolscache.Indexer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache[gk] == nil {
		s.cache[gk] = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{})
	}
	return s.cache[gk]
}

// forget keeps cached objects across a restart. The new provider registers
// its own indexes and handlers.
func (s *apiServer) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers = map[schema.GroupKind][]toolscache.ResourceEventHandler{}
	for gk, old := range s.cache {
		s.cache[gk] = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{})
		_ = s.cache[gk].Replace(old.List(), "")
	}
}

// addIndex also indexes objects already in the cache.
func (s *apiServer) addIndex(gk schema.GroupKind, field string, fn client.IndexerFunc) error {
	return s.indexer(gk).AddIndexers(toolscache.Indexers{field: func(x any) ([]string, error) {
		return fn(x.(client.Object)), nil
	}})
}

// list supports the provider's lookups across namespaces. It assumes
// a field selector contains a single equality test.
func (s *apiServer) list(_ context.Context, _ client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
	o := client.ListOptions{}
	o.ApplyOptions(opts)
	if o.Namespace != "" || o.LabelSelector != nil {
		return errors.New("simulated API server cannot list by namespace or label")
	}
	ix := s.indexer(s.gk(l))
	found := ix.List()
	if o.FieldSelector != nil {
		var err error
		r := o.FieldSelector.Requirements()[0]
		if found, err = ix.ByIndex(r.Field, r.Value); err != nil {
			return err
		}
	}
	out := make([]runtime.Object, len(found))
	for i, x := range found {
		out[i] = x.(client.Object).DeepCopyObject()
	}
	return meta.SetList(l, out)
}
