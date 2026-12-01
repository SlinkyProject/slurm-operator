// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slurmapi "github.com/SlinkyProject/slurm-client/api/v0044"
	slurmclient "github.com/SlinkyProject/slurm-client/pkg/client"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test"
	"github.com/SlinkyProject/slurm-operator/test/k8sutils"
	"github.com/SlinkyProject/slurm-operator/test/slurm"
)

func checkControllerHealth(crClient crclient.Client, ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	// Get Controller CR
	controller := &slinkyv1beta1.Controller{}

	controllerKey := crclient.ObjectKey{
		Namespace: namespace,
		Name:      "slurm",
	}

	err := crClient.Get(ctx, controllerKey, controller)
	require.NoError(t, err, "failed to Get() controller using controller-runtime client")

	controllerUID := controller.UID

	// Get Controller StatefulSet using controller CR
	statefulSetKey := controller.Key()
	statefulSet := &appsv1.StatefulSet{}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(
			collect,
			crClient.Get(ctx, statefulSetKey, statefulSet),
			"failed to Get() statefulset using controller-runtime client",
		)
	}, workloadCreateTimeout, time.Second, "timed out waiting for controller StatefulSet %s", statefulSetKey)

	// Confirm ownership of controller statefulset
	for _, owner := range statefulSet.OwnerReferences {
		require.Equal(t, controllerUID, owner.UID, "dubious ownership of statefulset: %v", statefulSet)
	}

	// Wait for controller statefulset to become ready
	err = wait.For(conditions.New(config.Client().Resources()).ResourceScaled(statefulSet, func(object k8s.Object) int32 {
		return object.(*appsv1.StatefulSet).Status.ReadyReplicas
	}, *statefulSet.Spec.Replicas), test.ReadyPollOptions(ctx)...)
	if err != nil {
		_ = crClient.Get(ctx, controllerKey, controller)
		t.Fatalf(
			"timed out waiting for controller StatefulSet %s/%s to reach %d ready replicas: %v; controller status: %s; StatefulSet status: %s",
			statefulSet.Namespace,
			statefulSet.Name,
			*statefulSet.Spec.Replicas,
			err,
			test.StatusJSON(controller.Status),
			test.StatusJSON(statefulSet.Status),
		)
	}
}

const nodeSetReadyAttempts = 25

func checkStatefulSetReplicas(
	crClient crclient.Client,
	ctx context.Context,
	t *testing.T,
	statefulSetKey crclient.ObjectKey,
) {
	t.Helper()

	statefulSet := &appsv1.StatefulSet{}
	started := time.Now()

	for retry := range nodeSetReadyAttempts {
		if err := crClient.Get(ctx, statefulSetKey, statefulSet); err != nil {
			t.Fatalf("failed to Get() StatefulSet %s: %v", statefulSetKey, err)
		}

		desired := int32(1)
		if statefulSet.Spec.Replicas != nil {
			desired = *statefulSet.Spec.Replicas
		}

		if statefulSet.Status.ObservedGeneration >= statefulSet.Generation &&
			statefulSet.Status.AvailableReplicas == desired {
			return
		}

		if retry == nodeSetReadyAttempts-1 {
			t.Fatalf(
				"timed out after %s waiting for StatefulSet %s/%s replicas to become available: spec.replicas=%d; observed status=%s",
				time.Since(started).Round(time.Millisecond),
				statefulSet.Namespace,
				statefulSet.Name,
				desired,
				test.StatusJSON(statefulSet.Status),
			)
		}

		time.Sleep(5 * time.Second)
	}
}

