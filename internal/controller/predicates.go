package controller

import "sigs.k8s.io/controller-runtime/pkg/predicate"

// specChangedPredicate filters events on the primary CR (VaulticSecret, VaulticCertificate) down
// to creates, deletes and spec changes. Status writes don't bump metadata.generation (the CRDs
// use the status subresource), so the controller's own status updates no longer re-trigger a
// reconcile; the periodic refresh is driven by RequeueAfter and failures by the workqueue's
// exponential backoff, as intended.
func specChangedPredicate() predicate.Predicate {
	return predicate.GenerationChangedPredicate{}
}
