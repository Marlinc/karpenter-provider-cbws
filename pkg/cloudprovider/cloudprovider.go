// Package cloudprovider implements the Karpenter cloud provider for CBWS
// compute machines.
package cloudprovider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	computepb "go.cbws.cloud/api/compute/v1alpha1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/marlinc/karpenter-provider-cbws/pkg/apis/v1alpha1"
	"github.com/marlinc/karpenter-provider-cbws/pkg/bootstrap"
	"github.com/marlinc/karpenter-provider-cbws/pkg/cbws"
	"github.com/marlinc/karpenter-provider-cbws/pkg/instancetypes"
)

// ProviderName is the provider's name and the scheme of its provider IDs,
// cbws://<project>/<machine>, the same as the CBWS cloud controller
// manager's.
const ProviderName = "cbws"

const instanceTypeTTL = 5 * time.Minute

// Options configure the provider.
type Options struct {
	// Project is the CBWS project the machines are created in, without the
	// projects/ prefix.
	Project string
	// MachinePrefix is prepended to the NodeClaim name to form the machine
	// id. CBWS machines have no labels, so the provider recognizes its
	// machines by this prefix. Use a project per cluster.
	MachinePrefix string
	Pricing       instancetypes.Pricing
	// Version returns the cluster's Kubernetes version, such as v1.35.6.
	Version func(context.Context) (string, error)
	// APIReader reads kube-public/cluster-info without the cache, so the
	// controller needs no cluster-wide watch on ConfigMaps. Defaults to the
	// cached client.
	APIReader client.Reader
}

// CloudProvider is the CBWS Karpenter cloud provider.
type CloudProvider struct {
	kube    client.Client
	compute cbws.Compute
	opts    Options

	mu         sync.Mutex
	cached     []*cloudprovider.InstanceType
	cachedTime time.Time

	versions versionCache
}

var _ cloudprovider.CloudProvider = (*CloudProvider)(nil)

// New returns the provider.
func New(kube client.Client, compute cbws.Compute, opts Options) *CloudProvider {
	return &CloudProvider{kube: kube, compute: compute, opts: opts}
}

func (c *CloudProvider) Name() string { return ProviderName }

func (c *CloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.CBWSNodeClass{}}
}

func (c *CloudProvider) providerID(machineID string) string {
	return ProviderName + "://" + c.opts.Project + "/" + machineID
}

// machineName returns the machine resource name for a provider ID of this
// project and prefix.
func (c *CloudProvider) machineName(providerID string) (string, error) {
	rest, ok := strings.CutPrefix(providerID, ProviderName+"://")
	if !ok {
		return "", fmt.Errorf("provider ID %q is not a %s provider ID", providerID, ProviderName)
	}
	project, machine, ok := strings.Cut(rest, "/")
	if !ok || project != c.opts.Project || !strings.HasPrefix(machine, c.opts.MachinePrefix) {
		return "", fmt.Errorf("provider ID %q is not of project %s with prefix %q", providerID, c.opts.Project, c.opts.MachinePrefix)
	}
	return "projects/" + project + "/machines/" + machine, nil
}

func (c *CloudProvider) GetInstanceTypes(ctx context.Context, _ *karpv1.NodePool) ([]*cloudprovider.InstanceType, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && time.Since(c.cachedTime) < instanceTypeTTL {
		return c.cached, nil
	}
	types, err := c.compute.ListMachineTypes(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing machine types: %w", err)
	}
	its, skipped := instancetypes.Build(types, c.opts.Pricing)
	if len(skipped) > 0 {
		log.FromContext(ctx).Info("skipping machine types without a price", "types", skipped)
	}
	c.cached, c.cachedTime = its, time.Now()
	return its, nil
}