func testSlurmController(namespace string) types.Feature {
	return features.New("Assess the functionality of the Slurm controller").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			return ctx
		}).
		Assess("slurmctld is responsive", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForControllerPing(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), 80*time.Second)

			return ctx
		}).
		Assess("slurm controller can resolve nodeset by hostname", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkHostnameResolution(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "slinky-0")

			return ctx
		}).
		Assess("job launch & execution succeeds (srun)", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForSrunHostname(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "0:15", "slinky-0", 80*time.Second, 5*time.Second)

			return ctx
		}).
		Assess("batch job submission & completion succeeds (sbatch)", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkBatchJob(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "slinky-0")

			return ctx
		}).
		Assess("batch job cancellation succeeds (scancel)", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkBatchJobCancel(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "slinky-0")

			return ctx
		}).
		Assess("controller retains jobs when its pod is recreated", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err)
			podKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-controller-0"}
			before := &corev1.Pod{}
			require.NoError(t, crClient.Get(ctx, podKey, before))

			output, err := exec.CommandContext(ctx, "kubectl", "exec", "-n", namespace, podKey.Name, "-c", "slurmctld", "--", //nolint:gosec // Test-only code
				"sbatch", "--parsable", "--hold", "--job-name=e2e-persistence", "--wrap=true").CombinedOutput()
			require.NoError(t, err, "failed to submit held job: %s", output)
			jobID := strings.TrimSpace(string(output))
			_, err = strconv.ParseUint(jobID, 10, 64)
			require.NoError(t, err, "invalid job ID: %q", jobID)

			require.NoError(t, crClient.Delete(ctx, before))
			require.Eventually(t, func() bool {
				after := &corev1.Pod{}
				return crClient.Get(ctx, podKey, after) == nil && after.UID != before.UID &&
					after.DeletionTimestamp == nil && k8sutils.PodReady(after)
			}, 3*time.Minute, 2*time.Second, "controller pod was not recreated")

			output, err = exec.CommandContext(ctx, "kubectl", "exec", "-n", namespace, podKey.Name, "-c", "slurmctld", "--", //nolint:gosec // Test-only code
				"scontrol", "show", "job", jobID, "--oneliner").CombinedOutput()
			require.NoError(t, err, "controller lost job %s after pod recreation: %s", jobID, output)
			require.Contains(t, strings.Fields(string(output)), "JobName=e2e-persistence")
			require.Contains(t, strings.Fields(string(output)), "JobState=PENDING")
			output, err = exec.CommandContext(ctx, "kubectl", "exec", "-n", namespace, podKey.Name, "-c", "slurmctld", "--", //nolint:gosec // Test-only code
				"scancel", jobID).CombinedOutput()
			require.NoError(t, err, "failed to cancel held job %s: %s", jobID, output)
			return ctx
		}).
		Assess("slurmctld is responsive after restart", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForControllerPing(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), 80*time.Second)

			return ctx
		}).
		Assess("slurm controller can resolve nodeset by hostname after restart", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkHostnameResolution(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "slinky-0")

			return ctx
		}).
		Assess("job launch & execution succeeds (srun) after restart", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForSrunHostname(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "0:15", "slinky-0", 80*time.Second, 5*time.Second)

			return ctx
		}).Feature()
}

// haLivenessFailureThreshold is the slurmctld liveness probe failure threshold
// that testSlurmHA sets while it suspends the primary, so the kubelet does not
// restart the hung daemon before the backup takes over.
const haLivenessFailureThreshold = 60

