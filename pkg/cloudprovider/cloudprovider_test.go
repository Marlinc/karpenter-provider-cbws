package cloudprovider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/marlinc/karpenter-provider-cbws/pkg/apis/v1alpha1"
	"github.com/marlinc/karpenter-provider-cbws/pkg/instancetypes"
)

type fakeCompute struct {
	types     []*computepb.MachineType
	machines  map[string]*computepb.Machine
	created   []*computepb.Machine
	createMD  map[string]string
	deleted   []string
	createErr error
}

func (f *fakeCompute) ListMachineTypes(context.Context) ([]*computepb.MachineType, error) {
	return f.types, nil
}

func (f *fakeCompute) CreateMachine(_ context.Context, project, id string, m *computepb.Machine, md map[string]string) (*computepb.Machine, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	m.Name = "projects/" + project + "/machines/" + id
	f.created = append(f.created, m)
	f.createMD = md
	f.machines[m.Name] = m
	return m, nil
}

func (f *fakeCompute) GetMachine(_ context.Context, name string) (*computepb.Machine, error) {
	if m, ok := f.machines[name]; ok {
		return m, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "not found")
}

func (f *fakeCompute) ListMachines(context.Context, string) ([]*computepb.Machine, error) {
	var out []*computepb.Machine
	for _, m := range f.machines {
		out = append(out, m)
	}
	return out, nil
}

func (f *fakeCompute) DeleteMachine(_ context.Context, name string) error {
	if _, ok := f.machines[name]; !ok {
		return grpcstatus.Error(codes.NotFound, "not found")
	}
	delete(f.machines, name)
	f.deleted = append(f.deleted, name)
	return nil
}

func (f *fakeCompute) ResetMachine(context.Context, string, string) error { return nil }

func testCA(t *testing.T) []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kubernetes"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func newTestProvider(t *testing.T) (*CloudProvider, *fakeCompute) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gv := v1alpha1.GroupVersion
	scheme.AddKnownTypes(gv, &v1alpha1.CBWSNodeClass{}, &v1alpha1.CBWSNodeClassList{})
	metav1.AddToGroupVersion(scheme, gv)

	ca := testCA(t)
	kubeconfig := "apiVersion: v1\nkind: Config\nclusters:\n- name: \"\"\n  cluster:\n    server: https://10.0.0.1:6443\n    certificate-authority-data: " +
		base64.StdEncoding.EncodeToString(ca) + "\n"
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-public", Name: "cluster-info"}, Data: map[string]string{"kubeconfig": kubeconfig}},
		&v1alpha1.CBWSNodeClass{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec: v1alpha1.CBWSNodeClassSpec{
				Image:          "projects/img/images/kubernetes-{version}",
				CreateMetadata: map[string]string{"x-example": "net-1"},
			},
		},
	).Build()

	fc := &fakeCompute{
		machines: map[string]*computepb.Machine{},
		types: []*computepb.MachineType{
			{Name: "zones/z1/types/g4.2", Zone: "z1", Cpu: 2, MemoryMb: 4096, StockStatus: computepb.MachineType_STOCK_STATUS_IN_STOCK},
			{Name: "zones/z1/types/g4.4", Zone: "z1", Cpu: 4, MemoryMb: 8192, StockStatus: computepb.MachineType_STOCK_STATUS_IN_STOCK},
			{Name: "zones/z2/types/g4.2", Zone: "z2", Cpu: 2, MemoryMb: 4096, StockStatus: computepb.MachineType_STOCK_STATUS_OUT_OF_STOCK},
		},
	}
	p := New(kube, fc, Options{
		Project:       "p",
		MachinePrefix: "karpenter-",
		Pricing:       instancetypes.StaticPricing{Families: map[string]instancetypes.FamilyRate{"g4": {VCPUHour: 0.01, MemGiBHour: 0.005}}},
		Version:       func(context.Context) (string, error) { return "v1.35.6", nil },
	})
	return p, fc
}

