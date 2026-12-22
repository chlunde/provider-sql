/*
Copyright 2025 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package setup

import (
	"slices"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

var stamps = []string{meta.AnnotationKeyExternalCreatePending,
	meta.AnnotationKeyExternalCreateFailed, meta.AnnotationKeyExternalCreateSucceeded}

// skipStamps ignores updates that only add or change Create annotations.
// The managed reconciler writes them on every Create. After a failure,
// these updates would trigger an immediate retry and bypass backoff.
// Removing an annotation still triggers a reconcile to unblock the resource.
var skipStamps = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	o, n := e.ObjectOld, e.ObjectNew
	return o.GetResourceVersion() == n.GetResourceVersion() || // resync
		stampRemoved(o, n) ||
		!equality.Semantic.DeepEqual(unstamped(o), unstamped(n))
}}

func stampRemoved(o, n client.Object) bool {
	return slices.ContainsFunc(stamps, func(k string) bool {
		_, was := o.GetAnnotations()[k]
		_, is := n.GetAnnotations()[k]
		return was && !is
	})
}

func unstamped(o client.Object) client.Object {
	c := o.DeepCopyObject().(client.Object)
	meta.RemoveAnnotations(c, stamps...)
	if len(c.GetAnnotations()) == 0 {
		c.SetAnnotations(nil)
	}
	c.SetResourceVersion("")
	c.SetManagedFields(nil)
	return c
}
