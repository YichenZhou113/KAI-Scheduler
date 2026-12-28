// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package node_info

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/pod_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/pod_status"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/resource_info"
	"github.com/kai-scheduler/api/utilities/resources"
)

const sharesTestNode = "node0"

// newShareableGPUNode builds a node whose GPUs have 40Gi of memory each and can be shared.
func newShareableGPUNode(t *testing.T, gpus, gpuCount string, addPods, rmPods int) (*NodeInfo, *resource_info.ResourceVectorMap) {
	ni, vectorMap := newGPUNodeInfo(t, sharesTestNode, gpuCount, addPods, rmPods)
	ni.AllocatableVector.Set(resource_info.PodsIndex, 110)
	ni.IdleVector.Set(resource_info.PodsIndex, 110)
	slice := &resourceapi.ResourceSlice{Spec: resourceapi.ResourceSliceSpec{
		Driver: gpuDeviceClass, NodeName: ptr.To(sharesTestNode), Pool: resourceapi.ResourcePool{Name: sharesTestNode},
	}}
	for _, name := range []string{"gpu-0", "gpu-1"} {
		slice.Spec.Devices = append(slice.Spec.Devices, resourceapi.Device{
			Name: name, AllowMultipleAllocations: ptr.To(true),
			Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: resource.MustParse(gpus)}},
		})
	}
	ni.GPUDeviceCapacities = resources.NewGPUDeviceCapacities([]*resourceapi.ResourceSlice{slice}, nil, true)
	return ni, vectorMap
}

// memoryShareClaim requests a share of one GPU's memory. A non-empty device allocates it there.
func memoryShareClaim(name, memory, device string) *resourceapi.ResourceClaim {
	claim := sharedGPUClaim(name, "ns", gpuDeviceClass, sharesTestNode, device)
	quantity := map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse(memory)}
	claim.Spec.Devices.Requests[0].Exactly.Capacity = &resourceapi.CapacityRequirements{Requests: quantity}
	if device == "" {
		claim.Status.Allocation = nil
		return claim
	}
	claim.Status.Allocation.Devices.Results[0].ShareID = ptr.To(types.UID("share-" + name))
	claim.Status.Allocation.Devices.Results[0].ConsumedCapacity = quantity
	return claim
}

func shareTask(ni *NodeInfo, vectorMap *resource_info.ResourceVectorMap, pod string, status pod_status.PodStatus,
	claims ...*resourceapi.ResourceClaim,
) *pod_info.PodInfo {
	nodeName := sharesTestNode
	if status == pod_status.Pending {
		nodeName = ""
	}
	podSpec := draConsumerPod(pod, "ns", nodeName, claims[0].Name)
	podSpec.Spec.ResourceClaims = nil
	for _, claim := range claims {
		podSpec.Spec.ResourceClaims = append(podSpec.Spec.ResourceClaims,
			v1.PodResourceClaim{Name: claim.Name, ResourceClaimName: ptr.To(claim.Name)})
	}
	task := pod_info.NewTaskInfo(podSpec, vectorMap, pod_info.TaskInfoOptions{
		DraPodClaims: claims, GPUDeviceCapacities: ni.GPUDeviceCapacities,
	})
	task.Status = status
	return task
}

type gpuState struct {
	used, idle, releasing      float64
	idleOrPartly, releasingSum float64
}

func assertGPUState(t *testing.T, ni *NodeInfo, want gpuState, msg string) {
	t.Helper()
	idle, _ := ni.GetSumOfIdleGPUs()
	releasing, _ := ni.GetSumOfReleasingGPUs()
	got := []float64{
		ni.UsedVector.Get(resource_info.GPUIndex), ni.IdleVector.Get(resource_info.GPUIndex),
		ni.ReleasingVector.Get(resource_info.GPUIndex), idle, releasing,
	}
	assert.InDeltaSlice(t, []float64{want.used, want.idle, want.releasing, want.idleOrPartly, want.releasingSum}, got, 1e-9,
		"%s: want used, idle, releasing, sum of idle, sum of releasing %v, got %v", msg, want, got)
}