func (c *CloudProvider) Create(ctx context.Context, nodeClaim *karpv1.NodeClaim) (*karpv1.NodeClaim, error) {
	nodeClass := &v1alpha1.CBWSNodeClass{}
	if err := c.kube.Get(ctx, types.NamespacedName{Name: nodeClaim.Spec.NodeClassRef.Name}, nodeClass); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("resolving node class: %w", err))
		}
		return nil, fmt.Errorf("resolving node class: %w", err)
	}

	its, err := c.GetInstanceTypes(ctx, nil)
	if err != nil {
		return nil, err
	}
	it, offering := cheapest(its, scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...))
	if it == nil {
		return nil, cloudprovider.NewInsufficientCapacityError(errors.New("no available offering matches the requirements"))
	}
	zone := offering.Requirements.Get(corev1.LabelTopologyZone).Any()

	version, err := c.opts.Version(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the cluster version: %w", err)
	}
	reader := c.opts.APIReader
	if reader == nil {
		reader = c.kube
	}
	endpoint, caHash, err := bootstrap.ClusterInfo(ctx, reader)
	if err != nil {
		return nil, err
	}
	token, err := bootstrap.CreateToken(ctx, c.kube, time.Hour, nodeClaim.Name)
	if err != nil {
		return nil, err
	}
	// Until the machine exists, a failure leaves the token unused.
	created := false
	defer func() {
		if !created {
			if err := bootstrap.DeleteTokens(ctx, c.kube, nodeClaim.Name); err != nil {
				log.FromContext(ctx).Error(err, "deleting the unused bootstrap token", "nodeclaim", nodeClaim.Name)
			}
		}
	}()

	machineID := c.opts.MachinePrefix + nodeClaim.Name
	taints := append([]corev1.Taint{karpv1.UnregisteredNoExecuteTaint}, nodeClaim.Spec.Taints...)
	taints = append(taints, nodeClaim.Spec.StartupTaints...)
	userdata, err := bootstrap.JoinUserdata(bootstrap.JoinOptions{
		ProviderID: c.providerID(machineID),
		Version:    version,
		Endpoint:   endpoint,
		Token:      token,
		CAHash:     caHash,
		Taints:     taints,
		SSHKeys:    nodeClass.Spec.SSHKeys,
	})
	if err != nil {
		return nil, err
	}

	image := resolveImage(nodeClass.Spec.Image, version)
	m, err := c.compute.CreateMachine(ctx, c.opts.Project, machineID, &computepb.Machine{
		Type:           instancetypes.MachineTypeName(zone, it.Name),
		Image:          image,
		ServiceAccount: nodeClass.Spec.ServiceAccount,
		Userdata:       userdata,
	}, nodeClass.Spec.CreateMetadata)
	if err != nil {
		if code := grpcstatus.Code(err); code == codes.ResourceExhausted || code == codes.Unavailable {
			return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("creating machine %s: %w", machineID, err))
		}
		return nil, fmt.Errorf("creating machine %s: %w", machineID, err)
	}
	created = true
	nc := c.toNodeClaim(m, it)
	nc.Annotations = map[string]string{
		AnnotationNodeClassHash:        nodeClassHash(nodeClass.Spec),
		AnnotationNodeClassHashVersion: nodeClassHashVersion,
		AnnotationImage:                image,
	}
	return nc, nil
}

// cheapest returns the instance type and offering with the lowest price that
// are available and compatible with the requirements.
func cheapest(its []*cloudprovider.InstanceType, reqs scheduling.Requirements) (*cloudprovider.InstanceType, *cloudprovider.Offering) {
	var bestIT *cloudprovider.InstanceType
	var best *cloudprovider.Offering
	for _, it := range its {
		if reqs.Compatible(it.Requirements, scheduling.AllowUndefinedWellKnownLabels) != nil {
			continue
		}
		o := it.Offerings.Available().Compatible(reqs).Cheapest()
		if o != nil && (best == nil || o.Price < best.Price) {
			bestIT, best = it, o
		}
	}
	return bestIT, best
}

func (c *CloudProvider) Delete(ctx context.Context, nodeClaim *karpv1.NodeClaim) error {
	// The token controller deletes tokens after registration. This covers a
	// NodeClaim deleted before its node joined.
	if err := bootstrap.DeleteTokens(ctx, c.kube, nodeClaim.Name); err != nil {
		log.FromContext(ctx).Error(err, "deleting bootstrap tokens", "nodeclaim", nodeClaim.Name)
	}
	name, err := c.machineName(nodeClaim.Status.ProviderID)
	if err != nil {
		return cloudprovider.NewNodeClaimNotFoundError(err)
	}
	err = c.compute.DeleteMachine(ctx, name)
	if grpcstatus.Code(err) == codes.NotFound {
		return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("machine %s is gone", name))
	}
	if err != nil {
		return fmt.Errorf("deleting machine %s: %w", name, err)
	}
	// Karpenter calls Delete until it returns NodeClaimNotFoundError.
	return nil
}

