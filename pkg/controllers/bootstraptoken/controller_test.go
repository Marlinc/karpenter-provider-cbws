package bootstraptoken

import (
	"context"
	"testing"

	"github.com/awslabs/operatorpkg/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/marlinc/karpenter-provider-cbws/pkg/bootstrap"
)

func token(name, nodeClaim string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name, Labels: map[string]string{bootstrap.LabelNodeClaim: nodeClaim}},
		Type:       corev1.SecretTypeBootstrapToken,
	}
}

func tokenExists(t *testing.T, c client.Client, name string) bool {
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "kube-system", Name: name}, &corev1.Secret{})
	return err == nil
}

func TestReconcile(t *testing.T) {
	registered := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "registered"}}
	registered.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	launching := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "launching"}}
	launching.StatusConditions().Set(status.Condition{Type: karpv1.ConditionTypeRegistered, Status: metav1.ConditionUnknown, Reason: "AwaitingRegistration"})

	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
		WithObjects(registered, launching,
			token("bootstrap-token-aaaaaa", "registered"),
			token("bootstrap-token-bbbbbb", "launching"),
			token("bootstrap-token-cccccc", "gone"),
		).
		WithStatusSubresource(&karpv1.NodeClaim{}).
		Build()
	ctrl := &Controller{Client: c}

	for _, name := range []string{"registered", "launching", "gone"} {
		if _, err := ctrl.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
			t.Fatalf("Reconcile(%s): %v", name, err)
		}
	}

	for name, want := range map[string]bool{
		"bootstrap-token-aaaaaa": false, // node joined
		"bootstrap-token-bbbbbb": true,  // still needed
		"bootstrap-token-cccccc": false, // NodeClaim is gone
	} {
		if got := tokenExists(t, c, name); got != want {
			t.Errorf("token %s exists = %v, want %v", name, got, want)
		}
	}
}
