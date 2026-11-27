// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test/k8sutils"
	"github.com/SlinkyProject/slurm-operator/test/slurm"
)

// waitForDaemonSetReplicas waits for a DaemonSet-mode NodeSet and all of its
// pods to converge. Pass a negative expected value to accept the controller's
// non-zero desired count, which is useful during initial installation.
func waitForDaemonSetReplicas(
	crClient crclient.Client,
	ctx context.Context,
	t *testing.T,
	nodesetKey crclient.ObjectKey,
	expected int32,
) (*slinkyv1beta1.NodeSet, []corev1.Pod) {
	t.Helper()

	var (
		nodeset slinkyv1beta1.NodeSet
		pods    []corev1.Pod
	)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		current := &slinkyv1beta1.NodeSet{}
		if !assert.NoError(
			collect,
			crClient.Get(ctx, nodesetKey, current),
			"failed to get NodeSet",
		) {
			return
		}

		currentPods, err := k8sutils.NodeSetPods(ctx, crClient, current)
		if !assert.NoError(collect, err, "failed to list NodeSet pods") {
			return
		}

		nodeset = *current
		pods = currentPods

		desired := expected
		if desired < 0 {
			desired = current.Status.Desired
			assert.NotZero(collect, desired, "desired replica count is not populated")
		}

		assert.Equal(collect, current.Generation, current.Status.ObservedGeneration)
		assert.Equal(collect, desired, current.Status.Desired)
		assert.Equal(collect, desired, current.Status.Replicas)
		assert.Equal(collect, desired, current.Status.UpdatedReplicas)
		assert.Equal(collect, desired, current.Status.ReadyReplicas)
		assert.Equal(collect, desired, current.Status.AvailableReplicas)
		assert.Len(collect, currentPods, int(desired))

		for i := range currentPods {
			assert.True(collect, k8sutils.PodReady(&currentPods[i]), "pod %s is not ready", currentPods[i].Name)
		}
	}, 2*time.Minute, 2*time.Second,
		"DaemonSet-mode NodeSet %s/%s did not converge",
		nodesetKey.Namespace,
		nodesetKey.Name,
	)

	return &nodeset, pods
}

func testSlurmDaemonSet(namespace string) types.Feature {
	nodesetKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-worker-slinky"}
	var (
		initialDesired       int32
		originalNodeSelector map[string]string
		selectedNode         string
		workerHostname       string
		workerPod            string
	)

	return features.New("Assess DaemonSet scaling of the Slurm NodeSet").
		Assess("DaemonSet creates one ready Slurm worker per eligible Kubernetes node", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			nodeset, pods := waitForDaemonSetReplicas(crClient, ctx, t, nodesetKey, -1)
			require.Equal(t, slinkyv1beta1.ScalingModeDaemonset, nodeset.Spec.ScaleStrategy.Mode)
			require.Greater(t, nodeset.Status.Desired, int32(1), "DaemonSet scaling e2e test requires at least two eligible Kubernetes nodes")
			if nodeset.Spec.Replicas != nil {
				require.NotEqual(t, *nodeset.Spec.Replicas, nodeset.Status.Desired, "DaemonSet desired count must be node-driven, not spec.replicas")
			}

			initialDesired = nodeset.Status.Desired
			originalNodeSelector = make(map[string]string, len(nodeset.Spec.Template.PodSpecWrapper.NodeSelector))
			for key, value := range nodeset.Spec.Template.PodSpecWrapper.NodeSelector {
				originalNodeSelector[key] = value
			}

			seenNodes := make(map[string]struct{}, len(pods))
			for i := range pods {
				pod := &pods[i]
				require.NotEmpty(t, pod.Spec.NodeName, "DaemonSet pod %s was not assigned to a Kubernetes node", pod.Name)
				require.NotEmpty(t, pod.Spec.Hostname, "DaemonSet pod %s has no Slurm hostname", pod.Name)
				require.NotContains(t, seenNodes, pod.Spec.NodeName, "multiple DaemonSet pods were assigned to Kubernetes node %s", pod.Spec.NodeName)
				seenNodes[pod.Spec.NodeName] = struct{}{}
				require.Equal(t, string(slinkyv1beta1.ScalingModeDaemonset), pod.Labels[slinkyv1beta1.LabelNodeSetScalingMode])
				require.Empty(t, pod.Labels[slinkyv1beta1.LabelNodeSetPodIndex], "DaemonSet pod must not have a StatefulSet ordinal")
				require.Equal(t, pod.Spec.Hostname, pod.Labels[slinkyv1beta1.LabelNodeSetPodHostname])
			}

			selectedNode = pods[0].Spec.NodeName
			workerHostname = pods[0].Spec.Hostname
			workerPod = pods[0].Name
			return ctx
		}).
		Assess("DaemonSet worker participates in the Slurm cluster", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)
			workerClient := slurmClient.InPod(workerPod)

			waitForControllerPing(ctx, t, workerClient, 80*time.Second)
			waitForSlurmNodeIdle(ctx, t, workerClient, workerHostname, 80*time.Second)
			checkHostnameResolution(ctx, t, slurmClient, workerHostname)
			return ctx
		}).
		Assess("DaemonSet scales down when the NodeSet selects one Kubernetes node", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			selectedKubeNode := &corev1.Node{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Name: selectedNode}, selectedKubeNode), "failed to get selected Kubernetes node")
			hostnameLabel := selectedKubeNode.Labels[corev1.LabelHostname]
			require.NotEmpty(t, hostnameLabel, "selected Kubernetes node %s has no %s label", selectedNode, corev1.LabelHostname)

			nodeSelector := make(map[string]string, len(originalNodeSelector)+1)
			for key, value := range originalNodeSelector {
				nodeSelector[key] = value
			}
			nodeSelector[corev1.LabelHostname] = hostnameLabel
			k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
				nodeset.Spec.Template.PodSpecWrapper.NodeSelector = nodeSelector
			})

			_, pods := waitForDaemonSetReplicas(crClient, ctx, t, nodesetKey, 1)
			require.Equal(t, selectedNode, pods[0].Spec.NodeName)
			return ctx
		}).
		Assess("DaemonSet scales up when the original node selector is restored", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
				nodeset.Spec.Template.PodSpecWrapper.NodeSelector = originalNodeSelector
			})

			_, pods := waitForDaemonSetReplicas(crClient, ctx, t, nodesetKey, initialDesired)
			seenNodes := make(map[string]struct{}, len(pods))
			for i := range pods {
				require.NotContains(t, seenNodes, pods[i].Spec.NodeName, "multiple DaemonSet pods were assigned to Kubernetes node %s", pods[i].Spec.NodeName)
				seenNodes[pods[i].Spec.NodeName] = struct{}{}
			}
			return ctx
		}).Feature()
}

