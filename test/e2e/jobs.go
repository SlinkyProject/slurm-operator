// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/SlinkyProject/slurm-operator/test/slurm"
)

// slurmUser is the user the Slurm client commands run as in the chart's pods.
const slurmUser = "slurm"

// cancelJobsOnCleanup cancels every job with the given name when the test
// ends, so a failed assertion never leaves a job holding the node.
func cancelJobsOnCleanup(t *testing.T, slurmClient *slurm.Client, jobName string) {
	t.Helper()

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := slurmClient.CancelJobsByName(cleanupCtx, jobName); err != nil {
			t.Logf("failed to cancel jobs named %s: %v", jobName, err)
		}
	})
}

// checkBatchJob submits a batch job from the client's pod, waits for it to
// finish, and verifies its final state and the output it wrote on the worker.
func checkBatchJob(ctx context.Context, t *testing.T, slurmClient *slurm.Client, nodeName string) {
	t.Helper()

	const jobName = "slurm-e2e-sbatch"
	cancelJobsOnCleanup(t, slurmClient, jobName)

	jobID, err := slurmClient.Submit(ctx, slurm.BatchJob{
		Allocation: slurm.Allocation{
			Name:      jobName,
			NodeList:  nodeName,
			TimeLimit: "1",
		},
		Command: "hostname",
		WorkDir: "/tmp",
		Output:  "/tmp/" + jobName + "-%j.out",
	})
	require.NoError(t, err, "failed to submit batch job")

	job, err := slurmClient.WaitForJobState(ctx, jobID, 2*time.Minute, slurm.JobCompleted)
	require.NoError(t, err, "batch job did not complete")
	require.Equal(t, "0:0", job.ExitCode, "unexpected exit code for batch job %s", jobID)
	require.Equal(t, nodeName, job.BatchHost, "batch job %s ran on an unexpected node", jobID)

	log, err := slurmClient.JobOutput(ctx, jobID)
	require.NoError(t, err, "failed to read batch job %s log", jobID)
	require.Equal(t, nodeName, strings.TrimSpace(log), "unexpected output from batch job %s", jobID)
}

// checkBatchJobCancel submits a long-running batch job, cancels it once it is
// running, and verifies that Slurm reports it as canceled.
func checkBatchJobCancel(ctx context.Context, t *testing.T, slurmClient *slurm.Client, nodeName string) {
	t.Helper()

	const jobName = "slurm-e2e-scancel"
	cancelJobsOnCleanup(t, slurmClient, jobName)

	jobID, err := slurmClient.Submit(ctx, slurm.BatchJob{
		Allocation: slurm.Allocation{
			Name:      jobName,
			NodeList:  nodeName,
			TimeLimit: "10",
		},
		Command: "sleep 300",
		WorkDir: "/tmp",
		Output:  "/dev/null",
	})
	require.NoError(t, err, "failed to submit batch job")

	_, err = slurmClient.WaitForJobState(ctx, jobID, 2*time.Minute, slurm.JobRunning)
	require.NoError(t, err, "batch job did not start running")

	require.NoError(t, slurmClient.CancelJob(ctx, jobID), "failed to cancel batch job %s", jobID)

	_, err = slurmClient.WaitForJobState(ctx, jobID, time.Minute, slurm.JobCanceled)
	require.NoError(t, err, "batch job was not canceled")
}

// checkMultiNodeBatchJob runs one job step across all nodeNames and verifies
// that every node ran it, which needs the slurmd pods to reach each other.
func checkMultiNodeBatchJob(ctx context.Context, t *testing.T, slurmClient *slurm.Client, nodeNames []string) {
	t.Helper()

	const jobName = "slurm-e2e-multinode"
	cancelJobsOnCleanup(t, slurmClient, jobName)

	jobID, err := slurmClient.Submit(ctx, slurm.BatchJob{
		Allocation: slurm.Allocation{
			Name:      jobName,
			Nodes:     len(nodeNames),
			NodeList:  strings.Join(nodeNames, ","),
			TimeLimit: "1",
		},
		Command: "srun hostname",
		WorkDir: "/tmp",
		Output:  "/tmp/" + jobName + "-%j.out",
	})
	require.NoError(t, err, "failed to submit multi-node batch job")

	job, err := slurmClient.WaitForJobState(ctx, jobID, 2*time.Minute, slurm.JobCompleted)
	require.NoError(t, err, "multi-node batch job did not complete")
	require.Equal(t, "0:0", job.ExitCode, "unexpected exit code for multi-node batch job %s", jobID)

	log, err := slurmClient.JobOutput(ctx, jobID)
	require.NoError(t, err, "failed to read multi-node batch job %s log", jobID)
	hostnames := strings.Fields(log)
	slices.Sort(hostnames)
	require.Equal(t, slices.Sorted(slices.Values(nodeNames)), hostnames, "unexpected hosts in multi-node batch job %s output", jobID)
}