func nodeClaim(name string, reqs ...karpv1.NodeSelectorRequirementWithMinValues) *karpv1.NodeClaim {
	return &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: karpv1.NodeClaimSpec{
			NodeClassRef: &karpv1.NodeClassReference{Group: v1alpha1.Group, Kind: "CBWSNodeClass", Name: "default"},
			Requirements: reqs,
		},
	}
}

func TestCreatePicksCheapestAvailableOffering(t *testing.T) {
	p, fc := newTestProvider(t)
	nc, err := p.Create(context.Background(), nodeClaim("default-abc"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fc.created) != 1 {
		t.Fatalf("created %d machines", len(fc.created))
	}
	m := fc.created[0]
	if m.GetName() != "projects/p/machines/karpenter-default-abc" {
		t.Errorf("machine name %s", m.GetName())
	}
	// g4.2 in z2 is out of stock, so the cheapest available is g4.2 in z1.
	if m.GetType() != "zones/z1/types/g4.2" {
		t.Errorf("machine type %s, want zones/z1/types/g4.2", m.GetType())
	}
	if m.GetImage() != "projects/img/images/kubernetes-v1.35.6" {
		t.Errorf("image %s", m.GetImage())
	}
	if fc.createMD["x-example"] != "net-1" {
		t.Errorf("create metadata %v", fc.createMD)
	}
	for _, want := range []string{"cbws://p/karpenter-default-abc", "karpenter.sh/unregistered", "kubeadm join", "10.0.0.1:6443"} {
		if !strings.Contains(m.GetUserdata(), want) {
			t.Errorf("userdata has no %q", want)
		}
	}
	if nc.Status.ProviderID != "cbws://p/karpenter-default-abc" {
		t.Errorf("provider ID %s", nc.Status.ProviderID)
	}
	if nc.Labels[corev1.LabelInstanceTypeStable] != "g4.2" || nc.Labels[corev1.LabelTopologyZone] != "z1" {
		t.Errorf("labels %v", nc.Labels)
	}
}

func TestCreateHonorsRequirements(t *testing.T) {
	p, fc := newTestProvider(t)
	_, err := p.Create(context.Background(), nodeClaim("default-big", karpv1.NodeSelectorRequirementWithMinValues{
		Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"g4.4"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := fc.created[0].GetType(); got != "zones/z1/types/g4.4" {
		t.Errorf("machine type %s, want g4.4", got)
	}

	_, err = p.Create(context.Background(), nodeClaim("default-none", karpv1.NodeSelectorRequirementWithMinValues{
		Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"z2"},
	}))
	if !cloudprovider.IsInsufficientCapacityError(err) {
		t.Errorf("only out-of-stock offerings: err = %v, want insufficient capacity", err)
	}
}

func TestGetListDelete(t *testing.T) {
	p, fc := newTestProvider(t)
	ctx := context.Background()
	if _, err := p.Create(ctx, nodeClaim("default-abc")); err != nil {
		t.Fatal(err)
	}
	fc.machines["projects/p/machines/other"] = &computepb.Machine{Name: "projects/p/machines/other", Type: "zones/z1/types/g4.2"}

	ncs, err := p.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ncs) != 1 || ncs[0].Status.ProviderID != "cbws://p/karpenter-default-abc" {
		t.Errorf("List returned %d nodeclaims, want only the prefixed machine", len(ncs))
	}

	if _, err := p.Get(ctx, "cbws://p/karpenter-default-abc"); err != nil {
		t.Errorf("Get: %v", err)
	}
	if _, err := p.Get(ctx, "cbws://p/other"); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Errorf("Get of an unprefixed machine: err = %v, want not found", err)
	}

	nc := &karpv1.NodeClaim{Status: karpv1.NodeClaimStatus{ProviderID: "cbws://p/karpenter-default-abc"}}
	if err := p.Delete(ctx, nc); err != nil {
		t.Errorf("first Delete: %v, want nil while deleting", err)
	}
	if err := p.Delete(ctx, nc); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Errorf("second Delete: %v, want not found", err)
	}
	if _, ok := fc.machines["projects/p/machines/other"]; !ok {
		t.Error("the unprefixed machine was deleted")
	}
}

