// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slurmapi "github.com/SlinkyProject/slurm-client/api/v0044"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test"
	"github.com/SlinkyProject/slurm-operator/test/k8sutils"
	"github.com/SlinkyProject/slurm-operator/test/slurm"
)

const nodeSetReadyTimeout = 5 * time.Minute

func checkNodeSetReplicas(crClient crclient.Client, ctx context.Context, t *testing.T, config *envconf.Config, nodesetKey crclient.ObjectKey) {
	t.Helper()

	nodeset := &slinkyv1beta1.NodeSet{}
	started := time.Now()

	for {
		err := crClient.Get(ctx, nodesetKey, nodeset)
		require.NoError(t, err, "failed to Get() NodeSet using controller-runtime client")

		// Until the controller observes the latest spec, the status still
		// counts pods from the previous template as available.
		replicas := *nodeset.Spec.Replicas
		if nodeset.Status.ObservedGeneration == nodeset.Generation &&
			nodeset.Status.Replicas == replicas &&
			nodeset.Status.UpdatedReplicas == replicas &&
			nodeset.Status.AvailableReplicas == replicas {
			return
		}

		if time.Since(started) > nodeSetReadyTimeout {
			t.Fatalf(
				"timed out after %s waiting for NodeSet %s/%s replicas to become available: generation=%d spec.replicas=%d; observed status=%s",
				time.Since(started).Round(time.Millisecond),
				nodeset.Namespace,
				nodeset.Name,
				nodeset.Generation,
				replicas,
				test.StatusJSON(nodeset.Status),
			)
		}

		time.Sleep(time.Second)
	}
}

func testSlurmNodeSet(namespace string, busyScaleDown bool) types.Feature {
	feature := features.New("Assess the functionality of the Slurm NodeSet").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			return ctx
		}).
		Assess("Nodeset can contact controller", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForControllerPing(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod("slurm-worker-slinky-0"), 4*time.Minute)

			return ctx
		}).
		Assess("NodeSet is idle", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForSlurmNodeIdle(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod("slurm-worker-slinky-0"), "slinky-0", 80*time.Second)

			return ctx
		}).
		Assess("slurmd spool survives a container restart", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "Failed to get new controller-runtime client")

			podName := "slurm-worker-slinky-0"
			workerClient := slurm.NewClient(config.Client().RESTConfig(), namespace).InPod(podName)
			marker := "/var/spool/slurmd/e2e-restart-marker"
			restartCount := func() int32 {
				pod := &corev1.Pod{}
				require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: podName}, pod))
				for _, cs := range pod.Status.ContainerStatuses {
					if cs.Name == "slurmd" {
						return cs.RestartCount
					}
				}
				return 0
			}

			_, err = workerClient.Exec(ctx, "touch", marker)
			require.NoError(t, err, "failed to write spool marker")
			before := restartCount()

			// Stopping PID 1 restarts the container but keeps the Pod and its emptyDir volumes.
			_, _ = workerClient.Exec(ctx, "kill", "1") //nolint:errcheck
			require.Eventually(t, func() bool { return restartCount() > before }, 2*time.Minute, 5*time.Second, "slurmd container did not restart")

			eventuallyWithin(ctx, t, 2*time.Minute, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				_, err := workerClient.Exec(ctx, "test", "-f", marker)
				assert.NoError(collect, err)
			}, "spool marker %s did not survive the slurmd restart", marker)
			eventuallyWithin(ctx, t, 2*time.Minute, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				node, err := workerClient.Node(ctx, "slinky-0")
				if assert.NoError(collect, err) {
					assert.True(collect, node.IsIdle(), "Slurm node slinky-0 has state %v", node.State)
				}
			}, "Slurm node slinky-0 did not return to idle after the slurmd restart")

			_, _ = workerClient.Exec(ctx, "rm", "-f", marker) //nolint:errcheck

			return ctx
		}).
		Assess("NodeSet scale-up functions", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {

			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "Failed to get new controller-runtime client")

			nodesetKey := crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm-worker-slinky",
			}
			k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
				nodeset.Spec.Replicas = ptr.To[int32](2)
			})

			checkNodeSetReplicas(crClient, ctx, t, config, nodesetKey)

			return ctx
		}).
		Assess("NodeSets can resolve each other's hostnames", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkHostnameResolution(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod("slurm-worker-slinky-0"), "slinky-1")

			return ctx
		}).
		Assess("multi-node batch job runs on every NodeSet pod", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkMultiNodeBatchJob(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), []string{"slinky-0", "slinky-1"})

			return ctx
		})

	if busyScaleDown {
		return feature.Assess("NodeSet scale-down drains the busy node and keeps its pod until the job ends", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkScaleDownDrainsBusyNode(ctx, t, config, namespace)

			return ctx
		}).Feature()
	}

	return feature.
		Assess("NodeSet scale-down functions", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {

			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "Failed to get new controller-runtime client")

			nodesetKey := crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm-worker-slinky",
			}
			k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
				nodeset.Spec.Replicas = ptr.To[int32](1)
			})

			checkNodeSetReplicas(crClient, ctx, t, config, nodesetKey)

			return ctx
		}).Feature()
}