func TestDRAGPUShares_NodeAccounting(t *testing.T) {
	ni, vectorMap := newShareableGPUNode(t, "40Gi", "2", 3, 3)
	a := shareTask(ni, vectorMap, "a", pod_status.Running, memoryShareClaim("a", "10Gi", "gpu-0"))
	b := shareTask(ni, vectorMap, "b", pod_status.Running, memoryShareClaim("b", "20Gi", "gpu-0"))
	c := shareTask(ni, vectorMap, "c", pod_status.Running, memoryShareClaim("c", "10Gi", "gpu-1"))

	require.NoError(t, ni.AddTask(a))
	assertGPUState(t, ni, gpuState{used: 0.25, idle: 1, idleOrPartly: 1.75}, "one share on gpu-0")
	require.NoError(t, ni.AddTask(b))
	assertGPUState(t, ni, gpuState{used: 0.75, idle: 1, idleOrPartly: 1.25}, "two shares on gpu-0")
	require.NoError(t, ni.AddTask(c))
	assertGPUState(t, ni, gpuState{used: 1, idle: 0, idleOrPartly: 1}, "shares on both GPUs")

	require.NoError(t, ni.RemoveTask(b))
	assertGPUState(t, ni, gpuState{used: 0.5, idle: 0, idleOrPartly: 1.5}, "b removed")
	require.NoError(t, ni.RemoveTask(a))
	assertGPUState(t, ni, gpuState{used: 0.25, idle: 1, idleOrPartly: 1.75}, "gpu-0 is idle again")
	require.NoError(t, ni.RemoveTask(c))
	assertGPUState(t, ni, gpuState{idle: 2, idleOrPartly: 2}, "all removed")
	assert.Empty(t, ni.DRAGPUShares)
}

func TestDRAGPUShares_Releasing(t *testing.T) {
	ni, vectorMap := newShareableGPUNode(t, "40Gi", "1", 4, 4)
	a := shareTask(ni, vectorMap, "a", pod_status.Running, memoryShareClaim("a", "10Gi", "gpu-0"))
	b := shareTask(ni, vectorMap, "b", pod_status.Running, memoryShareClaim("b", "20Gi", "gpu-0"))
	require.NoError(t, ni.AddTask(a))
	require.NoError(t, ni.AddTask(b))

	a.Status = pod_status.Releasing
	require.NoError(t, ni.UpdateTask(a))
	assertGPUState(t, ni, gpuState{used: 0.75, idleOrPartly: 0.25, releasingSum: 0.25}, "only a's share is releasing")

	b.Status = pod_status.Releasing
	require.NoError(t, ni.UpdateTask(b))
	assertGPUState(t, ni, gpuState{used: 0.75, releasing: 1, releasingSum: 1}, "the whole GPU is releasing")

	require.NoError(t, ni.RemoveTask(a))
	require.NoError(t, ni.RemoveTask(b))
	assertGPUState(t, ni, gpuState{idle: 1, idleOrPartly: 1}, "both gone")
}

// Two pods that use one share through a common claim take it once.
func TestDRAGPUShares_SharedClaimCountedOnce(t *testing.T) {
	ni, vectorMap := newShareableGPUNode(t, "40Gi", "1", 2, 1)
	claim := memoryShareClaim("common", "10Gi", "gpu-0")
	a := shareTask(ni, vectorMap, "a", pod_status.Running, claim)
	b := shareTask(ni, vectorMap, "b", pod_status.Running, claim)
	require.NoError(t, ni.AddTask(a))
	require.NoError(t, ni.AddTask(b))
	assertGPUState(t, ni, gpuState{used: 0.25, idleOrPartly: 0.75}, "two pods, one share")
	require.NoError(t, ni.RemoveTask(a))
	assertGPUState(t, ni, gpuState{used: 0.25, idleOrPartly: 0.75}, "b still holds the share")
}