func bootstrapTokens(t *testing.T, p *CloudProvider) []corev1.Secret {
	t.Helper()
	list := &corev1.SecretList{}
	if err := p.kube.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	var out []corev1.Secret
	for _, s := range list.Items {
		if s.Type == corev1.SecretTypeBootstrapToken {
			out = append(out, s)
		}
	}
	return out
}

func TestBootstrapTokenDeletedOnDelete(t *testing.T) {
	p, _ := newTestProvider(t)
	ctx := context.Background()
	nc, err := p.Create(ctx, nodeClaim("default-abc"))
	if err != nil {
		t.Fatal(err)
	}
	tokens := bootstrapTokens(t, p)
	if len(tokens) != 1 || tokens[0].Labels["karpenter.cbws.cloud/nodeclaim"] != "default-abc" {
		t.Fatalf("after Create: tokens %v, want one labeled for default-abc", tokens)
	}
	if err := p.Delete(ctx, &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "default-abc"}, Status: nc.Status}); err != nil {
		t.Fatal(err)
	}
	if n := len(bootstrapTokens(t, p)); n != 0 {
		t.Errorf("after Delete: %d tokens, want 0", n)
	}
}

func TestBootstrapTokenDeletedWhenCreateFails(t *testing.T) {
	p, fc := newTestProvider(t)
	fc.createErr = grpcstatus.Error(codes.Internal, "boom")
	if _, err := p.Create(context.Background(), nodeClaim("default-abc")); err == nil {
		t.Fatal("Create succeeded, want an error")
	}
	if n := len(bootstrapTokens(t, p)); n != 0 {
		t.Errorf("after a failed Create: %d tokens, want 0", n)
	}
}

func TestIsDrifted(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestProvider(t)
	created, err := p.Create(ctx, nodeClaim("default-abc"))
	if err != nil {
		t.Fatal(err)
	}
	// What Karpenter stores: the NodeClaim with the annotations Create returned.
	nc := nodeClaim("default-abc")
	nc.Annotations = created.Annotations
	if nc.Annotations[AnnotationImage] != "projects/img/images/kubernetes-v1.35.6" {
		t.Fatalf("image annotation %q", nc.Annotations[AnnotationImage])
	}

	drift := func() cloudprovider.DriftReason {
		t.Helper()
		p.versions = versionCache{}
		r, err := p.IsDrifted(ctx, nc)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	updateClass := func(f func(*v1alpha1.CBWSNodeClass)) {
		t.Helper()
		cls := &v1alpha1.CBWSNodeClass{}
		if err := p.kube.Get(ctx, client.ObjectKey{Name: "default"}, cls); err != nil {
			t.Fatal(err)
		}
		f(cls)
		if err := p.kube.Update(ctx, cls); err != nil {
			t.Fatal(err)
		}
	}

	if r := drift(); r != "" {
		t.Errorf("right after Create: drift %q, want none", r)
	}

	updateClass(func(c *v1alpha1.CBWSNodeClass) { c.Spec.SSHKeys = []string{"ssh-ed25519 AAAA test"} })
	if r := drift(); r != "" {
		t.Errorf("after an SSH key change: drift %q, want none", r)
	}

	p.opts.Version = func(context.Context) (string, error) { return "v1.36.0", nil }
	if r := drift(); r != ImageDrift {
		t.Errorf("after a cluster upgrade: drift %q, want %q", r, ImageDrift)
	}
	p.opts.Version = func(context.Context) (string, error) { return "v1.35.6", nil }

	updateClass(func(c *v1alpha1.CBWSNodeClass) { c.Spec.CreateMetadata = map[string]string{"x-example": "net-2"} })
	if r := drift(); r != NodeClassDrift {
		t.Errorf("after a createMetadata change: drift %q, want %q", r, NodeClassDrift)
	}

	nc.Annotations[AnnotationNodeClassHashVersion] = "v0"
	if r := drift(); r != "" {
		t.Errorf("with another hash version: drift %q, want none", r)
	}
}
