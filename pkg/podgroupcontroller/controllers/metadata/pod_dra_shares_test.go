// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package metadata

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The queue status, and through it usage history, must be charged the same share of a GPU as the
// scheduler charges the queue.
func TestGetPodMetadata_DRAGPUShare(t *testing.T) {
	const gpu = "gpu.nvidia.com"
	memory := func(value string) map[resourceapi.QualifiedName]resource.Quantity {
		return map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse(value)}
	}
	// Each node is in a node pool of its own, named like the node.
	node := func(name string) *v1.Node {
		return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pool": name}}}
	}
	slice := func(nodeName, gpuMemory string) *resourceapi.ResourceSlice {
		return &resourceapi.ResourceSlice{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
			Spec: resourceapi.ResourceSliceSpec{
				Driver: gpu, NodeName: ptr.To(nodeName), Pool: resourceapi.ResourcePool{Name: nodeName},
				Devices: []resourceapi.Device{{
					Name: "gpu-0", AllowMultipleAllocations: ptr.To(true),
					Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: resource.MustParse(gpuMemory)}},
				}},
			},
		}
	}
	claim := func(allocatedOn string) *resourceapi.ResourceClaim {
		c := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
			Spec: resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{Requests: []resourceapi.DeviceRequest{{
				Name: "gpu", Exactly: &resourceapi.ExactDeviceRequest{
					DeviceClassName: gpu, AllocationMode: resourceapi.DeviceAllocationModeExactCount, Count: 1,
					Capacity: &resourceapi.CapacityRequirements{Requests: memory("10Gi")},
				},
			}}}},
		}
		if allocatedOn != "" {
			c.Status.Allocation = &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
				Results: []resourceapi.DeviceRequestAllocationResult{{
					Request: "gpu", Driver: gpu, Pool: allocatedOn, Device: "gpu-0",
					ShareID: ptr.To(types.UID("share")), ConsumedCapacity: memory("20Gi"),
				}},
			}}
		}
		return c
	}

	for name, tt := range map[string]struct {
		sharesEnabled                    bool
		allocatedOn                      string
		wantRequested, wantAllocatedGPUs string
	}{
		"pending, estimated from its node pool": {true, "", "250m", "0"},
		"pending, shares disabled":              {false, "", "1", "0"},
		"running, rounded up":                   {true, "node-a", "500m", "500m"},
		"running, shares disabled since":        {false, "node-a", "500m", "500m"},
		"running, device no longer published":   {true, "node-gone", "500m", "500m"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default"},
				Spec:       v1.PodSpec{ResourceClaims: []v1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To("claim")}}},
				Status:     v1.PodStatus{Phase: v1.PodPending},
			}
			if tt.allocatedOn != "" {
				pod.Spec.NodeName = tt.allocatedOn
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodScheduled, Status: v1.ConditionTrue}}
			}
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				node("node-a"), slice("node-a", "40Gi"), node("node-b"), slice("node-b", "80Gi"), claim(tt.allocatedOn),
			).Build()

			podMetadata, err := GetPodMetadata(context.Background(), pod, kubeClient, DRAConfig{
				APIVersion:       "V1",
				NodeSelector:     labels.SelectorFromSet(labels.Set{"pool": "node-a"}),
				GPUSharesEnabled: tt.sharesEnabled,
			})
			require.NoError(t, err)
			requested, allocated := podMetadata.RequestedResources[gpu], podMetadata.AllocatedResources[gpu]
			assert.Equal(t, tt.wantRequested, requested.String())
			assert.Equal(t, tt.wantAllocatedGPUs, allocated.String())
		})
	}
}