func testSlurmHA(namespace string) types.Feature {
	const primary = "slurm-controller-0"
	const backup = "slurm-controller-1"
	var primaryStopped bool
	var jobID, originalJobID string
	jobName := fmt.Sprintf("ha-failover-%d", time.Now().UnixNano())

	// Restrict each client to the daemon in the selected pod. A responding
	// standby, or a client falling back to another host, does not prove takeover.
	run := func(ctx context.Context, config *envconf.Config, pod string, command ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		args := []string{"--kubeconfig", config.KubeconfigFile(), "--context", config.KubeContext(),
			"exec", "-n", namespace, pod, "-c", "slurmctld", "--", "sh", "-ec", `
conf=$(mktemp)
trap 'rm -f "$conf"' EXIT
sed '/^SlurmctldHost=/d; /^SlurmctldAddr=/d' /etc/slurm/slurm.conf > "$conf"
printf '\nSlurmctldHost=%s(127.0.0.1)\n' "$(hostname -s)" >> "$conf"
export SLURM_CONF="$conf"
timeout 15s "$@"
`, "ha-check"}
		return exec.CommandContext(ctx, "kubectl", append(args, command...)...).CombinedOutput() //nolint:gosec // Test-only code
	}
	waitActive := func(ctx context.Context, t *testing.T, config *envconf.Config, pod string) {
		t.Helper()
		var output []byte
		var commandErr error
		err := wait.For(func(ctx context.Context) (bool, error) {
			output, commandErr = run(ctx, config, pod, "scontrol", "show", "config")
			return commandErr == nil, nil
		}, wait.WithContext(ctx), wait.WithTimeout(4*time.Minute), wait.WithInterval(3*time.Second), wait.WithImmediate())
		if err != nil {
			t.Fatalf("controller %s/%s did not become active: %v; last command error: %v; output: %s", namespace, pod, err, commandErr, output)
		}
	}

	return features.New("Assess Slurm controller HA failover").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err)
			controllerKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm"}
			controller := &slinkyv1beta1.Controller{}
			require.NoError(t, crClient.Get(ctx, controllerKey, controller))
			require.True(t, controller.Spec.HighAvailability.Enabled, "HA must be enabled")
			originalProbe := controller.Spec.Slurmctld.LivenessProbe.DeepCopy()

			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
				defer cancel()
				if primaryStopped {
					output, err := run(cleanupCtx, config, primary, "sh", "-ec", `kill -CONT $(pgrep -x slurmctld)`)
					if err != nil {
						t.Errorf("failed to resume HA primary: %v; output: %s", err, output)
					}
				}
				if jobID != "" {
					for _, name := range []string{jobName, jobName + "-primary", jobName + "-before"} {
						output, err := run(cleanupCtx, config, primary, "scancel", "--name="+name)
						if err != nil {
							t.Errorf("failed to clean up HA job %s: %v; output: %s", name, err, output)
						}
					}
				}
				current := &slinkyv1beta1.Controller{}
				if err := crClient.Get(cleanupCtx, controllerKey, current); err != nil {
					t.Errorf("failed to get HA Controller for probe restoration: %v", err)
					return
				}
				base := current.DeepCopy()
				current.Spec.Slurmctld.LivenessProbe = originalProbe
				if err := crClient.Patch(cleanupCtx, current, crclient.MergeFrom(base)); err != nil {
					t.Errorf("failed to restore HA liveness probe: %v", err)
				}
			})

			// Default liveness restarts a hung daemon before Slurm's 120s
			// takeover timeout. Keep it stopped long enough to exercise HA.
			pod := &corev1.Pod{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: primary}, pod))
			base := controller.DeepCopy()
			for _, container := range pod.Spec.Containers {
				if container.Name == "slurmctld" {
					controller.Spec.Slurmctld.LivenessProbe = container.LivenessProbe.DeepCopy()
				}
			}
			require.NotNil(t, controller.Spec.Slurmctld.LivenessProbe)
			controller.Spec.Slurmctld.LivenessProbe.FailureThreshold = haLivenessFailureThreshold
			require.NoError(t, crClient.Patch(ctx, controller, crclient.MergeFrom(base)))
			err = wait.For(func(ctx context.Context) (bool, error) {
				for _, name := range []string{primary, backup} {
					current := &corev1.Pod{}
					if err := crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, current); err != nil || !k8sutils.PodReady(current) || current.DeletionTimestamp != nil {
						return false, nil //nolint:nilerr
					}
					for _, container := range current.Spec.Containers {
						if container.Name == "slurmctld" && (container.LivenessProbe == nil || container.LivenessProbe.FailureThreshold != haLivenessFailureThreshold) {
							return false, nil
						}
					}
				}
				return true, nil
			}, wait.WithContext(ctx), wait.WithTimeout(3*time.Minute), wait.WithInterval(2*time.Second), wait.WithImmediate())
			require.NoError(t, err, "HA controller pods did not adopt the temporary liveness probe")
			waitActive(ctx, t, config, primary)
			output, err := exec.CommandContext(ctx, "kubectl", "exec", "-n", namespace, "slurm-worker-slinky-0", "-c", "slurmd", "--", //nolint:gosec // Test-only code
				"sbatch", "--parsable", "--hold", "--job-name="+jobName+"-before", "--wrap=true").CombinedOutput()
			require.NoError(t, err, "worker could not submit a job before failover: %s", output)
			originalJobID = strings.TrimSpace(string(output))
			_, err = strconv.ParseUint(originalJobID, 10, 64)
			require.NoError(t, err, "invalid job ID before failover: %q", originalJobID)
			// Slurm checkpoints asynchronously; suspend only after this job is saved.
			require.Eventually(t, func() bool {
				_, err := run(ctx, config, primary, "sh", "-ec", `grep -aFq -- "$1" /var/spool/slurmctld/*/job_state`, "checkpoint", jobName+"-before")
				return err == nil
			}, 30*time.Second, time.Second, "primary did not checkpoint the job before failover")
			return ctx
		}).
		Assess("slurmctld is responsive", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForControllerPing(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), 80*time.Second)

			return ctx
		}).
		Assess("both controller replicas are ready", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {

			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "Failed to get new controller-runtime client")

			controllerKey := crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm-controller",
			}

			checkStatefulSetReplicas(crClient, ctx, t, controllerKey)

			return ctx
		}).
		Assess("backup eventually takes over when the primary stops responding", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			primaryStopped = true
			output, err := run(ctx, config, primary, "sh", "-ec", `kill -STOP $(pgrep -x slurmctld)`)
			require.NoError(t, err, "failed to suspend the primary: %s", output)
			started := time.Now()
			waitActive(ctx, t, config, backup)
			t.Logf("backup took over after %s", time.Since(started).Round(time.Millisecond))
			return ctx
		}).
		Assess("normal clients can submit and execute jobs after failover", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err)
			require.NoError(t, discoveryv1.AddToScheme(crClient.Scheme()))
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				slices := &discoveryv1.EndpointSliceList{}
				if !assert.NoError(collect, crClient.List(ctx, slices, crclient.InNamespace(namespace),
					crclient.MatchingLabels{discoveryv1.LabelServiceName: "slurm-controller"})) {
					return
				}
				ready := 0
				for _, slice := range slices.Items {
					for _, endpoint := range slice.Endpoints {
						if !ptr.Deref(endpoint.Conditions.Ready, false) {
							continue
						}
						ready++
						if assert.NotNil(collect, endpoint.TargetRef) {
							assert.Equal(collect, backup, endpoint.TargetRef.Name, "Service must route to the active backup")
						}
					}
				}
				assert.Positive(collect, ready, "controller Service has no ready endpoints")
			}, time.Minute, 2*time.Second, "controller Service did not follow HA takeover")

			workerArgs := []string{"exec", "-n", namespace, "slurm-worker-slinky-0", "-c", "slurmd", "--"}
			output, err := exec.CommandContext(ctx, "kubectl", append(workerArgs, "scontrol", "show", "job", originalJobID, "--oneliner")...).CombinedOutput() //nolint:gosec // Test-only code
			require.NoError(t, err, "job %s submitted before failover was lost: %s", originalJobID, output)
			require.Contains(t, strings.Fields(string(output)), "JobName="+jobName+"-before")
			output, err = exec.CommandContext(ctx, "kubectl", append(workerArgs, "sbatch", "--parsable", "--hold", "--job-name="+jobName, "--wrap=true")...).CombinedOutput() //nolint:gosec // Test-only code
			require.NoError(t, err, "worker could not submit a job after failover: %s", output)
			jobID = strings.TrimSpace(string(output))
			_, err = strconv.ParseUint(jobID, 10, 64)
			require.NoError(t, err, "sbatch returned an invalid job ID: %q", jobID)
			waitForSrunHostname(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod("slurm-worker-slinky-0"),
				"0:01", "slinky-0", time.Minute, 2*time.Second)

			controller := &slinkyv1beta1.Controller{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: "slurm"}, controller))
			keyRef := controller.AuthJwtRef()
			secret := &corev1.Secret{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: keyRef.Name}, secret))
			restClient := newSlurmRESTClient(t, config, namespace, secret.Data[keyRef.Key])
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				pings := &slurmapi.V0044ControllerPingObjectList{}
				if !assert.NoError(collect, restClient.List(ctx, pings, &slurmclient.ListOptions{SkipCache: true})) {
					return
				}
				responding := false
				for _, ping := range pings.Items {
					if ptr.Deref(ping.Hostname, "") == backup && ping.Responding {
						responding = true
					}
				}
				assert.True(collect, responding, "REST API could not reach the active backup: %+v", pings.Items)
			}, time.Minute, 2*time.Second, "REST API did not follow HA takeover")
			return ctx
		}).
		Assess("primary restarts and retains jobs submitted during failover", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			// Finish the backup's checkpoint before the primary loads it.
			output, err := run(ctx, config, backup, "scontrol", "shutdown", "controller")
			require.NoError(t, err, "failed to shut down the backup: %s", output)
			err = wait.For(func(ctx context.Context) (bool, error) {
				output, err = run(ctx, config, backup, "sh", "-ec", "! pgrep -x slurmctld")
				return err == nil, nil
			}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(3*time.Second), wait.WithImmediate())
			require.NoError(t, err, "backup did not finish shutting down: %s", output)

			// Discard the suspended primary's stale memory; Supervisor restarts it.
			output, err = run(ctx, config, primary, "sh", "-ec", `kill -KILL $(pgrep -x slurmctld)`)
			require.NoError(t, err, "failed to restart the primary: %s", output)
			primaryStopped = false
			waitActive(ctx, t, config, primary)
			output, err = run(ctx, config, primary, "scontrol", "show", "job", jobID, "--oneliner")
			require.NoError(t, err, "primary lost job %s accepted by the backup: %s", jobID, output)
			require.Contains(t, strings.Fields(string(output)), "JobName="+jobName, "primary must retain the backup's submitted job")

			output, err = run(ctx, config, primary, "sbatch", "--parsable", "--hold", "--job-name="+jobName+"-primary", "--wrap=true")
			require.NoError(t, err, "primary rejected job submission after handover: %s", output)
			output, err = exec.CommandContext(ctx, "kubectl", "--kubeconfig", config.KubeconfigFile(), "--context", config.KubeContext(), //nolint:gosec // Test-only code
				"delete", "pod", "-n", namespace, backup, "--wait=false").CombinedOutput()
			require.NoError(t, err, "failed to restart the backup pod: %s", output)
			return ctx
		}).Feature()
}