func testSlurmNodeSetDaemonCordon(namespace string) types.Feature {
	return features.New("Assess DaemonSet NodeSet recreation on a cordoned node").
		Assess("NodeSet pod is recreated on a cordoned Kubernetes node", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			nodesetKey := crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm-worker-slinky",
			}
			nodeset := &slinkyv1beta1.NodeSet{}
			require.NoError(t, crClient.Get(ctx, nodesetKey, nodeset), "failed to get NodeSet")

			workerPod := &corev1.Pod{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm-worker-slinky-0",
			}, workerPod), "failed to get StatefulSet NodeSet pod")
			require.NotEmpty(t, workerPod.Spec.NodeName, "NodeSet pod %s/%s has empty spec.nodeName", workerPod.Namespace, workerPod.Name)

			targetNodeName := workerPod.Spec.NodeName
			targetNode := &corev1.Node{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Name: targetNodeName}, targetNode), "failed to get Node %s", targetNodeName)
			targetHostname := targetNode.Labels[corev1.LabelHostname]
			if targetHostname == "" {
				targetHostname = targetNodeName
			}

			originalScalingMode := nodeset.Spec.ScaleStrategy.Mode
			originalReplicas := int32(1)
			if nodeset.Spec.Replicas != nil {
				originalReplicas = *nodeset.Spec.Replicas
			}
			originalSelector := maps.Clone(nodeset.Spec.Template.PodSpecWrapper.NodeSelector)

			t.Cleanup(func() {
				cleanupCtx := context.Background()
				k8sutils.SetNodeUnschedulable(cleanupCtx, t, crClient, targetNodeName, false)
				restoreNodeSetStatefulSet(cleanupCtx, t, crClient, nodesetKey, originalScalingMode, originalReplicas, originalSelector)
			})

			pinNodeSetToDaemonNode(ctx, t, crClient, nodesetKey, targetHostname)
			daemonPod := waitForNodeSetPodOnNode(ctx, t, crClient, namespace, nodesetKey.Name, targetNodeName, "", slinkyv1beta1.ScalingModeDaemonset)
			require.True(
				t,
				k8sutils.HasUnschedulableToleration(daemonPod),
				"DaemonSet NodeSet pod %s/%s missing %s=NoSchedule toleration; got tolerations=%v",
				daemonPod.Namespace,
				daemonPod.Name,
				corev1.TaintNodeUnschedulable,
				daemonPod.Spec.Tolerations,
			)

			k8sutils.SetNodeUnschedulable(ctx, t, crClient, targetNodeName, true)
			require.NoError(t, crClient.Delete(ctx, daemonPod), "failed to delete DaemonSet NodeSet pod %s/%s", daemonPod.Namespace, daemonPod.Name)

			replacement := waitForNodeSetPodOnNode(ctx, t, crClient, namespace, nodesetKey.Name, targetNodeName, daemonPod.UID, slinkyv1beta1.ScalingModeDaemonset)
			require.True(
				t,
				k8sutils.HasUnschedulableToleration(replacement),
				"replacement DaemonSet NodeSet pod %s/%s missing %s=NoSchedule toleration; got tolerations=%v",
				replacement.Namespace,
				replacement.Name,
				corev1.TaintNodeUnschedulable,
				replacement.Spec.Tolerations,
			)

			k8sutils.SetNodeUnschedulable(ctx, t, crClient, targetNodeName, false)
			restoreNodeSetStatefulSet(ctx, t, crClient, nodesetKey, originalScalingMode, originalReplicas, originalSelector)
			// Replica counts can still describe the DaemonSet pod. Wait for the
			// named StatefulSet pod before the next feature uses it.
			err = wait.For(
				conditions.New(config.Client().Resources()).ResourceMatch(workerPod, func(object k8s.Object) bool {
					pod := object.(*corev1.Pod)
					return pod.DeletionTimestamp.IsZero() && k8sutils.PodReady(pod)
				}),
				wait.WithContext(ctx),
				wait.WithTimeout(2*time.Minute),
				wait.WithInterval(5*time.Second),
				wait.WithImmediate(),
			)
			require.NoError(t, err, "timed out waiting for restored StatefulSet NodeSet pod %s/%s to be ready", workerPod.Namespace, workerPod.Name)

			return ctx
		}).Feature()
}

