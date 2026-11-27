// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"sigs.k8s.io/e2e-framework/pkg/types"

	"github.com/SlinkyProject/slurm-operator/test"
)

// The suite does not install its cluster-wide dependencies; `make test-e2e`
// installs them before the tests run. These features only check that they are
// ready.

func testCertMgr() types.Feature {
	return deploymentsReady("Ensure cert-manager is installed", "cert-manager",
		"cert-manager", "cert-manager-cainjector", "cert-manager-webhook")
}

func testMariadbOperator() types.Feature {
	return deploymentsReady("Ensure mariadb-operator is installed", "mariadb",
		"mariadb-operator", "mariadb-operator-cert-controller", "mariadb-operator-webhook")
}

func testPrometheus() types.Feature {
	return deploymentsReady("Ensure prometheus is installed", "monitoring",
		"prometheus-kube-prometheus-operator")
}

func testSlurmOperator() types.Feature {
	return deploymentsReady("Ensure Slurm-operator is installed", test.SlinkyNamespace,
		"slurm-operator", "slurm-operator-webhook")
}