// eventuallyWithin retries attempt every interval until it passes or timeout
// elapses. Each attempt gets a context that ends with the wait, so a pod exec
// that hangs cannot outlive the timeout.
func eventuallyWithin(ctx context.Context, t *testing.T, timeout, interval time.Duration, attempt func(ctx context.Context, collect *assert.CollectT), msgAndArgs ...any) {
	t.Helper()

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		attempt(waitCtx, collect)
	}, timeout, interval, msgAndArgs...)
}

// waitForControllerPing waits until slurmctld answers scontrol ping from the
// client's pod.
func waitForControllerPing(ctx context.Context, t *testing.T, slurmClient *slurm.Client, timeout time.Duration) {
	t.Helper()

	eventuallyWithin(ctx, t, timeout, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
		assert.NoError(collect, slurmClient.PingController(ctx))
	}, "slurmctld did not answer ping from pod %s/%s", slurmClient.Namespace, slurmClient.Pod)
}

// waitForSrunHostname waits until srun, run in the client's pod, runs hostname
// on the wanted Slurm node. Each attempt first cancels the previous one if it
// is still queued or running.
func waitForSrunHostname(ctx context.Context, t *testing.T, slurmClient *slurm.Client, timeLimit, want string, timeout, interval time.Duration) {
	t.Helper()

	step := slurm.Step{
		Allocation: slurm.Allocation{
			Name:      "e2e-srun-hostname",
			TimeLimit: timeLimit,
		},
		Immediate: 10 * time.Second,
		Command:   []string{"hostname"},
	}
	eventuallyWithin(ctx, t, timeout, interval, func(ctx context.Context, collect *assert.CollectT) {
		_ = slurmClient.CancelJobsByName(ctx, step.Name) //nolint:errcheck
		stdout, err := slurmClient.Run(ctx, step)
		if assert.NoError(collect, err) {
			assert.Equal(collect, want, strings.TrimSpace(stdout))
		}
	}, "srun hostname from pod %s/%s did not run on %s", slurmClient.Namespace, slurmClient.Pod, want)
}

