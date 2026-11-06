// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package common

import (
	_ "embed"
	"os/exec"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
)

func TestInitconfOwnership(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  []string
		want string
	}{
		{name: "defaults", env: []string{}, want: "401:401"},
		{name: "custom", env: []string{"SLURM_USER_UID=1234", "SLURM_USER_GID=5678"}, want: "1234:5678"},
		{name: "zero GID", env: []string{"SLURM_USER_UID=1234", "SLURM_USER_GID=0"}, want: "1234:0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			script := strings.SplitN(initConfScript, "SLURM_MOUNT=", 2)[0]
			cmd := exec.Command("/bin/sh", "-c", script+`printf '%s:%s' "$SLURM_USER_UID" "$SLURM_USER_GID"`) //nolint:gosec // G204 - Test call
			cmd.Env = tt.env
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			require.Equal(t, tt.want, string(out))
		})
	}
}

func TestConfiglessArgs(t *testing.T) {
	tests := []struct {
		name       string
		controller *slinkyv1beta1.Controller
		want       []string
	}{
		{
			name: "singleton",
			controller: &slinkyv1beta1.Controller{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "slurm",
					Namespace: "slurm",
				},
			},
			want: []string{
				"--conf-server",
				"slurm-controller.slurm:6817",
			},
		},
		{
			name: "high availability",
			controller: &slinkyv1beta1.Controller{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "slurm",
					Namespace: "slurm",
				},
				Spec: slinkyv1beta1.ControllerSpec{
					HighAvailability: slinkyv1beta1.ControllerHighAvailability{
						Enabled: true,
						Backups: ptr.To[int32](2),
					},
				},
			},
			want: []string{
				"--conf-server",
				strings.Join([]string{
					"slurm-controller.slurm:6817",
				}, ","),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ConfiglessArgs(tt.controller)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_mergeEnvVar(t *testing.T) {
	type args struct {
		envVarList1 []corev1.EnvVar
		envVarList2 []corev1.EnvVar
		sep         string
	}
	tests := []struct {
		name string
		args args
		want []corev1.EnvVar
	}{
		{
			name: "empty",
			args: args{},
			want: []corev1.EnvVar{},
		},
		{
			name: "list 1",
			args: args{
				envVarList1: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
				},
				envVarList2: []corev1.EnvVar{},
				sep:         ",",
			},
			want: []corev1.EnvVar{
				{Name: "foo", Value: "bar"},
			},
		},
		{
			name: "list 2",
			args: args{
				envVarList1: []corev1.EnvVar{},
				envVarList2: []corev1.EnvVar{
					{Name: "fizz", Value: "buzz"},
				},
				sep: ",",
			},
			want: []corev1.EnvVar{
				{Name: "fizz", Value: "buzz"},
			},
		},
		{
			name: "both",
			args: args{
				envVarList1: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
				},
				envVarList2: []corev1.EnvVar{
					{Name: "fizz", Value: "buzz"},
				},
				sep: ",",
			},
			want: []corev1.EnvVar{
				{Name: "fizz", Value: "buzz"},
				{Name: "foo", Value: "bar"},
			},
		},
		{
			name: "append",
			args: args{
				envVarList1: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
					{Name: "fizz", Value: "buzz"},
				},
				envVarList2: []corev1.EnvVar{
					{Name: "foo", Value: "baz"},
				},
				sep: ",",
			},
			want: []corev1.EnvVar{
				{Name: "fizz", Value: "buzz"},
				{Name: "foo", Value: "bar,baz"},
			},
		},
		{
			name: "overwrite",
			args: args{
				envVarList1: []corev1.EnvVar{
					{Name: "foo", Value: "bar"},
					{Name: "foo", ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "config",
							},
							Key: "key",
						},
					}},
				},
				envVarList2: []corev1.EnvVar{
					{Name: "fizz", Value: "buzz"},
					{Name: "foo", ValueFrom: &corev1.EnvVarSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "config",
							},
							Key: "key",
						},
					}},
				},
				sep: ",",
			},
			want: []corev1.EnvVar{
				{Name: "fizz", Value: "buzz"},
				{Name: "foo", ValueFrom: &corev1.EnvVarSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "config",
						},
						Key: "key",
					},
				}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MergeEnvVar(tt.args.envVarList1, tt.args.envVarList2, tt.args.sep)
			sort.SliceStable(got, func(i, j int) bool {
				item1 := got[i]
				item2 := got[j]
				return item1.Name < item2.Name
			})
			sort.SliceStable(tt.want, func(i, j int) bool {
				item1 := tt.want[i]
				item2 := tt.want[j]
				return item1.Name < item2.Name
			})

			require.Equal(t, tt.want, got)
		})
	}
}

func TestCommonBuilder_GetContainerResourceLimits(t *testing.T) {
	client := fake.NewFakeClient()

	cpu1, err := resource.ParseQuantity("1")
	require.NoError(t, err)

	mem1g, err := resource.ParseQuantity("1Gi")
	require.NoError(t, err)

	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		container corev1.Container
		want      int64
		want2     int64
	}{
		{
			name:      "default",
			container: corev1.Container{},
			want:      0,
			want2:     0,
		},
		{
			name: "limits set",
			container: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"cpu":    cpu1,
						"memory": mem1g,
					},
				},
			},
			want:  1,
			want2: 1073741824,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := New(client)
			got, got2 := b.GetContainerResourceLimits(tt.container)

			require.Equal(t, tt.want, got)
			require.Equal(t, tt.want2, got2)
		})
	}
}

