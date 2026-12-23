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

// The informer cache is one client-go Indexer per kind, as in
// controller-runtime: a List by field is answered from the cache's index,
// never by the API server, and fails if nobody registered the field.

// indexer is the cache of one kind.
func (s *apiServer) indexer(gk schema.GroupKind) toolscache.Indexer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache[gk] == nil {
		s.cache[gk] = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{})
	}
	return s.cache[gk]
}

// forget drops the indexes and handlers of a provider that stopped: the next
// one registers its own.
func (s *apiServer) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers = map[schema.GroupKind][]toolscache.ResourceEventHandler{}
	for gk, old := range s.cache {
		s.cache[gk] = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{})
		_ = s.cache[gk].Replace(old.List(), "")
	}
}

// addIndex registers a field index and files the objects already cached.
func (s *apiServer) addIndex(gk schema.GroupKind, field string, fn client.IndexerFunc) error {
	return s.indexer(gk).AddIndexers(toolscache.Indexers{field: func(x any) ([]string, error) {
		return fn(x.(client.Object)), nil
	}})
}

// list reads the informer cache, as the manager's client does. The provider
// lists by one field, across namespaces.
func (s *apiServer) list(_ context.Context, _ client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
	o := client.ListOptions{}
	o.ApplyOptions(opts)
	if o.Namespace != "" || o.LabelSelector != nil {
		return errors.New("index.go: a List by namespace or label is not modelled")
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
