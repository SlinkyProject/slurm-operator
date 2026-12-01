// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/api/v1alpha1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	"github.com/SlinkyProject/slurm-operator/test"
)

// applyMariaDBYaml creates the MariaDB instance that Slurm accounting uses in
// namespace. The Slurm chart installs into the same namespace afterwards.
func applyMariaDBYaml(namespace string) types.Feature {
	return features.New("Ensure MariaDB instance exists for Slurm").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			requireTestNamespace(t, namespace)

			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			err = crClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
			require.True(t, err == nil || apierrors.IsAlreadyExists(err), "failed to create namespace %s: %v", namespace, err)

			manifest := filepath.Join(test.Basepath, "hack/resources/mariadb.yaml")
			output, err := exec.CommandContext(ctx, "kubectl", "apply", "--namespace", namespace, "--filename", manifest).CombinedOutput()
			require.NoError(t, err, "failed to apply MariaDB fixture in namespace %s: %s", namespace, output)

			return ctx
		}).
		Assess("Pod mariadb-0 running successfully", assessHealth(namespace, checkMariaDBHealth)).
		Feature()
}

func checkMariaDBHealth(crClient crclient.Client, ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	mariadbKey := crclient.ObjectKey{Namespace: namespace, Name: "mariadb"}
	err := crClient.Get(ctx, mariadbKey, &mariadbv1alpha1.MariaDB{})
	require.NoError(t, err, "failed to get MariaDB %s", mariadbKey)

	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "mariadb"},
	}
	err = wait.For(
		conditions.New(config.Client().Resources()).ResourceScaled(statefulSet, func(object k8s.Object) int32 {
			return object.(*appsv1.StatefulSet).Status.ReadyReplicas
		}, 1),
		append(test.ReadyPollOptions(ctx), wait.WithTimeout(10*time.Minute))...,
	)
	require.NoError(t, err,
		"timed out waiting for StatefulSet %s/%s to reach one ready replica; observed status: %s",
		statefulSet.Namespace, statefulSet.Name, test.StatusJSON(statefulSet.Status))
}
