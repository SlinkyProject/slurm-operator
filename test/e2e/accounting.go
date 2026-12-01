// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test"
	"github.com/SlinkyProject/slurm-operator/test/slurm"
)

func checkAccountingHealth(crClient crclient.Client, ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	// Get Accounting CR
	accounting := &slinkyv1beta1.Accounting{}

	accountingKey := crclient.ObjectKey{
		Namespace: namespace,
		Name:      "slurm",
	}

	err := crClient.Get(ctx, accountingKey, accounting)
	require.NoError(t, err, "failed to Get() accounting using accounting-runtime client")

	accountingUID := accounting.UID

	// Get Accounting StatefulSet using accounting CR
	statefulSetKey := accounting.Key()
	statefulSet := &appsv1.StatefulSet{}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(
			collect,
			crClient.Get(ctx, statefulSetKey, statefulSet),
			"failed to Get() statefulset using controller-runtime client",
		)
	}, workloadCreateTimeout, time.Second, "timed out waiting for accounting StatefulSet %s", statefulSetKey)

	// Confirm ownership of controller statefulset
	for _, owner := range statefulSet.OwnerReferences {
		require.Equal(t, accountingUID, owner.UID, "dubious ownership of statefulset: %v", statefulSet)
	}

	err = wait.For(conditions.New(config.Client().Resources()).ResourceScaled(statefulSet, func(object k8s.Object) int32 {
		return object.(*appsv1.StatefulSet).Status.ReadyReplicas
	}, *statefulSet.Spec.Replicas), test.ReadyPollOptions(ctx)...)
	if err != nil {
		_ = crClient.Get(ctx, accountingKey, accounting)
		t.Fatalf(
			"timed out waiting for accounting StatefulSet %s/%s to reach %d ready replicas: %v; Accounting status: %s; StatefulSet status: %s",
			statefulSet.Namespace,
			statefulSet.Name,
			*statefulSet.Spec.Replicas,
			err,
			test.StatusJSON(accounting.Status),
			test.StatusJSON(statefulSet.Status),
		)
	}
}

func testSlurmAccounting(namespace string) types.Feature {
	return features.New("Assess the functionality of the Slurm Accounting").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			return ctx
		}).
		Assess("Controller can contact accounting", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)
			eventuallyWithin(ctx, t, 80*time.Second, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				assert.NoError(collect, slurmClient.PingAccounting(ctx))
			}, "slurmdbd did not answer sacctmgr ping")

			return ctx
		}).
		Assess("Sacctmgr has cluster entry", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			clusters, err := slurm.NewClient(config.Client().RESTConfig(), namespace).Clusters(ctx)
			require.NoError(t, err, "failed to list clusters in slurmdbd")
			expectedClusterName := namespace + "_slurm"
			require.Equal(t, []string{expectedClusterName}, clusters, "clustername in slurmdbd does not match expected %s", expectedClusterName)

			return ctx
		}).
		Assess("Sacctmgr add account", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)
			eventuallyWithin(ctx, t, 40*time.Second, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				assert.NoError(collect, slurmClient.AddAccount(ctx, "test"))
			}, "failed to add account test")
			eventuallyWithin(ctx, t, 40*time.Second, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				found, err := slurmClient.HasAccount(ctx, "test")
				if assert.NoError(collect, err) {
					assert.True(collect, found, "account test not found")
				}
			}, "account test was not added to slurmdbd")

			return ctx
		}).
		Assess("Sacctmgr add user", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)
			eventuallyWithin(ctx, t, 40*time.Second, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				assert.NoError(collect, slurmClient.AddUser(ctx, "testuser", "test"))
			}, "failed to add user testuser")
			eventuallyWithin(ctx, t, 40*time.Second, 5*time.Second, func(ctx context.Context, collect *assert.CollectT) {
				found, err := slurmClient.HasUser(ctx, "testuser")
				if assert.NoError(collect, err) {
					assert.True(collect, found, "user testuser not found")
				}
			}, "user testuser was not added to slurmdbd")

			return ctx
		}).
		Assess("Batch job is charged to the requested account", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			checkJobAccount(ctx, t, slurm.NewClient(config.Client().RESTConfig(), namespace), "test")

			return ctx
		}).
		Assess("Sacctmgr delete account", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			slurmClient := slurm.NewClient(config.Client().RESTConfig(), namespace)
			require.NoError(t, slurmClient.DeleteAccount(ctx, "test"), "failed to delete account test")

			found, err := slurmClient.HasAccount(ctx, "test")
			require.NoError(t, err, "failed to look up account test")
			require.False(t, found, "account test was not deleted from slurmdbd")

			return ctx
		}).Feature()
}

// checkJobAccount runs a batch job charged to account and verifies that both
// slurmctld and slurmdbd record the account. sbatch runs as slurmUser, so that
// user is associated with the account first.
func checkJobAccount(ctx context.Context, t *testing.T, slurmClient *slurm.Client, account string) {
	t.Helper()

	const jobName = "slurm-e2e-account"

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(collect, slurmClient.AddUser(ctx, slurmUser, account))
	}, 40*time.Second, 5*time.Second, "failed to associate user %s with account %s", slurmUser, account)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		found, err := slurmClient.HasAssociation(ctx, slurmUser, account)
		if assert.NoError(collect, err) {
			assert.True(collect, found, "user %s is not associated with account %s", slurmUser, account)
		}
	}, 40*time.Second, 5*time.Second, "user %s was not associated with account %s in slurmdbd", slurmUser, account)

	cancelJobsOnCleanup(t, slurmClient, jobName)
	jobID, err := slurmClient.Submit(ctx, slurm.BatchJob{
		Allocation: slurm.Allocation{
			Name:      jobName,
			Account:   account,
			TimeLimit: "1",
		},
		Command: "hostname",
		WorkDir: "/tmp",
		Output:  "/dev/null",
	})
	require.NoError(t, err, "failed to submit batch job")

	job, err := slurmClient.WaitForJobState(ctx, jobID, 2*time.Minute, slurm.JobCompleted)
	require.NoError(t, err, "batch job %s did not complete", jobID)
	require.Equal(t, account, job.Account, "slurmctld charged batch job %s to the wrong account", jobID)

	// slurmctld sends job records to slurmdbd asynchronously.
	var record *slurm.AccountingRecord
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var err error
		record, err = slurmClient.JobAccounting(ctx, jobID)
		if assert.NoError(collect, err) {
			assert.Equal(collect, slurm.JobCompleted, record.State, "sacct state of batch job %s", jobID)
		}
	}, 2*time.Minute, 2*time.Second, "slurmdbd did not record batch job %s as completed", jobID)
	require.Equal(t, account, record.Account, "slurmdbd charged batch job %s to the wrong account", jobID)
	require.Equal(t, slurmUser, record.User, "slurmdbd recorded batch job %s for the wrong user", jobID)
}
