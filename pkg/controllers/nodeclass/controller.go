// Package nodeclass sets the Ready condition of CBWSNodeClasses. Karpenter
// only provisions for node pools whose node class is ready.
package nodeclass

import (
	"context"
	"strings"

	"github.com/awslabs/operatorpkg/status"
	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/marlinc/karpenter-provider-cbws/pkg/apis/v1alpha1"
)

// Controller validates CBWSNodeClasses.
type Controller struct {
	Client client.Client
}

// Register adds the controller to a manager.
func (c *Controller) Register(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("cbwsnodeclass").
		For(&v1alpha1.CBWSNodeClass{}).
		Complete(c)
}

func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	nc := &v1alpha1.CBWSNodeClass{}
	if err := c.Client.Get(ctx, req.NamespacedName, nc); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	stored := nc.DeepCopy()

	if problem := validate(nc); problem != "" {
		nc.StatusConditions().SetFalse(status.ConditionReady, "Invalid", problem)
	} else {
		nc.StatusConditions().SetTrue(status.ConditionReady)
	}
	if equality.Semantic.DeepEqual(stored.Status, nc.Status) {
		return reconcile.Result{}, nil
	}
	return reconcile.Result{}, c.Client.Status().Patch(ctx, nc, client.MergeFrom(stored))
}

func validate(nc *v1alpha1.CBWSNodeClass) string {
	if strings.TrimSpace(nc.Spec.Image) == "" {
		return "spec.image is empty"
	}
	return ""
}
