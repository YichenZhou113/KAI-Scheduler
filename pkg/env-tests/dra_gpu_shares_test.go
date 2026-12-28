// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package env_tests

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/xyproto/randomstring"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregate "k8s.io/component-base/featuregate/testing"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kai-scheduler/KAI-scheduler/pkg/env-tests/dynamicresource"
	"github.com/kai-scheduler/KAI-scheduler/pkg/env-tests/scheduler"
	"github.com/kai-scheduler/KAI-scheduler/pkg/env-tests/utils"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/actions"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/conf"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/conf_util"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/plugins"
	kaiv1alpha2 "github.com/kai-scheduler/api/scheduling/v1alpha2"
	schedulingv2 "github.com/kai-scheduler/api/scheduling/v2"
	schedulingv2alpha2 "github.com/kai-scheduler/api/scheduling/v2alpha2"
)

// Claims can take part of a GPU's memory (consumable capacity, KEP-5075). These tests check that
// queues are charged for that part, and that shares are placed, limited and reclaimed accordingly.
var _ = Describe("DRA claims for a share of a GPU", func() {
	const (
		interval        = 10 * time.Millisecond
		scheduleTimeout = 3 * time.Second
		deviceClassName = "gpu.nvidia.com"
		driverName      = "gpu.nvidia.com"
		wholeGPU        = ""
	)

	var (
		namespace *corev1.Namespace
		cleanup   []client.Object
		stopCh    chan struct{}
	)

	BeforeEach(func(ctx context.Context) {
		featuregate.SetFeatureGateDuringTest(GinkgoTB(), utilfeature.DefaultFeatureGate, features.DRAConsumableCapacity, true)

		namespace = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-" + randomstring.HumanFriendlyEnglishString(10)}}
		Expect(ctrlClient.Create(ctx, namespace)).To(Succeed())
		deviceClass := dynamicresource.CreateDeviceClass(deviceClassName)
		Expect(ctrlClient.Create(ctx, deviceClass)).To(Succeed())
		cleanup = []client.Object{deviceClass}
		stopCh = make(chan struct{})
	})

	AfterEach(func(ctx context.Context) {
		close(stopCh)
		Expect(utils.DeleteAllInNamespace(ctx, ctrlClient, namespace.Name,
			&corev1.Pod{}, &schedulingv2alpha2.PodGroup{}, &resourceapi.ResourceClaim{}, &kaiv1alpha2.BindRequest{},
		)).To(Succeed())
		Expect(utils.WaitForNoObjectsInNamespace(ctx, ctrlClient, namespace.Name, scheduleTimeout, interval,
			&corev1.PodList{}, &schedulingv2alpha2.PodGroupList{}, &resourceapi.ResourceClaimList{}, &kaiv1alpha2.BindRequestList{},
		)).To(Succeed())
		for _, object := range cleanup {
			Expect(ctrlClient.Delete(ctx, object)).To(Succeed())
			Expect(utils.WaitForObjectDeletion(ctx, ctrlClient, object, scheduleTimeout, interval)).To(Succeed())
		}
	})

	createQueue := func(ctx context.Context, name string, gpuQuota, gpuLimit float64) *schedulingv2.Queue {
		var parent string
		for _, queueName := range []string{name + "-department", name} {
			q := utils.CreateQueueObject(queueName, parent)
			q.Spec.Resources.GPU.Quota = gpuQuota
			q.Spec.Resources.GPU.Limit = gpuLimit
			q.Spec.Resources.GPU.OverQuotaWeight = 1
			Expect(ctrlClient.Create(ctx, q)).To(Succeed())
			cleanup = append([]client.Object{q}, cleanup...)
			parent = queueName
		}
		queue := &schedulingv2.Queue{}
		Expect(ctrlClient.Get(ctx, types.NamespacedName{Name: name}, queue)).To(Succeed())
		return queue
	}

	poolName := func(node string) string { return "gpu-device-name-" + node }
	deviceName := func(node string, i int) string { return fmt.Sprintf("%s-%d", poolName(node), i) }

	createNode := func(ctx context.Context, name string, gpus int, gpuMemory string) {
		nodeConfig := utils.DefaultNodeConfig(name)
		nodeConfig.GPUs = 0
		node := utils.CreateNodeObject(ctx, ctrlClient, nodeConfig)
		Expect(ctrlClient.Create(ctx, node)).To(Succeed())
		slice := dynamicresource.CreateNodeResourceSlice(name+"-slice", driverName, name, gpus)
		for i := range slice.Spec.Devices {
			slice.Spec.Devices[i].AllowMultipleAllocations = ptr.To(true)
			slice.Spec.Devices[i].Capacity = map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
				"memory": {Value: resource.MustParse(gpuMemory)},
			}
		}
		Expect(ctrlClient.Create(ctx, slice)).To(Succeed())
		cleanup = append(cleanup, slice, node)
	}

	startScheduler := func(schedulerConf *conf.SchedulerConfiguration) {
		Expect(scheduler.RunScheduler(cfg, schedulerConf, stopCh)).To(Succeed())
	}

	gpuSpreadConf := func() *conf.SchedulerConfiguration {
		// Actions and plugins are registered before the configuration is resolved.
		actions.InitDefaultActions()
		plugins.InitDefaultPlugins()
		schedulerConf, err := conf_util.GetDefaultSchedulerConf()
		Expect(err).NotTo(HaveOccurred())
		for _, tier := range schedulerConf.Tiers {
			for _, plugin := range tier.Plugins {
				if plugin.Name == "nodeplacement" {
					plugin.Arguments["gpu"] = "spread"
				}
			}
		}
		return schedulerConf
	}

	// submit creates a job with one pod per entry of memory, each with its own claim for that much of
	// one GPU's memory, or for a whole GPU. Pods are named <name>-0, <name>-1, ...
	submit := func(ctx context.Context, q *schedulingv2.Queue, name string, memory ...string) []*corev1.Pod {
		var pods []*corev1.Pod
		for i, amount := range memory {
			podName := fmt.Sprintf("%s-%d", name, i)
			claim := dynamicresource.CreateResourceClaim(podName, namespace.Name, q.Name,
				dynamicresource.DeviceRequest{Name: "gpu", Class: deviceClassName, Count: 1})
			if amount != wholeGPU {
				claim.Spec.Devices.Requests[0].Exactly.Capacity = &resourceapi.CapacityRequirements{
					Requests: map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse(amount)},
				}
			}
			Expect(ctrlClient.Create(ctx, claim)).To(Succeed())
			pod := utils.CreatePodObject(namespace.Name, podName, corev1.ResourceRequirements{})
			dynamicresource.UseClaim(pod, claim)
			// An evicted pod keeps its GPU until the kubelet has stopped it.
			pod.Spec.TerminationGracePeriodSeconds = ptr.To(int64(30))
			Expect(ctrlClient.Create(ctx, pod)).To(Succeed())
			pods = append(pods, pod)
		}
		Expect(utils.GroupPods(ctx, ctrlClient, utils.PodGroupConfig{
			QueueName: q.Name, PodgroupName: name, MinMember: int32(len(pods)),
		}, pods)).To(Succeed())
		return pods
	}

	// run makes a pod running on the first GPU of the node, with its claim allocated, as the binder
	// and the kubelet would.
	run := func(ctx context.Context, pod *corev1.Pod, node string) {
		claim := &resourceapi.ResourceClaim{}
		Expect(ctrlClient.Get(ctx, client.ObjectKeyFromObject(pod), claim)).To(Succeed())
		claim.Status.Allocation = &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
			Results: []resourceapi.DeviceRequestAllocationResult{{
				Request: "gpu", Driver: driverName, Pool: poolName(node), Device: deviceName(node, 0),
				ShareID:          ptr.To(uuid.NewUUID()),
				ConsumedCapacity: claim.Spec.Devices.Requests[0].Exactly.Capacity.Requests,
			}},
		}}
		claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: pod.Name, UID: pod.UID}}
		Expect(ctrlClient.Status().Update(ctx, claim)).To(Succeed())

		Expect(ctrlClient.SubResource("binding").Create(ctx, pod, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: node}})).To(Succeed())
		Expect(ctrlClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		Expect(ctrlClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// deviceOf returns the device in the pod's bind request, or "" if it has none.
	deviceOf := func(ctx context.Context, podName string) string {
		var bindRequests kaiv1alpha2.BindRequestList
		Expect(ctrlClient.List(ctx, &bindRequests, client.InNamespace(namespace.Name))).To(Succeed())
		for _, bindRequest := range bindRequests.Items {
			if bindRequest.Spec.PodName != podName {
				continue
			}
			for _, claimAllocation := range bindRequest.Spec.ResourceClaimAllocations {
				if claimAllocation.Allocation != nil && len(claimAllocation.Allocation.Devices.Results) == 1 {
					return claimAllocation.Allocation.Devices.Results[0].Device
				}
			}
		}
		return ""
	}
	expectBound := func(ctx context.Context, podName string) string {
		GinkgoHelper()
		Eventually(func() string { return deviceOf(ctx, podName) }).WithTimeout(scheduleTimeout).WithPolling(interval).
			ShouldNot(BeEmpty(), "pod %s", podName)
		return deviceOf(ctx, podName)
	}
	expectNotBound := func(ctx context.Context, podName string) {
		GinkgoHelper()
		Consistently(func() string { return deviceOf(ctx, podName) }).WithTimeout(scheduleTimeout).WithPolling(interval).
			Should(BeEmpty(), "pod %s", podName)
	}

	It("charges the queue for the shares, not for whole GPUs", func(ctx context.Context) {
		queue := createQueue(ctx, "shares", 0, 1)
		createNode(ctx, "share-node", 2, "40Gi")
		startScheduler(nil)

		// One GPU of quota holds four quarters, one job at a time.
		for i := range 4 {
			name := fmt.Sprintf("quarter-%d", i)
			submit(ctx, queue, name, "10Gi")
			expectBound(ctx, name+"-0")
		}
		// The node has room, the queue does not.
		submit(ctx, queue, "over", "10Gi")
		expectNotBound(ctx, "over-0")
		other := createQueue(ctx, "other", 0, 1)
		submit(ctx, other, "control", "10Gi")
		expectBound(ctx, "control-0")
	})

	It("charges a gang for the sum of its shares", func(ctx context.Context) {
		queue := createQueue(ctx, "shares", 0, 1)
		createNode(ctx, "share-node", 2, "40Gi")
		startScheduler(nil)

		submit(ctx, queue, "over", "20Gi", "20Gi", "10Gi")
		expectNotBound(ctx, "over-0")
		submit(ctx, queue, "fits", "20Gi", "10Gi", "10Gi")
		for i := range 3 {
			expectBound(ctx, fmt.Sprintf("fits-%d", i))
		}
	})

	It("keeps a share within the limit when GPU sizes differ", func(ctx context.Context) {
		// 10Gi is half of a GPU on the first node and a quarter on the second. The nodes score the same
		// with spread placement, and the first one sorts first.
		queue := createQueue(ctx, "shares", 0, 0.25)
		createNode(ctx, "share-node-0", 1, "20Gi")
		createNode(ctx, "share-node-1", 1, "40Gi")
		startScheduler(gpuSpreadConf())

		submit(ctx, queue, "quarter", "10Gi")
		Expect(expectBound(ctx, "quarter-0")).To(Equal(deviceName("share-node-1", 0)))
	})

	It("does not give a GPU with a share on it to a whole GPU claim", func(ctx context.Context) {
		queue := createQueue(ctx, "shares", 0, -1)
		createNode(ctx, "share-node", 2, "40Gi")
		startScheduler(nil)

		submit(ctx, queue, "share", "10Gi")
		shared := expectBound(ctx, "share-0")
		submit(ctx, queue, "whole", wholeGPU)
		Expect(expectBound(ctx, "whole-0")).NotTo(Equal(shared))
		submit(ctx, queue, "second-whole", wholeGPU)
		expectNotBound(ctx, "second-whole-0")
		// The rest of the shared GPU stays available to shares.
		submit(ctx, queue, "rest", "30Gi")
		Expect(expectBound(ctx, "rest-0")).To(Equal(shared))
	})

	// The device of a share is only known after the session, so within it only the DRA allocator can tell
	// that the GPU is no longer free for a claim that needs a whole one.
	for _, order := range [][]string{{"10Gi", wholeGPU}, {wholeGPU, "10Gi"}} {
		It(fmt.Sprintf("places only the first of two jobs on one GPU in a session, memory %q", order), func(ctx context.Context) {
			queue := createQueue(ctx, "shares", 0, -1)
			createNode(ctx, "share-node", 1, "40Gi")
			submit(ctx, queue, "first", order[0])
			time.Sleep(time.Second) // jobs are ordered by creation time, which has a precision of 1s
			submit(ctx, queue, "second", order[1])
			startScheduler(nil)

			expectBound(ctx, "first-0")
			expectNotBound(ctx, "second-0")
		})
	}

	It("places a share and a whole GPU of a gang on different GPUs", func(ctx context.Context) {
		queue := createQueue(ctx, "shares", 0, -1)
		createNode(ctx, "one-gpu", 1, "40Gi")
		startScheduler(nil)
		submit(ctx, queue, "gang", "10Gi", wholeGPU)
		expectNotBound(ctx, "gang-0")
		expectNotBound(ctx, "gang-1")

		createNode(ctx, "two-gpus", 2, "40Gi")
		Expect(expectBound(ctx, "gang-0")).NotTo(Equal(expectBound(ctx, "gang-1")))
	})

	It("reclaims only the shares that a queue below its fair share needs", func(ctx context.Context) {
		first, second := createQueue(ctx, "first", 0, -1), createQueue(ctx, "second", 0, -1)
		starved := createQueue(ctx, "starved", 0.25, -1)
		createNode(ctx, "share-node", 1, "40Gi")
		var running []*corev1.Pod
		for i := range 2 {
			running = append(running, submit(ctx, first, fmt.Sprintf("first-%d", i), "10Gi")...)
			running = append(running, submit(ctx, second, fmt.Sprintf("second-%d", i), "10Gi")...)
		}
		for _, pod := range running {
			run(ctx, pod, "share-node")
		}
		startScheduler(nil)

		terminating := func() []string {
			var names []string
			for _, pod := range running {
				current := &corev1.Pod{}
				err := ctrlClient.Get(ctx, client.ObjectKeyFromObject(pod), current)
				if client.IgnoreNotFound(err) == nil && (err != nil || current.DeletionTimestamp != nil) {
					names = append(names, pod.Name)
				}
			}
			return names
		}
		// The GPU is full, so nothing is evicted until the starved queue asks for its share.
		Consistently(terminating).WithTimeout(time.Second).WithPolling(interval).Should(BeEmpty())
		submit(ctx, starved, "starved", "10Gi")
		Eventually(terminating).WithTimeout(scheduleTimeout).WithPolling(interval).Should(HaveLen(1))
		Consistently(terminating).WithTimeout(time.Second).WithPolling(interval).Should(HaveLen(1))

		// Once the evicted pod is gone and its claim is deleted, the starved pod takes its place.
		evicted := types.NamespacedName{Namespace: namespace.Name, Name: terminating()[0]}
		claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: evicted.Namespace, Name: evicted.Name}}
		Expect(ctrlClient.Delete(ctx, claim)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: evicted.Namespace, Name: evicted.Name}}
		Expect(ctrlClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		Expect(expectBound(ctx, "starved-0")).To(Equal(deviceName("share-node", 0)))
		Expect(terminating()).To(HaveLen(1))
	})
})