// waitForSlurmNodeIdle waits until scontrol, run in the client's pod, reports
// the Slurm node as idle. Each attempt first cancels the jobs of the slurm user
// so leftovers from earlier tests do not keep the node busy.
func waitForSlurmNodeIdle(ctx context.Context, t *testing.T, slurmClient *slurm.Client, slurmNode string, timeout time.Duration) {
	t.Helper()

	controllerClient := slurmClient.InPod(slurm.ControllerPod)
	eventuallyWithin(ctx, t, timeout, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
		_ = controllerClient.CancelJobsByUser(ctx, "slurm") //nolint:errcheck
		node, err := slurmClient.Node(ctx, slurmNode)
		if assert.NoError(collect, err) {
			assert.True(collect, node.IsIdle(), "Slurm node %s has state %v", slurmNode, node.State)
		}
	}, "Slurm node %s did not become idle", slurmNode)
}

// checkHostnameResolution checks that the client's pod resolves the address
// slurmctld has for the Slurm node to the node's hostname.
func checkHostnameResolution(ctx context.Context, t *testing.T, slurmClient *slurm.Client, nodeName string) {
	t.Helper()

	controllerClient := slurmClient.InPod(slurm.ControllerPod)
	eventuallyWithin(ctx, t, 80*time.Second, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
		node, err := controllerClient.Node(ctx, nodeName)
		if !assert.NoError(collect, err) || !assert.NotEmpty(collect, node.Address, "Slurm node %s has no address", nodeName) {
			return
		}
		stdout, err := slurmClient.Exec(ctx, "getent", "hosts", node.Address)
		if !assert.NoError(collect, err) {
			return
		}
		fields := strings.Fields(stdout)
		if assert.Greater(collect, len(fields), 1, "getent hosts %s printed no hostname: %q", node.Address, stdout) {
			assert.True(collect, strings.HasPrefix(fields[len(fields)-1], nodeName),
				"address %s resolves to %q, want a name starting with %s", node.Address, fields[len(fields)-1], nodeName)
		}
	}, "pod %s/%s could not resolve Slurm node %s", slurmClient.Namespace, slurmClient.Pod, nodeName)
}

