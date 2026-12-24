// Package csitaint removes the CSI startup taint from a node once the Hetzner
// CSI driver has registered there.
package csitaint

import (
	"context"
	"fmt"
	"time"

	"github.com/awslabs/operatorpkg/reasonable"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/operator/injection"

	"github.com/itsh-cloud/karpenter-provider-hcloud/api/v1alpha1"
)

// ControllerName is how this controller identifies itself in logs and metrics.
const ControllerName = "node.csitaint"

// conflictRequeue is the delay after losing an optimistic-lock race, long
// enough for the cache to catch up with the write that won.
const conflictRequeue = time.Second

// Controller removes v1alpha1.TaintCSINotReady from nodes whose CSINode lists
// the Hetzner CSI driver.
//
// It never adds the taint. Declaring it in a NodePool's startupTaints is the
// opt-in, and what makes core hold back Initialized, and with it the drain of
// the node being replaced, until the taint is gone.
type Controller struct {
	kubeClient client.Client
}

// NewController returns the CSI startup taint controller.
func NewController(kubeClient client.Client) *Controller {
	return &Controller{kubeClient: kubeClient}
}

func (c *Controller) Reconcile(ctx context.Context, node *corev1.Node) (reconcile.Result, error) {
	ctx = injection.WithControllerName(ctx, ControllerName)

	// Checked here as well as in the watch, because a CSINode event enqueues
	// its node unfiltered.
	if !isHeld(node) || !node.GetDeletionTimestamp().IsZero() {
		return reconcile.Result{}, nil
	}

	csiNode := &storagev1.CSINode{}
	if err := c.kubeClient.Get(ctx, client.ObjectKeyFromObject(node), csiNode); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(fmt.Errorf("getting csinode, %w", err))
	}
	if !lo.ContainsBy(csiNode.Spec.Drivers, func(d storagev1.CSINodeDriver) bool { return d.Name == v1alpha1.CSIDriver }) {
		return reconcile.Result{}, nil
	}

	stored := node.DeepCopy()
	node.Spec.Taints = lo.Reject(node.Spec.Taints, func(t corev1.Taint, _ int) bool { return isCSITaint(t) })

	// Optimistic lock because a merge patch replaces the whole taint list, which
	// core, the CNI and the kubelet write too.
	if err := c.kubeClient.Patch(ctx, node, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{RequeueAfter: conflictRequeue}, nil
		}
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).Info("removed the CSI startup taint: the driver has registered", "node", node.Name)
	return reconcile.Result{}, nil
}

// isHeld reports whether a node is Karpenter's and still carries the taint.
func isHeld(o client.Object) bool {
	node, ok := o.(*corev1.Node)
	return ok && node.Labels[karpv1.NodePoolLabelKey] != "" && lo.ContainsBy(node.Spec.Taints, isCSITaint)
}

// isCSITaint matches on the key alone, so the effect stays the NodePool's choice.
func isCSITaint(t corev1.Taint) bool {
	return t.Key == v1alpha1.TaintCSINotReady
}

// Register wires the controller into the manager.
func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(ControllerName).
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(isHeld))).
		// A CSINode shares its node's name, so its own key is the node's.
		Watches(&storagev1.CSINode{}, &handler.EnqueueRequestForObject{}).
		WithOptions(controller.Options{
			RateLimiter:             reasonable.RateLimiter(),
			MaxConcurrentReconciles: 10,
		}).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
}
