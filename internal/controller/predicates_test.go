package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
)

// A status-only write (same generation) must not re-trigger a reconcile, or every sync
// immediately queues the next one and the operator hot-loops against the Vaultic API.
func TestSpecChangedPredicate_IgnoresStatusOnlyUpdates(t *testing.T) {
	p := specChangedPredicate()

	oldObj := &vaulticv1.VaulticSecret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "ns", Generation: 1}}
	statusOnly := oldObj.DeepCopy()
	now := metav1.Now()
	statusOnly.Status.LastSyncTime = &now
	if p.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: statusOnly}) {
		t.Fatal("status-only update triggered a reconcile")
	}

	specChange := oldObj.DeepCopy()
	specChange.Generation = 2
	if !p.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: specChange}) {
		t.Fatal("spec change (generation bump) did not trigger a reconcile")
	}

	if !p.Create(event.CreateEvent{Object: oldObj}) {
		t.Fatal("create did not trigger a reconcile")
	}
}
