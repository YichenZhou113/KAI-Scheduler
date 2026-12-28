// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package cluster_info

import (
	"testing"

	"github.com/stretchr/testify/assert"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/utils/ptr"

	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/node_info"
	"github.com/kai-scheduler/api/utilities/resources"
)

func TestNewGPUDeviceCapacities_PendingEstimate(t *testing.T) {
	const gpu = "gpu.nvidia.com"
	slice := func(nodeName *string, memory string) *resourceapi.ResourceSlice {
		return &resourceapi.ResourceSlice{Spec: resourceapi.ResourceSliceSpec{
			Driver: gpu, NodeName: nodeName, Pool: resourceapi.ResourcePool{Name: memory},
			Devices: []resourceapi.Device{{
				Name: "gpu-0", AllowMultipleAllocations: ptr.To(true),
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: resource.MustParse(memory)}},
			}},
		}}
	}
	inShard, otherShard, shared := slice(ptr.To("node-a"), "40Gi"), slice(ptr.To("node-b"), "80Gi"), slice(nil, "100Gi")
	claim := &resourceapi.ResourceClaim{Spec: resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{
		Requests: []resourceapi.DeviceRequest{{Name: "gpu", Exactly: &resourceapi.ExactDeviceRequest{
			DeviceClassName: gpu, AllocationMode: resourceapi.DeviceAllocationModeExactCount, Count: 1,
			Capacity: &resourceapi.CapacityRequirements{Requests: map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse("10Gi")}},
		}}},
	}}}

	for name, tt := range map[string]struct {
		gate   bool
		slices []*resourceapi.ResourceSlice
		want   float64
	}{
		"devices of the scheduler's nodes":       {true, []*resourceapi.ResourceSlice{inShard, otherShard}, 0.25},
		"devices that are not local to one node": {true, []*resourceapi.ResourceSlice{inShard, shared}, 0.1},
		"only devices of nodes in another shard": {true, []*resourceapi.ResourceSlice{otherShard}, 1},
		"the allocator cannot allocate shares":   {false, []*resourceapi.ResourceSlice{inShard}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DRAConsumableCapacity, tt.gate)
			nodes := map[string]*node_info.NodeInfo{"node-a": {Name: "node-a"}}
			capacities := newGPUDeviceCapacities(tt.slices, []*resourceapi.ResourceClaim{claim}, nodes)
			assert.Same(t, capacities, nodes["node-a"].GPUDeviceCapacities)
			got := resources.ExtractDRAGPUsFromClaims([]*resourceapi.ResourceClaim{claim}, capacities)
			assert.InDelta(t, tt.want, got[gpu].GPUs(), 1e-9)
		})
	}
}
