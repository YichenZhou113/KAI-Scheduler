// Copyright 2025 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package metadata

import (
	"context"
	"fmt"

	v1 "k8s.io/api/core/v1"
	resourcehelpers "k8s.io/component-helpers/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	commonpod "github.com/kai-scheduler/KAI-scheduler/pkg/common/pod"
	"github.com/kai-scheduler/KAI-scheduler/pkg/podgroupcontroller/controllers/resources"
	commonresources "github.com/kai-scheduler/api/utilities/resources"
)

type PodMetadata struct {
	RequestedResources v1.ResourceList
	AllocatedResources v1.ResourceList
}

func GetPodMetadata(
	ctx context.Context, pod *v1.Pod, kubeClient client.Client, draAPIVersion string,
) (*PodMetadata, error) {
	var err error

	if isTerminalPod(pod) {
		// DRA ResourceClaims of terminal pods are deleted by the DRA driver, and
		// the pod no longer requests or holds any resources, so skip the lookup.
		return &PodMetadata{
			RequestedResources: v1.ResourceList{},
			AllocatedResources: v1.ResourceList{},
		}, nil
	}

	draClaims, err := commonresources.FetchPodResourceClaims(ctx, pod, kubeClient, draAPIVersion)
	if err != nil {
		return nil, err
	}

	gpuDeviceCapacities, err := commonresources.FetchGPUDeviceCapacities(ctx, draClaims, kubeClient, draAPIVersion)
	if err != nil {
		return nil, err
	}
	draGPUs := commonresources.DRAGPUResourceList(draClaims, gpuDeviceCapacities)

	requestedResources := v1.ResourceList{}
	if isActivePod(pod) {
		requestedResources, err = calculateRequestedResources(pod, draGPUs)
		if err != nil {
			return nil, err
		}
	}

	allocatedResources := v1.ResourceList{}
	if commonpod.IsAllocated(pod) {
		allocatedResources, err = calculatedAllocatedResources(ctx, pod, kubeClient, draGPUs)
		if err != nil {
			return nil, err
		}
	}

	return &PodMetadata{
		RequestedResources: requestedResources,
		AllocatedResources: allocatedResources,
	}, nil
}

func isActivePod(pod *v1.Pod) bool {
	return pod.Status.Phase == v1.PodPending || pod.Status.Phase == v1.PodRunning
}

func isTerminalPod(pod *v1.Pod) bool {
	return pod.Status.Phase == v1.PodSucceeded || pod.Status.Phase == v1.PodFailed
}

func calculatedAllocatedResources(
	ctx context.Context, pod *v1.Pod, kubeClient client.Client, draGPUs v1.ResourceList,
) (v1.ResourceList, error) {
	// Same aggregation the scheduler charges internally (KEP-753 sidecar formula,
	// KEP-1287 effective requests, KEP-2837 pod-level resources), keeping queue
	// status consistent with the resize webhook's delta baseline.
	allocatedResources := resourcehelpers.PodRequests(pod, resourcehelpers.PodResourcesOptions{
		UseStatusResources: true,
		ExcludeOverhead:    true,
	})

	gpuSharingReceivedResources, err := resources.ExtractGPUSharingReceivedResources(ctx, pod, kubeClient)
	if err != nil {
		logger := log.FromContext(ctx)
		logger.Error(err, fmt.Sprintf("failed to calculate GPU sharing received resources for pod %s/%s",
			pod.Namespace, pod.Name))
		return nil, err
	}
	allocatedResources = resources.SumResources(allocatedResources, gpuSharingReceivedResources)

	allocatedResources = resources.SumResources(allocatedResources, draGPUs)

	return allocatedResources, nil
}

func calculateRequestedResources(pod *v1.Pod, draGPUs v1.ResourceList) (v1.ResourceList, error) {
	requestedResources := resourcehelpers.PodRequests(pod, resourcehelpers.PodResourcesOptions{
		ExcludeOverhead: true,
	})
	gpuSharingRequestedResources, err := resources.ExtractGPUSharingRequestedResources(pod)
	if err != nil {
		return nil, err
	}
	requestedResources = resources.SumResources(requestedResources, gpuSharingRequestedResources)

	requestedResources = resources.SumResources(requestedResources, draGPUs)

	return requestedResources, nil
}
