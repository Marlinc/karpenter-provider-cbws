package instancetypes

import (
	"math"
	"testing"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func mt(zone, name string, cpu, memMB int32, stock computepb.MachineType_StockStatus) *computepb.MachineType {
	return &computepb.MachineType{
		Name: MachineTypeName(zone, name), Zone: zone, Cpu: cpu, MemoryMb: memMB,
		EphemeralDiskGb: 40, StockStatus: stock,
	}
}

func TestBuild(t *testing.T) {
	pricing := StaticPricing{Families: map[string]FamilyRate{"g4": {VCPUHour: 0.01, MemGiBHour: 0.005}}}
	its, skipped := Build([]*computepb.MachineType{
		mt("nl-ein-1", "g4.2", 2, 4096, computepb.MachineType_STOCK_STATUS_IN_STOCK),
		mt("nl-ein-2", "g4.2", 2, 4096, computepb.MachineType_STOCK_STATUS_OUT_OF_STOCK),
		mt("nl-ein-1", "s2.4", 2, 4096, computepb.MachineType_STOCK_STATUS_IN_STOCK),
	}, pricing)

	if len(skipped) != 1 || skipped[0] != "s2.4" {
		t.Errorf("skipped = %v, want [s2.4] (no price)", skipped)
	}
	if len(its) != 1 {
		t.Fatalf("got %d instance types, want 1", len(its))
	}
	it := its[0]
	if it.Name != "g4.2" {
		t.Errorf("name = %s", it.Name)
	}
	if len(it.Offerings) != 2 {
		t.Fatalf("got %d offerings, want one per zone", len(it.Offerings))
	}
	want := 2*0.01 + 4*0.005
	for _, o := range it.Offerings {
		if math.Abs(o.Price-want) > 1e-9 {
			t.Errorf("price = %v, want %v", o.Price, want)
		}
		zone := o.Requirements.Get(corev1.LabelTopologyZone).Any()
		if wantAvail := zone == "nl-ein-1"; o.Available != wantAvail {
			t.Errorf("zone %s available = %v, want %v", zone, o.Available, wantAvail)
		}
	}
	if got := it.Capacity.Memory().Value(); got != 4096*1024*1024 {
		t.Errorf("memory = %d", got)
	}
	if got := it.Requirements.Get(LabelInstanceFamily).Any(); got != "g4" {
		t.Errorf("family label = %s", got)
	}
}

func TestStaticPricingDefault(t *testing.T) {
	p := StaticPricing{Default: &FamilyRate{VCPUHour: 1, MemGiBHour: 1}}
	if got, ok := p.Price("x9", 2, 2048); !ok || got != 4 {
		t.Errorf("Price = %v, %v; want 4, true", got, ok)
	}
}

func TestFamily(t *testing.T) {
	for in, want := range map[string]string{"g4.2": "g4", "g2.4-20G": "g2", "s2.32": "s2"} {
		if got, err := Family(in); err != nil || got != want {
			t.Errorf("Family(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := Family("weird"); err == nil {
		t.Error("Family(weird) should fail")
	}
}