func pinNodeSetToDaemonNode(ctx context.Context, t *testing.T, crClient crclient.Client, nodesetKey crclient.ObjectKey, nodeName string) {
	t.Helper()

	k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
		nodeset.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
		selector := maps.Clone(nodeset.Spec.Template.PodSpecWrapper.NodeSelector)
		if selector == nil {
			selector = map[string]string{}
		}
		selector["kubernetes.io/hostname"] = nodeName
		nodeset.Spec.Template.PodSpecWrapper.NodeSelector = selector
	})
}

func restoreNodeSetStatefulSet(ctx context.Context, t *testing.T, crClient crclient.Client, nodesetKey crclient.ObjectKey, scalingMode slinkyv1beta1.ScalingModeType, replicas int32, nodeSelector map[string]string) {
	t.Helper()

	k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
		nodeset.Spec.ScaleStrategy.Mode = scalingMode
		nodeset.Spec.Replicas = &replicas
		nodeset.Spec.Template.PodSpecWrapper.NodeSelector = maps.Clone(nodeSelector)
	})
}

func waitForNodeSetPodOnNode(
	ctx context.Context,
	t *testing.T,
	crClient crclient.Client,
	namespace string,
	nodesetName string,
	nodeName string,
	excludeUID k8stypes.UID,
	scalingMode slinkyv1beta1.ScalingModeType,
) *corev1.Pod {
	t.Helper()

	var found *corev1.Pod
	require.Eventually(t, func() bool {
		pods := &corev1.PodList{}
		err := crClient.List(ctx, pods,
			crclient.InNamespace(namespace),
			crclient.MatchingLabels{
				"app.kubernetes.io/name":     "slurmd",
				"app.kubernetes.io/instance": nodesetName,
			},
		)
		if err != nil {
			t.Logf("failed to list NodeSet pods for %s/%s: %v", namespace, nodesetName, err)
			return false
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.DeletionTimestamp != nil {
				continue
			}
			if excludeUID != "" && pod.UID == excludeUID {
				continue
			}
			if slinkyv1beta1.ScalingModeType(pod.Labels[slinkyv1beta1.LabelNodeSetScalingMode]) != scalingMode {
				continue
			}
			if pod.Spec.NodeName != nodeName {
				continue
			}
			if !k8sutils.PodReady(pod) {
				continue
			}
			found = pod.DeepCopy()
			return true
		}
		return false
	}, 4*time.Minute, 2*time.Second,
		"timed out waiting for ready %s NodeSet pod of %s/%s on node %s (excluding uid %s)",
		scalingMode, namespace, nodesetName, nodeName, excludeUID,
	)
	return found
}