// checkScaleDownDrainsBusyNode scales a two-replica NodeSet to one while both
// Slurm nodes run jobs, and verifies that the condemned pod survives until its
// node drains. The NodeSet must not have recreated slinky-1 recently, because
// the replacement registers while the preStop hook's DOWN state still holds.
func checkScaleDownDrainsBusyNode(ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	crClient, err := GetControllerRuntimeClient(config)
	require.NoError(t, err, "failed to get controller-runtime client")

	const (
		keptNode     = "slinky-0"
		drainedNode  = "slinky-1"
		keptJobName  = "slurm-e2e-scale-down-kept"
		drainJobName = "slurm-e2e-scale-down-drained"
	)
	nodesetKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-worker-slinky"}
	keptPodKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-worker-slinky-0"}
	drainedPodKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-worker-slinky-1"}

	nodeset := &slinkyv1beta1.NodeSet{}
	require.NoError(t, crClient.Get(ctx, nodesetKey, nodeset), "failed to get NodeSet")
	require.Equal(t, int32(2), ptr.Deref(nodeset.Spec.Replicas, 1), "busy scale-down check needs a two-replica NodeSet")

	slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)
	cancelJobsOnCleanup(t, slurmClient, keptJobName)
	cancelJobsOnCleanup(t, slurmClient, drainJobName)

	// Scale-in condemns the pod whose running jobs end first, so the job
	// that must survive gets the longer time limit.
	keptJobID, err := slurmClient.Submit(ctx, slurm.BatchJob{
		Allocation: slurm.Allocation{
			Name:      keptJobName,
			NodeList:  keptNode,
			TimeLimit: "30",
		},
		Command: "sleep 1800",
		WorkDir: "/tmp",
		Output:  "/dev/null",
	})
	require.NoError(t, err, "failed to submit the job to keep")
	drainJobID, err := slurmClient.Submit(ctx, slurm.BatchJob{
		Allocation: slurm.Allocation{
			Name:      drainJobName,
			NodeList:  drainedNode,
			TimeLimit: "10",
		},
		Command: "sleep 600",
		WorkDir: "/tmp",
		Output:  "/dev/null",
	})
	require.NoError(t, err, "failed to submit the job to drain")

	_, err = slurmClient.WaitForJobState(ctx, keptJobID, 2*time.Minute, slurm.JobRunning)
	require.NoError(t, err, "the job to keep did not start running")
	_, err = slurmClient.WaitForJobState(ctx, drainJobID, 2*time.Minute, slurm.JobRunning)
	require.NoError(t, err, "the job to drain did not start running")

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		keptDeadline, err := k8sutils.PodDeadline(ctx, crClient, keptPodKey)
		if !assert.NoError(collect, err) {
			return
		}
		drainedDeadline, err := k8sutils.PodDeadline(ctx, crClient, drainedPodKey)
		if !assert.NoError(collect, err) {
			return
		}
		assert.True(collect, drainedDeadline.Before(keptDeadline),
			"deadline of %s (%s) is not before %s (%s)", drainedPodKey.Name, drainedDeadline, keptPodKey.Name, keptDeadline)
	}, 2*time.Minute, 2*time.Second, "NodeSet pods did not get the deadlines of their running jobs")

	drainedPod := &corev1.Pod{}
	require.NoError(t, crClient.Get(ctx, drainedPodKey, drainedPod), "failed to get the pod to drain")

	k8sutils.MutateNodeSet(ctx, t, crClient, nodesetKey, func(nodeset *slinkyv1beta1.NodeSet) {
		nodeset.Spec.Replicas = ptr.To[int32](1)
	})

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		node, err := slurmClient.Node(ctx, drainedNode)
		if assert.NoError(collect, err) {
			assert.Contains(collect, node.State, slurmapi.V0044NodeStateDRAIN, "Slurm node %s has state %v", drainedNode, node.State)
		}
	}, 2*time.Minute, 2*time.Second, "Slurm node %s was not drained for scale-in", drainedNode)

	// Outlast the NodeSet controller's 30-second drain requeue, which started
	// before the node reported DRAIN.
	require.Never(t, func() bool {
		current := &corev1.Pod{}
		err := crClient.Get(ctx, drainedPodKey, current)
		return err != nil || current.UID != drainedPod.UID || current.DeletionTimestamp != nil
	}, 35*time.Second, time.Second, "pod %s was deleted while its Slurm node was still running a job", drainedPodKey.Name)

	job, err := slurmClient.Job(ctx, drainJobID)
	require.NoError(t, err, "failed to get the job to drain")
	require.Equal(t, slurm.JobRunning, job.State, "the job on the draining node did not keep running")

	require.NoError(t, slurmClient.CancelJob(ctx, drainJobID), "failed to cancel the job to drain")
	_, err = slurmClient.WaitForJobState(ctx, drainJobID, time.Minute, slurm.JobCanceled)
	require.NoError(t, err, "the job to drain was not canceled")

	require.Eventually(t, func() bool {
		current := &corev1.Pod{}
		err := crClient.Get(ctx, drainedPodKey, current)
		return apierrors.IsNotFound(err) || (err == nil && current.UID != drainedPod.UID)
	}, 3*time.Minute, 2*time.Second, "pod %s was not deleted after its Slurm node drained", drainedPodKey.Name)
	checkNodeSetReplicas(crClient, ctx, t, config, nodesetKey)

	job, err = slurmClient.Job(ctx, keptJobID)
	require.NoError(t, err, "failed to get the job to keep")
	require.Equal(t, slurm.JobRunning, job.State, "scale-in interrupted the job on the remaining node")
	require.Equal(t, keptNode, job.BatchHost, "the job to keep moved to an unexpected node")

	require.NoError(t, slurmClient.CancelJob(ctx, keptJobID), "failed to cancel the job to keep")
	_, err = slurmClient.WaitForJobState(ctx, keptJobID, time.Minute, slurm.JobCanceled)
	require.NoError(t, err, "the job to keep was not canceled")
}

