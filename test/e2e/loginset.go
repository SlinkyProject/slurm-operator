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

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test"
)

func checkLoginSetHealth(crClient crclient.Client, ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	// Get LoginSet CR
	loginSet := &slinkyv1beta1.LoginSet{}

	loginSetKey := crclient.ObjectKey{
		Namespace: namespace,
		Name:      "slurm-login-slinky",
	}

	err := crClient.Get(ctx, loginSetKey, loginSet)
	require.NoError(t, err, "failed to Get() loginSet using controller-runtime client")

	loginSetUID := loginSet.UID

	// Get loginSet Deployment using loginSet CR
	deploymentKey := loginSet.Key()
	deployment := &appsv1.Deployment{}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(
			collect,
			crClient.Get(ctx, deploymentKey, deployment),
			"failed to Get() deployment using controller-runtime client",
		)
	}, workloadCreateTimeout, time.Second, "timed out waiting for LoginSet Deployment %s", deploymentKey)

	// Confirm ownership of loginSet deployment
	for _, owner := range deployment.OwnerReferences {
		require.Equal(t, loginSetUID, owner.UID, "dubious ownership of deployment: %v", deployment)
	}

	// Check whether loginSet deployment is healthy
	err = wait.For(conditions.New(config.Client().Resources()).ResourceScaled(deployment, func(object k8s.Object) int32 {
		return object.(*appsv1.Deployment).Status.ReadyReplicas
	}, *deployment.Spec.Replicas), test.ReadyPollOptions(ctx)...)
	if err != nil {
		_ = crClient.Get(ctx, loginSetKey, loginSet)
		t.Fatalf(
			"timed out waiting for LoginSet Deployment %s/%s to reach %d ready replicas: %v; LoginSet status: %s; Deployment status: %s",
			deployment.Namespace,
			deployment.Name,
			*deployment.Spec.Replicas,
			err,
			test.StatusJSON(loginSet.Status),
			test.StatusJSON(deployment.Status),
		)
	}
}
