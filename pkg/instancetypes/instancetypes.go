// Package instancetypes turns CBWS machine types into Karpenter instance
// types.
package instancetypes

import (
	"fmt"
	"sort"
	"strings"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

// Labels the provider adds to its instance types.
const (
	LabelInstanceFamily = "karpenter.cbws.cloud/instance-family"
	LabelInstanceCPU    = "karpenter.cbws.cloud/instance-cpu"
	LabelInstanceMemory = "karpenter.cbws.cloud/instance-memory"
)

// maxPods is the kubelet default.
const maxPods = 110

// Karpenter only schedules on labels it knows. Register the provider labels
// as well known, as the Karpenter providers of other clouds do.
func init() {
	karpv1.WellKnownLabels.Insert(LabelInstanceFamily, LabelInstanceCPU, LabelInstanceMemory)
	karpv1.RestrictedLabelDomains.Insert("karpenter.cbws.cloud")
}

// Build groups machine types by name, one instance type per name with one
// offering per zone. Machine types without a price are skipped and returned
// in skipped, so a gap in the price table is visible.
func Build(types []*computepb.MachineType, pricing Pricing) (its []*cloudprovider.InstanceType, skipped []string) {
	byName := map[string][]*computepb.MachineType{}
	for _, t := range types {
		_, name := ParseMachineType(t.GetName())
		byName[name] = append(byName[name], t)
	}

	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		zones := byName[name]
		first := zones[0]
		family, err := Family(name)
		if err != nil {
			skipped = append(skipped, name)
			continue
		}
		price, ok := pricing.Price(family, first.GetCpu(), first.GetMemoryMb())
		if !ok {
			skipped = append(skipped, name)
			continue
		}
		its = append(its, newInstanceType(name, family, first, zones, price))
	}
	return its, skipped
}

func newInstanceType(name, family string, shape *computepb.MachineType, zones []*computepb.MachineType, price float64) *cloudprovider.InstanceType {
	capacity := corev1.ResourceList{
		corev1.ResourceCPU:              *resource.NewQuantity(int64(shape.GetCpu()), resource.DecimalSI),
		corev1.ResourceMemory:           *resource.NewQuantity(int64(shape.GetMemoryMb())*1024*1024, resource.BinarySI),
		corev1.ResourcePods:             *resource.NewQuantity(maxPods, resource.DecimalSI),
		corev1.ResourceEphemeralStorage: *resource.NewQuantity(int64(shape.GetEphemeralDiskGb())*1000*1000*1000, resource.DecimalSI),
	}

	var offerings cloudprovider.Offerings
	var zoneNames []string
	for _, z := range zones {
		zone, _ := ParseMachineType(z.GetName())
		if zone == "" {
			zone = z.GetZone()
		}
		zoneNames = append(zoneNames, zone)
		offerings = append(offerings, &cloudprovider.Offering{
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zone),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
			),
			Price:     price,
			Available: z.GetStockStatus() != computepb.MachineType_STOCK_STATUS_OUT_OF_STOCK,
		})
	}

	return &cloudprovider.InstanceType{
		Name: name,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, name),
			scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, karpv1.ArchitectureAmd64),
			scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, string(corev1.Linux)),
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zoneNames...),
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
			scheduling.NewRequirement(LabelInstanceFamily, corev1.NodeSelectorOpIn, family),
			scheduling.NewRequirement(LabelInstanceCPU, corev1.NodeSelectorOpIn, fmt.Sprint(shape.GetCpu())),
			scheduling.NewRequirement(LabelInstanceMemory, corev1.NodeSelectorOpIn, fmt.Sprint(shape.GetMemoryMb())),
		),
		Offerings: offerings,
		Capacity:  capacity,
		Overhead: &cloudprovider.InstanceTypeOverhead{
			KubeReserved: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
			SystemReserved: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			EvictionThreshold: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("100Mi"),
			},
		},
	}
}

// ParseMachineType splits zones/nl-ein-1/types/g4.2 into nl-ein-1 and g4.2.
func ParseMachineType(t string) (zone, name string) {
	parts := strings.Split(t, "/")
	if len(parts) == 4 && parts[0] == "zones" && parts[2] == "types" {
		return parts[1], parts[3]
	}
	if i := strings.LastIndex(t, "/"); i >= 0 {
		return "", t[i+1:]
	}
	return "", t
}

// MachineTypeName returns the resource name of a machine type in a zone.
func MachineTypeName(zone, name string) string {
	return "zones/" + zone + "/types/" + name
}
