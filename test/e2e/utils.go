// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test"
)

// workloadCreateTimeout bounds how long the health checks wait for the
// operator to create a component's StatefulSet or Deployment. The operator
// reconciles each kind of object with a few workers, and a sync for a cluster
// whose Slurm API is not up yet can block for 30 seconds, so with every
// scenario installing at once a new object can wait in the queue for longer.
const workloadCreateTimeout = 3 * time.Minute

func getFeaturesFromConfig(install bool, runTests bool, config test.SlurmInstallationConfig, beforeSteps []types.Feature) []types.Feature {
	steps := beforeSteps
	if config.HA {
		steps = append([]types.Feature{createSlurmHAState(config.Namespace)}, steps...)
	}

	if install {
		steps = append(steps, installSlurm(config))
	}
	if runTests {
		if config.Topology {
			// These features cordon and annotate Kubernetes Nodes, which every
			// scenario shares, so their scenario runs them and nothing else.
			steps = append(steps, testSlurmNodeSetDaemonCordon(config.Namespace))
			steps = append(steps, testSlurmNodeSetTopologySync(config.Namespace))
			steps = append(steps, testSlurmNodeSetCordonKeepsSlurmDrain(config.Namespace))
			return steps
		}

		basic := !config.Accounting && !config.DaemonSet && !config.Login && !config.Metrics && !config.Pyxis && !config.HA && !config.Ephemeral

		if config.HA {
			steps = append(steps, testSlurmHA(config.Namespace))
			steps = append(steps, waitForSlurmSettledAfterHA(config.Namespace))
		}
		if config.DaemonSet {
			steps = append(steps, testSlurmRestAPI(config.Namespace, config.Accounting))
			steps = append(steps, testSlurmDaemonSet(config.Namespace))
		} else {
			if config.Ephemeral {
				steps = append(steps, testSlurmControllerEphemeral(config.Namespace))
			} else if !config.HA {
				steps = append(steps, testSlurmController(config.Namespace))
			}
			steps = append(steps, testSlurmRestAPI(config.Namespace, config.Accounting))
			steps = append(steps, testSlurmNodeSet(config.Namespace, basic))
		}

		if basic {
			steps = append(steps, testSlurmControllerReconfigure(config.Namespace))
			steps = append(steps, testSlurmJWTKeyRotation(config.Namespace))
		}

		if config.Metrics {
			steps = append(steps, testSlurmMetrics(config.Namespace))
		}

		if config.Accounting {
			steps = append(steps, testSlurmAccounting(config.Namespace))
		}
	}

	return steps
}

func GetControllerRuntimeClient(config *envconf.Config) (crclient.Client, error) {
	var scheme = k8sruntime.NewScheme()
	err := slinkyv1beta1.AddToScheme(scheme)
	if err != nil {
		return nil, err
	}
	err = appsv1.AddToScheme(scheme)
	if err != nil {
		return nil, err
	}
	err = corev1.AddToScheme(scheme)
	if err != nil {
		return nil, err
	}

	err = mariadbv1alpha1.AddToScheme(scheme)
	if err != nil {
		return nil, err
	}

	return klient.NewControllerRuntimeClient(config.Client().RESTConfig(), scheme)
}

// deploymentsReady returns a feature that checks each Deployment in namespace
// is ready.
func deploymentsReady(name, namespace string, deployments ...string) types.Feature {
	feature := features.New(name)
	for _, deployment := range deployments {
		feature.Assess("Deployment "+deployment+" is ready", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			return test.CheckDeploymentStatus(ctx, t, config, deployment, namespace)
		})
	}
	return feature.Feature()
}