func testSlurmControllerReconfigure(namespace string) types.Feature {
	feature := features.New("Assess Slurm controller configuration updates")
	for _, inplace := range []bool{false, true} {
		feature.Assess(fmt.Sprintf("configuration updates with inplaceReconfigure=%t", inplace), func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err)
			values := fmt.Sprintf("controller:\n  inplaceReconfigure: %t\n  extraConfMap:\n    SlurmctldDebug: info\nconfigFiles:\n  e2e.conf: before\n", inplace)
			upgradeSlurm(t, config, namespace, values)
			podKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-controller-0"}
			before := &corev1.Pod{}
			require.Eventually(t, func() bool {
				if err := crClient.Get(ctx, podKey, before); err != nil || !k8sutils.PodReady(before) || before.DeletionTimestamp != nil {
					return false
				}
				// Wait for the mode switch and its initial configuration to finish.
				for _, container := range before.Spec.InitContainers {
					if container.Name == "reconfigure" {
						return inplace && controllerConfigMatches(ctx, namespace, "info", "before")
					}
				}
				return !inplace && controllerConfigMatches(ctx, namespace, "info", "before")
			}, 3*time.Minute, 2*time.Second, "controller did not adopt initial configuration")

			upgradeSlurm(t, config, namespace, strings.ReplaceAll(strings.ReplaceAll(values, "info", "debug"), "before", "after"))
			after := &corev1.Pod{}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				if !assert.NoError(collect, crClient.Get(ctx, podKey, after)) {
					return
				}
				assert.True(collect, k8sutils.PodReady(after) && after.DeletionTimestamp == nil)
				assert.True(collect, controllerConfigMatches(ctx, namespace, "debug", "after"), "effective Slurm configuration did not update")
				if inplace {
					assert.Equal(collect, before.UID, after.UID, "inplace reconfigure replaced the pod")
					assert.Equal(collect, before.Status.ContainerStatuses, after.Status.ContainerStatuses, "inplace reconfigure restarted a container")
					assert.Equal(collect, before.Status.InitContainerStatuses, after.Status.InitContainerStatuses, "inplace reconfigure restarted a sidecar")
				} else {
					assert.NotEqual(collect, before.UID, after.UID, "configuration update did not replace the pod")
				}
			}, 3*time.Minute, 2*time.Second, "controller configuration update failed")
			return ctx
		})
	}
	return feature.Feature()
}

