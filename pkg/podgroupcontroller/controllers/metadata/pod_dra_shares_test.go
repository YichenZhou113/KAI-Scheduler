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
	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Spec: resourceapi.ResourceSliceSpec{
			Driver: gpu, NodeName: ptr.To("node-a"), Pool: resourceapi.ResourcePool{Name: "node-a"},
			Devices: []resourceapi.Device{{
				Name: "gpu-0", AllowMultipleAllocations: ptr.To(true),
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: resource.MustParse("40Gi")}},
			}},
		},
	}
	claim := func(allocated bool) *resourceapi.ResourceClaim {
		c := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
			Spec: resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{Requests: []resourceapi.DeviceRequest{{
				Name: "gpu", Exactly: &resourceapi.ExactDeviceRequest{
					DeviceClassName: gpu, AllocationMode: resourceapi.DeviceAllocationModeExactCount, Count: 1,
					Capacity: &resourceapi.CapacityRequirements{Requests: memory("10Gi")},
				},
			}}}},
		}
		if allocated {
			c.Status.Allocation = &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
				Results: []resourceapi.DeviceRequestAllocationResult{{
					Request: "gpu", Driver: gpu, Pool: "node-a", Device: "gpu-0",
					ShareID: ptr.To(types.UID("share")), ConsumedCapacity: memory("20Gi"),
				}},
			}}
		}
		return c
	}

	for name, tt := range map[string]struct {
		allocated                        bool
		wantRequested, wantAllocatedGPUs string
	}{
		"pending":             {false, "250m", "0"},
		"running, rounded up": {true, "500m", "500m"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default"},
				Spec:       v1.PodSpec{ResourceClaims: []v1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To("claim")}}},
				Status:     v1.PodStatus{Phase: v1.PodPending},
			}
			if tt.allocated {
				pod.Spec.NodeName = "node-a"
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodScheduled, Status: v1.ConditionTrue}}
			}
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(slice.DeepCopy(), claim(tt.allocated)).Build()

			podMetadata, err := GetPodMetadata(context.Background(), pod, kubeClient, "V1")
			require.NoError(t, err)
			requested, allocated := podMetadata.RequestedResources[gpu], podMetadata.AllocatedResources[gpu]
			assert.Equal(t, tt.wantRequested, requested.String())
			assert.Equal(t, tt.wantAllocatedGPUs, allocated.String())
		})
	}
}
