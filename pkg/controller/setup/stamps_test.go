/*
Copyright 2026 The Crossplane Authors.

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
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

func TestSkipStamps(t *testing.T) {
	p, f, s := meta.AnnotationKeyExternalCreatePending, meta.AnnotationKeyExternalCreateFailed, meta.AnnotationKeyExternalCreateSucceeded
	t1, t2 := "2026-12-21T10:00:01Z", "2026-12-21T10:00:11Z"
	ext := func(rv string, ann map[string]string, db string) *v1alpha1.Extension {
		// The API server also updates managedFields with a timestamp in whole seconds.
		x := &v1alpha1.Extension{ObjectMeta: metav1.ObjectMeta{Name: "x", ResourceVersion: rv, Annotations: ann,
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "provider", Time: &metav1.Time{Time: time.Unix(int64(rv[0]), 0)}}}}}
		x.Spec.ForProvider.Database = &db
		return x
	}
	withCond := func(x *v1alpha1.Extension, c xpv2.Condition) *v1alpha1.Extension {
		x.SetConditions(c)
		return x
	}
	deleted := func(x *v1alpha1.Extension) *v1alpha1.Extension {
		now := metav1.Now()
		x.SetDeletionTimestamp(&now)
		return x
	}
	cases := map[string]struct {
		old, new *v1alpha1.Extension
		want     bool // true if the event reaches the queue
	}{
		// Ignore new pending and failed timestamps so backoff still applies.
		"RestampFailed": {ext("5", map[string]string{p: t1, f: t1}, "db"), ext("6", map[string]string{p: t2, f: t2}, "db"), false},
		"FirstPending":  {ext("4", nil, "db"), ext("5", map[string]string{p: t1}, "db"), false},
		"Succeeded":     {ext("5", map[string]string{p: t1}, "db"), ext("6", map[string]string{p: t1, s: t2}, "db"), false},
		// Removing a timestamp by hand unblocks a create-pending resource.
		"StampRemoved":  {ext("5", map[string]string{p: t1}, "db"), ext("6", map[string]string{}, "db"), true},
		"StampReplaced": {ext("5", map[string]string{p: t1}, "db"), ext("6", map[string]string{f: t2}, "db"), true},
		"SpecToo":       {ext("5", map[string]string{p: t1}, "db"), ext("6", map[string]string{p: t2}, "other"), true},
		"SpecOnly":      {ext("5", nil, "db"), ext("6", nil, "other"), true},
		"Other":         {ext("5", map[string]string{"a": "1"}, "db"), ext("6", map[string]string{"a": "2"}, "db"), true},
		"ExternalName":  {ext("5", map[string]string{p: t1}, "db"), ext("6", map[string]string{p: t1, s: t2, meta.AnnotationKeyExternalName: "y"}, "db"), true},
		"StatusToo": {ext("5", map[string]string{p: t1}, "db"),
			withCond(ext("6", map[string]string{p: t2}, "db"), xpv2.ReconcileSuccess()), true},
		"Deleted": {ext("5", map[string]string{p: t1}, "db"), deleted(ext("6", map[string]string{p: t2}, "db")), true},
		// Keep resync events, where old == new.
		"Resync": {ext("5", map[string]string{p: t1}, "db"), ext("5", map[string]string{p: t1}, "db"), true},
	}
	pr := skipStamps
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := pr.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}
	if !pr.Create(event.CreateEvent{Object: ext("1", nil, "db")}) || !pr.Delete(event.DeleteEvent{Object: ext("1", nil, "db")}) {
		t.Error("expected both Create and Delete events to pass")
	}
}
