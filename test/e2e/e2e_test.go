// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/types"

	"github.com/SlinkyProject/slurm-operator/test"
)

func parseE2EFlags(imageConfig *test.SlurmImageConfig) {
	flag.StringVar(&imageConfig.Repo, "e2e-image-repo", "ghcr.io/slinkyproject", "container registry + repo providing Slurm container images")
	flag.StringVar(&imageConfig.Tag, "e2e-image-tag", "26.05-ubuntu26.04", "image tag to use for Slurm images")
	flag.Parse()
}

// TestMain configures the environment within which all e2e-tests are run
func TestMain(m *testing.M) {
	parseE2EFlags(&test.SlurmImage)
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "slurm-operator-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "kubeconfig")
	cfg, err := test.E2EConfig(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// This also scopes direct go test invocations, including every subprocess.
	if err := os.Setenv("KUBECONFIG", path); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("HELM_KUBECONTEXT", cfg.KubeContext()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	test.Testenv = env.NewWithConfig(cfg)
	test.Basepath = test.GetBasePath()

	// launch package tests
	return test.Testenv.Run(m)
}

func TestSlurmChart(t *testing.T) {
	tests := []struct {
		name    string
		install bool
		test    bool
		// exclusive scenarios change cluster-scoped objects, such as Kubernetes
		// Node annotations or cordons, so they must not run in parallel.
		exclusive    bool
		dependencies []types.Feature
		config       test.SlurmInstallationConfig
	}{
		{
			name: "Validate Slurm-operator deployment",
			config: test.SlurmInstallationConfig{
				Namespace: "slurm",
			},
			dependencies: []types.Feature{
				testCertMgr(),
				testSlurmOperator(),
			},
		},
		{
			name:    "Install Slurm",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				Namespace: "slurm-e2e-basic",
			},
		},
		{
			name:      "Install Slurm with node cordon and topology",
			install:   true,
			test:      true,
			exclusive: true,
			config: test.SlurmInstallationConfig{
				Namespace: "slurm-e2e-topology",
				Topology:  true,
			},
		},
		{
			name:    "Install Slurm without controller persistence",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				Ephemeral: true,
				Namespace: "slurm-e2e-ephemeral",
			},
		},
		{
			name:    "Install Slurm with DaemonSet scaling",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				DaemonSet: true,
				Namespace: "slurm-e2e-daemonset",
			},
		},
		{
			name:    "Install Slurm with login",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				Login:     true,
				Namespace: "slurm-e2e-login",
			},
		},
		{
			name:    "Install Slurm with metrics",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				Metrics:   true,
				Namespace: "slurm-e2e-metrics",
			},
			dependencies: []types.Feature{
				testPrometheus(),
			},
		},
		{
			name:    "Install Slurm with Pyxis, Login, and Accounting",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				Accounting: true,
				Login:      true,
				Pyxis:      true,
				Namespace:  "slurm-e2e-pyxis-accounting",
			},
			dependencies: []types.Feature{
				testMariadbOperator(),
				applyMariaDBYaml("slurm-e2e-pyxis-accounting"),
			},
		},
		{
			name:    "Install Slurm and exercise HA mode",
			install: true,
			test:    true,
			config: test.SlurmInstallationConfig{
				HA:        true,
				Namespace: "slurm-e2e-ha",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Parallel subtests wait until every non-parallel sibling has
			// finished, so exclusive scenarios never overlap with the others.
			if !tt.exclusive {
				t.Parallel()
			}

			steps := getFeaturesFromConfig(tt.install, tt.test, tt.config, tt.dependencies)
			if len(steps) == 0 {
				t.Skip("scenario is not configured with any E2E features")
			}

			installAttempted := false
			for _, feature := range steps {
				if feature.Name() == "Helm install slurm" {
					installAttempted = true
				}
				_ = test.Testenv.Test(t, feature)
				if t.Failed() {
					test.CaptureFailureDiagnostics(
						t,
						feature.Name(),
						tt.config.Namespace,
						test.SlinkyNamespace,
					)
					break
				}
			}

			// Keep cleanup separate from the feature loop so a failed feature can
			// be diagnosed before its resources are removed.
			if installAttempted {
				_ = test.Testenv.Test(t, uninstallSlurm(tt.config.Namespace))
			}
		})
	}
}