func controllerConfigMatches(ctx context.Context, namespace, debug, contents string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "kubectl", "exec", "-n", namespace, "slurm-controller-0", "-c", "slurmctld", "--", //nolint:gosec // Test-only code
		"sh", "-ec", `scontrol show config | grep -E "^SlurmctldDebug[[:space:]]*=[[:space:]]*$1$"; test "$(cat /etc/slurm/e2e.conf)" = "$2"`, "config-check", debug, contents).CombinedOutput()
	return err == nil && len(output) > 0
}

func testSlurmControllerEphemeral(namespace string) types.Feature {
	return features.New("Assess Slurm controller without persistence").
		Assess("controller uses ephemeral state and can execute jobs", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err)
			pod := &corev1.Pod{}
			require.NoError(t, crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: "slurm-controller-0"}, pod))
			found := false
			for _, volume := range pod.Spec.Volumes {
				if volume.Name == "statesave" {
					require.NotNil(t, volume.EmptyDir, "controller state must use emptyDir when persistence is disabled")
					found = true
				}
			}
			require.True(t, found, "controller has no state volume")
			waitForSrunHostname(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod(pod.Name),
				"0:01", "slinky-0", time.Minute, 2*time.Second)
			return ctx
		}).Feature()
}

// waitForSlurmSettledAfterHA returns a feature that waits for the cluster to
// recover from testSlurmHA before later features run. The HA test's cleanup
// restores the controller liveness probe, which restarts both controller pods,
// and a worker's slurmd can restart while the primary is suspended. Until both
// settle, NodeSet updates and job launches can stall or fail.
func waitForSlurmSettledAfterHA(namespace string) types.Feature {
	const worker = "slurm-worker-slinky-0"

	return features.New("Wait for Slurm to settle after HA failover").
		Assess("controller pods run with the restored liveness probe", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				for _, name := range []string{"slurm-controller-0", "slurm-controller-1"} {
					pod := &corev1.Pod{}
					if !assert.NoError(collect, crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, pod)) {
						return
					}
					assert.True(collect, k8sutils.PodReady(pod) && pod.DeletionTimestamp == nil, "pod %s is not ready", name)
					for _, container := range pod.Spec.Containers {
						if container.Name == "slurmctld" && container.LivenessProbe != nil {
							assert.NotEqual(collect, int32(haLivenessFailureThreshold), container.LivenessProbe.FailureThreshold,
								"pod %s still runs the HA test's liveness probe", name)
						}
					}
				}
			}, 5*time.Minute, 2*time.Second, "controller pods did not restart with the restored liveness probe")
			return ctx
		}).
		Assess("slurmctld answers the workers", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForControllerPing(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod(worker), 4*time.Minute)
			return ctx
		}).
		Assess("slinky-0 is idle", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			waitForSlurmNodeIdle(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace).InPod(worker), "slinky-0", 2*time.Minute)
			return ctx
		}).Feature()
}
