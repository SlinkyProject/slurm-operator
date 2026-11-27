// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/client-go/rest"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slurmclient "github.com/SlinkyProject/slurm-client/pkg/client"
	clienttoken "github.com/SlinkyProject/slurm-client/pkg/client/token"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/internal/controller/token/slurmjwt"
	"github.com/SlinkyProject/slurm-operator/test"
)

func checkRestAPIHealth(crClient crclient.Client, ctx context.Context, t *testing.T, config *envconf.Config, namespace string) {
	t.Helper()

	// Get RestAPI CR
	restapi := &slinkyv1beta1.RestApi{}

	restapiKey := crclient.ObjectKey{
		Namespace: namespace,
		Name:      "slurm",
	}

	err := crClient.Get(ctx, restapiKey, restapi)
	require.NoError(t, err, "failed to Get() restapi using controller-runtime client")

	restapiUID := restapi.UID

	// Get RestAPI Deployment using RestAPI CR
	deploymentKey := restapi.Key()
	deployment := &appsv1.Deployment{}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(
			collect,
			crClient.Get(ctx, deploymentKey, deployment),
			"failed to Get() deployment using controller-runtime client",
		)
	}, workloadCreateTimeout, time.Second, "timed out waiting for REST API Deployment %s", deploymentKey)

	// Confirm ownership of RestAPI deployment
	for _, owner := range deployment.OwnerReferences {
		require.Equal(t, restapiUID, owner.UID, "dubious ownership of deployment: %v", deployment)
	}

	// Check whether RestAPI deployment is healthy
	err = wait.For(conditions.New(config.Client().Resources()).ResourceScaled(deployment, func(object k8s.Object) int32 {
		return object.(*appsv1.Deployment).Status.ReadyReplicas
	}, *deployment.Spec.Replicas), test.ReadyPollOptions(ctx)...)
	if err != nil {
		_ = crClient.Get(ctx, restapiKey, restapi)
		t.Fatalf(
			"timed out waiting for REST API Deployment %s/%s to reach %d ready replicas: %v; REST API status: %s; Deployment status: %s",
			deployment.Namespace,
			deployment.Name,
			*deployment.Spec.Replicas,
			err,
			test.StatusJSON(restapi.Status),
			test.StatusJSON(deployment.Status),
		)
	}
}

func testSlurmRestAPI(namespace string, withAccounting bool) types.Feature {
	return features.New("Assess the functionality of the Slurm RestAPI").
		Setup(func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			return ctx
		}).
		Assess("slurmrestd container args match expectations", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			wants := []string{"-s", "openapi/slurmctld", "0.0.0.0:6820"}
			if withAccounting {
				wants = []string{"0.0.0.0:6820"}
			}

			deployment := &appsv1.Deployment{}
			require.NoError(t, config.Client().Resources().Get(ctx, "slurm-restapi", namespace, deployment), "failed to get REST API Deployment")
			require.NotEmpty(t, deployment.Spec.Template.Spec.Containers, "REST API Deployment has no containers")
			require.Equal(t, wants, deployment.Spec.Template.Spec.Containers[0].Args)

			return ctx
		}).Feature()
}

func newSlurmRESTClient(t *testing.T, config *envconf.Config, namespace string, jwtKey []byte) slurmclient.Client {
	t.Helper()
	authToken, err := slurmjwt.NewToken(jwtKey).NewSignedToken()
	require.NoError(t, err, "failed to generate Slurm auth token")
	restConfig := rest.CopyConfig(config.Client().RESTConfig())
	// HA ping also waits for the unresponsive peer's Slurm RPC timeout.
	restConfig.Timeout = 30 * time.Second
	httpClient, err := rest.HTTPClientFor(restConfig)
	require.NoError(t, err, "failed to create Kubernetes API HTTP client")
	server := fmt.Sprintf("%s/api/v1/namespaces/%s/services/http:slurm-restapi:slurmrestd/proxy",
		strings.TrimRight(restConfig.Host, "/"), namespace)
	client, err := slurmclient.NewClient(&slurmclient.Config{
		Server:        server,
		TokenProvider: clienttoken.StaticProvider(authToken),
		HTTPClient:    httpClient,
	})
	require.NoError(t, err, "failed to create Slurm REST client")
	return client
}
