// Copyright 2025 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package resource_info

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"golang.org/x/exp/maps"
	v1 "k8s.io/api/core/v1"

	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/common_info/resources"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/log"
	draresources "github.com/kai-scheduler/api/utilities/resources"
)

const (
	minGPUs                             = 0.01
	gpuPortionsAsDecimalsRoundingFactor = 100
	wholeGpuPortion                     = 1
	fractionDefaultCount                = 1
)

type GpuResourceRequirement struct {
	count        int64
	portion      float64
	gpuMemory    int64
	draGpus      map[string]draresources.DRAGPUs
	migResources map[v1.ResourceName]int64
}

func NewGpuResourceRequirement() *GpuResourceRequirement {
	return &GpuResourceRequirement{
		count:        0,
		portion:      0,
		gpuMemory:    0,
		draGpus:      make(map[string]draresources.DRAGPUs),
		migResources: make(map[v1.ResourceName]int64),
	}
}

func NewGpuResourceRequirementWithGpus(gpus float64, gpuMemory int64) *GpuResourceRequirement {
	gResource := &GpuResourceRequirement{
		count:        0,
		portion:      gpus,
		gpuMemory:    gpuMemory,
		draGpus:      make(map[string]draresources.DRAGPUs),
		migResources: make(map[v1.ResourceName]int64),
	}
	if gpus >= wholeGpuPortion {
		gResource.count = int64(gpus)
		gResource.portion = wholeGpuPortion
	} else if gpus > 0 || gpuMemory > 0 { // Fraction
		gResource.count = fractionDefaultCount
	}
	return gResource
}

func NewGpuResourceRequirementWithMultiFraction(count int64, portion float64, gpuMemory int64) *GpuResourceRequirement {
	gResource := &GpuResourceRequirement{
		count:        count,
		portion:      portion,
		gpuMemory:    gpuMemory,
		draGpus:      make(map[string]draresources.DRAGPUs),
		migResources: make(map[v1.ResourceName]int64),
	}
	return gResource
}

func NewGpuResourceRequirementWithMig(migResources map[v1.ResourceName]int64) *GpuResourceRequirement {
	return &GpuResourceRequirement{
		count:        0,
		portion:      0,
		gpuMemory:    0,
		draGpus:      make(map[string]draresources.DRAGPUs),
		migResources: migResources,
	}
}

// SetDraGpus sets the GPUs requested through DRA claims, by device class.
func (g *GpuResourceRequirement) SetDraGpus(draGpus map[string]draresources.DRAGPUs) {
	g.draGpus = make(map[string]draresources.DRAGPUs, len(draGpus))
	maps.Copy(g.draGpus, draGpus)
}

func (g *GpuResourceRequirement) IsEmpty() bool {
	if getExtendedResourceGpus(g.portion, g.count) > minGPUs {
		return false
	}
	for _, draGpus := range g.draGpus {
		if draGpus.GPUs() > 0 {
			return false
		}
	}
	for _, rQuant := range g.migResources {
		if rQuant > 0 {
			return false
		}
	}
	return true
}

func (g *GpuResourceRequirement) Clone() *GpuResourceRequirement {
	return &GpuResourceRequirement{
		count:        g.count,
		portion:      g.portion,
		gpuMemory:    g.gpuMemory,
		draGpus:      maps.Clone(g.draGpus),
		migResources: maps.Clone(g.migResources),
	}
}

// Add sums `gg` into `g`. KAI represents whole and fractional GPU requests as
// `count × portion`; summing two requirements with different non-zero
// fractional portions has no canonical representation, so we surface that as
// an error (mirroring `SetMaxResource`). Whole-GPU additions (portion = 1) and
// summing into an empty receiver are well-defined.
func (g *GpuResourceRequirement) Add(gg *GpuResourceRequirement) error {
	if gg == nil {
		return nil
	}
	if g.portion == 0 && g.count == 0 {
		g.count = gg.count
		g.portion = gg.portion
	} else if gg.portion != 0 || gg.count != 0 {
		if g.portion != gg.portion {
			return fmt.Errorf("cannot add GpuResourceRequirements with different fractional portions: %v vs %v", g.portion, gg.portion)
		}
		g.count += gg.count
	}
	for name, ggDraGpus := range gg.draGpus {
		g.draGpus[name] = g.draGpus[name].Add(ggDraGpus)
	}
	for name, ggQuant := range gg.migResources {
		g.migResources[name] += ggQuant
	}
	return nil
}

func (g *GpuResourceRequirement) SetMaxResource(gg *GpuResourceRequirement) error {
	if g.portion != 0 && gg.portion != 0 && g.portion != gg.portion {
		return fmt.Errorf("cannot calculate max resource for GpuResourceRequirements with different fractional portions. %v vs %v", g.portion, gg.portion)
	}
	if getExtendedResourceGpus(gg.portion, gg.count) > getExtendedResourceGpus(g.portion, g.count) {
		g.count = gg.count
		g.portion = gg.portion
	}
	for name, ggDraGpus := range gg.draGpus {
		if gDraGpus, found := g.draGpus[name]; !found || ggDraGpus.GPUs() > gDraGpus.GPUs() {
			g.draGpus[name] = ggDraGpus
		}
	}
	for name, ggQuant := range gg.migResources {
		if gQuant, found := g.migResources[name]; !found || ggQuant > gQuant {
			g.migResources[name] = ggQuant
		}
	}
	return nil
}

