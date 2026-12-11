// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package workerbuilder

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/internal/builder/common"
)

func TestBuilder_BuildClusterWorkerService(t *testing.T) {
	type fields struct {
		client client.Client
	}
	type args struct {
		nodeset *slinkyv1beta1.NodeSet
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "default",
			fields: fields{
				client: fake.NewFakeClient(),
			},
			args: args{
				nodeset: &slinkyv1beta1.NodeSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "gpu-1",
						Namespace: "slinky",
					},
					Spec: slinkyv1beta1.NodeSetSpec{
						ControllerRef: corev1.LocalObjectReference{
							Name: "slurm",
						},
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := New(tt.fields.client)
			got, err := b.BuildClusterWorkerService(tt.args.nodeset)

			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, common.SlurmClusterWorkerServiceName(tt.args.nodeset.Spec.ControllerRef.Name), got.Name)
			require.Empty(t, got.OwnerReferences)
			require.Equal(t, corev1.ClusterIPNone, got.Spec.ClusterIP)
			require.Equal(t, ptr.To(corev1.IPFamilyPolicyPreferDualStack), got.Spec.IPFamilyPolicy)
			require.Len(t, got.Spec.Ports, 1)
			require.Equal(t, int32(common.SlurmdPort), got.Spec.Ports[0].Port)
		})
	}
}
