// Package bootstraptoken deletes the bootstrap token of a NodeClaim once its
// node has joined, or once the NodeClaim is deleted.
package bootstraptoken

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/marlinc/karpenter-provider-cbws/pkg/bootstrap"
)

// Controller deletes bootstrap tokens that are no longer needed.
type Controller struct {
	Client client.Client
}

// Register adds the controller to a manager.
func (c *Controller) Register(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("cbws.bootstraptoken").
		For(&karpv1.NodeClaim{}).
		Complete(c)
}

func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	nc := &karpv1.NodeClaim{}
	err := c.Client.Get(ctx, req.NamespacedName, nc)
	switch {
	case apierrors.IsNotFound(err):
		// Gone: its token, if any, is unused.
	case err != nil:
		return reconcile.Result{}, err
	case nc.DeletionTimestamp != nil, nc.StatusConditions().Get(karpv1.ConditionTypeRegistered).IsTrue():
		// Deleted, or the node has joined: the token has done its job.
	default:
		return reconcile.Result{}, nil
	}
	if err := bootstrap.DeleteTokens(ctx, c.Client, req.Name); err != nil {
		return reconcile.Result{}, err
	}
	log.FromContext(ctx).V(1).Info("deleted bootstrap tokens", "nodeclaim", req.Name)
	return reconcile.Result{}, nil
}
