// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	slurmapi "github.com/SlinkyProject/slurm-client/api/v0044"
	slurmclient "github.com/SlinkyProject/slurm-client/pkg/client"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/test/k8sutils"
)

func testSlurmJWTKeyRotation(namespace string) types.Feature {
	return features.New("Assess Slurm JWT signing key rotation").
		Assess("referenced JWT Secret updates refresh the Slurm client", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			crClient, err := GetControllerRuntimeClient(config)
			require.NoError(t, err, "failed to get controller-runtime client")

			controller := &slinkyv1beta1.Controller{}
			controllerKey := crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm",
			}
			require.NoError(t, crClient.Get(ctx, controllerKey, controller), "failed to get Controller")

			jwtKeyRef := controller.AuthJwtRef()
			secretKey := crclient.ObjectKey{
				Namespace: controller.Namespace,
				Name:      jwtKeyRef.Name,
			}
			jwtSecret := &corev1.Secret{}
			require.NoError(t, crClient.Get(ctx, secretKey, jwtSecret), "failed to get JWT Secret")

			// The chart-generated Secret is immutable. Recreate it once with the
			// same data so the test can exercise a real Secret Update event.
			if jwtSecret.Immutable != nil && *jwtSecret.Immutable {
				mutableSecret := jwtSecret.DeepCopy()
				mutableSecret.ResourceVersion = ""
				mutableSecret.UID = ""
				mutableSecret.CreationTimestamp = metav1.Time{}
				mutableSecret.DeletionTimestamp = nil
				mutableSecret.DeletionGracePeriodSeconds = nil
				mutableSecret.ManagedFields = nil
				mutableSecret.Immutable = nil

				require.NoError(t, crClient.Delete(ctx, jwtSecret), "failed to delete immutable JWT Secret")
				require.Eventually(t, func() bool {
					current := &corev1.Secret{}
					return apierrors.IsNotFound(crClient.Get(ctx, secretKey, current))
				}, 30*time.Second, 500*time.Millisecond, "timed out waiting for immutable JWT Secret deletion")
				require.NoError(t, crClient.Create(ctx, mutableSecret), "failed to recreate mutable JWT Secret")
			}

			// Capture the current slurmctld pod. Updating the key should replace it
			// so Slurm and the operator both begin using the new signing key.
			controllerPodKey := crclient.ObjectKey{
				Namespace: namespace,
				Name:      "slurm-controller-0",
			}
			oldControllerPod := &corev1.Pod{}
			require.NoError(t, crClient.Get(ctx, controllerPodKey, oldControllerPod), "failed to get slurmctld pod")

			randomKey := make([]byte, 64)
			_, err = rand.Read(randomKey)
			require.NoError(t, err, "failed to generate rotated JWT signing key")

			jwtSecret = &corev1.Secret{}
			require.NoError(t, crClient.Get(ctx, secretKey, jwtSecret), "failed to get mutable JWT Secret")
			jwtSecret.Data[jwtKeyRef.Key] = []byte(hex.EncodeToString(randomKey))
			require.NoError(t, crClient.Update(ctx, jwtSecret), "failed to update JWT Secret")

			require.Eventually(t, func() bool {
				current := &corev1.Pod{}
				if err := crClient.Get(ctx, controllerPodKey, current); err != nil {
					return false
				}
				return current.UID != oldControllerPod.UID && k8sutils.PodReady(current)
			}, 2*time.Minute, 2*time.Second, "timed out waiting for slurmctld to adopt the rotated JWT key")

			operatorClient := newSlurmRESTClient(t, config, namespace, jwtSecret.Data[jwtKeyRef.Key])

			require.Eventually(t, func() bool {
				pings := &slurmapi.V0044ControllerPingObjectList{}
				err := operatorClient.List(ctx, pings, &slurmclient.ListOptions{SkipCache: true})
				return err == nil
			}, 2*time.Minute, 2*time.Second, "timed out waiting for a controller ping using the rotated JWT key")

			return ctx
		}).Feature()
}