func (g *GpuResourceRequirement) LessEqual(gg *GpuResourceRequirement) bool {
	if g.count > gg.count {
		return false
	}
	if !lessEqualWithMinDiff(g.portion, gg.portion, minGPUs) {
		return false
	}

	for name, gQuant := range g.migResources {
		ggQuant, found := gg.migResources[name]
		if !found || gQuant > ggQuant {
			return false
		}
	}
	return true
}

// GetGpusQuota returns the total number of gpus requested by the pod. It includes whole gpus, fractional gpus, gpu dra claims and the MIG gpus.
func (g *GpuResourceRequirement) GetGpusQuota() float64 {
	var totalGpusQuota float64
	for migResource, quant := range g.migResources {
		gpuPortion, _, err := resources.ExtractGpuAndMemoryFromMigResourceName(migResource.String())
		if err != nil {
			log.InfraLogger.Errorf("Failed to get device portion from %v", migResource)
			continue
		}

		totalGpusQuota += float64(gpuPortion) * float64(quant)
	}
	totalGpusQuota += g.GetDraGpusQuota()
	totalGpusQuota += getExtendedResourceGpus(g.portion, g.count)

	return totalGpusQuota
}

// DraGpus returns the GPUs requested through DRA claims, by device class.
func (g *GpuResourceRequirement) DraGpus() map[string]draresources.DRAGPUs {
	return g.draGpus
}

// TotalDraGpus returns the GPUs requested through DRA claims, summed over the device classes.
func (g *GpuResourceRequirement) TotalDraGpus() draresources.DRAGPUs {
	total := draresources.DRAGPUs{}
	for _, draGpus := range g.draGpus {
		total = total.Add(draGpus)
	}
	return total
}

// GetDraGpusQuota returns the number of GPUs requested through DRA claims. A claim for part of a
// device's capacity counts as its share of the device.
func (g *GpuResourceRequirement) GetDraGpusQuota() float64 {
	return g.TotalDraGpus().GPUs()
}

func (g *GpuResourceRequirement) MigResources() map[v1.ResourceName]int64 {
	return g.migResources
}

func (g *GpuResourceRequirement) ClearMigResources() {
	g.migResources = map[v1.ResourceName]int64{}
}

func (g *GpuResourceRequirement) GpuMemory() int64 {
	return g.gpuMemory
}

func (g *GpuResourceRequirement) GPUs() float64 {
	return getExtendedResourceGpus(g.portion, g.count)
}

// GpuMemoryAsGpuFraction converts a GPU-memory request into an equivalent whole-GPU
// quota amount using gpuDeviceMemory as the per-device memory basis. Returns 0 for
// non-memory requests or non-positive gpuDeviceMemory.
func (g *GpuResourceRequirement) GpuMemoryAsGpuFraction(gpuDeviceMemory int64) float64 {
	if g.gpuMemory <= 0 || gpuDeviceMemory <= 0 {
		return 0
	}
	return float64(g.count) * (float64(g.gpuMemory) / float64(gpuDeviceMemory))
}

func (g *GpuResourceRequirement) GetNumOfGpuDevices() int64 {
	return g.count
}

func (g *GpuResourceRequirement) GpuFractionalPortion() float64 {
	return g.portion
}

func (g *GpuResourceRequirement) IsFractionalRequest() bool {
	if g.gpuMemory > 0 {
		return true
	}
	return g.count > 0 && g.portion < wholeGpuPortion
}

func (g *GpuResourceRequirement) GpusAsString() string {
	var requestedGpuString string
	if g.IsFractionalRequest() && g.GetNumOfGpuDevices() > 1 {
		requestedGpuString = fmt.Sprintf("%d X %s", g.GetNumOfGpuDevices(),
			strconv.FormatFloat(g.GpuFractionalPortion(), 'g', 3, 64))
	} else if len(g.draGpus) > 0 {
		requestedGpuString = strconv.FormatFloat(g.GetDraGpusQuota(), 'g', 3, 64) + " as DRA gpu claims "
	} else {
		requestedGpuString = strconv.FormatFloat(g.GPUs(), 'g', 3, 64)
	}
	return requestedGpuString
}

func getExtendedResourceGpus(portion float64, count int64) float64 {
	// use fixed-point arithmetic to avoid floating point errors
	portionAsDecimals := int64(math.Round(portion * gpuPortionsAsDecimalsRoundingFactor))
	return float64(portionAsDecimals*count) / gpuPortionsAsDecimalsRoundingFactor
}

func IsMigResource(rName v1.ResourceName) bool {
	return strings.HasPrefix(string(rName), "nvidia.com/mig-")
}

func lessEqualWithMinDiff(l, r, minDiff float64) bool {
	return l < r || math.Abs(l-r) < minDiff
}