func TestCommonBuilder_GetPodResourceLimits(t *testing.T) {
	client := fake.NewFakeClient()

	cpu1, err := resource.ParseQuantity("1")
	require.NoError(t, err)

	mem1g, err := resource.ParseQuantity("1Gi")
	require.NoError(t, err)

	tests := []struct {
		name  string // description of this test case
		pod   corev1.PodSpec
		want  int64
		want2 int64
	}{
		{
			name:  "default",
			pod:   corev1.PodSpec{},
			want:  0,
			want2: 0,
		},
		{
			name: "limits set",
			pod: corev1.PodSpec{
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"cpu":    cpu1,
						"memory": mem1g,
					},
				},
			},
			want:  1,
			want2: 1073741824,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := New(client)
			got, got2 := b.GetPodResourceLimits(tt.pod)

			require.Equal(t, tt.want, got)
			require.Equal(t, tt.want2, got2)
		})
	}
}

func Test_BuildMergedConfig(t *testing.T) {
	tests := []struct {
		name            string
		confRaw         string
		mergeParameters map[string][]string
		want            string
	}{
		{
			name:            "empty",
			confRaw:         ``,
			mergeParameters: make(map[string][]string),
			want:            ``,
		},
		{
			name:    "empty, with mergeParams",
			confRaw: ``,
			mergeParameters: map[string][]string{
				"Foo": {"bar", "baz"},
			},
			want: ``,
		},
		{
			name:    "merge with mergeParams",
			confRaw: `Foo=fizz,buzz`,
			mergeParameters: map[string][]string{
				"Foo": {"bar", "baz"},
			},
			want: `Foo=bar,baz,buzz,fizz`,
		},
		{
			name:    "trailing comma",
			confRaw: `Foo=fizz,buzz,`,
			mergeParameters: map[string][]string{
				"Foo": {"bar", "baz"},
			},
			want: `Foo=bar,baz,buzz,fizz`,
		},
		{
			name:    "merge, with overlap",
			confRaw: `Foo=fizz,overlap,buzz`,
			mergeParameters: map[string][]string{
				"Foo": {"bar", "overlap", "baz"},
			},
			want: `Foo=bar,baz,buzz,fizz,overlap`,
		},
		{
			name: "merge multiple, with overlap",
			confRaw: `Stuff0=junk
Foo=bar,overlap
Stuff1=junk
Fizz=buzz,overlap
Stuff2=junk`,
			mergeParameters: map[string][]string{
				"Foo":   {"thing", "overlap"},
				"Fizz":  {"thing", "overlap"},
				"Other": {"thing"},
			},
			want: `Fizz=buzz,overlap,thing
Foo=bar,overlap,thing`,
		},
		{
			name: "overlap, mixed case",
			confRaw: `Stuff0=junk
foo=bar,overlap
Stuff1=junk
fizz=buzz,overlap
Stuff2=junk`,
			mergeParameters: map[string][]string{
				"Foo":   {"Thing", "Overlap"},
				"Fizz":  {"Thing", "Overlap"},
				"Other": {"Thing"},
			},
			want: `Fizz=Overlap,Thing,buzz
Foo=Overlap,Thing,bar`,
		},
		{
			name:    "kv parameters",
			confRaw: `Foo=bar,opt=1`,
			mergeParameters: map[string][]string{
				"Foo": {"this", "that=2"},
			},
			want: `Foo=bar,opt=1,that=2,this`,
		},
		{
			name:    "kv parameters overlap",
			confRaw: `Foo=overlap=1`,
			mergeParameters: map[string][]string{
				"Foo": {"overlap=0"},
			},
			want: `Foo=overlap=0`,
		},
		{
			name: "comments",
			confRaw: `#
## HEADER
Foo=bar # comment
# Foo=bar1`,
			mergeParameters: map[string][]string{
				"Foo": {"opt"},
			},
			want: `Foo=bar,opt`,
		},
		{
			name: "duplicate kv",
			confRaw: `Foo=bar0
Foo=bar1`,
			mergeParameters: map[string][]string{
				"Foo": {"opt"},
			},
			want: `Foo=bar1,opt`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, BuildMergedConfig(tt.confRaw, tt.mergeParameters))
		})
	}
}

func Test_parseSlurmConfKV(t *testing.T) {
	tests := []struct {
		name    string
		confRaw string
		want    map[string]string
	}{
		{
			name:    "empty",
			confRaw: "",
			want:    map[string]string{},
		},
		{
			name: "lines",
			confRaw: `Foo=Bar
fizz=buzz`,
			want: map[string]string{
				"foo":  "Bar",
				"fizz": "buzz",
			},
		},
		{
			name: "comments",
			confRaw: `Foo=Bar
# test
fizz=buzz # comment`,
			want: map[string]string{
				"foo":  "Bar",
				"fizz": "buzz",
			},
		},
		{
			name: "last duplicate key wins",
			confRaw: `Foo=first
# ignored
Foo=second`,
			want: map[string]string{
				"foo": "second",
			},
		},
		{
			name:    "has a comment",
			confRaw: `Foo=bar #notpartofvalue`,
			want: map[string]string{
				"foo": "bar",
			},
		},
		{
			name: "backslash continuation",
			confRaw: `Foo=opt0,\
opt1`,
			want: map[string]string{
				"foo": "opt0,opt1",
			},
		},
		{
			name: "backslash continuation chained",
			confRaw: `Foo=a,\
b,\
c`,
			want: map[string]string{
				"foo": "a,b,c",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, parseSlurmConfKV(tt.confRaw))
		})
	}
}

func Test_parseKVKey(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want string
	}{
		{
			name: "empty",
			s:    "",
			want: "",
		},
		{
			name: "kv",
			s:    "foo=bar",
			want: "foo",
		},
		{
			name: "titlecase",
			s:    "FooOpt=bar",
			want: "fooopt",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, parseKVKey(tt.s))
		})
	}
}