// Pods with several claims mix whole devices and shares. 0.3 is not exact in binary, so the whole
// device must not get lost in rounding.
func TestDRAGPUShares_WholeDeviceAndShare(t *testing.T) {
	ni, vectorMap := newShareableGPUNode(t, "40Gi", "2", 1, 1)
	whole := sharedGPUClaim("whole", "ns", gpuDeviceClass, sharesTestNode, "gpu-1")
	task := shareTask(ni, vectorMap, "a", pod_status.Running, memoryShareClaim("part", "12Gi", "gpu-0"), whole)
	assert.InDelta(t, 1.3, task.ResReqVector.Get(resource_info.GPUIndex), 1e-9)
	require.NoError(t, ni.AddTask(task))
	assertGPUState(t, ni, gpuState{used: 1.3, idleOrPartly: 0.7}, "added")
	require.NoError(t, ni.RemoveTask(task))
	assertGPUState(t, ni, gpuState{idle: 2, idleOrPartly: 2}, "removed")
}

// A pod placed in this session has no devices yet: its share is taken from the room left for shares,
// and the node keeps its idle GPUs.
func TestDRAGPUShares_PlacedInSession(t *testing.T) {
	for _, status := range []pod_status.PodStatus{pod_status.Allocated, pod_status.Pipelined} {
		t.Run(status.String(), func(t *testing.T) {
			ni, vectorMap := newShareableGPUNode(t, "40Gi", "1", 1, 1)
			task := shareTask(ni, vectorMap, "a", pod_status.Pending, memoryShareClaim("a", "10Gi", ""))
			task.Status = status
			require.NoError(t, ni.AddTask(task))
			assertGPUState(t, ni, gpuState{used: 0.25, idle: 1, idleOrPartly: 0.75}, "placed")
			require.NoError(t, ni.RemoveTask(task))
			assertGPUState(t, ni, gpuState{idle: 1, idleOrPartly: 1}, "rolled back")
			assert.Zero(t, ni.PlacedDRANanoShares)
		})
	}
}

func TestDRAGPUShares_Fit(t *testing.T) {
	share := func(memory string) *resourceapi.ResourceClaim { return memoryShareClaim("pending", memory, "") }
	whole := sharedGPUClaim("whole", "ns", gpuDeviceClass, sharesTestNode, "")
	whole.Status.Allocation = nil

	tests := map[string]struct {
		gpus   string
		claims []*resourceapi.ResourceClaim
		want   bool
	}{
		"a share fits beside another share":                   {"1", []*resourceapi.ResourceClaim{share("10Gi")}, true},
		"a whole GPU does not fit on a GPU in use":            {"1", []*resourceapi.ResourceClaim{whole}, false},
		"a whole GPU fits on the idle GPU":                    {"2", []*resourceapi.ResourceClaim{whole}, true},
		"a whole GPU and a share need one idle GPU":           {"2", []*resourceapi.ResourceClaim{share("12Gi"), whole}, true},
		"a whole GPU and a share do not fit without idle GPU": {"1", []*resourceapi.ResourceClaim{share("12Gi"), whole}, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ni, vectorMap := newShareableGPUNode(t, "40Gi", tt.gpus, 1, 0)
			running := shareTask(ni, vectorMap, "running", pod_status.Running, memoryShareClaim("running", "10Gi", "gpu-0"))
			require.NoError(t, ni.AddTask(running))
			assert.Equal(t, tt.want, ni.IsTaskAllocatable(shareTask(ni, vectorMap, "new", pod_status.Pending, tt.claims...)))
		})
	}

	t.Run("a share needs a GPU node", func(t *testing.T) {
		ni, vectorMap := newShareableGPUNode(t, "40Gi", "0", 0, 0)
		assert.False(t, ni.IsTaskAllocatable(shareTask(ni, vectorMap, "new", pod_status.Pending, share("10Gi"))))
	})
}

func TestGpuSharingNodeInfoClone_DRAGPUShares(t *testing.T) {
	ni, vectorMap := newShareableGPUNode(t, "40Gi", "1", 1, 0)
	require.NoError(t, ni.AddTask(shareTask(ni, vectorMap, "a", pod_status.Running, memoryShareClaim("a", "10Gi", "gpu-0"))))
	ni.PlacedDRANanoShares = 5

	clone := ni.GpuSharingNodeInfo.Clone()
	assert.Equal(t, ni.DRAGPUShares, clone.DRAGPUShares)
	assert.Equal(t, int64(5), clone.PlacedDRANanoShares)
	for device := range clone.DRAGPUShares {
		clear(clone.DRAGPUShares[device])
		assert.NotEmpty(t, ni.DRAGPUShares[device], "the clone must not share its maps")
	}
}
