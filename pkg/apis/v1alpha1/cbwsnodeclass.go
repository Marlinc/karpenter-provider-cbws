// Package v1alpha1 contains the CBWSNodeClass API.
// +kubebuilder:object:generate=true
// +groupName=karpenter.cbws.cloud
package v1alpha1

import (
	"github.com/awslabs/operatorpkg/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
)

// Group is the API group of the CBWS provider.
const Group = "karpenter.cbws.cloud"

// GroupVersion is the API group and version of the CBWS provider.
var GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

func init() {
	metav1.AddToGroupVersion(scheme.Scheme, GroupVersion)
	scheme.Scheme.AddKnownTypes(GroupVersion, &CBWSNodeClass{}, &CBWSNodeClassList{})
}

// CBWSNodeClassSpec describes the machines Karpenter creates for a node pool.
type CBWSNodeClassSpec struct {
	// Image is the image or image family the machines boot from. It must
	// have kubeadm and the kubelet installed, or install them from its
	// userdata. {version} is replaced by the cluster's Kubernetes version,
	// such as v1.35.6.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// CreateMetadata is sent as gRPC metadata with every CreateMachine call,
	// for example to put the machines on the cluster's private network.
	// +optional
	CreateMetadata map[string]string `json:"createMetadata,omitempty"`
	// ServiceAccount is the email of the service account the machines run
	// as. Empty means no service account.
	// +optional
	ServiceAccount string `json:"serviceAccount,omitempty"`
	// SSHKeys are public keys installed for the image's default user.
	// +optional
	SSHKeys []string `json:"sshKeys,omitempty"`
}

// CBWSNodeClassStatus is the observed state of a CBWSNodeClass.
type CBWSNodeClassStatus struct {
	// +optional
	Conditions []status.Condition `json:"conditions,omitempty"`
}

// CBWSNodeClass is the provider-specific configuration of a node pool.
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=cbwsnodeclasses,scope=Cluster,categories=karpenter,shortName={cbwsnc,cbwsncs}
// +kubebuilder:subresource:status
type CBWSNodeClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CBWSNodeClassSpec   `json:"spec,omitempty"`
	Status CBWSNodeClassStatus `json:"status,omitempty"`
}

// CBWSNodeClassList is a list of CBWSNodeClasses.
// +kubebuilder:object:root=true
type CBWSNodeClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CBWSNodeClass `json:"items"`
}

func (in *CBWSNodeClass) StatusConditions(opts ...status.ForOption) status.ConditionSet {
	return status.NewReadyConditions().For(in, opts...)
}

func (in *CBWSNodeClass) GetConditions() []status.Condition {
	return in.Status.Conditions
}

func (in *CBWSNodeClass) SetConditions(conditions []status.Condition) {
	in.Status.Conditions = conditions
}