// testSlurmNodeSetCordonKeepsSlurmDrain covers External Drain Preservation for
// a drain made in Slurm just before a cordon, while the operator's Slurm node
// cache can still show the node without it.
func testSlurmNodeSetCordonKeepsSlurmDrain(namespace string) types.Feature {
	return features.New("Assess a Slurm drain made just before a cordon").
		Assess("Cordon and uncordon keep the drain and its reason", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkCordonKeepsSlurmDrain(ctx, t, config, namespace)

			return ctx
		}).Feature()
}

// checkCordonKeepsSlurmDrain drains a Slurm node with scontrol, cordons its
// Kubernetes node right after, and then uncordons it. The drain and its reason
// must outlast both.
func checkCordonKeepsSlurmDrain(ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	const (
		slurmNodeName = "slinky-0"
		reason        = "e2e: drained in Slurm just before the cordon"
		// Outlasts the operator's 30-second Slurm node cache sync period.
		holdTime = 45 * time.Second
	)

	crClient, err := GetControllerRuntimeClient(config)
	require.NoError(t, err, "failed to get controller-runtime client")
	slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)

	pod := &corev1.Pod{}
	podKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-worker-slinky-0"}
	require.NoError(t, crClient.Get(ctx, podKey, pod), "failed to get NodeSet pod %s", podKey.Name)
	nodeName := pod.Spec.NodeName
	require.NotEmpty(t, nodeName, "NodeSet pod %s has empty spec.nodeName", podKey.Name)

	waitForSlurmNodeIdle(ctx, t, slurmClient, slurmNodeName, 2*time.Minute)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		k8sutils.SetNodeUnschedulable(cleanupCtx, t, crClient, nodeName, false)
		if _, err := slurmClient.Exec(cleanupCtx, "scontrol", "update", "nodename="+slurmNodeName, "state=resume"); err != nil {
			t.Logf("failed to resume Slurm node %s: %v", slurmNodeName, err)
		}
	})

	_, err = slurmClient.Exec(ctx, "scontrol", "update", "nodename="+slurmNodeName, "state=drain", "reason="+reason)
	require.NoError(t, err, "failed to drain Slurm node %s", slurmNodeName)
	k8sutils.SetNodeUnschedulable(ctx, t, crClient, nodeName, true)
	requireSlurmDrainHeld(ctx, t, slurmClient, slurmNodeName, reason, holdTime)

	k8sutils.SetNodeUnschedulable(ctx, t, crClient, nodeName, false)
	requireSlurmDrainHeld(ctx, t, slurmClient, slurmNodeName, reason, holdTime)
}

// requireSlurmDrainHeld fails if the Slurm node loses its drain or its reason
// within holdTime.
func requireSlurmDrainHeld(ctx context.Context, t *testing.T, slurmClient *slurm.Client, nodeName, reason string, holdTime time.Duration) {
	t.Helper()

	require.Never(t, func() bool {
		node, err := slurmClient.Node(ctx, nodeName)
		if err != nil {
			t.Logf("failed to get Slurm node %s: %v", nodeName, err)
			return false
		}
		if !slices.Contains(node.State, slurmapi.V0044NodeStateDRAIN) || node.Reason != reason {
			t.Logf("Slurm node %s has state %v and reason %q", nodeName, node.State, node.Reason)
			return true
		}
		return false
	}, holdTime, 2*time.Second, "Slurm node %s lost its drain or its reason %q", nodeName, reason)
}