func (c *CloudProvider) Get(ctx context.Context, providerID string) (*karpv1.NodeClaim, error) {
	name, err := c.machineName(providerID)
	if err != nil {
		return nil, cloudprovider.NewNodeClaimNotFoundError(err)
	}
	m, err := c.compute.GetMachine(ctx, name)
	if grpcstatus.Code(err) == codes.NotFound {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("machine %s not found", name))
	}
	if err != nil {
		return nil, fmt.Errorf("getting machine %s: %w", name, err)
	}
	return c.toNodeClaim(m, c.instanceType(ctx, m)), nil
}

func (c *CloudProvider) List(ctx context.Context) ([]*karpv1.NodeClaim, error) {
	machines, err := c.compute.ListMachines(ctx, c.opts.Project)
	if err != nil {
		return nil, fmt.Errorf("listing machines: %w", err)
	}
	var out []*karpv1.NodeClaim
	for _, m := range machines {
		id := m.GetName()[strings.LastIndex(m.GetName(), "/")+1:]
		if strings.HasPrefix(id, c.opts.MachinePrefix) {
			out = append(out, c.toNodeClaim(m, c.instanceType(ctx, m)))
		}
	}
	return out, nil
}

func (c *CloudProvider) Reboot(ctx context.Context, nodeClaim *karpv1.NodeClaim, operationID string) error {
	name, err := c.machineName(nodeClaim.Status.ProviderID)
	if err != nil {
		return fmt.Errorf("rebooting nodeclaim %s: %w", nodeClaim.Name, err)
	}
	return c.compute.ResetMachine(ctx, name, operationID)
}

func (c *CloudProvider) RepairPolicies() []cloudprovider.RepairPolicy {
	return []cloudprovider.RepairPolicy{
		{ConditionType: corev1.NodeReady, ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		{ConditionType: corev1.NodeReady, ConditionStatus: corev1.ConditionUnknown, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
	}
}

// instanceType returns the instance type of a machine, or nil if it is not
// offered any more.
func (c *CloudProvider) instanceType(ctx context.Context, m *computepb.Machine) *cloudprovider.InstanceType {
	its, err := c.GetInstanceTypes(ctx, nil)
	if err != nil {
		return nil
	}
	_, name := instancetypes.ParseMachineType(m.GetType())
	it, _ := lo.Find(its, func(it *cloudprovider.InstanceType) bool { return it.Name == name })
	return it
}

func (c *CloudProvider) toNodeClaim(m *computepb.Machine, it *cloudprovider.InstanceType) *karpv1.NodeClaim {
	id := m.GetName()[strings.LastIndex(m.GetName(), "/")+1:]
	zone, typeName := instancetypes.ParseMachineType(m.GetType())

	nc := &karpv1.NodeClaim{}
	nc.Name = strings.TrimPrefix(id, c.opts.MachinePrefix)
	nc.Labels = map[string]string{
		corev1.LabelInstanceTypeStable: typeName,
		corev1.LabelTopologyZone:       zone,
		karpv1.CapacityTypeLabelKey:    karpv1.CapacityTypeOnDemand,
	}
	if it != nil {
		for key, req := range it.Requirements {
			if req.Len() == 1 {
				nc.Labels[key] = req.Values()[0]
			}
		}
		nc.Status.Capacity = it.Capacity
		nc.Status.Allocatable = it.Allocatable()
	}
	nc.Labels[corev1.LabelTopologyZone] = zone
	nc.Status.ProviderID = c.providerID(id)
	nc.Status.ImageID = m.GetImage()
	if t := m.GetCreateTime(); t != nil {
		nc.CreationTimestamp = metav1.NewTime(t.AsTime())
	}
	if m.GetState() == computepb.Machine_STATE_STOPPING || m.GetState() == computepb.Machine_STATE_TERMINATED {
		now := metav1.Now()
		nc.DeletionTimestamp = &now
	}
	return nc
}
