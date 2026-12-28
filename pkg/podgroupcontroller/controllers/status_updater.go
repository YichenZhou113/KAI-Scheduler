// Copyright 2025 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "k8s.io/api/core/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kai-scheduler/KAI-scheduler/pkg/podgroupcontroller/controllers/cluster_relations"
	"github.com/kai-scheduler/KAI-scheduler/pkg/podgroupcontroller/controllers/metadata"
	"github.com/kai-scheduler/KAI-scheduler/pkg/podgroupcontroller/controllers/patcher"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/conf"
	"github.com/kai-scheduler/api/scheduling/v2alpha2"
	commonpodgroup "github.com/kai-scheduler/api/utilities/podgroup"
)

func (r *PodGroupReconciler) handlePodGroupStatus(ctx context.Context, podGroup *v2alpha2.PodGroup) (
	ctrl.Result, error) {

	logger := log.FromContext(ctx)
	relatedPods, err := cluster_relations.GetAllPodsOfPodGroup(ctx, podGroup, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get pods from podGroup <%s/%s>. Error: %w",
			podGroup.Namespace, podGroup.Name, err)
	}

	podGroupMetadata, err := r.calculatePodGroupMetadata(ctx, podGroup, relatedPods)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = r.updateStatusIfNecessary(ctx, podGroup, podGroupMetadata)
	if err != nil {
		logger.Error(err, fmt.Sprintf("Failed to update podgroup %s/%s with metadata",
			podGroup.Namespace, podGroup.Name))
	}
	return ctrl.Result{}, err
}

func (r *PodGroupReconciler) updateStatusIfNecessary(
	ctx context.Context, podGroup *v2alpha2.PodGroup, podGroupMetadata *metadata.PodGroupMetadata,
) error {
	logger := log.FromContext(ctx)

	if !patcher.ShouldUpdatePodGroupStatus(podGroup, podGroupMetadata) {
		return nil
	}

	logger.Info(fmt.Sprintf("Updated status for podgroup %s/%s with metadata %v",
		podGroup.Namespace, podGroup.Name, podGroupMetadata))
	err := patcher.UpdatePodGroupStatus(ctx, podGroup, podGroupMetadata, r.Client)
	return client.IgnoreNotFound(err)
}

func (r *PodGroupReconciler) calculatePodGroupMetadata(
	ctx context.Context, podGroup *v2alpha2.PodGroup, relatedPods v1.PodList,
) (*metadata.PodGroupMetadata, error) {
	var err error
	logger := log.FromContext(ctx)
	podGroupMetadata := metadata.NewPodGroupMetadata()

	podGroupMetadata.Preemptibility, err = commonpodgroup.GetPreemptibility(ctx, podGroup, r.Client)
	if err != nil {
		logger.Error(err, fmt.Sprintf("Failed to calculate preemtability for pod-group %s/%s",
			podGroup.Namespace, podGroup.Name))
		return nil, err
	}

	corePods := map[string]bool{}
	if podGroup.Status.SchedulingState != nil {
		for _, name := range podGroup.Status.SchedulingState.CorePods {
			corePods[name] = true
		}
	}

	draConfig, err := r.draConfigForPodGroup(podGroup)
	if err != nil {
		return nil, err
	}
	for _, relatedPod := range relatedPods.Items {
		if err := addPodMetadata(
			ctx, podGroupMetadata, relatedPod, corePods[relatedPod.Name], r.Client, draConfig,
		); err != nil {
			return nil, err
		}
	}
	logger.V(3).Info(fmt.Sprintf("Pod-group calculated metadata %v", podGroupMetadata))
	return podGroupMetadata, nil
}

// draConfigForPodGroup returns the DRA configuration for pods of the pod group. A scheduler places the pod
// groups with its node pool label on the nodes with the same label.
func (r *PodGroupReconciler) draConfigForPodGroup(podGroup *v2alpha2.PodGroup) (metadata.DRAConfig, error) {
	nodePool := conf.SchedulingNodePoolParams{
		NodePoolLabelKey:   r.config.NodePoolLabelKey,
		NodePoolLabelValue: podGroup.Labels[r.config.NodePoolLabelKey],
	}
	nodeSelector, err := nodePool.GetLabelSelector()
	if err != nil {
		return metadata.DRAConfig{}, fmt.Errorf("failed to select the nodes of podGroup <%s/%s>: %w",
			podGroup.Namespace, podGroup.Name, err)
	}
	return metadata.DRAConfig{
		APIVersion:       r.DRAAPIVersion,
		NodeSelector:     nodeSelector,
		GPUSharesEnabled: r.config.DRAGPUSharesEnabled,
	}, nil
}

func addPodMetadata(
	ctx context.Context, podGroupMetadata *metadata.PodGroupMetadata, pod v1.Pod, isCore bool,
	kubeclient client.Client, draConfig metadata.DRAConfig,
) error {
	logger := log.FromContext(ctx)

	podMetadata, err := metadata.GetPodMetadata(ctx, &pod, kubeclient, draConfig)
	if err != nil {
		logger.Error(err, fmt.Sprintf("Failed to calculate metadata for pod %s/%s", pod.Namespace, pod.Name))
		return err
	}
	logger.V(3).Info(fmt.Sprintf("For pod %s/%s calculated metadata %v",
		pod.Namespace, pod.Name, podMetadata))

	podGroupMetadata.AddPodMetadata(podMetadata, isCore)
	return nil
}
