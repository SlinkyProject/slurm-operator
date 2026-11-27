// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"
	"sigs.k8s.io/e2e-framework/third_party/helm"

	"github.com/SlinkyProject/slurm-operator/test"
)

func createSlurmHAState(namespace string) types.Feature {
	return features.New("Create Slurm HA state PVC").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			if namespace == "" || namespace == "slurm" {
				t.Fatalf("HA fixture namespace = %q, want a dedicated test namespace", namespace)
			}
			crClient, err := GetControllerRuntimeClient(config)
			if err != nil {
				t.Fatalf("failed to get controller-runtime client: %v", err)
			}
			namespaceObject := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			if err := crClient.Create(ctx, namespaceObject); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatalf("failed to create HA namespace %s: %v", namespace, err)
			}

			storageClass := "nfs"
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "slurmctld-state", Namespace: namespace},
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: &storageClass,
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("4Gi")},
					},
				},
			}
			if err := crClient.Create(ctx, pvc); err != nil {
				t.Fatalf("failed to create HA PVC %s/%s: %v", namespace, pvc.Name, err)
			}
			return ctx
		}).Feature()
}

const slurmRelease = "slurm"

// slurmImages lists the chart values that select a Slurm image, with the
// image's name in the registry chosen by --e2e-image-repo.
var slurmImages = []struct {
	value string
	image string
}{
	{"controller.slurmctld.image", "slurmctld"},
	{"controller.reconfigure.image", "slurmctld"},
	{"restapi.slurmrestd.image", "slurmrestd"},
	{"accounting.slurmdbd.image", "slurmdbd"},
	{"loginsetDefaults.login.image", "login"},
	{"nodesetDefaults.slurmd.image", "slurmd"},
}

// installSlurm installs the Slurm chart configured by slurmConfig and waits
// for every component it enables to become ready.
func installSlurm(slurmConfig test.SlurmInstallationConfig) types.Feature {
	namespace := slurmConfig.Namespace
	feature := features.New("Helm install slurm").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			requireTestNamespace(t, namespace)
			err := helm.New(config.KubeconfigFile()).RunInstall(
				helm.WithName(slurmRelease),
				helm.WithNamespace(namespace),
				helm.WithChart(filepath.Join(test.Basepath, "helm/slurm")),
				helm.WithArgs(slurmHelmArgs(slurmConfig)...),
				helm.WithWait(),
				helm.WithTimeout("10m"),
			)
			require.NoError(t, err, "failed to install the Slurm chart in namespace %s", namespace)
			return ctx
		}).
		Assess("Controller StatefulSet is ready", assessHealth(namespace, checkControllerHealth)).
		Assess("REST API Deployment is ready", assessHealth(namespace, checkRestAPIHealth)).
		Assess("NodeSet replicas are available", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			nodesetKey := crclient.ObjectKey{Namespace: namespace, Name: "slurm-worker-slinky"}
			if slurmConfig.DaemonSet {
				waitForDaemonSetReplicas(crClient, ctx, t, nodesetKey, -1)
			} else {
				checkNodeSetReplicas(crClient, ctx, t, config, nodesetKey)
			}
			return ctx
		})

	if slurmConfig.Accounting {
		feature.Assess("Accounting StatefulSet is ready", assessHealth(namespace, checkAccountingHealth))
	}
	if slurmConfig.Login {
		feature.Assess("LoginSet Deployment is ready", assessHealth(namespace, checkLoginSetHealth))
	}
	return feature.Feature()
}

// slurmHelmArgs returns the helm install arguments for slurmConfig. Helm runs
// through a shell-like parser, so values with special characters are quoted.
func slurmHelmArgs(slurmConfig test.SlurmInstallationConfig) []string {
	args := []string{
		"--values " + filepath.Join(test.Basepath, "helm/slurm/values.yaml"),
		"--set nodesets.slinky.enabled=true",
		"--set partitions.all.enabled=true",
		"--create-namespace",
	}

	if slurmConfig.Ephemeral {
		args = append(args, "--set controller.persistence.enabled=false")
	}
	if slurmConfig.Topology {
		args = append(args, "--values "+filepath.Join(test.Basepath, "test/e2e/resources/topology-values.yaml"))
	}
	if slurmConfig.Accounting {
		args = append(args, "--set 'accounting.enabled=true'")
	}
	if slurmConfig.Login || slurmConfig.Pyxis {
		args = append(args, "--set 'loginsets.slinky.enabled=true'")
	}
	if slurmConfig.Metrics {
		args = append(args,
			"--set 'controller.metrics.enabled=true'",
			"--set 'controller.metrics.serviceMonitor.enabled=true'",
		)
	}
	if slurmConfig.DaemonSet {
		args = append(args, "--set 'nodesets.slinky.scaleStrategy.mode=DaemonSet'")
	}
	if slurmConfig.Pyxis {
		args = append(args,
			`--set-json 'configFiles={"plugstack.conf":"include /usr/share/pyxis/*"}'`,
			"--set 'loginsets.slinky.login.image.repository="+test.SlurmImage.Repo+"/login-pyxis'",
			"--set 'loginsets.slinky.securityContext.privileged=true'",
			"--set 'nodesets.slinky.slurmd.image.repository="+test.SlurmImage.Repo+"/slurmd-pyxis'",
		)
	}

	if slurmConfig.HA {
		args = append(args,
			"--set 'controller.ha.enabled=true'",
			"--set 'controller.persistence.existingClaim=slurmctld-state'",
		)
	}

	for _, image := range slurmImages {
		if test.SlurmImage.Repo != "" {
			args = append(args, fmt.Sprintf("--set '%s.repository=%s/%s'", image.value, test.SlurmImage.Repo, image.image))
		}
		if test.SlurmImage.Tag != "" {
			args = append(args, fmt.Sprintf("--set '%s.tag=%s'", image.value, test.SlurmImage.Tag))
		}
	}
	return args
}

func uninstallSlurm(namespace string) types.Feature {
	return features.New("Helm uninstall slurm").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			requireTestNamespace(t, namespace)
			ctx = test.DoUninstallHelmChart(ctx, t, config, slurmRelease, namespace)
			return test.DoDeleteNamespace(ctx, t, config, namespace)
		}).Feature()
}

// upgradeSlurm preserves the fixture's images and other installation values.
func upgradeSlurm(t *testing.T, config *envconf.Config, namespace, values string) {
	t.Helper()
	valuesFile := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(valuesFile, []byte(values), 0o600))
	err := helm.New(config.KubeconfigFile()).RunUpgrade(
		helm.WithName("slurm"),
		helm.WithNamespace(namespace),
		helm.WithChart(filepath.Join(test.Basepath, "helm/slurm")),
		helm.WithArgs("--reuse-values", "--values "+valuesFile),
	)
	require.NoError(t, err, "failed to upgrade Slurm in %s", namespace)
}

// assessHealth adapts a component health check to a feature step.
func assessHealth(namespace string, check func(crclient.Client, context.Context, *testing.T, *envconf.Config, string)) features.Func {
	return func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
		crClient, err := GetControllerRuntimeClient(config)
		require.NoError(t, err, "failed to get controller-runtime client")
		check(crClient, ctx, t, config, namespace)
		return ctx
	}
}

// requireTestNamespace stops a test that would install into, modify, or delete
// the developer's Slurm release, which lives in the "slurm" namespace.
func requireTestNamespace(t *testing.T, namespace string) {
	t.Helper()
	require.NotEmpty(t, namespace, "e2e test namespace must not be empty")
	require.NotEqual(t, "slurm", namespace, "e2e tests must not touch the developer namespace")
}
