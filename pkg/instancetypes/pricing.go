package instancetypes

import (
	"fmt"
	"strings"
)

// Pricing returns the hourly price of a machine type in EUR. Prices are per
// family: a number of vCPUs and an amount of memory, each with an hourly
// price.
type Pricing interface {
	// Price returns the hourly price of a machine with cpu vCPUs and memMiB
	// of memory in the given family, and false if the family has no price.
	Price(family string, cpu int32, memMiB int32) (float64, bool)
}

// FamilyRate is the hourly price of one vCPU and of one GiB of memory.
type FamilyRate struct {
	VCPUHour   float64 `json:"vcpuHour"`
	MemGiBHour float64 `json:"memGiBHour"`
}

// StaticPricing prices machine types from a fixed table, until the prices
// can be read from an API. Families missing from the table use Default when
// it is set.
type StaticPricing struct {
	Families map[string]FamilyRate `json:"families"`
	Default  *FamilyRate           `json:"default,omitempty"`
}

func (p StaticPricing) Price(family string, cpu, memMiB int32) (float64, bool) {
	r, ok := p.Families[family]
	if !ok {
		if p.Default == nil {
			return 0, false
		}
		r = *p.Default
	}
	return float64(cpu)*r.VCPUHour + float64(memMiB)/1024*r.MemGiBHour, true
}

// Family returns the family of a machine type name: g4.2 -> g4,
// g2.4-20G -> g2.
func Family(typeName string) (string, error) {
	family, _, ok := strings.Cut(typeName, ".")
	if !ok || family == "" {
		return "", fmt.Errorf("machine type %q has no family", typeName)
	}
	return family, nil
}
