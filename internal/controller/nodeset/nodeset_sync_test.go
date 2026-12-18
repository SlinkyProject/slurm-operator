// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package nodeset

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	kubecontroller "k8s.io/kubernetes/pkg/controller"
	"k8s.io/kubernetes/pkg/controller/history"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	slurmapi "github.com/SlinkyProject/slurm-client/api/v0044"
	slurmclient "github.com/SlinkyProject/slurm-client/pkg/client"
	sinterceptor "github.com/SlinkyProject/slurm-client/pkg/client/interceptor"
	slurmerrors "github.com/SlinkyProject/slurm-client/pkg/errors"
	slurmobject "github.com/SlinkyProject/slurm-client/pkg/object"
	slurmutils "github.com/SlinkyProject/slurm-client/pkg/utils"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/internal/builder/labels"
	builder "github.com/SlinkyProject/slurm-operator/internal/builder/workerbuilder"
	"github.com/SlinkyProject/slurm-operator/internal/clientmap"
	"github.com/SlinkyProject/slurm-operator/internal/controller/nodeset/podcontrol"
	"github.com/SlinkyProject/slurm-operator/internal/controller/nodeset/slurmcontrol"
	nodesetutils "github.com/SlinkyProject/slurm-operator/internal/controller/nodeset/utils"
	"github.com/SlinkyProject/slurm-operator/internal/defaults"
	eventutils "github.com/SlinkyProject/slurm-operator/internal/events"
	"github.com/SlinkyProject/slurm-operator/internal/utils/historycontrol"
	"github.com/SlinkyProject/slurm-operator/internal/utils/podinfo"
	"github.com/SlinkyProject/slurm-operator/internal/utils/podutils"
	"github.com/SlinkyProject/slurm-operator/internal/utils/structutils"
	"github.com/SlinkyProject/slurm-operator/internal/utils/testutils"
)

func newNodeSetController(client client.Client, clientMap *clientmap.ClientMap) *NodeSetReconciler {
	eventRecorder := events.NewFakeRecorder(10)
	r := &NodeSetReconciler{
		Client:         client,
		Scheme:         client.Scheme(),
		ClientMap:      clientMap,
		builder:        builder.New(client),
		eventRecorder:  eventRecorder,
		historyControl: historycontrol.NewHistoryControl(client),
		podControl:     podcontrol.NewPodControl(client, eventRecorder),
		slurmControl:   slurmcontrol.NewSlurmControl(clientMap),
		expectations:   kubecontroller.NewUIDTrackingControllerExpectations(kubecontroller.NewControllerExpectations()),
	}
	return r
}

func newNodeSetControllerWithPropagatedNodeConditions(
	client client.Client,
	clientMap *clientmap.ClientMap,
	propagated []corev1.NodeConditionType,
) *NodeSetReconciler {
	r := newNodeSetController(client, clientMap)
	r.propagatedNodeConditions = propagated
	return r
}

func newNodeSet(name, controllerName string, replicas int32) *slinkyv1beta1.NodeSet {
	return &slinkyv1beta1.NodeSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      name,
		},
		Spec: slinkyv1beta1.NodeSetSpec{
			ControllerRef: corev1.LocalObjectReference{
				Name: controllerName,
			},
			Replicas: new(replicas),
			ScaleStrategy: slinkyv1beta1.NodeSetScaleStrategy{
				Mode: slinkyv1beta1.ScalingModeStatefulset,
			},
			Template: slinkyv1beta1.PodTemplate{
				Metadata: slinkyv1beta1.Metadata{
					Labels: map[string]string{
						"foo": "bar",
					},
				},
			},
			Slurmd: slinkyv1beta1.ContainerWrapper{
				Container: corev1.Container{
					Image: "slurmd",
				},
			},
			ExtraConf: "Weight=10",
			LogFile: slinkyv1beta1.ContainerWrapper{
				Container: corev1.Container{
					Image: "alpine",
				},
			},
		},
	}
}

func newNodeSetPodWithStatus(
	nodeset *slinkyv1beta1.NodeSet,
	controller *slinkyv1beta1.Controller,
	ordinal int,
	podPhase corev1.PodPhase,
	podConditions []corev1.PodConditionType,
) *corev1.Pod {
	pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, ordinal, "")
	pod.Status.Phase = podPhase
	for _, condType := range podConditions {
		condition := corev1.PodCondition{
			Type:   condType,
			Status: corev1.ConditionTrue,
		}
		pod.Status.Conditions = append(pod.Status.Conditions, condition)
	}
	return pod
}

func newClientMap(controllerName string, client slurmclient.Client) *clientmap.ClientMap {
	cm := clientmap.NewClientMap()
	key := types.NamespacedName{
		Namespace: corev1.NamespaceDefault,
		Name:      controllerName,
	}
	cm.Add(key, client)
	return cm
}

// newFakeClientReservationOutage returns a Slurm client whose reservation
// lookups fail for as long as failing is true.
func newFakeClientReservationOutage(failing *atomic.Bool, initObjLists ...slurmobject.ObjectList) slurmclient.Client {
	base := newFakeClientList(sinterceptor.Funcs{}, initObjLists...)
	return sinterceptor.NewClient(base, sinterceptor.Funcs{
		Get: func(ctx context.Context, key slurmobject.ObjectKey, obj slurmobject.Object, opts ...slurmclient.GetOption) error {
			if _, ok := obj.(*slurmapi.V0044ReservationInfo); ok && failing.Load() {
				return errors.New(http.StatusText(http.StatusBadGateway))
			}
			return base.Get(ctx, key, obj, opts...)
		},
	})
}

func newDaemonPodForNodeSet(name, nodeName string, nodeset *slinkyv1beta1.NodeSet) *corev1.Pod {
	ns := corev1.NamespaceDefault
	if nodeset != nil {
		ns = nodeset.Namespace
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels: map[string]string{
				slinkyv1beta1.LabelNodeSetPodHostname: nodeName,
				slinkyv1beta1.LabelNodeSetScalingMode: string(slinkyv1beta1.ScalingModeDaemonset),
			},
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
		},
	}
	if nodeset != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(nodeset, slinkyv1beta1.NodeSetGVK)}
	}
	return pod
}

func newNodeSetPodSlurmNode(pod *corev1.Pod) *slurmapi.V0044Node {
	node := &slurmapi.V0044Node{
		Name: ptr.To(pod.GetName()),
	}
	switch {
	case podutils.IsPending(pod):
		node.State = nil
	default:
		node.State = ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE})
	}
	return node
}

func makePodCreated(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Phase = corev1.PodPending
	return pod
}

func makePodHealthy(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Phase = corev1.PodRunning
	podCond := corev1.PodCondition{
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}
	pod.Status.Conditions = append(pod.Status.Conditions, podCond)
	return pod
}

func makePodRunningNotReady(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Phase = corev1.PodRunning
	return pod
}

func TestNodeSetReconciler_syncReservationFinalizer(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	ctx := context.Background()
	nonZeroReservation := &slurmapi.V0044ReservationInfo{}

	// Configure times for testing
	now, err := time.Parse(time.RFC3339, "2026-03-04T00:00:00Z")
	require.NoError(t, err)
	startTime := now.Unix()
	endTime := now.Add(time.Hour).Unix()

	nodeList := &slurmapi.V0044NodeObjectList{}
	reservationList := &slurmapi.V0044ReservationInfoObjectList{
		Items: []slurmapi.V0044ReservationInfo{
			{

				Name:      ptr.To("SlurmOperatorMaint-foo"),
				StartTime: &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(startTime), Set: ptr.To(true)},
				EndTime:   &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(endTime), Set: ptr.To(true)},
			},
		},
	}
	sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
	clientMap := newClientMap(controller.Name, sclient)

	sclientWithRes := newFakeClientList(sinterceptor.Funcs{}, nodeList, reservationList)
	clientMapWithRes := newClientMap(controller.Name, sclientWithRes)

	failing := &atomic.Bool{}
	failing.Store(true)
	sclientOutage := newFakeClientReservationOutage(failing, nodeList, reservationList)
	clientMapOutage := newClientMap(controller.Name, sclientOutage)

	type fields struct {
		slurmControl slurmcontrol.SlurmControlInterface
	}
	type args struct {
		nodeset    *slinkyv1beta1.NodeSet
		controller *slinkyv1beta1.Controller
		getRes     *slurmapi.V0044ReservationInfo
	}
	tests := []struct {
		name           string
		fields         fields
		args           args
		wantErr        bool
		wantFinalizers []string
	}{
		{
			name: "controller not found removes reservation finalizer",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMap),
			},
			args: args{

				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation, "other.finalizer/test"}
					return ns
				}(),
			},
			wantErr:        false,
			wantFinalizers: []string{"other.finalizer/test"},
		},
		{
			name: "GetReservationForNodeSet error",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMap),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
					return ns
				}(),
				controller: controller,
				getRes:     nonZeroReservation,
			},
			wantErr: false,
		},
		{
			name: "no reservation removes reservation finalizer",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMap),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
					return ns
				}(),
				controller: controller,
			},
			wantErr:        false,
			wantFinalizers: nil,
		},
		{
			name: "deleting with reservation removes finalizer",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMapWithRes),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
					now := metav1.Now()
					ns.DeletionTimestamp = &now
					return ns
				}(),
				controller: controller,
			},
			wantErr:        false,
			wantFinalizers: nil,
		},
		{
			name: "no finalizer skips reservation lookup",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMapOutage),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{"other.finalizer/test"}
					now := metav1.Now()
					ns.DeletionTimestamp = &now
					return ns
				}(),
				controller: controller,
			},
			wantErr:        false,
			wantFinalizers: []string{"other.finalizer/test"},
		},
		{
			name: "active NodeSet keeps finalizer on reservation lookup error",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMapOutage),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
					return ns
				}(),
				controller: controller,
			},
			wantErr:        false,
			wantFinalizers: []string{slinkyv1beta1.FinalizerNodeSetReservation},
		},
		{
			name: "active NodeSet without Slurm client removes finalizer",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientmap.NewClientMap()),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
					return ns
				}(),
				controller: controller,
			},
			wantErr:        false,
			wantFinalizers: nil,
		},
		{
			name: "deleting NodeSet without Slurm client removes finalizer",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientmap.NewClientMap()),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
					now := metav1.Now()
					ns.DeletionTimestamp = &now
					return ns
				}(),
				controller: controller,
			},
			wantErr:        false,
			wantFinalizers: nil,
		},
		{
			name: "deleting NodeSet returns reservation lookup error",
			fields: fields{
				slurmControl: slurmcontrol.NewSlurmControl(clientMapOutage),
			},
			args: args{
				nodeset: func() *slinkyv1beta1.NodeSet {
					ns := newNodeSet("foo", controller.Name, 2)
					ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
					now := metav1.Now()
					ns.DeletionTimestamp = &now
					return ns
				}(),
				controller: controller,
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var client client.Client

			switch {
			case tt.args.controller != nil && tt.args.nodeset != nil:
				client = fake.NewFakeClient(tt.args.controller.DeepCopy(), tt.args.nodeset.DeepCopy())
			case tt.args.controller != nil && tt.args.nodeset == nil:
				client = fake.NewFakeClient(tt.args.controller.DeepCopy())
			case tt.args.controller == nil && tt.args.nodeset != nil:
				client = fake.NewFakeClient(tt.args.nodeset.DeepCopy())
			default:
				client = fake.NewFakeClient()
			}

			r := newNodeSetController(client, nil)
			r.slurmControl = tt.fields.slurmControl
			err := r.syncReservationFinalizer(ctx, tt.args.nodeset)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			gotFinalizers := slices.Clone(tt.args.nodeset.Finalizers)
			slices.Sort(gotFinalizers)
			want := slices.Clone(tt.wantFinalizers)
			slices.Sort(want)
			require.Equal(t, want, gotFinalizers)
		})
	}
}

func TestNodeSetReconciler_adoptOrphanRevisions(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	type fields struct {
		Client client.Client
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "No revisions",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 2),
			},
			wantErr: false,
		},
		{
			name: "Adopt the revision",
			fields: fields{
				Client: fake.NewFakeClient(newNodeSet("foo", controller.Name, 2), &appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "foo-00000",
						Labels: map[string]string{
							"foo": "bar",
						},
					},
				}),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 2),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			err := r.adoptOrphanRevisions(tt.args.ctx, tt.args.nodeset)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNodeSetReconciler_doAdoptOrphanRevisions(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	type fields struct {
		Client client.Client
	}
	type args struct {
		nodeset   *slinkyv1beta1.NodeSet
		revisions []*appsv1.ControllerRevision
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "No revisions",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				nodeset:   newNodeSet("foo", controller.Name, 2),
				revisions: []*appsv1.ControllerRevision{},
			},
			wantErr: false,
		},
		{
			name: "Adopt revision",
			fields: fields{
				Client: fake.NewFakeClient(&appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "foo-00000",
						Labels: map[string]string{
							"foo": "bar",
						},
					},
				}),
			},
			args: args{
				nodeset: newNodeSet("foo", controller.Name, 2),
				revisions: []*appsv1.ControllerRevision{
					{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: corev1.NamespaceDefault,
							Name:      "foo-00000",
							Labels: map[string]string{
								"foo": "bar",
							},
						},
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			err := r.doAdoptOrphanRevisions(tt.args.nodeset, tt.args.revisions)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNodeSetReconciler_listRevisions(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	type fields struct {
		Client client.Client
		Scheme *runtime.Scheme
	}
	type args struct {
		nodeset *slinkyv1beta1.NodeSet
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    []*appsv1.ControllerRevision
		wantErr bool
	}{
		{
			name: "Empty",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				nodeset: newNodeSet("foo", controller.Name, 2),
			},
			want:    []*appsv1.ControllerRevision{},
			wantErr: false,
		},
		{
			name: "Has revisions",
			fields: fields{
				Client: fake.NewFakeClient(&appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "foo-00000",
						Labels:    labels.NewBuilder().WithWorkerSelectorLabels(newNodeSet("foo", controller.Name, 2)).Build(),
					},
				}),
			},
			args: args{
				nodeset: newNodeSet("foo", controller.Name, 2),
			},
			want: []*appsv1.ControllerRevision{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:       corev1.NamespaceDefault,
						Name:            "foo-00000",
						Labels:          labels.NewBuilder().WithWorkerSelectorLabels(newNodeSet("foo", controller.Name, 2)).Build(),
						ResourceVersion: "999",
					},
				},
			},
			wantErr: false,
		},
		{
			name: "No matching labels",
			fields: fields{
				Client: fake.NewFakeClient(&appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "foo-00000",
					},
				}),
			},
			args: args{
				nodeset: newNodeSet("foo", controller.Name, 2),
			},
			want:    []*appsv1.ControllerRevision{},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			got, err := r.listRevisions(tt.args.nodeset)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, apiequality.Semantic.DeepEqual(got, tt.want), "NodeSetReconciler.listRevisions() = %v, want %v", got, tt.want)
		})
	}
}

func TestNodeSetReconciler_getNodeSetPods(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 2)
	type fields struct {
		Client client.Client
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    []string
		wantErr bool
	}{
		{
			name: "selector match",
			fields: fields{
				Client: fake.NewFakeClient(
					nodeset.DeepCopy(),
					nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, ""),
					&corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name: "blank",
						},
					}),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
			},
			want:    []string{klog.KObj(nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")).String()},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			got, err := r.getNodeSetPods(tt.args.ctx, tt.args.nodeset)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			gotPodNames := make([]string, len(got))
			for i, pod := range got {
				gotPodNames[i] = klog.KObj(pod).String()
			}
			require.Equal(t, tt.want, gotPodNames)
		})
	}
}

// TestNodeSetReconciler_Sync_DeletionStillSyncsStatus guards against regressing to an
// early exit on DeletionTimestamp that skips syncStatus (see commit b63e603e, which
// added that early exit for the accounting/controller/restapi/token controllers but
// swept nodeset up too, even though nodeset must keep syncing status -- e.g. while
// FinalizerNodeSetReservation holds the object -- until it's actually removed).
func TestNodeSetReconciler_Sync_DeletionStillSyncsStatus(t *testing.T) {
	now := metav1.Now()
	nodeset := newNodeSet("foo", "slurm", 0)
	nodeset.Generation = 5
	nodeset.DeletionTimestamp = &now
	nodeset.Finalizers = []string{"test.slinky.slurm.net/keep-alive"}

	fakeClient := fake.NewClientBuilder().WithRuntimeObjects(nodeset).WithStatusSubresource(nodeset).Build()
	r := newNodeSetController(fakeClient, clientmap.NewClientMap())

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(nodeset)}
	require.NoError(t, r.Sync(context.TODO(), req))

	got := &slinkyv1beta1.NodeSet{}
	require.NoError(t, fakeClient.Get(context.TODO(), client.ObjectKeyFromObject(nodeset), got))
	require.Equal(t, nodeset.Generation, got.Status.ObservedGeneration,
		"status must still be synced while a NodeSet is terminating")
}

// A reservation API outage must not hold back pod scaling or status updates of
// an active NodeSet, and reconciliation must recover once the API is back.
func TestNodeSetReconciler_Sync_ReservationOutage(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	tests := []struct {
		name           string
		nodeset        *slinkyv1beta1.NodeSet
		wantOutageErr  bool
		wantFinalizers []string
	}{
		{
			name:    "NodeSet without reservation is unaffected",
			nodeset: newNodeSet("foo", controller.Name, 2),
		},
		{
			name: "NodeSet with reservation reports the error but still scales",
			nodeset: func() *slinkyv1beta1.NodeSet {
				ns := newNodeSet("foo", controller.Name, 2)
				ns.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
				ns.Spec.UpdateStrategy.ScheduledUpdate = slinkyv1beta1.ScheduledUpdateNodeSetStrategy{
					StartTime: metav1.Now(),
					Duration:  metav1.Duration{Duration: time.Minute},
				}
				ns.Finalizers = []string{slinkyv1beta1.FinalizerNodeSetReservation}
				return ns
			}(),
			wantOutageErr:  true,
			wantFinalizers: []string{slinkyv1beta1.FinalizerNodeSetReservation},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			nodeset := tt.nodeset.DeepCopy()
			nodeset.Generation = 2
			nodeset.Status.ObservedGeneration = 1

			kubeClient := fake.NewClientBuilder().
				WithRuntimeObjects(controller.DeepCopy(), nodeset).
				WithStatusSubresource(nodeset).
				Build()
			failing := &atomic.Bool{}
			failing.Store(true)
			sclient := newFakeClientReservationOutage(failing, &slurmapi.V0044NodeObjectList{})
			r := newNodeSetController(kubeClient, newClientMap(controller.Name, sclient))
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(nodeset)}

			err := r.Sync(ctx, req)
			if tt.wantOutageErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			podList := &corev1.PodList{}
			require.NoError(t, kubeClient.List(ctx, podList, client.InNamespace(nodeset.Namespace)))
			require.Len(t, podList.Items, 2, "pods must scale up during a reservation API outage")

			got := &slinkyv1beta1.NodeSet{}
			require.NoError(t, kubeClient.Get(ctx, req.NamespacedName, got))
			require.Equal(t, nodeset.Generation, got.Status.ObservedGeneration,
				"status must be synced during a reservation API outage")
			require.Equal(t, tt.wantFinalizers, got.Finalizers)

			failing.Store(false)
			require.NoError(t, r.Sync(ctx, req), "Sync must recover with the reservation API")
		})
	}
}

func TestNodeSetReconciler_syncSlurmReservation(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	reservationList := &slurmapi.V0044ReservationInfoObjectList{
		Items: []slurmapi.V0044ReservationInfo{
			{Name: ptr.To("SlurmOperatorMaint-foo")},
		},
	}
	tests := []struct {
		name            string
		finalizers      []string
		failing         bool
		noClient        bool
		wantErr         bool
		wantFinalizers  []string
		wantReservation bool
	}{
		{
			name:            "no finalizer skips reservation lookup",
			failing:         true,
			wantReservation: true,
		},
		{
			name:            "no Slurm client removes finalizer",
			finalizers:      []string{slinkyv1beta1.FinalizerNodeSetReservation},
			noClient:        true,
			wantReservation: true,
		},
		{
			name:            "finalizer keeps protecting cleanup on reservation lookup error",
			finalizers:      []string{slinkyv1beta1.FinalizerNodeSetReservation},
			failing:         true,
			wantErr:         true,
			wantFinalizers:  []string{slinkyv1beta1.FinalizerNodeSetReservation},
			wantReservation: true,
		},
		{
			name:       "finalizer deletes reservation",
			finalizers: []string{slinkyv1beta1.FinalizerNodeSetReservation},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			// Not using the Scheduled update strategy, hence must not have a reservation.
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Finalizers = tt.finalizers

			kubeClient := fake.NewFakeClient(controller.DeepCopy(), nodeset.DeepCopy())
			failing := &atomic.Bool{}
			failing.Store(tt.failing)
			sclient := newFakeClientReservationOutage(failing, reservationList)
			clientMap := newClientMap(controller.Name, sclient)
			if tt.noClient {
				clientMap = clientmap.NewClientMap()
			}
			r := newNodeSetController(kubeClient, clientMap)

			err := r.syncSlurmReservation(ctx, nodeset, nil)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantFinalizers, nodeset.Finalizers)

			failing.Store(false)
			err = sclient.Get(ctx, "SlurmOperatorMaint-foo", &slurmapi.V0044ReservationInfo{})
			if tt.wantReservation {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, slurmerrors.ErrNotFound)
			}
		})
	}
}

func TestNodeSetReconciler_sync(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	hash := "test-hash"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pods    []*corev1.Pod
		hash    string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			// Without a Slurm client there is nothing to reconcile against, so
			// every Slurm-backed sync step is skipped rather than erroring.
			name: "No client",
			fields: fields{
				Client:    fake.NewFakeClient(controller.DeepCopy()),
				ClientMap: clientmap.NewClientMap(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 0),
				pods:    []*corev1.Pod{},
				hash:    hash,
			},
			wantErr: false,
		},
		{
			name: "No synchronous Slurm lookup without resolved worker identities",
			fields: fields{
				Client: fake.NewFakeClient(controller.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					sclient := newFakeClientList(sinterceptor.Funcs{
						List: func(ctx context.Context, list slurmobject.ObjectList, opts ...slurmclient.ListOption) error {
							return errors.New("slurm connection refused")
						},
					})
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 2),
				pods:    []*corev1.Pod{},
				hash:    hash,
			},
			wantErr: false,
		},
		{
			name: "All sync steps succeed with empty pod list",
			fields: fields{
				Client: fake.NewFakeClient(controller.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 0),
				pods:    []*corev1.Pod{},
				hash:    hash,
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.sync(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func BenchmarkNodeSetReconciler_sync(b *testing.B) {
	benchmarks := []struct {
		name    string
		wantErr bool
	}{
		{
			name:    "default",
			wantErr: false,
		},
	}
	for _, bb := range benchmarks {
		b.Run(bb.name, func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				controller := &slinkyv1beta1.Controller{
					ObjectMeta: metav1.ObjectMeta{
						Name: "slurm",
					},
				}
				nodeset := testutils.NewNodeset("slinky", controller, 1)
				kubeClient := fake.NewFakeClient(controller.DeepCopy())
				sclient := newFakeClientList(sinterceptor.Funcs{})
				clientMap := newClientMap(controller.Name, sclient)
				r := newNodeSetController(kubeClient, clientMap)
				b.StartTimer()

				if err := r.sync(context.TODO(), nodeset, nil, ""); (err != nil) != bb.wantErr {
					b.Errorf("NodeSetReconciler.sync() error = %v, wantErr %v", err, bb.wantErr)
				}
			}
		})
	}
}

func TestNodeSetReconciler_syncNodeSetPods(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	hash := "test-hash"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pods    []*corev1.Pod
		hash    string
	}
	type testCaseFields struct {
		name            string
		fields          fields
		args            args
		wantPods        int
		wantErr         bool
		wantCordoned    []*corev1.Pod
		wantNotCordoned []*corev1.Pod
	}
	tests := []testCaseFields{
		{
			name: "Scale up from 0 to 2 creates pods",
			fields: fields{
				Client: fake.NewFakeClient(controller.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 2),
				pods:    []*corev1.Pod{},
				hash:    hash,
			},
			wantPods: 2,
			wantErr:  false,
		},
		func() testCaseFields {
			ns := newNodeSet("foo", controller.Name, 2)
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 0, hash)
			makePodHealthy(pod0)
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 1, hash)
			makePodHealthy(pod1)
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod0),
					*newNodeSetPodSlurmNode(pod1),
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Steady state with matching replica count processes pods",
				fields: fields{
					Client:    fake.NewFakeClient(controller.DeepCopy(), ns.DeepCopy(), pod0.DeepCopy(), pod1.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: ns.DeepCopy(),
					pods:    []*corev1.Pod{pod0.DeepCopy(), pod1.DeepCopy()},
					hash:    hash,
				},
				wantPods: 2,
				wantErr:  false,
			}
		}(),
		func() testCaseFields {
			ns := newNodeSet("foo", controller.Name, 1)
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 0, hash)
			makePodHealthy(pod0)
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 1, hash)
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 2, hash)
			makePodHealthy(pod2)
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod0),
					*newNodeSetPodSlurmNode(pod1),
					*newNodeSetPodSlurmNode(pod2),
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Scale down from 3 to 1 deletes excess pods",
				fields: fields{
					Client:    fake.NewFakeClient(controller.DeepCopy(), ns.DeepCopy(), pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: ns.DeepCopy(),
					pods:    []*corev1.Pod{pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy()},
					hash:    hash,
				},
				wantPods: 1,
				wantErr:  false,
			}
		}(),
		{
			name: "Scale up fails when Controller CR is missing",
			fields: fields{
				Client: fake.NewFakeClient(),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("foo", controller.Name, 2),
				pods:    []*corev1.Pod{},
				hash:    hash,
			},
			wantErr: true,
		},
		func() testCaseFields {
			// Regression: when pod-1 (old, pending) is deleted and pod-1' (new) is
			// being created, syncNodeSetPods used to pass podsNewScaling as podsToKeep
			// to doPodScale, causing syncPodUncordon to remove the cordon annotation
			// from pod-0 which was being drained by syncRollingUpdate.
			ns := newNodeSet("foo", controller.Name, 2)
			const oldHash = "old-hash"
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 0, oldHash)
			makePodHealthy(pod0)
			if pod0.Annotations == nil {
				pod0.Annotations = make(map[string]string)
			}
			pod0.Annotations[slinkyv1beta1.AnnotationPodCondemned] = "true"
			slurmNodeName := nodesetutils.GetSlurmNodeName(pod0)
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:   ptr.To(slurmNodeName),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod pending termination for scale-in")),
					},
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Scale-up does not uncordon pod condemned by rolling update",
				fields: fields{
					Client:    fake.NewFakeClient(controller.DeepCopy(), ns.DeepCopy(), pod0.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: ns.DeepCopy(),
					pods:    []*corev1.Pod{pod0.DeepCopy()},
					hash:    hash,
				},
				wantPods:     2,
				wantErr:      false,
				wantCordoned: []*corev1.Pod{pod0},
			}
		}(),
		func() testCaseFields {
			// Regression: SplitActivePods already prefers condemned pods for deletion
			// (see the "cordon < not cordon" step in ActivePods.Less), so a single
			// scale-in candidate from a prior rolling-update reconcile is handled. But
			// when more pods are already condemned/draining than the current diff can
			// delete, the overflow lands in the keep set. syncNodeSetPods used to pass
			// that keep set straight to doPodScale, whose syncPodUncordon would then
			// remove the condemn from the overflow pod(s), fighting the rolling update.
			ns := newNodeSet("foo", controller.Name, 2)
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 0, hash)
			makePodHealthy(pod0)
			// Distinct UIDs matter here: doPodScale's ExcludePods(podsToKeep,
			// podsToDelete) matches by UID, and zero-value UIDs would collide across
			// all these synthetic pods, masking the very keep/delete split this test
			// is exercising.
			pod0.UID = types.UID("pod-0-uid")
			condemnedPod := func(ordinal int) *corev1.Pod {
				pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, ordinal, hash)
				makePodHealthy(pod)
				pod.UID = types.UID(fmt.Sprintf("pod-%d-uid", ordinal))
				if pod.Annotations == nil {
					pod.Annotations = make(map[string]string)
				}
				pod.Annotations[slinkyv1beta1.AnnotationPodCondemned] = "true"
				return pod
			}
			pod1 := condemnedPod(1)
			pod2 := condemnedPod(2)
			pod3 := condemnedPod(3)
			drainedSlurmNode := func(pod *corev1.Pod) slurmapi.V0044Node {
				return slurmapi.V0044Node{
					Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod)),
					State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDRAIN}),
					Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod pending termination for scale-in")),
				}
			}
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod0),
					drainedSlurmNode(pod1),
					drainedSlurmNode(pod2),
					drainedSlurmNode(pod3),
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Scale-down does not uncordon drain backlog exceeding the current diff",
				fields: fields{
					Client: fake.NewFakeClient(controller.DeepCopy(), ns.DeepCopy(),
						pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy(), pod3.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: ns.DeepCopy(),
					pods:    []*corev1.Pod{pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy(), pod3.DeepCopy()},
					hash:    hash,
				},
				// diff=2 deletes the two highest-ordinal cordoned pods (pod3, pod2);
				// pod1 is the drain-backlog overflow that must stay cordoned.
				wantPods:     2,
				wantErr:      false,
				wantCordoned: []*corev1.Pod{pod1},
			}
		}(),
		func() testCaseFields {
			// ReplicaSet FilterActivePods: terminating pods are not active, so
			// they must not count toward surplus (or SplitActivePods picks the
			// highest-ordinal healthy pod instead).
			ns := newNodeSet("foo", controller.Name, 2)
			now := metav1.Now()
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 0, hash)
			makePodHealthy(pod0)
			pod0.DeletionTimestamp = &now
			pod0.Finalizers = []string{"slinky.slurm.net/test"}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 1, hash)
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), ns, controller, 2, hash)
			makePodHealthy(pod2)
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod0),
					*newNodeSetPodSlurmNode(pod1),
					*newNodeSetPodSlurmNode(pod2),
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Scale-down does not drain a healthy pod when another is already terminating",
				fields: fields{
					Client:    fake.NewFakeClient(controller.DeepCopy(), ns.DeepCopy(), pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: ns.DeepCopy(),
					pods:    []*corev1.Pod{pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy()},
					hash:    hash,
				},
				wantPods:        3,
				wantErr:         false,
				wantNotCordoned: []*corev1.Pod{pod1, pod2},
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.syncNodeSetPods(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			podList := &corev1.PodList{}
			optsList := &client.ListOptions{
				Namespace: tt.args.nodeset.Namespace,
			}
			err = tt.fields.Client.List(ctx, podList, optsList)
			require.NoError(t, err)

			// If we are not scaling down, podList.Items should reflect current state
			if len(tt.args.pods) <= tt.wantPods {
				require.Equal(t, tt.wantPods, len(podList.Items))
			}

			// If we are scaling down, we need to sync again
			if len(tt.args.pods) > tt.wantPods {
				err = r.syncNodeSetPods(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)
				if tt.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				err = tt.fields.Client.List(ctx, podList, optsList)
				require.NoError(t, err)
			}

			for _, pod := range tt.wantCordoned {
				gotPod := &corev1.Pod{}
				require.NoError(t, r.Get(tt.args.ctx, client.ObjectKeyFromObject(pod), gotPod))
				require.True(t, podutils.IsPodCondemned(gotPod), "pod %s should remain condemned after scale-up", pod.Name)
			}
			for _, pod := range tt.wantNotCordoned {
				gotPod := &corev1.Pod{}
				require.NoError(t, r.Get(tt.args.ctx, client.ObjectKeyFromObject(pod), gotPod))
				require.False(t, podutils.IsPodCondemned(gotPod), "pod %s should not be condemned for scale-in", pod.Name)
			}
		})
	}
}

func isNodeDrain(ctx context.Context, slurmClient slurmclient.Client, pod *corev1.Pod) (bool, error) {
	if slurmClient == nil {
		return false, slurmcontrol.ErrNoSlurmClient
	}
	slurmNode := &slurmapi.V0044Node{}
	key := slurmobject.ObjectKey(nodesetutils.GetSlurmNodeName(pod))
	if err := slurmClient.Get(ctx, key, slurmNode); err != nil {
		return false, err
	}
	isDrain := slurmutils.GetStateAsSet(slurmNode.State).Has(slurmapi.V0044NodeStateDRAIN)
	return isDrain, nil
}

func TestNodeSetReconciler_processCondemned(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx       context.Context
		nodeset   *slinkyv1beta1.NodeSet
		condemned []*corev1.Pod
		i         int
	}
	type testCaseFields struct {
		name           string
		fields         fields
		args           args
		wantErr        bool
		wantDrain      bool
		wantDelete     bool
		wantPodDeleted bool
	}
	tests := []testCaseFields{
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "pod-0",
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewFakeClient(nodeset, podList)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pods[0])),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "drain",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        false,
				wantDrain:      true,
				wantDelete:     true,
				wantPodDeleted: true,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "pod-0",
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewFakeClient(nodeset, podList)
			slurmClient := newFakeClientList(sinterceptor.Funcs{})
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "delete",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        false,
				wantDrain:      false,
				wantDelete:     true,
				wantPodDeleted: true,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "pod-0",
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewFakeClient(nodeset, podList)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name: ptr.To(nodesetutils.GetSlurmNodeName(pods[0])),
						State: ptr.To([]slurmapi.V0044NodeState{
							slurmapi.V0044NodeStateIDLE,
							slurmapi.V0044NodeStateDRAIN,
						}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "delete after drain",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        false,
				wantDrain:      true,
				wantDelete:     false,
				wantPodDeleted: true,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			now := metav1.Now()
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         corev1.NamespaceDefault,
						Name:              "pod-0",
						DeletionTimestamp: &now,
						Finalizers:        []string{"test-finalizer"},
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewFakeClient(nodeset, podList)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pods[0])),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "skip terminating pod",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        false,
				wantDrain:      false,
				wantDelete:     false,
				wantPodDeleted: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "pod-0",
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewFakeClient(nodeset, podList)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pods[0])),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "wait for drain while slurm node is busy",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        false,
				wantDrain:      true,
				wantDelete:     false,
				wantPodDeleted: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "pod-0",
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewClientBuilder().
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						return http.ErrHandlerTimeout
					},
					Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						return http.ErrHandlerTimeout
					},
				}).
				WithRuntimeObjects(nodeset, podList).
				Build()
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pods[0])),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "k8s error",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        true,
				wantDrain:      false,
				wantDelete:     false,
				wantPodDeleted: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pods := []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: corev1.NamespaceDefault,
						Name:      "pod-0",
					},
					Spec: corev1.PodSpec{NodeName: "worker-a", Hostname: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			podList := &corev1.PodList{
				Items: structutils.DereferenceList(pods),
			}
			client := fake.NewFakeClient(nodeset, podList)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name: ptr.To(nodesetutils.GetSlurmNodeName(pods[0])),
					},
				},
			}
			slurmInterceptorFn := sinterceptor.Funcs{
				Update: func(ctx context.Context, obj slurmobject.Object, req any, opts ...slurmclient.UpdateOption) error {
					return http.ErrHandlerTimeout
				},
			}
			slurmClient := newFakeClientList(slurmInterceptorFn, slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)

			return testCaseFields{
				name: "slurm error",
				fields: fields{
					Client:    client,
					ClientMap: clientMap,
				},
				args: args{
					ctx:       context.TODO(),
					nodeset:   nodeset,
					condemned: pods,
					i:         0,
				},
				wantErr:        true,
				wantDrain:      false,
				wantDelete:     false,
				wantPodDeleted: false,
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.processCondemned(tt.args.ctx, tt.args.nodeset, tt.args.condemned, tt.args.i)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			slurmClient := tt.fields.ClientMap.Get(types.NamespacedName{
				Namespace: tt.args.nodeset.Namespace,
				Name:      tt.args.nodeset.Spec.ControllerRef.Name,
			})
			pod := tt.args.condemned[tt.args.i]
			isDrain, err := isNodeDrain(t.Context(), slurmClient, pod)
			if !errors.Is(err, slurmcontrol.ErrNoSlurmClient) && !errors.Is(err, slurmerrors.ErrNotFound) {
				require.NoError(t, err)
			}
			gotPod := &corev1.Pod{}
			podKey := client.ObjectKeyFromObject(pod)
			getErr := r.Get(tt.args.ctx, podKey, gotPod)
			if tt.wantDelete {
				require.True(t, apierrors.IsNotFound(getErr), "expected pod to be deleted, but it still exists")
			} else {
				require.Equal(t, tt.wantDrain, isDrain, "got = %v, wantDrain %v", isDrain, tt.wantDrain)
			}
			podStillExists := getErr == nil
			podGone := apierrors.IsNotFound(getErr)
			if getErr != nil && !podGone {
				require.NoError(t, getErr)
			}
			if tt.wantPodDeleted {
				require.True(t, podGone, "expected pod to be deleted from the API server")
			}
			if !tt.wantPodDeleted && !tt.wantErr {
				require.True(t, podStillExists, "expected pod to still exist")
			}
		})
	}
}

func TestNodeSetReconciler_syncCordon(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "slurm",
			Namespace: corev1.NamespaceDefault,
		},
	}
	nodeset := newNodeSet("nodeset-a", controller.Name, 2)

	newPod := func(cordon bool) *corev1.Pod {
		p := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
		p.Spec.NodeName = "kube-node-1"
		if cordon {
			if p.Annotations == nil {
				p.Annotations = make(map[string]string)
			}
			p.Annotations[slinkyv1beta1.AnnotationPodCordon] = "true"
		}
		return p
	}

	slurmNodeName := nodesetutils.GetSlurmNodeName(newPod(false))

	tests := []struct {
		name                     string
		kubeNode                 *corev1.Node
		pod                      *corev1.Pod
		slurmNodeList            *slurmapi.V0044NodeObjectList
		podPatchErr              error
		slurmUpdateErr           error
		propagatedNodeConditions []corev1.NodeConditionType
		wantErr                  bool
		wantPodCordoned          bool
		wantSlurmDrain           bool
		wantReasonSub            string
		wantEvent                bool
	}{
		{
			name: "drain failure preserves successful cordon event",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{{
					Name:  ptr.To(slurmNodeName),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
				}},
			},
			slurmUpdateErr:  http.ErrAbortHandler,
			wantErr:         true,
			wantPodCordoned: true,
			wantSlurmDrain:  false,
			wantEvent:       true,
		},
		{
			name: "pod patch failure does not report success event",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{{
					Name:  ptr.To(slurmNodeName),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
				}},
			},
			podPatchErr: http.ErrAbortHandler,
			wantErr:     true,
		},
		{
			name: "already cordoned pod still drains without another cordon event",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
			},
			pod: newPod(true),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{{
					Name:  ptr.To(slurmNodeName),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
				}},
			},
			wantPodCordoned: true,
			wantSlurmDrain:  true,
			wantReasonSub:   "kube-node-1",
		},
		{
			name: "kubernetes node cordoned cordons pod and drains slurm",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			wantPodCordoned: true,
			wantSlurmDrain:  true,
			wantReasonSub:   "kube-node-1",
			wantEvent:       true,
		},
		{
			name: "kubernetes node cordon reason annotation is propagated to slurm",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "kube-node-1",
					Annotations: map[string]string{
						slinkyv1beta1.AnnotationNodeCordonReason: "custom maintenance window",
					},
				},
				Spec: corev1.NodeSpec{Unschedulable: true},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			wantPodCordoned: true,
			wantSlurmDrain:  true,
			wantReasonSub:   "custom maintenance window",
			wantEvent:       true,
		},
		{
			name: "condemned pod on schedulable node drains slurm",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: func() *corev1.Pod {
				p := newPod(false)
				p.Annotations[slinkyv1beta1.AnnotationPodCondemned] = "true"
				return p
			}(),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			wantPodCordoned: false,
			wantSlurmDrain:  true,
		},
		{
			name: "cordoned pod on uncordoned node uncordons pod and undrains slurm",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: newPod(true),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name: ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{
							slurmapi.V0044NodeStateIDLE,
							slurmapi.V0044NodeStateDRAIN,
						}),
					},
				},
			},
			wantPodCordoned: false,
			wantSlurmDrain:  false,
		},
		{
			name: "cordon-requested pod on schedulable node cordons pod and drains slurm",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: func() *corev1.Pod {
				p := newPod(false)
				p.Annotations[slinkyv1beta1.AnnotationPodCordonRequested] = "true"
				return p
			}(),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			wantPodCordoned: true,
			wantSlurmDrain:  true,
		},
		{
			name: "uncordoned pod undrains slurm node",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name: ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{
							slurmapi.V0044NodeStateIDLE,
							slurmapi.V0044NodeStateDRAIN,
						}),
					},
				},
			},
			wantPodCordoned: false,
			wantSlurmDrain:  false,
		},
		{
			name: "terminating pod keeps slurm node drained",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: func() *corev1.Pod {
				p := newPod(false)
				p.DeletionTimestamp = ptr.To(metav1.Now())
				p.Finalizers = []string{"test/finalizer"}
				return p
			}(),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name: ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{
							slurmapi.V0044NodeStateIDLE,
							slurmapi.V0044NodeStateDRAIN,
						}),
						Reason: ptr.To("slurm-operator: Pod is terminating"),
					},
				},
			},
			wantPodCordoned: false,
			wantSlurmDrain:  true,
		},
		{
			name: "external slurm reason is left unchanged",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: newPod(true),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:   ptr.To(slurmNodeName),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
						Reason: ptr.To("manual operator drain outside slurm-operator"),
					},
				},
			},
			wantPodCordoned: true,
			wantSlurmDrain:  false,
		},
		{
			name: "unresponsive slurm node is left unchanged",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: false},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:   ptr.To(slurmNodeName),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDOWN}),
						Reason: ptr.To("Not responding to ping"),
					},
				},
			},
			wantPodCordoned: false,
			wantSlurmDrain:  false,
		},
		{
			name: "propagated node condition true becomes slurm drain reason",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:    corev1.NodeDiskPressure,
							Status:  corev1.ConditionTrue,
							Reason:  "KubeletHasDiskPressure",
							Message: "POD has insufficient ephemeral storage",
						},
					},
				},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{corev1.NodeDiskPressure},
			wantPodCordoned:          true,
			wantSlurmDrain:           true,
			wantReasonSub:            "(KubeletHasDiskPressure: POD has insufficient ephemeral storage)",
			wantEvent:                true,
		},
		{
			name: "multiple propagated node conditions join with semicolon",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:    corev1.NodeMemoryPressure,
							Status:  corev1.ConditionTrue,
							Reason:  "KubeletHasInsufficientMemory",
							Message: "Memory pressure",
						},
						{
							Type:    corev1.NodeDiskPressure,
							Status:  corev1.ConditionTrue,
							Reason:  "KubeletHasDiskPressure",
							Message: "Disk pressure",
						},
					},
				},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{
				corev1.NodeMemoryPressure,
				corev1.NodeDiskPressure,
			},
			wantPodCordoned: true,
			wantSlurmDrain:  true,
			wantReasonSub:   "(KubeletHasInsufficientMemory: Memory pressure); (KubeletHasDiskPressure: Disk pressure)",
			wantEvent:       true,
		},
		{
			name: "propagated type not true falls back to default cordon reason",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:    corev1.NodeDiskPressure,
							Status:  corev1.ConditionFalse,
							Reason:  "KubeletHasNoDiskPressure",
							Message: "ignored",
						},
					},
				},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{corev1.NodeDiskPressure},
			wantPodCordoned:          true,
			wantSlurmDrain:           true,
			wantReasonSub:            "kube-node-1",
			wantEvent:                true,
		},
		{
			name: "node condition not in propagated list uses default cordon reason",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:    corev1.NodeDiskPressure,
							Status:  corev1.ConditionTrue,
							Reason:  "KubeletHasDiskPressure",
							Message: "should not propagate",
						},
					},
				},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{corev1.NodeMemoryPressure},
			wantPodCordoned:          true,
			wantSlurmDrain:           true,
			wantReasonSub:            "kube-node-1",
			wantEvent:                true,
		},
		{
			name: "node cordon reason annotation overrides propagated conditions",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "kube-node-1",
					Annotations: map[string]string{
						slinkyv1beta1.AnnotationNodeCordonReason: "annotation overrides conditions",
					},
				},
				Spec: corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:    corev1.NodePIDPressure,
							Status:  corev1.ConditionTrue,
							Reason:  "KubeletHasPIDPressure",
							Message: "many processes",
						},
					},
				},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(slurmNodeName),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{corev1.NodePIDPressure},
			wantPodCordoned:          true,
			wantSlurmDrain:           true,
			wantReasonSub:            "annotation overrides conditions",
			wantEvent:                true,
		},
		{
			name: "operator drain reason follows propagated condition changes while cordoned",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:    "MaintenancePlanned",
							Status:  corev1.ConditionTrue,
							Reason:  "MaintenanceWindow",
							Message: "Hardware maintenance is scheduled",
						},
						{
							Type:    "DrainInProgress",
							Status:  corev1.ConditionTrue,
							Reason:  "AdminDrain",
							Message: "Draining for firmware update",
						},
					},
				},
			},
			pod: newPod(true),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{{
					Name:   new(slurmNodeName),
					State:  new([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE, slurmapi.V0044NodeStateDRAIN}),
					Reason: new(slurmcontrol.FormatNodeReason("(MaintenanceWindow: Hardware maintenance is scheduled)")),
				}},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{"MaintenancePlanned", "DrainInProgress"},
			wantPodCordoned:          true,
			wantSlurmDrain:           true,
			wantReasonSub:            "(MaintenanceWindow: Hardware maintenance is scheduled); (AdminDrain: Draining for firmware update)",
		},
		{
			name: "externally set drain reason is preserved when node is cordoned",
			kubeNode: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-node-1"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{
						Type:    "DrainInProgress",
						Status:  corev1.ConditionTrue,
						Reason:  "AdminDrain",
						Message: "Draining for firmware update",
					}},
				},
			},
			pod: newPod(false),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{{
					Name:   new(slurmNodeName),
					State:  new([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE, slurmapi.V0044NodeStateDRAIN}),
					Reason: new("admin: replacing DIMM"),
				}},
			},
			propagatedNodeConditions: []corev1.NodeConditionType{"DrainInProgress"},
			wantPodCordoned:          false,
			wantSlurmDrain:           true,
			wantReasonSub:            "admin: replacing DIMM",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := tt.pod.DeepCopy()
			interceptorFuncs := sinterceptor.Funcs{}
			if tt.slurmUpdateErr != nil {
				interceptorFuncs.Update = func(context.Context, slurmobject.Object, any, ...slurmclient.UpdateOption) error {
					return tt.slurmUpdateErr
				}
			}
			slurmClient := newFakeClientList(interceptorFuncs, tt.slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)
			kubeInterceptorFuncs := interceptor.Funcs{}
			if tt.podPatchErr != nil {
				kubeInterceptorFuncs.Patch = func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return tt.podPatchErr
				}
			}
			k8sClient := fake.NewClientBuilder().
				WithObjects(nodeset.DeepCopy(), pod.DeepCopy(), tt.kubeNode.DeepCopy()).
				WithInterceptorFuncs(kubeInterceptorFuncs).
				Build()
			r := newNodeSetControllerWithPropagatedNodeConditions(k8sClient, clientMap, tt.propagatedNodeConditions)
			recorder := testutils.NewEventRecorder(1)
			r.eventRecorder = recorder

			err := r.syncCordon(context.Background(), nodeset.DeepCopy(), []*corev1.Pod{pod})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.wantEvent {
				event := testutils.ReadOneRecordedEvent(t, recorder)
				require.Equal(t, string(eventutils.ReasonNodeCordon), event.Reason)
				require.Equal(t, "Cordon", event.Action)
				require.Equal(t, pod, event.Related)
			}
			testutils.AssertNoRecordedEvents(t, recorder)

			gotPod := &corev1.Pod{}
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(pod), gotPod))
			require.Equal(t, tt.wantPodCordoned, podutils.IsPodCordon(gotPod), "IsPodCordon() result")

			gotNode := &slurmapi.V0044Node{}
			mapKey := types.NamespacedName{
				Namespace: nodeset.Namespace,
				Name:      nodeset.Spec.ControllerRef.Name,
			}
			sc := r.ClientMap.Get(mapKey)
			require.NotNil(t, sc)
			require.NoError(t, sc.Get(context.Background(), slurmclient.ObjectKey(slurmNodeName), gotNode))
			require.Equal(t, tt.wantSlurmDrain, slurmutils.GetStateAsSet(gotNode.State).Has(slurmapi.V0044NodeStateDRAIN), "Slurm node DRAIN")
			if tt.wantReasonSub != "" {
				reason := ptr.Deref(gotNode.Reason, "")
				require.True(t, strings.Contains(reason, tt.wantReasonSub), "Slurm node Reason = %q, want substring %q", reason, tt.wantReasonSub)
			}
		})
	}
}

func TestNodeSetReconciler_syncCordon_EventAcrossReconciles(t *testing.T) {
	tests := []struct {
		name                string
		failDrain           bool
		uncordonBeforeRetry bool
	}{
		{name: "unchanged reconcile does not repeat event"},
		{name: "drain retry does not repeat event", failDrain: true},
		{name: "node uncordon before retry uncordons pod without repeating event", failDrain: true, uncordonBeforeRetry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			controller := &slinkyv1beta1.Controller{
				ObjectMeta: metav1.ObjectMeta{Name: "slurm", Namespace: corev1.NamespaceDefault},
			}
			nodeset := newNodeSet("nodeset-a", controller.Name, 1)
			pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			pod.Spec.NodeName = "kube-node-1"
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: pod.Spec.NodeName},
				Spec:       corev1.NodeSpec{Unschedulable: true},
			}
			slurmNodeName := nodesetutils.GetSlurmNodeName(pod)
			baseSlurmClient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{{
					Name:  ptr.To(slurmNodeName),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
				}},
			})
			drainErr := errors.New("transient drain failure")
			var updateErr error
			if tt.failDrain {
				updateErr = drainErr
			}
			updateCalls := 0
			slurmClient := sinterceptor.NewClient(baseSlurmClient, sinterceptor.Funcs{
				Update: func(ctx context.Context, obj slurmobject.Object, req any, opts ...slurmclient.UpdateOption) error {
					updateCalls++
					if updateErr != nil {
						return updateErr
					}
					return baseSlurmClient.Update(ctx, obj, req, opts...)
				},
			})
			kubeClient := fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy(), node.DeepCopy())
			r := newNodeSetController(kubeClient, newClientMap(controller.Name, slurmClient))
			recorder := testutils.NewEventRecorder(4)
			r.eventRecorder = recorder

			err := r.syncCordon(ctx, nodeset, []*corev1.Pod{pod})
			if tt.failDrain {
				require.ErrorIs(t, err, drainErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, updateCalls)
			persistedPod := &corev1.Pod{}
			require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), persistedPod))
			require.True(t, podutils.IsPodCordon(persistedPod))
			event := testutils.ReadOneRecordedEvent(t, recorder)
			require.Equal(t, string(eventutils.ReasonNodeCordon), event.Reason)
			require.Equal(t, string(eventutils.ActionCordon), event.Action)
			require.Equal(t, corev1.EventTypeNormal, event.Type)
			require.Equal(t, nodeset, event.Regarding)
			require.Equal(t, persistedPod, event.Related)
			testutils.AssertNoRecordedEvents(t, recorder)

			podResourceVersion := persistedPod.ResourceVersion
			updateErr = nil
			updateCalls = 0
			if tt.uncordonBeforeRetry {
				node.Spec.Unschedulable = false
				require.NoError(t, kubeClient.Update(ctx, node))
			}
			require.NoError(t, r.syncCordon(ctx, nodeset, []*corev1.Pod{persistedPod}))
			testutils.AssertNoRecordedEvents(t, recorder)
			require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), persistedPod))
			slurmNode := &slurmapi.V0044Node{}
			require.NoError(t, slurmClient.Get(ctx, slurmclient.ObjectKey(slurmNodeName), slurmNode))
			if tt.uncordonBeforeRetry {
				require.Zero(t, updateCalls, "uncordoned node with undrained Slurm node must not mutate Slurm")
				require.False(t, podutils.IsPodCordon(persistedPod))
				require.False(t, slurmutils.GetStateAsSet(slurmNode.State).Has(slurmapi.V0044NodeStateDRAIN))
			} else {
				if tt.failDrain {
					require.Equal(t, 1, updateCalls, "retry must drain the already-cordoned pod's Slurm node")
				} else {
					require.Zero(t, updateCalls, "unchanged reconcile must not mutate Slurm")
				}
				require.Equal(t, podResourceVersion, persistedPod.ResourceVersion, "retry must not patch the pod again")
				require.True(t, slurmutils.GetStateAsSet(slurmNode.State).Has(slurmapi.V0044NodeStateDRAIN))
			}
		})
	}
}

func TestNodeSetReconciler_doPodProcessing(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 2)
	hash := "test-hash"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx          context.Context
		nodeset      *slinkyv1beta1.NodeSet
		pods         []*corev1.Pod
		podsToDelete []*corev1.Pod
	}
	type testCaseFields struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}
	tests := []testCaseFields{
		{
			name: "Empty pod lists",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:          context.TODO(),
				nodeset:      nodeset.DeepCopy(),
				pods:         []*corev1.Pod{},
				podsToDelete: []*corev1.Pod{},
			},
			wantErr: false,
		},
		func() testCaseFields {
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod0)
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod0),
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Running pods with matching hash are processed",
				fields: fields{
					Client:    fake.NewFakeClient(nodeset.DeepCopy(), pod0.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:          context.TODO(),
					nodeset:      nodeset.DeepCopy(),
					pods:         []*corev1.Pod{pod0.DeepCopy()},
					podsToDelete: []*corev1.Pod{},
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod0)
			nodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDRAIN}),
					},
				},
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
			return testCaseFields{
				name: "Pods to delete are condemned",
				fields: fields{
					Client:    fake.NewFakeClient(nodeset.DeepCopy(), pod0.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:          context.TODO(),
					nodeset:      nodeset.DeepCopy(),
					pods:         []*corev1.Pod{},
					podsToDelete: []*corev1.Pod{pod0.DeepCopy()},
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod0)
			sclient := newFakeClientList(sinterceptor.Funcs{
				Get: func(ctx context.Context, key slurmobject.ObjectKey, obj slurmobject.Object, opts ...slurmclient.GetOption) error {
					return errors.New("slurm connection refused")
				},
			})
			return testCaseFields{
				name: "Error propagated when condemned pod processing fails",
				fields: fields{
					Client:    fake.NewFakeClient(nodeset.DeepCopy(), pod0.DeepCopy()),
					ClientMap: newClientMap(controller.Name, sclient),
				},
				args: args{
					ctx:          context.TODO(),
					nodeset:      nodeset.DeepCopy(),
					pods:         []*corev1.Pod{},
					podsToDelete: []*corev1.Pod{pod0.DeepCopy()},
				},
				wantErr: true,
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.doPodProcessing(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.podsToDelete)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNodeSetReconciler_processNodeSetPod(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: corev1.NamespaceDefault,
			Name:      "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 2)
	pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pod     *corev1.Pod
	}
	tests := []struct {
		name       string
		fields     fields
		args       args
		wantErr    bool
		wantDelete bool
	}{
		{
			name: "Running pod with consistent identity is a no-op",
			fields: fields{
				Client: func() client.Client {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodRunning
					return fake.NewFakeClient(nodeset.DeepCopy(), p)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod: func() *corev1.Pod {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodRunning
					return p
				}(),
			},
			wantErr: false,
		},
		{
			name: "Failed pod triggers deletion",
			fields: fields{
				Client: func() client.Client {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodFailed
					return fake.NewFakeClient(nodeset.DeepCopy(), p)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod: func() *corev1.Pod {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodFailed
					return p
				}(),
			},
			wantErr:    false,
			wantDelete: true,
		},
		{
			name: "Succeeded pod triggers deletion",
			fields: fields{
				Client: func() client.Client {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodSucceeded
					return fake.NewFakeClient(nodeset.DeepCopy(), p)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod: func() *corev1.Pod {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodSucceeded
					return p
				}(),
			},
			wantErr:    false,
			wantDelete: true,
		},
		{
			name: "Terminating failed pod is skipped",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy()),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod: func() *corev1.Pod {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodFailed
					now := metav1.Now()
					p.DeletionTimestamp = &now
					p.Finalizers = []string{"test-finalizer"}
					return p
				}(),
			},
			wantErr:    false,
			wantDelete: false,
		},
		{
			name: "Pending pod calls update",
			fields: fields{
				Client: func() client.Client {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodPending
					return fake.NewFakeClient(nodeset.DeepCopy(), p)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod: func() *corev1.Pod {
					p := pod.DeepCopy()
					p.Status.Phase = corev1.PodPending
					return p
				}(),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.processNodeSetPod(tt.args.ctx, tt.args.nodeset, tt.args.pod)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			gotPod := &corev1.Pod{}
			getErr := tt.fields.Client.Get(tt.args.ctx, client.ObjectKeyFromObject(tt.args.pod), gotPod)
			if tt.wantDelete {
				require.True(t, apierrors.IsNotFound(getErr), "expected pod to be deleted, but it still exists")
			} else if getErr != nil {
				require.True(t, apierrors.IsNotFound(getErr), "Client.Get() unexpected error = %v", getErr)
			}
		})
	}
}

func TestNodeSetReconciler_makePodCordonAndDrain(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 2)
	pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx            context.Context
		nodeset        *slinkyv1beta1.NodeSet
		pod            *corev1.Pod
		reason         string
		overrideReason bool
	}
	tests := []struct {
		name           string
		fields         fields
		args           args
		wantNodeReason string
		wantErr        bool
	}{
		{
			name: "success",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
				reason:  "test",
			},
			wantNodeReason: slurmcontrol.FormatNodeReason("test"),
			wantErr:        false,
		},
		{
			name: "do not override reason",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name: ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{
									slurmapi.V0044NodeStateIDLE,
									slurmapi.V0044NodeStateDRAIN,
								}),
								Reason: ptr.To("preserve me"),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:            context.TODO(),
				nodeset:        nodeset.DeepCopy(),
				pod:            pod.DeepCopy(),
				reason:         "test",
				overrideReason: false,
			},
			wantNodeReason: "preserve me",
			wantErr:        false,
		},
		{
			name: "override reason",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name: ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{
									slurmapi.V0044NodeStateIDLE,
									slurmapi.V0044NodeStateDRAIN,
								}),
								Reason: ptr.To("override me"),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:            context.TODO(),
				nodeset:        nodeset.DeepCopy(),
				pod:            pod.DeepCopy(),
				reason:         "test",
				overrideReason: true,
			},
			wantNodeReason: slurmcontrol.FormatNodeReason("test"),
			wantErr:        false,
		},
		{
			name: "success with drain state annotations",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDRAIN}),
								Reason: ptr.To("test reason"),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
				reason:  "test",
			},
			wantNodeReason: "test reason",
			wantErr:        false,
		},
		{
			name: "kubernetes update failure",
			fields: fields{
				Client: fake.NewClientBuilder().
					WithInterceptorFuncs(interceptor.Funcs{
						Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							return http.ErrAbortHandler
						},
						Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							return http.ErrAbortHandler
						},
					}).
					WithRuntimeObjects(nodeset.DeepCopy(), pod.DeepCopy()).
					Build(),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
				reason:  "test",
			},
			wantErr: true,
		},
		{
			name: "slurm update failure",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{
						Update: func(ctx context.Context, obj slurmobject.Object, req any, opts ...slurmclient.UpdateOption) error {
							return errors.New(http.StatusText(http.StatusInternalServerError))
						},
					}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
				reason:  "test",
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			mapKey := types.NamespacedName{
				Namespace: nodeset.Namespace,
				Name:      nodeset.Spec.ControllerRef.Name,
			}
			_, err := r.makePodCordonAndDrain(tt.args.ctx, tt.args.nodeset, tt.args.pod, tt.args.reason, tt.args.overrideReason)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			// Check Pod Annotations
			gotPod := &corev1.Pod{}
			if getErr := r.Get(tt.args.ctx, client.ObjectKeyFromObject(tt.args.pod), gotPod); getErr != nil {
				require.True(t, apierrors.IsNotFound(getErr), "client.Get() error = %v", getErr)
			} else {
				require.True(t, podutils.IsPodCordon(gotPod), "IsPodCordon() = false")
			}
			sc := r.ClientMap.Get(mapKey)
			require.NotNil(t, sc)
			gotSlurmNode := &slurmapi.V0044Node{}
			if getErr := sc.Get(tt.args.ctx, slurmclient.ObjectKey(nodesetutils.GetSlurmNodeName(tt.args.pod)), gotSlurmNode); getErr != nil {
				require.True(t, getErr.Error() == http.StatusText(http.StatusNotFound), "slurmclient.Get() error = %v", getErr)
			}
			require.True(t, slurmutils.GetStateAsSet(gotSlurmNode.State).Has(slurmapi.V0044NodeStateDRAIN), "SlurmNode Has DRAIN = false")
			gotNodeReason := ptr.Deref(gotSlurmNode.Reason, "")
			require.Equal(t, tt.wantNodeReason, gotNodeReason)
		})
	}
}

func TestNodeSetReconciler_makePodCordon(t *testing.T) {
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-0",
		},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-1",
			Annotations: map[string]string{
				slinkyv1beta1.AnnotationPodCordon: "true",
			},
		},
	}
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx context.Context
		pod *corev1.Pod
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{

		{
			name: "NotFound",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				pod: pod1.DeepCopy(),
			},
			wantErr: false,
		},
		{
			name: "cordoned",
			fields: fields{
				Client: fake.NewFakeClient(pod2.DeepCopy()),
			},
			args: args{
				ctx: context.TODO(),
				pod: pod2.DeepCopy(),
			},
			wantErr: false,
		},
		{
			name: "not cordoned",
			fields: fields{
				Client: fake.NewFakeClient(pod1.DeepCopy()),
			},
			args: args{
				ctx: context.TODO(),
				pod: pod1.DeepCopy(),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			wantChanged := !tt.wantErr && !podutils.IsPodCordon(tt.args.pod)
			changed, err := r.makePodCordon(tt.args.ctx, tt.args.pod)
			require.Equal(t, wantChanged, changed)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			// Check Pod Annotations
			gotPod := &corev1.Pod{}
			if getErr := r.Get(tt.args.ctx, client.ObjectKeyFromObject(tt.args.pod), gotPod); getErr != nil {
				require.True(t, apierrors.IsNotFound(getErr), "client.Get() error = %v", getErr)
			} else if !tt.wantErr {
				require.True(t, podutils.IsPodCordon(gotPod), "IsPodCordon() = false")
			}
		})
	}
}

func TestNodeSetReconciler_makePodUncordonAndUndrain(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 2)
	pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
	pod.Annotations[slinkyv1beta1.AnnotationPodCordon] = "true"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pod     *corev1.Pod
		reason  string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "success",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name: ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{
									slurmapi.V0044NodeStateIDLE,
									slurmapi.V0044NodeStateDRAIN,
								}),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
			},
			wantErr: false,
		},
		{
			name: "kubernetes update failure",
			fields: fields{
				Client: fake.NewClientBuilder().
					WithInterceptorFuncs(interceptor.Funcs{
						Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							return http.ErrAbortHandler
						},
						Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							return http.ErrAbortHandler
						},
					}).
					WithRuntimeObjects(nodeset.DeepCopy(), pod.DeepCopy()).
					Build(),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name: ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{
									slurmapi.V0044NodeStateIDLE,
									slurmapi.V0044NodeStateDRAIN,
								}),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
			},
			wantErr: true,
		},
		{
			name: "slurm update failure",
			fields: fields{
				Client: fake.NewFakeClient(nodeset.DeepCopy(), pod.DeepCopy()),
				ClientMap: func() *clientmap.ClientMap {
					nodeList := &slurmapi.V0044NodeObjectList{
						Items: []slurmapi.V0044Node{
							{
								Name: ptr.To(nodesetutils.GetSlurmNodeName(pod)),
								State: ptr.To([]slurmapi.V0044NodeState{
									slurmapi.V0044NodeStateIDLE,
									slurmapi.V0044NodeStateDRAIN,
								}),
							},
						},
					}
					sclient := newFakeClientList(sinterceptor.Funcs{
						Update: func(ctx context.Context, obj slurmobject.Object, req any, opts ...slurmclient.UpdateOption) error {
							return errors.New(http.StatusText(http.StatusInternalServerError))
						},
					}, nodeList)
					return newClientMap(controller.Name, sclient)
				}(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: nodeset.DeepCopy(),
				pod:     pod.DeepCopy(),
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.makePodUncordonAndUndrain(tt.args.ctx, tt.args.nodeset, tt.args.pod, tt.args.reason)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			// Check Pod Annotations
			gotPod := &corev1.Pod{}
			if getErr := r.Get(tt.args.ctx, client.ObjectKeyFromObject(tt.args.pod), gotPod); getErr != nil {
				require.True(t, apierrors.IsNotFound(getErr), "client.Get() error = %v", getErr)
			} else if !tt.wantErr {
				require.False(t, podutils.IsPodCordon(gotPod), "IsPodCordon() = true, want false")
			}
			// Check Slurm Node State
			gotSlurmNode := &slurmapi.V0044Node{}
			mapKey := types.NamespacedName{
				Namespace: nodeset.Namespace,
				Name:      nodeset.Spec.ControllerRef.Name,
			}
			sc := r.ClientMap.Get(mapKey)
			require.NotNil(t, sc)
			if getErr := sc.Get(tt.args.ctx, slurmclient.ObjectKey(nodesetutils.GetSlurmNodeName(tt.args.pod)), gotSlurmNode); getErr != nil {
				require.True(t, getErr.Error() == http.StatusText(http.StatusNotFound), "slurmclient.Get() error = %v", getErr)
			} else if !tt.wantErr {
				require.False(t, slurmutils.GetStateAsSet(gotSlurmNode.State).Has(slurmapi.V0044NodeStateDRAIN), "SlurmNode Has DRAIN = true, want false")
			}
		})
	}
}

func TestNodeSetReconciler_makePodUncordon(t *testing.T) {
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-0",
			Annotations: map[string]string{
				slinkyv1beta1.AnnotationPodCordon: "true",
			},
		},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-1",
		},
	}
	type fields struct {
		Client client.Client
	}
	type args struct {
		ctx context.Context
		pod *corev1.Pod
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "NotFound",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				pod: pod1.DeepCopy(),
			},
			wantErr: false,
		},
		{
			name: "cordoned",
			fields: fields{
				Client: fake.NewFakeClient(pod1.DeepCopy()),
			},
			args: args{
				ctx: context.TODO(),
				pod: pod1.DeepCopy(),
			},
			wantErr: false,
		},
		{
			name: "not cordoned",
			fields: fields{
				Client: fake.NewFakeClient(pod2.DeepCopy()),
			},
			args: args{
				ctx: context.TODO(),
				pod: pod2.DeepCopy(),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			err := r.makePodUncordon(tt.args.ctx, tt.args.pod)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			// Check Pod Annotations
			gotPod := &corev1.Pod{}
			if getErr := r.Get(tt.args.ctx, client.ObjectKeyFromObject(tt.args.pod), gotPod); getErr != nil {
				require.True(t, apierrors.IsNotFound(getErr), "client.Get() error = %v", getErr)
			} else if !tt.wantErr {
				require.False(t, podutils.IsPodCordon(gotPod), "IsPodCordon() = true, want false")
			}
		})
	}
}

func TestNodeSetReconciler_syncUpdate(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	const hash = "12345"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pods    []*corev1.Pod
		hash    string
	}
	type testCaseFields struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}
	tests := []testCaseFields{
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.OnDeleteNodeSetStrategyType
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "OnDelete",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("10%")),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "RollingUpdate",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
			startTime := time.Now()
			endTime := startTime.Add(time.Hour)
			nodeset.Spec.UpdateStrategy.ScheduledUpdate = slinkyv1beta1.ScheduledUpdateNodeSetStrategy{
				StartTime: metav1.Time{Time: startTime},
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmReservationList := &slurmapi.V0044ReservationInfoObjectList{
				Items: []slurmapi.V0044ReservationInfo{
					{
						Name:      ptr.To("SlurmOperatorMaint-foo"),
						StartTime: &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(startTime.Unix()), Set: ptr.To(true)},
						EndTime:   &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(endTime.Unix()), Set: ptr.To(true)},
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList, slurmReservationList)
			return testCaseFields{
				name: "ScheduledUpdate",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.syncUpdate(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNodeSetReconciler_syncRollingUpdate(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	const hash = "12345"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pods    []*corev1.Pod
		hash    string
	}
	type testCaseFields struct {
		name            string
		fields          fields
		args            args
		wantErr         bool
		wantCordoned    []*corev1.Pod
		wantNotCordoned []*corev1.Pod
		wantDeleted     []*corev1.Pod
	}
	tests := []testCaseFields{
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("10%")),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod2)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "update",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr:     false,
				wantDeleted: []*corev1.Pod{pod2},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("10%")),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, hash)
			makePodHealthy(pod2)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "no update",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("10%")),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "update, with unhealthy",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodRunningNotReady(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod2)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod1),
					*newNodeSetPodSlurmNode(pod2),
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "throttled by unavailable new pod",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr:         false,
				wantNotCordoned: []*corev1.Pod{pod2},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 3)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodRunningNotReady(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodCreated(pod2)
			pod3 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 2, "")
			makePodHealthy(pod3)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2, pod3)
			// pod2 is deliberately absent: an unhealthy pod that never
			// registered with Slurm.
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod1),
					*newNodeSetPodSlurmNode(pod3),
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "unhealthy old pod deleted while budget exhausted",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2, pod3},
					hash:    hash,
				},
				wantErr:         false,
				wantNotCordoned: []*corev1.Pod{pod3},
				wantDeleted:     []*corev1.Pod{pod2},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 3)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(2)),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodRunningNotReady(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodCreated(pod2)
			pod3 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 2, "")
			makePodHealthy(pod3)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2, pod3)
			// pod2 is deliberately absent: an unhealthy pod that never
			// registered with Slurm.
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					*newNodeSetPodSlurmNode(pod1),
					*newNodeSetPodSlurmNode(pod3),
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "unhealthy old pod does not consume the budget",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2, pod3},
					hash:    hash,
				},
				wantErr:     false,
				wantDeleted: []*corev1.Pod{pod2, pod3},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			makePodHealthy(pod0)
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod1)
			pod1.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodCondemned: "true",
				slinkyv1beta1.AnnotationPodDeadline:  time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			}
			k8sclient := fake.NewFakeClient(nodeset, pod0, pod1)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED, slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod is pending termination for scale-in")),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "idle old pod overtakes condemned draining candidate",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod0, pod1},
					hash:    hash,
				},
				wantErr:         false,
				wantNotCordoned: []*corev1.Pod{pod1},
				wantDeleted:     []*corev1.Pod{pod0},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			// pod0 is already on the new revision and not ready yet, consuming the maxUnavailable=1 budget.
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodCreated(pod0)
			// pod1 was cordoned by the user and is in podsToKeep.
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod1)
			pod1.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodCordonRequested: "true",
				slinkyv1beta1.AnnotationPodCordon:          "true",
			}
			k8sclient := fake.NewFakeClient(nodeset, pod0, pod1)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED, slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod (default/foo-1) was cordoned")),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "cordon-requested pod in podsToKeep keeps pod-cordon under RollingUpdate",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod0, pod1},
					hash:    hash,
				},
				wantErr:      false,
				wantCordoned: []*corev1.Pod{pod1},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			// pod0 has an earlier deadline beyond hysteresis; pod1 was recently condemned (unsettled).
			// pod0 is condemned and drained while pod1 in podsToKeep stays condemned/drained until settled.
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			makePodHealthy(pod0)
			pod0.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodDeadline: time.Now().Add(time.Hour).Format(time.RFC3339),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod1)
			pod1.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodCondemned: time.Now().UTC().Format(time.RFC3339),
				slinkyv1beta1.AnnotationPodDeadline:  time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			}
			k8sclient := fake.NewFakeClient(nodeset, pod0, pod1)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}),
					},
					{
						Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED, slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod is pending termination for scale-in")),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "earlier deadline busy pod overtakes unsettled condemned candidate and holds displaced candidate until settled",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod0, pod1},
					hash:    hash,
				},
				wantErr:      false,
				wantCordoned: []*corev1.Pod{pod0, pod1},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			// Both pod0 and pod1 are already condemned/draining; pod0 has the earlier deadline,
			// so pod1 in podsToKeep is now uncondemned and undrained.
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			makePodHealthy(pod0)
			pod0.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodCondemned: "true",
				slinkyv1beta1.AnnotationPodDeadline:  time.Now().Add(time.Hour).Format(time.RFC3339),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod1)
			pod1.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodCondemned: "true",
				slinkyv1beta1.AnnotationPodDeadline:  time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			}
			k8sclient := fake.NewFakeClient(nodeset, pod0, pod1)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED, slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod is pending termination for scale-in")),
					},
					{
						Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED, slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod is pending termination for scale-in")),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "earlier deadline condemned pod keeps drain and uncondemns displaced condemned pod",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod0, pod1},
					hash:    hash,
				},
				wantErr:         false,
				wantCordoned:    []*corev1.Pod{pod0},
				wantNotCordoned: []*corev1.Pod{pod1},
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
			nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			// pod0 has a slightly earlier deadline within hysteresis of condemned pod1,
			// so pod1 stays condemned and pod0 is not condemned.
			pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			makePodHealthy(pod0)
			pod0.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodDeadline: time.Now().Add(time.Hour).Format(time.RFC3339),
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod1)
			pod1.Annotations = map[string]string{
				slinkyv1beta1.AnnotationPodCondemned: "true",
				slinkyv1beta1.AnnotationPodDeadline:  time.Now().Add(time.Hour + time.Minute).Format(time.RFC3339),
			}
			k8sclient := fake.NewFakeClient(nodeset, pod0, pod1)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}),
					},
					{
						Name:   ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State:  ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED, slurmapi.V0044NodeStateDRAIN}),
						Reason: ptr.To(slurmcontrol.FormatNodeReason("Pod is pending termination for scale-in")),
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			return testCaseFields{
				name: "condemned candidate within deadline hysteresis is not overtaken by busy pod",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod0, pod1},
					hash:    hash,
				},
				wantErr:         false,
				wantCordoned:    []*corev1.Pod{pod1},
				wantNotCordoned: []*corev1.Pod{pod0},
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.syncRollingUpdate(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			slurmClient := tt.fields.ClientMap.Get(types.NamespacedName{
				Namespace: tt.args.nodeset.Namespace,
				Name:      tt.args.nodeset.Spec.ControllerRef.Name,
			})
			for _, pod := range tt.wantCordoned {
				gotPod := &corev1.Pod{}
				if err := r.Get(tt.args.ctx, client.ObjectKeyFromObject(pod), gotPod); err != nil {
					t.Fatalf("Get pod: %v", err)
				}
				if got, want := podutils.IsPodCordon(gotPod) || podutils.IsPodCondemned(gotPod), true; got != want {
					t.Errorf("IsPodCordon||IsPodCondemned(%s) = %v, want %v", pod.Name, got, want)
				}
				isDrain, err := isNodeDrain(tt.args.ctx, slurmClient, pod)
				require.NoError(t, err)
				if !isDrain {
					t.Errorf("isNodeDrain(%s) = false, want true", pod.Name)
				}
			}
			for _, pod := range tt.wantNotCordoned {
				gotPod := &corev1.Pod{}
				if err := r.Get(tt.args.ctx, client.ObjectKeyFromObject(pod), gotPod); err != nil {
					t.Fatalf("Get pod: %v", err)
				}
				if got, want := podutils.IsPodCordon(gotPod) || podutils.IsPodCondemned(gotPod), false; got != want {
					t.Errorf("IsPodCordon||IsPodCondemned(%s) = %v, want %v", pod.Name, got, want)
				}
				isDrain, err := isNodeDrain(tt.args.ctx, slurmClient, pod)
				require.NoError(t, err)
				if isDrain {
					t.Errorf("isNodeDrain(%s) = true, want false", pod.Name)
				}
			}
			for _, pod := range tt.wantDeleted {
				gotPod := &corev1.Pod{}
				err := r.Get(tt.args.ctx, client.ObjectKeyFromObject(pod), gotPod)
				if err == nil {
					t.Errorf("expected pod %s to be deleted, but it still exists", pod.Name)
				} else if !apierrors.IsNotFound(err) {
					t.Errorf("Client.Get() unexpected error = %v", err)
				}
			}
		})
	}

	t.Run("candidate switching lifecycle across reconciles", func(t *testing.T) {
		ctx := t.Context()
		base := time.Now().Truncate(time.Second)
		nodeset := newNodeSet("foo", controller.Name, 2)
		nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
		nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
		}
		pod0 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
		makePodHealthy(pod0)
		pod0.Annotations = map[string]string{
			slinkyv1beta1.AnnotationPodDeadline: base.Add(24 * time.Hour).Format(time.RFC3339),
		}
		pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
		makePodHealthy(pod1)
		pod1.Annotations = map[string]string{
			slinkyv1beta1.AnnotationPodDeadline: base.Add(2 * time.Hour).Format(time.RFC3339),
		}
		k8sclient := fake.NewFakeClient(nodeset, pod0, pod1)
		slurmNodeList := &slurmapi.V0044NodeObjectList{
			Items: []slurmapi.V0044Node{
				{
					Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod0)),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}),
				},
				{
					Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}),
				},
			},
		}
		slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
		r := newNodeSetController(k8sclient, newClientMap(controller.Name, slurmClient))

		reconcileOnce := func() {
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod0), pod0))
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod1), pod1))
			pods := []*corev1.Pod{pod0, pod1}
			require.NoError(t, r.syncCordon(ctx, nodeset, pods))
			require.NoError(t, r.syncRollingUpdate(ctx, nodeset, pods, hash))
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod0), pod0))
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod1), pod1))
		}
		assertCandidate := func(condemned, kept *corev1.Pod) {
			t.Helper()
			require.True(t, podutils.IsPodCondemned(condemned))
			require.False(t, podutils.IsPodCondemned(kept))
			condemnedDrain, err := isNodeDrain(ctx, slurmClient, condemned)
			require.NoError(t, err)
			require.True(t, condemnedDrain)
			keptDrain, err := isNodeDrain(ctx, slurmClient, kept)
			require.NoError(t, err)
			require.False(t, keptDrain)
		}

		// Reconcile 1: pod1 has earlier deadline (+2h vs +24h), so pod1 is condemned and drained.
		reconcileOnce()
		assertCandidate(pod1, pod0)

		// Reconcile 2: pod0 deadline moves slightly earlier (+1h58m vs +2h), within 5m hysteresis -> no swap.
		pod0.Annotations[slinkyv1beta1.AnnotationPodDeadline] = base.Add(2*time.Hour - 2*time.Minute).Format(time.RFC3339)
		require.NoError(t, r.Update(ctx, pod0))
		reconcileOnce()
		assertCandidate(pod1, pod0)

		// Reconcile 3: pod0 deadline shortens to +30m (beyond hysteresis), so pod0 is condemned and drained,
		// while pod1 (still within its settle window) stays condemned/drained.
		pod0.Annotations[slinkyv1beta1.AnnotationPodDeadline] = base.Add(30 * time.Minute).Format(time.RFC3339)
		require.NoError(t, r.Update(ctx, pod0))
		reconcileOnce()
		require.True(t, podutils.IsPodCondemned(pod0))
		require.False(t, podutils.IsPodCondemnedSettled(pod0, time.Now()))
		require.True(t, podutils.IsPodCondemned(pod1))
		for _, pod := range []*corev1.Pod{pod0, pod1} {
			isDrain, err := isNodeDrain(ctx, slurmClient, pod)
			require.NoError(t, err)
			require.True(t, isDrain)
		}

		// Reconcile 4: immediate next reconcile (before CondemnSettleWindow elapses, job cache still stale)
		// still holds both candidates condemned and drained.
		reconcileOnce()
		require.True(t, podutils.IsPodCondemned(pod0))
		require.True(t, podutils.IsPodCondemned(pod1))

		// Reconcile 5: settle window has elapsed on both candidates, and a long job was allocated to pod0
		// just before it drained (+48h vs +2h) -> pod1 wins again and settled pod0 in podsToKeep is uncondemned and undrained.
		pod1.Annotations[slinkyv1beta1.AnnotationPodCondemned] = base.Add(-2 * podutils.CondemnSettleWindow).Format(time.RFC3339)
		require.NoError(t, r.Update(ctx, pod1))
		pod0.Annotations[slinkyv1beta1.AnnotationPodCondemned] = base.Add(-2 * podutils.CondemnSettleWindow).Format(time.RFC3339)
		pod0.Annotations[slinkyv1beta1.AnnotationPodDeadline] = base.Add(48 * time.Hour).Format(time.RFC3339)
		require.NoError(t, r.Update(ctx, pod0))
		reconcileOnce()
		assertCandidate(pod1, pod0)

		// Reconcile 6: pod0's job finishes early (+30m vs +2h) -> pod0 is condemned/drained and settled pod1 in podsToKeep is uncondemned/undrained.
		pod0.Annotations[slinkyv1beta1.AnnotationPodDeadline] = base.Add(30 * time.Minute).Format(time.RFC3339)
		require.NoError(t, r.Update(ctx, pod0))
		reconcileOnce()
		assertCandidate(pod0, pod1)

		// Reconcile 7: pod0 finishes its workload (IDLE+DRAIN) -> pod0 is deleted, pod1 stays uncondemned/undrained.
		slurmNode0 := &slurmapi.V0044Node{}
		require.NoError(t, slurmClient.Get(ctx, slurmobject.ObjectKey(nodesetutils.GetSlurmNodeName(pod0)), slurmNode0))
		slurmNode0.State = ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE, slurmapi.V0044NodeStateDRAIN})
		require.NoError(t, slurmClient.Update(ctx, slurmNode0, slurmapi.V0044UpdateNodeMsg{}))
		pods := []*corev1.Pod{pod0, pod1}
		require.NoError(t, r.syncCordon(ctx, nodeset, pods))
		require.NoError(t, r.syncRollingUpdate(ctx, nodeset, pods, hash))
		require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(pod0), pod0)))
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod1), pod1))
		require.False(t, podutils.IsPodCondemned(pod1))
		pod1Drain, err := isNodeDrain(ctx, slurmClient, pod1)
		require.NoError(t, err)
		require.False(t, pod1Drain)
	})
}

func TestNodeSetReconciler_syncScheduledUpdate(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	const hash = "12345"
	type fields struct {
		Client    client.Client
		ClientMap *clientmap.ClientMap
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pods    []*corev1.Pod
		hash    string
	}
	type testCaseFields struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}
	tests := []testCaseFields{
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
			startTime := time.Now()
			endTime := startTime.Add(time.Hour)
			nodeset.Spec.UpdateStrategy.ScheduledUpdate = slinkyv1beta1.ScheduledUpdateNodeSetStrategy{
				StartTime: metav1.Time{Time: startTime},
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			makePodHealthy(pod2)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmReservationList := &slurmapi.V0044ReservationInfoObjectList{
				Items: []slurmapi.V0044ReservationInfo{
					{
						Name:      ptr.To("SlurmOperatorMaint-foo"),
						StartTime: &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(startTime.Unix()), Set: ptr.To(true)},
						EndTime:   &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(endTime.Unix()), Set: ptr.To(true)},
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList, slurmReservationList)
			return testCaseFields{
				name: "update",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
			startTime := time.Now()
			endTime := startTime.Add(time.Hour)
			nodeset.Spec.UpdateStrategy.ScheduledUpdate = slinkyv1beta1.ScheduledUpdateNodeSetStrategy{
				StartTime: metav1.Time{Time: startTime},
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, hash)
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, hash)
			makePodHealthy(pod2)
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod2)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmReservationList := &slurmapi.V0044ReservationInfoObjectList{
				Items: []slurmapi.V0044ReservationInfo{
					{
						Name:      ptr.To("SlurmOperatorMaint-foo"),
						StartTime: &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(startTime.Unix()), Set: ptr.To(true)},
						EndTime:   &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(endTime.Unix()), Set: ptr.To(true)},
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList, slurmReservationList)
			return testCaseFields{
				name: "no update",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
		func() testCaseFields {
			nodeset := newNodeSet("foo", controller.Name, 2)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
			startTime := time.Now()
			endTime := startTime.Add(time.Hour)

			nodeset.Spec.UpdateStrategy.ScheduledUpdate = slinkyv1beta1.ScheduledUpdateNodeSetStrategy{
				StartTime: metav1.Time{Time: startTime},
			}
			pod1 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
			makePodHealthy(pod1)
			pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
			k8sclient := fake.NewFakeClient(nodeset, pod1, pod2)
			slurmNodeList := &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(pod1)),
						State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
					},
				},
			}
			slurmReservationList := &slurmapi.V0044ReservationInfoObjectList{
				Items: []slurmapi.V0044ReservationInfo{
					{
						Name:      ptr.To("SlurmOperatorMaint-foo"),
						StartTime: &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(startTime.Unix()), Set: ptr.To(true)},
						EndTime:   &slurmapi.V0044Uint64NoValStruct{Number: ptr.To(endTime.Unix()), Set: ptr.To(true)},
					},
				},
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList, slurmReservationList)
			return testCaseFields{
				name: "update, with unhealthy",
				fields: fields{
					Client:    k8sclient,
					ClientMap: newClientMap(controller.Name, slurmClient),
				},
				args: args{
					ctx:     context.TODO(),
					nodeset: nodeset,
					pods:    []*corev1.Pod{pod1, pod2},
					hash:    hash,
				},
				wantErr: false,
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, tt.fields.ClientMap)
			err := r.syncScheduledUpdate(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestNodeSetReconciler_splitUpdatePods(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	now := metav1.Now()
	const hash = "12345"
	type fields struct {
		Client client.Client
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
		pods    []*corev1.Pod
		hash    string
	}
	tests := []struct {
		name             string
		fields           fields
		args             args
		wantPodsToDelete []string
		wantPodsToKeep   []string
	}{
		{
			name: "OnDelete",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				nodeset: func() *slinkyv1beta1.NodeSet {
					nodeset := newNodeSet("foo", controller.Name, 0)
					nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.OnDeleteNodeSetStrategyType
					return nodeset
				}(),
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-0",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: hash,
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodFailed,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-1",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
				},
				hash: hash,
			},
			wantPodsToDelete: []string{},
			wantPodsToKeep:   []string{"pod-0", "pod-1"},
		},
		{
			name: "RollingUpdate",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				nodeset: func() *slinkyv1beta1.NodeSet {
					nodeset := newNodeSet("foo", controller.Name, 0)
					nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
					nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
						MaxUnavailable: ptr.To(intstr.FromString("100%")),
					}
					return nodeset
				}(),
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-0",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: hash,
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodFailed,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-1",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
				},
				hash: hash,
			},
			wantPodsToDelete: []string{},
			wantPodsToKeep:   []string{"pod-0", "pod-1"},
		},
		{
			name: "RollingUpdate throttled by terminating pod",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				nodeset: func() *slinkyv1beta1.NodeSet {
					nodeset := newNodeSet("foo", controller.Name, 2)
					nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
					nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
						MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					}
					return nodeset
				}(),
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "pod-0",
							DeletionTimestamp: &now,
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-1",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
				},
				hash: hash,
			},
			wantPodsToDelete: []string{},
			wantPodsToKeep:   []string{"pod-1"},
		},
		{
			name: "RollingUpdate ignores scale-in remnants",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				nodeset: func() *slinkyv1beta1.NodeSet {
					nodeset := newNodeSet("foo", controller.Name, 1)
					nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
					nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
						MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					}
					return nodeset
				}(),
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-0",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "pod-1",
							DeletionTimestamp: &now,
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
						},
					},
				},
				hash: hash,
			},
			wantPodsToDelete: []string{"pod-0"},
			wantPodsToKeep:   []string{},
		},
		{
			name: "RollingUpdate percentage budget",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx: context.TODO(),
				nodeset: func() *slinkyv1beta1.NodeSet {
					nodeset := newNodeSet("foo", controller.Name, 4)
					nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.RollingUpdateNodeSetStrategyType
					nodeset.Spec.UpdateStrategy.RollingUpdate = slinkyv1beta1.RollingUpdateNodeSetStrategy{
						MaxUnavailable: ptr.To(intstr.FromString("50%")),
					}
					return nodeset
				}(),
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-0",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: hash,
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-1",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-2",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-3",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{
									Type:               corev1.PodReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: now,
								},
							},
						},
					},
				},
				hash: hash,
			},
			wantPodsToDelete: []string{"pod-3"},
			wantPodsToKeep:   []string{"pod-0", "pod-1", "pod-2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			gotPodsToDelete, gotPodsToKeep := r.splitUpdatePods(tt.args.ctx, tt.args.nodeset, tt.args.pods, tt.args.hash)

			gotPodsToDeleteOrdered := make([]string, len(gotPodsToDelete))
			for i := range gotPodsToDelete {
				gotPodsToDeleteOrdered[i] = gotPodsToDelete[i].Name
			}
			gotPodsToKeepOrdered := make([]string, len(gotPodsToKeep))
			for i := range gotPodsToKeep {
				gotPodsToKeepOrdered[i] = gotPodsToKeep[i].Name
			}

			slices.Sort(gotPodsToDeleteOrdered)
			slices.Sort(gotPodsToKeepOrdered)
			require.Equal(t, tt.wantPodsToDelete, gotPodsToDeleteOrdered)
			require.Equal(t, tt.wantPodsToKeep, gotPodsToKeepOrdered)
		})
	}
}

func Test_findUpdatedPods(t *testing.T) {
	type args struct {
		pods []*corev1.Pod
		hash string
	}
	tests := []struct {
		name        string
		args        args
		wantNewPods []string
		wantOldPods []string
	}{
		{
			name: "1 new, 1 old",
			args: func() args {
				const hash = "12345"
				pods := []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-0",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: hash,
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pod-1",
							Labels: map[string]string{
								history.ControllerRevisionHashLabel: "",
							},
						},
					},
				}
				return args{
					pods: pods,
					hash: hash,
				}
			}(),
			wantNewPods: []string{"pod-0"},
			wantOldPods: []string{"pod-1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotNewPods, gotOldPods := findUpdatedPods(tt.args.pods, tt.args.hash)

			gotNewPodsOrdered := make([]string, len(gotNewPods))
			for i := range tt.wantNewPods {
				gotNewPodsOrdered[i] = gotNewPods[i].Name
			}
			gotOldPodsOrdered := make([]string, len(gotOldPods))
			for i := range tt.wantNewPods {
				gotOldPodsOrdered[i] = gotOldPods[i].Name
			}

			slices.Sort(gotNewPodsOrdered)
			slices.Sort(gotOldPodsOrdered)
			require.Equal(t, tt.wantNewPods, gotNewPodsOrdered)
			require.Equal(t, tt.wantOldPods, gotOldPodsOrdered)
		})
	}
}

func TestNodeSetReconciler_syncClusterWorkerService(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	type fields struct {
		Client client.Client
	}
	type args struct {
		ctx     context.Context
		nodeset *slinkyv1beta1.NodeSet
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "success",
			fields: fields{
				Client: fake.NewFakeClient(),
			},
			args: args{
				ctx:     context.TODO(),
				nodeset: newNodeSet("gpu-1", controller.Name, 2),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newNodeSetController(tt.fields.Client, nil)
			err := r.syncClusterWorkerService(tt.args.ctx, tt.args.nodeset)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestNodeSetReconciler_syncSlurmTopology(t *testing.T) {
	const (
		existingTopology = "topo-block:old"
		nodeTopology     = "topo-block:b0"
	)

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node1",
			Annotations: map[string]string{
				slinkyv1beta1.AnnotationNodeTopologySpec: nodeTopology,
			},
		},
	}
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 2)
	pendingPod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
	pendingPod.Annotations[slinkyv1beta1.AnnotationNodeTopologySpec] = existingTopology
	allocatedPod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
	allocatedPod.Spec.NodeName = node.Name
	allocatedPod.Annotations[slinkyv1beta1.AnnotationNodeTopologySpec] = existingTopology
	noAnnotationsPod := allocatedPod.DeepCopy()
	noAnnotationsPod.Annotations = nil

	tests := []struct {
		name         string
		syncTopology *bool
		pod          *corev1.Pod
		wantTopology string
	}{
		{
			name:         "pending",
			pod:          pendingPod,
			wantTopology: existingTopology,
		},
		{
			name:         "default",
			pod:          allocatedPod,
			wantTopology: nodeTopology,
		},
		{
			name:         "enabled",
			syncTopology: ptr.To(true),
			pod:          allocatedPod,
			wantTopology: nodeTopology,
		},
		{
			name:         "disabled",
			syncTopology: ptr.To(false),
			pod:          allocatedPod,
			wantTopology: existingTopology,
		},
		{
			name:         "nil annotations",
			pod:          noAnnotationsPod,
			wantTopology: nodeTopology,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			nodeset := nodeset.DeepCopy()
			nodeset.Spec.SyncTopology = tt.syncTopology
			pod := tt.pod.DeepCopy()
			kubeClient := fake.NewFakeClient(node.DeepCopy(), pod.DeepCopy())
			slurmNodeList := &slurmapi.V0044NodeObjectList{}
			if pod.Spec.NodeName != "" {
				slurmNodeList.Items = []slurmapi.V0044Node{
					{
						Name:     ptr.To(nodesetutils.GetSlurmNodeName(pod)),
						State:    ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
						Topology: ptr.To(existingTopology),
					},
				}
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, slurmNodeList)
			r := newNodeSetController(kubeClient, newClientMap(controller.Name, sclient))

			require.NoError(t, r.syncSlurmTopology(ctx, nodeset, []*corev1.Pod{pod}))

			gotPod := &corev1.Pod{}
			require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod), "Get() failed")
			require.Equal(t, tt.wantTopology, gotPod.Annotations[slinkyv1beta1.AnnotationNodeTopologySpec], "syncSlurmTopology() pod topology")

			if pod.Spec.NodeName == "" {
				return
			}

			gotSlurmNode := &slurmapi.V0044Node{}
			slurmNodeKey := slurmclient.ObjectKey(nodesetutils.GetSlurmNodeName(pod))
			require.NoError(t, sclient.Get(ctx, slurmNodeKey, gotSlurmNode), "Get() failed")
			require.Equal(t, tt.wantTopology, ptr.Deref(gotSlurmNode.Topology, ""), "syncSlurmTopology() Slurm node topology")
		})
	}
}

func TestNodeSetReconciler_syncSlurmFeatures(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node0",
		},
	}
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node1",
			Annotations: map[string]string{
				slinkyv1beta1.AnnotationNodeFeaturesSpec: "nn-75bfcf47ca3e4f7dc,GPU",
			},
		},
	}
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	nodeset := newNodeSet("foo", controller.Name, 3)
	pod := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
	pod2 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 1, "")
	pod2.Spec.NodeName = node2.Name
	pod3 := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 2, "")
	pod3.Spec.NodeName = node.Name
	nodeEq := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-eq",
			Annotations: map[string]string{
				slinkyv1beta1.AnnotationNodeFeaturesSpec: "location=us-east-2,nn-aaaa1111",
			},
		},
	}
	podEq := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 3, "")
	podEq.Spec.NodeName = nodeEq.Name

	// DaemonSet-mode pod: GetSlurmNodeName resolves the Slurm node name from
	// pod.Spec.Hostname (set by the daemonset pod builder), exercising the other
	// branch from the StatefulSet-mode pods above.
	dnode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dnode",
			Annotations: map[string]string{
				slinkyv1beta1.AnnotationNodeFeaturesSpec: "nn-bbbb2222,IB",
			},
		},
	}
	daemonPod := newDaemonPodForNodeSet("foo-daemon", dnode.Name, nodeset)
	daemonPod.Spec.Hostname = dnode.Name

	// Node without the features annotation, with a pod whose Slurm node still carries
	// a stale operator-prefixed feature, used to verify cleanup on annotation removal.
	nodeClean := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-clean"}}
	podClean := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 4, "")
	podClean.Spec.NodeName = nodeClean.Name

	prefix := slinkyv1beta1.NodeFeaturePrefix
	// slurmNodeForPod returns a one-node list for the pod's Slurm node, seeded with
	// the given features in both available and active (e.g. the registration baseline).
	slurmNodeForPod := func(p *corev1.Pod, features ...string) *slurmapi.V0044NodeObjectList {
		n := slurmapi.V0044Node{
			Name:  ptr.To(nodesetutils.GetSlurmNodeName(p)),
			State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE}),
		}
		if len(features) > 0 {
			n.Features = ptr.To(slurmapi.V0044CsvString(features))
			n.ActiveFeatures = ptr.To(slurmapi.V0044CsvString(features))
		}
		return &slurmapi.V0044NodeObjectList{Items: []slurmapi.V0044Node{n}}
	}

	tests := []struct {
		name         string
		client       client.Client
		slurmNodes   *slurmapi.V0044NodeObjectList // Slurm node registered for the pod, or nil
		nodeset      *slinkyv1beta1.NodeSet
		pods         []*corev1.Pod
		wantFeatures []string
		wantNoUpdate bool // assert the reconcile issues no Slurm node update
		wantErr      bool
	}{
		{
			name:         "pending",
			client:       fake.NewFakeClient(node.DeepCopy(), node2.DeepCopy(), pod.DeepCopy()),
			nodeset:      nodeset,
			pods:         []*corev1.Pod{pod.DeepCopy()},
			wantNoUpdate: true,
		},
		{
			name:       "allocated with annotation",
			client:     fake.NewFakeClient(node.DeepCopy(), node2.DeepCopy(), pod2.DeepCopy()),
			slurmNodes: slurmNodeForPod(pod2, "foo"),
			nodeset:    nodeset,
			pods:       []*corev1.Pod{pod2.DeepCopy()},
			// Baseline "foo" preserved; annotation "nn-75bfcf47ca3e4f7dc,GPU" applied under the prefix.
			wantFeatures: []string{"foo", prefix + "GPU", prefix + "nn-75bfcf47ca3e4f7dc"},
		},
		{
			name:       "allocated without annotation skips update",
			client:     fake.NewFakeClient(node.DeepCopy(), node2.DeepCopy(), pod3.DeepCopy()),
			slurmNodes: slurmNodeForPod(pod3, "foo"),
			nodeset:    nodeset,
			pods:       []*corev1.Pod{pod3.DeepCopy()},
			// No annotation and no prefixed features present: nothing to do.
			wantNoUpdate: true,
			wantFeatures: []string{"foo"},
		},
		{
			name:       "annotation removed clears prefixed features",
			client:     fake.NewFakeClient(nodeClean.DeepCopy(), podClean.DeepCopy()),
			slurmNodes: slurmNodeForPod(podClean, "foo", prefix+"stale"),
			nodeset:    nodeset,
			pods:       []*corev1.Pod{podClean.DeepCopy()},
			// No annotation: strip the operator-prefixed feature, preserve the baseline.
			wantFeatures: []string{"foo"},
		},
		{
			name:       "allocated with =-bearing feature",
			client:     fake.NewFakeClient(nodeEq.DeepCopy(), podEq.DeepCopy()),
			slurmNodes: slurmNodeForPod(podEq, "foo"),
			nodeset:    nodeset,
			pods:       []*corev1.Pod{podEq.DeepCopy()},
			// annotation is comma-split only, so "location=us-east-2" stays a single feature token
			wantFeatures: []string{"foo", prefix + "location=us-east-2", prefix + "nn-aaaa1111"},
		},
		{
			name:       "daemonset mode with annotation",
			client:     fake.NewFakeClient(dnode.DeepCopy(), daemonPod.DeepCopy()),
			slurmNodes: slurmNodeForPod(daemonPod, "foo"),
			nodeset:    nodeset,
			pods:       []*corev1.Pod{daemonPod.DeepCopy()},
			// DaemonSet pods resolve the Slurm node name via pod.Spec.Hostname.
			wantFeatures: []string{"foo", prefix + "IB", prefix + "nn-bbbb2222"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			updates := 0
			funcs := sinterceptor.Funcs{}
			if tt.wantNoUpdate {
				// Count (and suppress) Slurm node updates so we can assert none are issued.
				funcs.Update = func(_ context.Context, _ slurmobject.Object, _ any, _ ...slurmclient.UpdateOption) error {
					updates++
					return nil
				}
			}
			var lists []slurmobject.ObjectList
			if tt.slurmNodes != nil {
				lists = append(lists, tt.slurmNodes)
			}
			clientMap := newClientMap(controller.Name, newFakeClientList(funcs, lists...))
			r := newNodeSetController(tt.client, clientMap)
			gotErr := r.syncSlurmFeatures(ctx, tt.nodeset, tt.pods)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("syncSlurmFeatures() failed: %v", gotErr)
				}
				return
			}
			if tt.wantErr {
				t.Fatal("syncSlurmFeatures() succeeded unexpectedly")
			}
			if tt.wantNoUpdate && updates != 0 {
				t.Errorf("syncSlurmFeatures() issued %d Slurm update(s), want 0", updates)
			}
			for _, pod := range tt.pods {
				if pod.Spec.NodeName == "" {
					continue
				}
				mapKey := types.NamespacedName{
					Namespace: tt.nodeset.Namespace,
					Name:      tt.nodeset.Spec.ControllerRef.Name,
				}
				sclient := clientMap.Get(mapKey)
				if sclient == nil {
					continue
				}
				slurmNode := &slurmapi.V0044Node{}
				slurmNodeKey := slurmclient.ObjectKey(nodesetutils.GetSlurmNodeName(pod))
				if err := sclient.Get(ctx, slurmNodeKey, slurmNode); err != nil {
					t.Errorf("Get() failed: %v", err)
				}
				gotAvail := ptr.Deref(slurmNode.Features, slurmapi.V0044CsvString{})
				gotActive := ptr.Deref(slurmNode.ActiveFeatures, slurmapi.V0044CsvString{})
				slices.Sort(gotAvail)
				slices.Sort(gotActive)
				want := slices.Clone(tt.wantFeatures)
				slices.Sort(want)
				if !slices.Equal(gotAvail, want) {
					t.Errorf("Slurm node available features = %v, want %v", gotAvail, want)
				}
				if !slices.Equal(gotActive, want) {
					t.Errorf("Slurm node active features = %v, want %v", gotActive, want)
				}
			}
		})
	}
}

func TestGetNodesToDaemonPods(t *testing.T) {
	nodeset := newNodeSet("foo", "ctrl", 1)
	nodeset.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
	nodeset2 := newNodeSet("foo2", "ctrl", 1)
	nodeset2.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = slinkyv1beta1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := newNodeSetController(client, nil)

	cases := map[string]struct {
		includeDeletedTerminal bool
		pods                   []*corev1.Pod
		expectedPodNames       []string
	}{
		"exclude deleted terminal pods": {
			pods: []*corev1.Pod{
				newDaemonPodForNodeSet("matching-owned-0", "node-0", nodeset),
				newDaemonPodForNodeSet("matching-orphan-0", "node-0", nil),
				newDaemonPodForNodeSet("matching-owned-1", "node-1", nodeset),
				newDaemonPodForNodeSet("matching-orphan-1", "node-1", nil),
				func() *corev1.Pod {
					pod := newDaemonPodForNodeSet("matching-owned-succeeded-pod-0", "node-0", nodeset)
					pod.Status = corev1.PodStatus{Phase: corev1.PodSucceeded}
					return pod
				}(),
				func() *corev1.Pod {
					pod := newDaemonPodForNodeSet("matching-owned-failed-pod-1", "node-1", nodeset)
					pod.Status = corev1.PodStatus{Phase: corev1.PodFailed}
					return pod
				}(),
				func() *corev1.Pod {
					pod := newDaemonPodForNodeSet("matching-owned-succeeded-deleted-pod-0", "node-0", nodeset)
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					pod.Status = corev1.PodStatus{Phase: corev1.PodSucceeded}
					return pod
				}(),
				func() *corev1.Pod {
					pod := newDaemonPodForNodeSet("matching-owned-failed-deleted-pod-1", "node-1", nodeset)
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					pod.Status = corev1.PodStatus{Phase: corev1.PodFailed}
					return pod
				}(),
			},
			expectedPodNames: []string{
				"matching-owned-0", "matching-orphan-0", "matching-owned-1", "matching-orphan-1",
				"matching-owned-succeeded-pod-0", "matching-owned-failed-pod-1",
			},
		},
		"include deleted terminal pods": {
			includeDeletedTerminal: true,
			pods: []*corev1.Pod{
				newDaemonPodForNodeSet("matching-owned-0", "node-0", nodeset),
				newDaemonPodForNodeSet("matching-orphan-0", "node-0", nil),
				newDaemonPodForNodeSet("matching-owned-1", "node-1", nodeset),
				newDaemonPodForNodeSet("matching-orphan-1", "node-1", nil),
				func() *corev1.Pod {
					pod := newDaemonPodForNodeSet("matching-owned-succeeded-pod-0", "node-0", nodeset)
					pod.Status = corev1.PodStatus{Phase: corev1.PodSucceeded}
					return pod
				}(),
				func() *corev1.Pod {
					pod := newDaemonPodForNodeSet("matching-owned-failed-deleted-pod-1", "node-1", nodeset)
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					pod.Status = corev1.PodStatus{Phase: corev1.PodFailed}
					return pod
				}(),
			},
			expectedPodNames: []string{
				"matching-owned-0", "matching-orphan-0", "matching-owned-1", "matching-orphan-1",
				"matching-owned-succeeded-pod-0", "matching-owned-failed-deleted-pod-1",
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			nodesToDaemonPods := r.getNodesToDaemonPods(ctx, nodeset, tc.pods, tc.includeDeletedTerminal)
			gotPods := map[string]bool{}
			for node, pods := range nodesToDaemonPods {
				for _, pod := range pods {
					require.Equal(t, node, pod.Spec.NodeName, "pod %v grouped into %v but belongs in %v", pod.Name, node, pod.Spec.NodeName)
					gotPods[pod.Name] = true
				}
			}
			for _, wantName := range tc.expectedPodNames {
				require.True(t, gotPods[wantName], "expected pod %v but didn't get it", wantName)
				delete(gotPods, wantName)
			}
			for podName := range gotPods {
				require.Fail(t, "unexpected pod was returned", "unexpected pod %v was returned", podName)
			}
		})
	}
}

// newNodeForNodeSetTest returns a node for NodeShouldRunDaemonPod tests.
func newNodeForNodeSetTest(name string, labels map[string]string, unschedulable bool) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceMemory: *resource.NewQuantity(100*1024*1024, resource.BinarySI),
				corev1.ResourceCPU:    *resource.NewMilliQuantity(1000, resource.DecimalSI),
			},
		},
		Spec: corev1.NodeSpec{
			Unschedulable: unschedulable,
		},
	}
	return node
}

func TestNodeShouldRunDaemonPod(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "slurm",
			Namespace: corev1.NamespaceDefault,
		},
	}
	sch := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sch)
	_ = slinkyv1beta1.AddToScheme(sch)

	// NodeSet with no extra constraints (template has default pod spec from newNodeSet).
	nodeSetBasic := newNodeSet("foo", controller.Name, 1)
	nodeSetBasic.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset

	// NodeSet with NodeSelector that does not match node (node has type=production, selector wants type=test).
	nodeSetNodeSelectorMismatch := newNodeSet("foo", controller.Name, 1)
	nodeSetNodeSelectorMismatch.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
	nodeSetNodeSelectorMismatch.Spec.Template.PodSpecWrapper.NodeSelector = map[string]string{"type": "test"}

	// NodeSet with NodeSelector that matches node (type=production).
	nodeSetNodeSelectorMatch := newNodeSet("foo", controller.Name, 1)
	nodeSetNodeSelectorMatch.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
	nodeSetNodeSelectorMatch.Spec.Template.PodSpecWrapper.NodeSelector = map[string]string{"type": "production"}

	// NodeSet with NodeAffinity required type=production -> matches node with type=production.
	nodeSetAffinityMatch := newNodeSet("foo", controller.Name, 1)
	nodeSetAffinityMatch.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
	nodeSetAffinityMatch.Spec.Template.PodSpecWrapper.Affinity = &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      "type",
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"production"},
					}},
				}},
			},
		},
	}

	// NodeSet with NodeAffinity required type=production -> does NOT match node with type=staging.
	nodeSetAffinityMismatch := newNodeSet("foo", controller.Name, 1)
	nodeSetAffinityMismatch.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
	nodeSetAffinityMismatch.Spec.Template.PodSpecWrapper.Affinity = &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      "type",
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"production"},
					}},
				}},
			},
		},
	}

	cases := []struct {
		predicateName                    string
		node                             *corev1.Node
		nodeset                          *slinkyv1beta1.NodeSet
		shouldRun, shouldContinueRunning bool
	}{
		{
			predicateName:         "ShouldRunDaemonPod",
			node:                  newNodeForNodeSetTest("test-node", map[string]string{"type": "production"}, false),
			nodeset:               nodeSetBasic,
			shouldRun:             true,
			shouldContinueRunning: true,
		},
		{
			predicateName:         "ErrNodeSelectorNotMatch",
			node:                  newNodeForNodeSetTest("test-node", map[string]string{"type": "production"}, false),
			nodeset:               nodeSetNodeSelectorMismatch,
			shouldRun:             false,
			shouldContinueRunning: false,
		},
		{
			predicateName:         "ShouldRunDaemonPod_NodeSelectorMatch",
			node:                  newNodeForNodeSetTest("test-node", map[string]string{"type": "production"}, false),
			nodeset:               nodeSetNodeSelectorMatch,
			shouldRun:             true,
			shouldContinueRunning: true,
		},
		{
			predicateName:         "ShouldRunDaemonPod_NodeAffinityMatch",
			node:                  newNodeForNodeSetTest("test-node", map[string]string{"type": "production"}, false),
			nodeset:               nodeSetAffinityMatch,
			shouldRun:             true,
			shouldContinueRunning: true,
		},
		{
			predicateName:         "ShouldRunDaemonPodOnUnschedulableNode",
			node:                  newNodeForNodeSetTest("test-node", map[string]string{"type": "production"}, true),
			nodeset:               nodeSetBasic,
			shouldRun:             true,
			shouldContinueRunning: true,
		},
		{
			predicateName:         "ErrNodeAffinityNotMatch",
			node:                  newNodeForNodeSetTest("test-node", map[string]string{"type": "staging"}, false),
			nodeset:               nodeSetAffinityMismatch,
			shouldRun:             false,
			shouldContinueRunning: false,
		},
	}

	for _, c := range cases {
		t.Run(c.predicateName, func(t *testing.T) {
			ctx := context.Background()
			client := fake.NewClientBuilder().
				WithScheme(sch).
				WithObjects(controller).
				Build()
			r := newNodeSetController(client, nil)

			shouldRun, shouldContinueRunning := r.NodeShouldRunDaemonPod(ctx, c.node, c.nodeset)
			require.Equal(t, c.shouldRun, shouldRun, "NodeShouldRunDaemonPod(): predicateName: %v expected shouldRun: %v, got: %v", c.predicateName, c.shouldRun, shouldRun)
			require.Equal(t, c.shouldContinueRunning, shouldContinueRunning, "NodeShouldRunDaemonPod(): predicateName: %v expected shouldContinueRunning: %v, got: %v", c.predicateName, c.shouldContinueRunning, shouldContinueRunning)
		})
	}
}

func TestNodeSetReconciler_podsShouldBeOnNode(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "slurm",
			Namespace: corev1.NamespaceDefault,
		},
	}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = slinkyv1beta1.AddToScheme(scheme)

	nodesetBasic := newNodeSet("foo", controller.Name, 1)
	nodesetBasic.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset

	nodesetNodeSelectorMismatch := newNodeSet("bar", controller.Name, 1)
	nodesetNodeSelectorMismatch.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
	nodesetNodeSelectorMismatch.Spec.Template.PodSpecWrapper.NodeSelector = map[string]string{"type": "test"}

	nodeReady := newNodeForNodeSetTest("node-ready", map[string]string{"type": "production"}, false)
	nodeMismatch := newNodeForNodeSetTest("node-mismatch", map[string]string{"type": "production"}, false)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(controller).
		Build()
	r := newNodeSetController(client, nil)

	ctx := context.Background()

	tests := []struct {
		name                      string
		node                      *corev1.Node
		nodeset                   *slinkyv1beta1.NodeSet
		nodeToDaemonPods          map[string][]*corev1.Pod
		expectedNeedingDaemonPods []string
		expectedPodNamesToDelete  []string
	}{
		{
			name:                      "Node should run daemon pod but no pod exists",
			node:                      nodeReady,
			nodeset:                   nodesetBasic,
			nodeToDaemonPods:          map[string][]*corev1.Pod{},
			expectedNeedingDaemonPods: []string{"node-ready"},
			expectedPodNamesToDelete:  nil,
		},
		{
			name:    "Node should run and has one running pod",
			node:    nodeReady,
			nodeset: nodesetBasic,
			nodeToDaemonPods: map[string][]*corev1.Pod{
				"node-ready": {newDaemonPodForNodeSet("pod-1", "node-ready", nodesetBasic)},
			},
			expectedNeedingDaemonPods: nil,
			expectedPodNamesToDelete:  nil,
		},
		{
			name:    "Node should run and has failed pod",
			node:    nodeReady,
			nodeset: nodesetBasic,
			nodeToDaemonPods: map[string][]*corev1.Pod{
				"node-ready": func() []*corev1.Pod {
					pod := newDaemonPodForNodeSet("failed-pod", "node-ready", nodesetBasic)
					pod.Status.Phase = corev1.PodFailed
					return []*corev1.Pod{pod}
				}(),
			},
			expectedNeedingDaemonPods: nil,
			expectedPodNamesToDelete:  []string{"failed-pod"},
		},
		{
			name:    "Node should run and has succeeded pod",
			node:    nodeReady,
			nodeset: nodesetBasic,
			nodeToDaemonPods: map[string][]*corev1.Pod{
				"node-ready": func() []*corev1.Pod {
					pod := newDaemonPodForNodeSet("succeeded-pod", "node-ready", nodesetBasic)
					pod.Status.Phase = corev1.PodSucceeded
					return []*corev1.Pod{pod}
				}(),
			},
			expectedNeedingDaemonPods: nil,
			expectedPodNamesToDelete:  []string{"succeeded-pod"},
		},
		{
			name:    "Node should run and has multiple running pods, prunes to oldest",
			node:    nodeReady,
			nodeset: nodesetBasic,
			nodeToDaemonPods: map[string][]*corev1.Pod{
				"node-ready": func() []*corev1.Pod {
					p1 := newDaemonPodForNodeSet("old-pod", "node-ready", nodesetBasic)
					p1.Status = corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Unix(1, 0))},
						},
					}
					p1.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
					p2 := newDaemonPodForNodeSet("new-pod", "node-ready", nodesetBasic)
					p2.Status = corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Unix(2, 0))},
						},
					}
					p2.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
					return []*corev1.Pod{p1, p2}
				}(),
			},
			expectedNeedingDaemonPods: nil,
			expectedPodNamesToDelete:  []string{"old-pod"},
		},
		{
			name:    "Node should not run (selector mismatch) but has pods, delete all",
			node:    nodeMismatch,
			nodeset: nodesetNodeSelectorMismatch,
			nodeToDaemonPods: map[string][]*corev1.Pod{
				"node-mismatch": {newDaemonPodForNodeSet("pod-tainted", "node-mismatch", nodesetNodeSelectorMismatch)},
			},
			expectedNeedingDaemonPods: nil,
			expectedPodNamesToDelete:  []string{"pod-tainted"},
		},
		{
			name:                      "Node should not run and no pods",
			node:                      nodeMismatch,
			nodeset:                   nodesetNodeSelectorMismatch,
			nodeToDaemonPods:          map[string][]*corev1.Pod{},
			expectedNeedingDaemonPods: nil,
			expectedPodNamesToDelete:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needing, toDelete := r.podsShouldBeOnNode(ctx, tt.node, tt.nodeToDaemonPods, tt.nodeset)
			require.True(t, slices.Equal(needing, tt.expectedNeedingDaemonPods), "nodesNeedingDaemonPods = %v, want %v", needing, tt.expectedNeedingDaemonPods)
			gotNames := make([]string, 0, len(toDelete))
			for _, p := range toDelete {
				gotNames = append(gotNames, p.Name)
			}
			require.True(t, slices.Equal(gotNames, tt.expectedPodNamesToDelete), "podsToDelete names = %v, want %v", gotNames, tt.expectedPodNamesToDelete)
		})
	}
}

func TestDaemonSetHostnameMismatchReplacement(t *testing.T) {
	for _, test := range []struct {
		name, hostname   string
		phase            corev1.PodPhase
		wantMismatch     bool
		matchingPod      bool
		busy             bool
		terminating      bool
		missingNode      bool
		selectorMismatch bool
	}{
		{name: "matching hostname", hostname: "gpu-a", phase: corev1.PodRunning},
		{name: "running mismatch", hostname: "gpu-old", phase: corev1.PodRunning, wantMismatch: true},
		{name: "pending unbound mismatch", hostname: "gpu-old", phase: corev1.PodPending, wantMismatch: true},
		{name: "mismatch excluded from duplicate cleanup", hostname: "gpu-old", phase: corev1.PodPending, wantMismatch: true, matchingPod: true},
		{name: "busy mismatch is drained", hostname: "gpu-old", phase: corev1.PodRunning, wantMismatch: true, busy: true},
		{name: "terminating pod is ignored", hostname: "gpu-old", phase: corev1.PodRunning, terminating: true},
		{name: "failed pod uses existing cleanup", hostname: "gpu-old", phase: corev1.PodFailed},
		{name: "succeeded pod uses existing cleanup", hostname: "gpu-old", phase: corev1.PodSucceeded},
		{name: "deleted target is ignored", hostname: "gpu-old", phase: corev1.PodRunning, missingNode: true},
		{name: "ineligible target uses placement cleanup", hostname: "gpu-old", phase: corev1.PodRunning, selectorMismatch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			nodeset := newNodeSet("workers", "slurm", 1)
			nodeset.UID = "workers-uid"
			nodeset.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.OnDeleteNodeSetStrategyType
			if test.selectorMismatch {
				nodeset.Spec.Template.PodSpecWrapper.NodeSelector = map[string]string{"pool": "other"}
			}
			controller := &slinkyv1beta1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "slurm", Namespace: nodeset.Namespace}}
			node := newNodeForNodeSetTest("worker-a", map[string]string{"pool": "workers"}, false)
			node.Annotations = map[string]string{slinkyv1beta1.AnnotationNodeHostnameOverride: "gpu-a"}
			kubeClient := fake.NewFakeClient(nodeset, controller)
			if !test.missingNode {
				require.NoError(t, kubeClient.Create(ctx, node))
			}
			pod := nodesetutils.NewNodeSetDaemonSetPod(kubeClient, nodeset, controller, node.Name, test.hostname, "")
			pod.Name = "workers-old"
			pod.UID = "workers-old-uid"
			pod.Status.Phase = test.phase
			if test.phase != corev1.PodPending {
				pod.Spec.NodeName = node.Name
			}
			if test.terminating {
				pod.Finalizers = []string{"test"}
			}
			require.NoError(t, kubeClient.Create(ctx, pod))
			if test.terminating {
				require.NoError(t, kubeClient.Delete(ctx, pod))
				require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			}
			pods := []*corev1.Pod{pod}
			if test.matchingPod {
				matching := pod.DeepCopy()
				matching.Name = "workers-current"
				matching.UID = "workers-current-uid"
				matching.ResourceVersion = ""
				matching.Spec.NodeName = node.Name
				matching.Spec.Hostname = "gpu-a"
				matching.Labels[slinkyv1beta1.LabelNodeSetPodHostname] = "gpu-a"
				matching.Status.Phase = corev1.PodRunning
				matching.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				require.NoError(t, kubeClient.Create(ctx, matching))
				pods = append(pods, matching)
			}
			state := []slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE, slurmapi.V0044NodeStateDRAIN}
			if test.busy {
				state = []slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{Items: []slurmapi.V0044Node{{
				Name: ptr.To(test.hostname), State: &state,
			}}})
			reconciler := newNodeSetController(kubeClient, newClientMap("slurm", slurmClient))
			mismatches, err := reconciler.getHostnameMismatches(ctx, nodeset, pods)
			require.NoError(t, err)
			if !test.wantMismatch {
				require.Empty(t, mismatches)
				return
			}
			require.Equal(t, []*corev1.Pod{pod}, mismatches)
			require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, pods, ""))
			current := &corev1.Pod{}
			err = kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), current)
			wantRemaining := len(pods)
			if test.busy {
				require.NoError(t, err)
				require.True(t, podutils.IsPodCondemned(current))
				require.False(t, podutils.IsPodCordonRequested(current))
			} else {
				require.True(t, apierrors.IsNotFound(err))
				wantRemaining--
			}
			if test.matchingPod {
				require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{}))
			}
			remaining := &corev1.PodList{}
			require.NoError(t, kubeClient.List(ctx, remaining))
			require.Len(t, remaining.Items, wantRemaining)
		})
	}
}

func TestNodeSetReconciler_syncSlurmNodes(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	type testCase struct {
		name       string
		kclient    client.Client
		clientMap  *clientmap.ClientMap
		nodeset    *slinkyv1beta1.NodeSet
		pods       []*corev1.Pod
		wantPods   []*corev1.Pod
		wantErr    bool
		wantEvents []*corev1.Pod
	}
	tests := []testCase{
		{
			name:      "empty",
			kclient:   fake.NewFakeClient(),
			clientMap: newClientMap(controller.Name, newFakeClientList(sinterceptor.Funcs{})),
			nodeset:   newNodeSet("foo", controller.Name, 2),
		},
		func() testCase {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pod0 := newNodeSetPodWithStatus(nodeset, controller, 0, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
			pod1 := newNodeSetPodWithStatus(nodeset, controller, 1, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
			kclient := fake.NewFakeClient(nodeset, pod0, pod1)
			sclient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{Name: ptr.To(nodesetutils.GetSlurmNodeName(pod0))},
					{Name: ptr.To(nodesetutils.GetSlurmNodeName(pod1))},
				},
			})
			clientMap := newClientMap(controller.Name, sclient)
			return testCase{
				name:      "all are registered",
				kclient:   kclient,
				clientMap: clientMap,
				nodeset:   nodeset,
				pods: []*corev1.Pod{
					pod0,
					pod1,
				},
				wantPods: []*corev1.Pod{
					pod0,
					pod1,
				},
			}
		}(),
		func() testCase {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pod0 := newNodeSetPodWithStatus(nodeset, controller, 0, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
			pod1 := newNodeSetPodWithStatus(nodeset, controller, 1, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
			kclient := fake.NewFakeClient(nodeset, pod0, pod1)
			sclient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					// {Name: new(nodesetutils.GetSlurmNodeName(pod0))}, // unregistered
					// {Name: new(nodesetutils.GetSlurmNodeName(pod1))}, // unregistered
				},
			})
			clientMap := newClientMap(controller.Name, sclient)
			return testCase{
				name:      "all are unregistered",
				kclient:   kclient,
				clientMap: clientMap,
				nodeset:   nodeset,
				pods: []*corev1.Pod{
					pod0,
					pod1,
				},
				wantPods:   nil,
				wantEvents: []*corev1.Pod{pod0, pod1},
			}
		}(),
		func() testCase {
			nodeset := newNodeSet("foo", controller.Name, 2)
			pod0 := newNodeSetPodWithStatus(nodeset, controller, 0, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
			pod1 := newNodeSetPodWithStatus(nodeset, controller, 1, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
			// Without a Slurm client the registered-node list is unknown, so no
			// pod may be pruned and the sync is skipped without erroring.
			return testCase{
				name:      "no client",
				kclient:   fake.NewFakeClient(nodeset, pod0, pod1),
				clientMap: clientmap.NewClientMap(),
				nodeset:   nodeset,
				pods: []*corev1.Pod{
					pod0,
					pod1,
				},
				wantPods: []*corev1.Pod{
					pod0,
					pod1,
				},
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			r := NewReconciler(tt.kclient, tt.clientMap, nil)
			recorder := testutils.NewEventRecorder(len(tt.pods) + 1)
			r.eventRecorder = recorder
			gotErr := r.syncSlurmNodes(ctx, tt.nodeset, tt.pods)
			if tt.wantErr {
				require.Error(t, gotErr)
			} else {
				require.NoError(t, gotErr)
			}
			gotEvents := make([]*corev1.Pod, 0, len(tt.wantEvents))
			for range tt.wantEvents {
				event := testutils.ReadOneRecordedEvent(t, recorder)
				require.Equal(t, string(eventutils.ReasonSlurmNodeNotRegistered), event.Reason)
				require.Equal(t, "Delete", event.Action)
				gotEvents = append(gotEvents, event.Related.(*corev1.Pod))
			}
			require.ElementsMatch(t, tt.wantEvents, gotEvents)
			testutils.AssertNoRecordedEvents(t, recorder)
			podList := &corev1.PodList{}
			require.NoError(t, tt.kclient.List(ctx, podList))
			gotNames := make([]string, len(podList.Items))
			for i := range podList.Items {
				gotNames[i] = podList.Items[i].Name
			}
			wantNames := make([]string, len(tt.wantPods))
			for i, pod := range tt.wantPods {
				wantNames[i] = pod.Name
			}
			slices.Sort(gotNames)
			slices.Sort(wantNames)
			require.Equal(t, wantNames, gotNames)
		})
	}
}

func TestNodeNamedScaleUpBeforeNodesExist(t *testing.T) {
	ctx := context.Background()
	nodeset := newNodeSet("workers", "slurm", 2)
	nodeset.UID = "workers-uid"
	nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(true)
	nodeset.Spec.PreferKubernetesNodeName = ptr.To(true)
	defaults.SetNodeSetDefaults(nodeset)
	controller := &slinkyv1beta1.Controller{ObjectMeta: metav1.ObjectMeta{
		Name: "slurm", Namespace: nodeset.Namespace,
	}}
	kubeClient := fake.NewClientBuilder().WithObjects(nodeset, controller).
		WithStatusSubresource(&corev1.Pod{}).Build()
	lookups := 0
	slurmClient := newFakeClientList(sinterceptor.Funcs{
		Get: func(context.Context, slurmobject.ObjectKey, slurmobject.Object, ...slurmclient.GetOption) error {
			lookups++
			return errors.New("unexpected lookup before worker Nodes exist")
		},
	}, &slurmapi.V0044NodeObjectList{})
	reconciler := newNodeSetController(kubeClient, newClientMap("slurm", slurmClient))
	revision, err := newRevision(nodeset, 1, ptr.To[int32](0))
	require.NoError(t, err)
	hash := historycontrol.GetRevision(revision.Labels)
	require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, nil, hash))

	podList := &corev1.PodList{}
	require.NoError(t, kubeClient.List(ctx, podList))
	require.Len(t, podList.Items, 2)
	for index := range podList.Items {
		pod := &podList.Items[index]
		pod.Status.Phase = corev1.PodPending
		require.NoError(t, kubeClient.Status().Update(ctx, pod))
		require.NotEmpty(t, pod.Name)
		require.Empty(t, pod.Spec.NodeName)
		require.Empty(t, nodesetutils.GetSlurmNodeName(pod))
	}
	pods := structutils.ReferenceList(podList.Items)
	for range 2 {
		require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, pods, hash))
		require.NoError(t, reconciler.syncSlurmStatus(ctx, nodeset, pods))
		status, err := reconciler.calculateReplicaStatus(ctx, nodeset, pods, revision, revision)
		require.NoError(t, err)
		require.Equal(t, int32(2), status.Replicas)
		require.Equal(t, int32(2), status.Updated)
		require.Equal(t, int32(2), status.Unavailable)
		slurmStatus, err := reconciler.slurmControl.CalculateNodeStatus(ctx, nodeset, pods)
		require.NoError(t, err)
		require.Zero(t, slurmStatus.Total)
	}
	for _, pod := range pods {
		current := &corev1.Pod{}
		require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), current))
		require.Equal(t, pod.Spec, current.Spec)
		require.Empty(t, nodesetutils.GetSlurmNodeName(current))
		require.False(t, podutils.IsPodCordon(current))
	}

	nodeset.Spec.Replicas = ptr.To[int32](0)
	require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, pods, hash))
	require.NoError(t, kubeClient.List(ctx, podList))
	require.Empty(t, podList.Items)
	require.Zero(t, lookups)
}

func TestPreferredNamingPlacementUpdates(t *testing.T) {
	for _, change := range []struct {
		name                                                     string
		oldPinned, newPinned, oldOversubscribe, newOversubscribe bool
		busy                                                     bool
	}{
		{name: "enable pin", newPinned: true},
		{name: "disable pin", oldPinned: true},
		{name: "enable oversubscription", oldPinned: true, newPinned: true, newOversubscribe: true},
		{name: "disable oversubscription", oldPinned: true, newPinned: true, oldOversubscribe: true},
		{name: "busy worker switching to node naming", newPinned: true, busy: true},
		{name: "busy worker falling back to pod naming", oldPinned: true, busy: true},
	} {
		for _, strategy := range []slinkyv1beta1.NodeSetUpdateStrategyType{slinkyv1beta1.RollingUpdateNodeSetStrategyType, slinkyv1beta1.OnDeleteNodeSetStrategyType, slinkyv1beta1.ScheduledUpdateNodeSetStrategyType} {
			t.Run(change.name+"/"+string(strategy), func(t *testing.T) {
				ctx := context.Background()
				nodeset := newNodeSet("workers", "slurm", 1)
				nodeset.UID = "workers-uid"
				nodeset.Spec.PreferKubernetesNodeName = ptr.To(true)
				nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(change.oldPinned)
				nodeset.Spec.OversubscribeNode = change.oldOversubscribe
				nodeset.Spec.UpdateStrategy.Type = strategy
				nodeset.Status.OrdinalToNode = map[string]string{"0": "worker-a"}
				controller := &slinkyv1beta1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "slurm", Namespace: nodeset.Namespace}}
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Annotations: map[string]string{slinkyv1beta1.AnnotationNodeHostnameOverride: "gpu-a"}}}
				kclient := fake.NewFakeClient(nodeset, node, controller)
				oldRevision, err := newRevision(nodeset, 1, ptr.To[int32](0))
				require.NoError(t, err)
				pod := nodesetutils.NewNodeSetStatefulSetPod(kclient, nodeset, controller, 0, historycontrol.GetRevision(oldRevision.Labels))
				pod.Spec.NodeName = node.Name
				pod.Status.Phase = corev1.PodRunning
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				require.NoError(t, kclient.Create(ctx, pod))
				oldName := nodesetutils.GetSlurmNodeName(pod)
				nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(change.newPinned)
				nodeset.Spec.OversubscribeNode = change.newOversubscribe
				revision, err := newRevision(nodeset, 2, ptr.To[int32](0))
				require.NoError(t, err)
				require.False(t, history.EqualRevision(oldRevision, revision))
				hash := historycontrol.GetRevision(revision.Labels)
				state := []slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE, slurmapi.V0044NodeStateDRAIN}
				if change.busy {
					state = []slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}
				}
				sclient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{Items: []slurmapi.V0044Node{{
					Name: ptr.To(oldName), State: &state,
				}}})
				reconciler := newNodeSetController(kclient, newClientMap("slurm", sclient))
				mismatches, err := reconciler.getHostnameMismatches(ctx, nodeset, []*corev1.Pod{pod})
				require.NoError(t, err)
				require.Empty(t, mismatches, "placement updates must use updateStrategy")
				nodesetutils.UpdateIdentity(nodeset, pod)
				require.Equal(t, oldName, nodesetutils.GetSlurmNodeName(pod))
				require.NoError(t, reconciler.syncUpdate(ctx, nodeset, []*corev1.Pod{pod}, hash))
				current := &corev1.Pod{}
				err = kclient.Get(ctx, client.ObjectKeyFromObject(pod), current)
				if strategy != slinkyv1beta1.RollingUpdateNodeSetStrategyType || change.busy {
					require.NoError(t, err)
					require.Equal(t, oldName, nodesetutils.GetSlurmNodeName(current))
					if strategy == slinkyv1beta1.RollingUpdateNodeSetStrategyType {
						require.True(t, podutils.IsPodCondemned(current))
						require.False(t, podutils.IsPodCordonRequested(current))
					}
					return
				}
				require.True(t, apierrors.IsNotFound(err))
				require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, nil, hash))
				require.NoError(t, kclient.Get(ctx, client.ObjectKeyFromObject(pod), current))
				want := "workers-0"
				if change.newPinned && !change.newOversubscribe {
					want = "gpu-a"
				}
				require.Equal(t, want, nodesetutils.GetSlurmNodeName(current))
				require.Equal(t, pod.Spec.Volumes, current.Spec.Volumes)
			})
		}
	}
}

func TestStatefulSetHostnameOverrideReplacement(t *testing.T) {
	for _, test := range []struct {
		name, oldOverride, newOverride string
		noPin, podMode, busy, wantErr  bool
		wantReplace                    bool
	}{
		{name: "added", newOverride: "gpu-a", wantReplace: true},
		{name: "changed", oldOverride: "gpu-a", newOverride: "gpu-b", wantReplace: true},
		{name: "removed", oldOverride: "gpu-a", wantReplace: true},
		{name: "unchanged", oldOverride: "gpu-a", newOverride: "gpu-a"},
		{name: "added override matches current hostname", newOverride: "worker-a"},
		{name: "removed override matches default hostname", oldOverride: "worker-a"},
		{name: "no override"},
		{name: "wait for initial pin", newOverride: "gpu-a", noPin: true},
		{name: "disabled preference ignores override", newOverride: "gpu-a", podMode: true},
		{name: "busy old identity is drained", oldOverride: "gpu-a", newOverride: "gpu-b", busy: true, wantReplace: true},
		{name: "invalid override preserves pod", oldOverride: "gpu-a", newOverride: "not.valid", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			nodeset := newNodeSet("workers", "slurm", 1)
			nodeset.UID = "workers-uid"
			nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(true)
			nodeset.Spec.PreferKubernetesNodeName = ptr.To(true)
			nodeset.Spec.UpdateStrategy.Type = slinkyv1beta1.OnDeleteNodeSetStrategyType
			nodeset.Status.OrdinalToNode = map[string]string{"0": "worker-a"}
			if test.podMode {
				nodeset.Spec.PreferKubernetesNodeName = ptr.To(false)
			}
			if test.noPin {
				nodeset.Status.OrdinalToNode = nil
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Annotations: map[string]string{
				slinkyv1beta1.AnnotationNodeHostnameOverride: test.oldOverride,
			}}}
			controller := &slinkyv1beta1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "slurm", Namespace: nodeset.Namespace}}
			kclient := fake.NewFakeClient(nodeset, node, controller)
			pod := nodesetutils.NewNodeSetStatefulSetPod(kclient, nodeset, controller, 0, "")
			pod.Spec.NodeName = node.Name
			pod.Status.Phase = corev1.PodRunning
			require.NoError(t, kclient.Create(ctx, pod))
			oldName := nodesetutils.GetSlurmNodeName(pod)
			node.Annotations[slinkyv1beta1.AnnotationNodeHostnameOverride] = test.newOverride
			require.NoError(t, kclient.Update(ctx, node))
			state := []slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE, slurmapi.V0044NodeStateDRAIN}
			if test.busy {
				state = []slurmapi.V0044NodeState{slurmapi.V0044NodeStateALLOCATED}
			}
			sclient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{Items: []slurmapi.V0044Node{{
				Name: ptr.To(oldName), State: &state,
			}}})
			reconciler := newNodeSetController(kclient, newClientMap("slurm", sclient))
			mismatches, err := reconciler.getHostnameMismatches(ctx, nodeset, []*corev1.Pod{pod})
			if test.wantErr {
				require.ErrorContains(t, err, "invalid hostname override")
				require.Error(t, reconciler.syncNodeSetPods(ctx, nodeset, []*corev1.Pod{pod}, ""))
				require.NoError(t, kclient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.wantReplace, len(mismatches) > 0)
			if !test.wantReplace {
				current := &corev1.Pod{}
				require.NoError(t, kclient.Get(ctx, client.ObjectKeyFromObject(pod), current))
				require.Equal(t, oldName, nodesetutils.GetSlurmNodeName(current))
				return
			}
			require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, []*corev1.Pod{pod}, ""))
			current := &corev1.Pod{}
			err = kclient.Get(ctx, client.ObjectKeyFromObject(pod), current)
			if test.busy {
				require.NoError(t, err)
				require.True(t, podutils.IsPodCondemned(current))
				require.False(t, podutils.IsPodCordonRequested(current))
				require.Equal(t, oldName, nodesetutils.GetSlurmNodeName(current))
				return
			}
			require.True(t, apierrors.IsNotFound(err))
			require.NoError(t, reconciler.syncNodeSetPods(ctx, nodeset, nil, ""))
			require.NoError(t, kclient.Get(ctx, client.ObjectKeyFromObject(pod), current))
			want := test.newOverride
			if want == "" {
				want = "worker-a"
			}
			require.Equal(t, pod.Spec.Hostname, current.Spec.Hostname)
			require.Equal(t, want, nodesetutils.GetSlurmNodeName(current))
			require.Equal(t, pod.Name, current.Name)
			require.Equal(t, pod.Spec.Volumes, current.Spec.Volumes)
			mismatches, err = reconciler.getHostnameMismatches(ctx, nodeset, []*corev1.Pod{current})
			require.NoError(t, err)
			require.Empty(t, mismatches)
		})
	}
}

func TestStatefulSetHostnameOverrideRecords(t *testing.T) {
	for _, policy := range []slinkyv1beta1.NodeSetPruneSlurmNodeRecordType{
		slinkyv1beta1.NodeSetPruneNodeRecordTypeAuto,
		slinkyv1beta1.NodeSetPruneNodeRecordTypeAlways,
		slinkyv1beta1.NodeSetPruneNodeRecordTypeNodeNotFound, //nolint:staticcheck // SA1019
	} {
		for _, test := range []struct {
			name, recordName, override string
			wantPruned                 bool
			unpinned, oversubscribed   bool
		}{
			{name: "override restart", recordName: "gpu-a", override: "gpu-a"},
			{name: "default restart", recordName: "worker-a"},
			{name: "changed override", recordName: "gpu-a", override: "gpu-b", wantPruned: true},
			{name: "removed override", recordName: "gpu-a", wantPruned: true},
			{name: "added override", recordName: "worker-a", override: "gpu-a", wantPruned: true},
			{name: "unpinning removes old node record", recordName: "gpu-a", unpinned: true, wantPruned: true},
			{name: "unpinning retains fallback record", recordName: "workers-0", unpinned: true},
			{name: "oversubscription removes old node record", recordName: "gpu-a", oversubscribed: true, wantPruned: true},
			{name: "oversubscription retains fallback record", recordName: "workers-0", oversubscribed: true},
		} {
			t.Run(fmt.Sprintf("%s/%s", policy, test.name), func(t *testing.T) {
				ctx := context.Background()
				nodeset := newNodeSet("workers", "slurm", 1)
				nodeset.UID = "workers-uid"
				nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(!test.unpinned)
				nodeset.Spec.OversubscribeNode = test.oversubscribed
				nodeset.Spec.PreferKubernetesNodeName = ptr.To(true)
				nodeset.Spec.PruneSlurmNodeRecords = policy
				nodeset.Status.OrdinalToNode = map[string]string{"0": "worker-a"}
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Annotations: map[string]string{
					slinkyv1beta1.AnnotationNodeHostnameOverride: test.override,
				}}}
				info := podinfo.PodInfo{Namespace: nodeset.Namespace, PodName: "workers-0", Node: node.Name, NodeSetName: nodeset.Name, NodeSetUID: string(nodeset.UID)}
				sclient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{Items: []slurmapi.V0044Node{{
					Name: ptr.To(test.recordName), Comment: ptr.To(info.ToString()),
					State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDOWN, slurmapi.V0044NodeStateNOTRESPONDING}),
				}}})
				reconciler := newNodeSetController(fake.NewFakeClient(nodeset, node), newClientMap("slurm", sclient))
				require.NoError(t, reconciler.syncSlurmNodeRecords(ctx, nodeset, nil))
				require.NoError(t, reconciler.syncSlurmNodeRecords(ctx, nodeset, nil))
				err := sclient.Get(ctx, slurmclient.ObjectKey(test.recordName), &slurmapi.V0044Node{})
				if test.wantPruned || policy == slinkyv1beta1.NodeSetPruneNodeRecordTypeAlways {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestNodeNamedSlurmNodeRecordLifecycle(t *testing.T) {
	for _, test := range []struct {
		name               string
		podNode            string
		oldNodeExists      bool
		pinNoLongerMatches bool
		podHostnameMode    bool
		foreign            bool
		never              bool
		wantPruned         bool
		pinLookupErr       error
		wantErr            bool
	}{
		{name: "restart retains valid pin", oldNodeExists: true},
		{name: "running pod retains identity", oldNodeExists: true, podNode: "worker-a"},
		{name: "running pod skips pin lookup", oldNodeExists: true, podNode: "worker-a", pinLookupErr: errors.New("pin lookup failed")},
		{name: "no defunct records skip pin lookup", oldNodeExists: true, foreign: true, pinLookupErr: errors.New("pin lookup failed")},
		{name: "missing pod propagates pin lookup failure", oldNodeExists: true, pinLookupErr: errors.New("pin lookup failed"), wantErr: true},
		{name: "deleted backing node", wantPruned: true},
		{name: "pin no longer matches template", oldNodeExists: true, pinNoLongerMatches: true, wantPruned: true},
		{name: "replacement pod changes identity", oldNodeExists: true, podNode: "worker-b", wantPruned: true},
		{name: "unpinned pod hostname mode preserves records", podHostnameMode: true},
		{name: "foreign record preserved", foreign: true},
		{name: "never preserves records", never: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			nodeset := newNodeSet("workers", "slurm", 1)
			nodeset.UID = "nodeset-uid"
			nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(true)
			nodeset.Spec.PreferKubernetesNodeName = ptr.To(true)
			nodeset.Spec.PruneSlurmNodeRecords = slinkyv1beta1.NodeSetPruneNodeRecordTypeAuto
			nodeset.Status.OrdinalToNode = map[string]string{"0": "worker-a"}
			if test.never {
				nodeset.Spec.PruneSlurmNodeRecords = slinkyv1beta1.NodeSetPruneNodeRecordTypeNever
			}
			if test.podHostnameMode {
				nodeset.Spec.PreferKubernetesNodeName = ptr.To(false)
				nodeset.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(false)
			}
			if test.pinNoLongerMatches {
				nodeset.Spec.Template.PodSpecWrapper.NodeSelector = map[string]string{"pool": "replacement"}
			}
			objects := []client.Object{nodeset}
			if test.oldNodeExists {
				objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}})
			}
			if test.podNode != "" {
				pod := newNodeSetPodWithStatus(nodeset, &slinkyv1beta1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "slurm"}}, 0, corev1.PodRunning, nil)
				pod.Spec.NodeName = test.podNode
				pod.Labels[slinkyv1beta1.LabelNodeSetPodHostname] = test.podNode
				objects = append(objects, pod)
			}
			info := podinfo.PodInfo{Namespace: nodeset.Namespace, PodName: "workers-0", Node: "worker-a", NodeSetName: nodeset.Name, NodeSetUID: string(nodeset.UID)}
			if test.foreign {
				info.NodeSetUID = "other-uid"
			}
			slurmNode := slurmapi.V0044Node{
				Name: ptr.To("worker-a"), Comment: ptr.To(info.ToString()),
				State: ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateDOWN, slurmapi.V0044NodeStateDRAIN}),
			}
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, &slurmapi.V0044NodeObjectList{Items: []slurmapi.V0044Node{slurmNode}})
			kubeClient := fake.NewClientBuilder().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, kubeClient client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if _, isNode := object.(*corev1.Node); isNode && test.pinLookupErr != nil {
						return test.pinLookupErr
					}
					return kubeClient.Get(ctx, key, object, opts...)
				},
			}).Build()
			reconciler := newNodeSetController(kubeClient, newClientMap("slurm", slurmClient))
			for range 2 {
				err := reconciler.syncSlurmNodeRecords(ctx, nodeset, nil)
				if test.wantErr {
					require.ErrorIs(t, err, test.pinLookupErr)
				} else {
					require.NoError(t, err)
				}
			}
			err := slurmClient.Get(ctx, slurmclient.ObjectKey("worker-a"), &slurmapi.V0044Node{})
			if test.wantPruned {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNodeSetReconciler_syncSlurmNodeRecordsAutoForNodeNotFound(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}

	defunctNodeState := ptr.To([]slurmapi.V0044NodeState{
		slurmapi.V0044NodeStateDOWN,
		slurmapi.V0044NodeStateNOTRESPONDING,
	})
	podInfo := func(ns *slinkyv1beta1.NodeSet, podName, node string) *string {
		return ptr.To((&podinfo.PodInfo{
			Namespace:   corev1.NamespaceDefault,
			PodName:     podName,
			Node:        node,
			NodeSetName: ns.Name,
			NodeSetUID:  string(ns.UID),
		}).ToString())
	}

	tests := []struct {
		name               string
		useStatefulSetMode bool
		selector           map[string]string
		setup              func(ns *slinkyv1beta1.NodeSet) (kubeObjs []runtime.Object, slurmNodes []slurmapi.V0044Node, stillExist, pruned []string)
		interceptor        sinterceptor.Funcs
		scalingMode        slinkyv1beta1.ScalingModeType
		wantErr            bool
	}{
		{
			name: "prunes defunct ghost node but keeps node backed by running pod",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				pod := newNodeSetPodWithStatus(ns, controller, 0, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
				pod.Spec.Hostname = "worker-b"
				if pod.Labels == nil {
					pod.Labels = make(map[string]string)
				}
				pod.Labels[slinkyv1beta1.LabelNodeSetScalingMode] = string(slinkyv1beta1.ScalingModeDaemonset)
				kubeNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-b"}}
				existingSlurmName := nodesetutils.GetSlurmNodeName(pod)
				defunctPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("foo-ghost"),
						State:   defunctNodeState,
						Comment: podInfo(ns, defunctPodName, "worker-a"),
					},
					{
						Name:    ptr.To(existingSlurmName),
						State:   defunctNodeState,
						Comment: podInfo(ns, pod.Name, "worker-b"),
					},
				}
				return []runtime.Object{pod, kubeNode}, nodes, []string{existingSlurmName}, []string{"foo-ghost"}
			},
		},
		{
			name:               "statefulset prunes stale identity but keeps current identity for the same pod name",
			useStatefulSetMode: true,
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ns.Spec.ScaleStrategy.StatefulSet.PinToNode = ptr.To(true)
				ns.Spec.PreferKubernetesNodeName = ptr.To(true)
				ns.Status.OrdinalToNode = map[string]string{"0": "worker-b"}
				pod := newNodeSetPodWithStatus(ns, controller, 0, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
				pod.Spec.NodeName = "worker-b"
				pod.Labels[slinkyv1beta1.LabelNodeSetPodHostname] = "worker-b"
				kubeNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-b"}}
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("worker-a"),
						State:   defunctNodeState,
						Comment: podInfo(ns, pod.Name, "worker-a"),
					},
					{
						Name:    ptr.To("worker-b"),
						State:   defunctNodeState,
						Comment: podInfo(ns, pod.Name, "worker-b"),
					},
				}
				return []runtime.Object{pod, kubeNode}, nodes, []string{"worker-b"}, []string{"worker-a"}
			},
		},
		{
			name: "skips when kube node still maps to slurm node by default (no selectors)",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ghostPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				kubeNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}}
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("worker-a"),
						State:   defunctNodeState,
						Comment: podInfo(ns, ghostPodName, "worker-a"),
					},
				}
				return []runtime.Object{kubeNode}, nodes, []string{"worker-a"}, nil
			},
		},
		{
			name: "skips when kube node still maps to slurm node by default (selectors match)",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ghostPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				kubeNode := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "worker-a",
						Labels: map[string]string{
							"test.nvidia.com": "test",
						},
					},
				}
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("worker-a"),
						State:   defunctNodeState,
						Comment: podInfo(ns, ghostPodName, "worker-a"),
					},
				}
				return []runtime.Object{kubeNode}, nodes, []string{"worker-a"}, nil
			},
			selector: map[string]string{
				"test.nvidia.com": "test",
			},
		},
		{
			name: "prunes when kube node maps to slurm nodes and selectors don't match",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ghostPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				kubeNode := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "worker-a",
						Labels: map[string]string{
							"test.nvidia.com": "foo",
						},
					},
				}
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("worker-a"),
						State:   defunctNodeState,
						Comment: podInfo(ns, ghostPodName, "worker-a"),
					},
				}
				return []runtime.Object{kubeNode}, nodes, []string{}, []string{"worker-a"}
			},
			selector: map[string]string{
				"test.nvidia.com": "bar",
			},
		},
		{
			name: "skips when kube node override still maps to slurm node",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ghostPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				kubeNode := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "worker-a",
						Annotations: map[string]string{
							slinkyv1beta1.AnnotationNodeHostnameOverride: "slurm-node-x",
						},
					},
				}
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("slurm-node-x"),
						State:   defunctNodeState,
						Comment: podInfo(ns, ghostPodName, "worker-a"),
					},
				}
				return []runtime.Object{kubeNode}, nodes, []string{"slurm-node-x"}, nil
			},
		},
		{
			name: "prunes when kube node override no longer maps to slurm node",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ghostPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				kubeNode := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "worker-a",
						Annotations: map[string]string{
							slinkyv1beta1.AnnotationNodeHostnameOverride: "new-name",
						},
					},
				}
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("stale-name"),
						State:   defunctNodeState,
						Comment: podInfo(ns, ghostPodName, "worker-a"),
					},
				}
				return []runtime.Object{kubeNode}, nodes, nil, []string{"stale-name"}
			},
		},
		{
			name:               "skips for statefulset naming opt-out",
			useStatefulSetMode: true,
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				ns.Spec.PreferKubernetesNodeName = ptr.To(false)
				defunctPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("foo-ghost"),
						State:   defunctNodeState,
						Comment: podInfo(ns, defunctPodName, "worker-a"),
					},
				}
				return nil, nodes, []string{"foo-ghost"}, nil
			},
		},
		{
			name: "error when slurm delete fails (e.g. reservation conflict)",
			setup: func(ns *slinkyv1beta1.NodeSet) ([]runtime.Object, []slurmapi.V0044Node, []string, []string) {
				defunctPodName := nodesetutils.GetOrdinalPodName(ns, 1)
				nodes := []slurmapi.V0044Node{
					{
						Name:    ptr.To("reserved-node"),
						State:   defunctNodeState,
						Comment: podInfo(ns, defunctPodName, "worker-a"),
					},
				}
				return nil, nodes, []string{"reserved-node"}, nil
			},
			interceptor: sinterceptor.Funcs{
				Delete: func(_ context.Context, _ slurmobject.Object, _ ...slurmclient.DeleteOption) error {
					return errors.New("Node used by active reservation")
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			nodeset := newNodeSet("foo", controller.Name, 1)
			nodeset.UID = types.UID("foo-uid")
			nodeset.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeDaemonset
			if tt.useStatefulSetMode {
				nodeset.Spec.ScaleStrategy.Mode = slinkyv1beta1.ScalingModeStatefulset
			}
			nodeset.Spec.PruneSlurmNodeRecords = slinkyv1beta1.NodeSetPruneNodeRecordTypeNodeNotFound //nolint:staticcheck // SA1019
			if len(tt.selector) > 0 {
				nodeset.Spec.Template.PodSpecWrapper.NodeSelector = tt.selector
			}

			kubeObjs, slurmNodes, stillExist, pruned := tt.setup(nodeset)
			initObjs := append([]runtime.Object{nodeset}, kubeObjs...)

			kclient := fake.NewFakeClient(initObjs...)
			sclient := newFakeClientList(tt.interceptor, &slurmapi.V0044NodeObjectList{Items: slurmNodes})
			clientMap := newClientMap(controller.Name, sclient)
			r := NewReconciler(kclient, clientMap, nil)

			err := r.syncSlurmNodeRecordsAutoForNodeNotFound(ctx, nodeset)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			for _, name := range stillExist {
				require.NoError(t, sclient.Get(ctx, slurmclient.ObjectKey(name), &slurmapi.V0044Node{}), "expected Slurm node %q to remain", name)
			}
			for _, name := range pruned {
				require.Error(t, sclient.Get(ctx, slurmclient.ObjectKey(name), &slurmapi.V0044Node{}), "expected Slurm node %q to be pruned", name)
			}
		})
	}
}

func Test_sanitizeSlurmReason(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
		{
			name:  "plain reason unchanged",
			input: "Node was cordoned by admin",
			want:  "Node was cordoned by admin",
		},
		{
			name:  "leading and trailing whitespace trimmed",
			input: "  needs maintenance  ",
			want:  "needs maintenance",
		},
		{
			name:  "newlines replaced with spaces to prevent log spoofing",
			input: "line1\nline2",
			want:  "line1 line2",
		},
		{
			name:  "carriage return and tab replaced with spaces",
			input: "a\r\tb",
			want:  "a  b",
		},
		{
			name:  "carriage return newline injection is neutralized",
			input: "drained\r\nFATAL fake log entry",
			want:  "drained  FATAL fake log entry",
		},
		{
			name:  "control characters stripped",
			input: "bad\x00\x07reason",
			want:  "badreason",
		},
		{
			name:  "ansi escape sequence stripped",
			input: "reason\x1b[31mred\x1b[0m",
			want:  "reason[31mred[0m",
		},
		{
			name:  "multibyte characters preserved",
			input: "café draining",
			want:  "café draining",
		},
		{
			name:  "truncated to max length",
			input: strings.Repeat("a", maxSlurmReasonLength+50),
			want:  strings.Repeat("a", maxSlurmReasonLength),
		},
		{
			name:  "truncation does not split multibyte runes",
			input: strings.Repeat("é", maxSlurmReasonLength+10),
			want:  strings.Repeat("é", maxSlurmReasonLength),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeSlurmReason(tt.input)

			require.Equal(t, tt.want, got)
			require.LessOrEqual(t, utf8.RuneCountInString(got), maxSlurmReasonLength)
		})
	}
}

func TestNodeSetReconciler_syncSlurmNodeRecordsAutoForInvalidReg(t *testing.T) {
	ctx := context.Background()
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "slurm",
			Namespace: corev1.NamespaceDefault,
		},
	}
	nodeset := newNodeSet("nodeset-a", controller.Name, 1)
	nodeset.Spec.PruneSlurmNodeRecords = slinkyv1beta1.NodeSetPruneNodeRecordTypeAuto

	newRunningPod := func(ordinal int) *corev1.Pod {
		p := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, ordinal, "")
		return makePodHealthy(p)
	}

	invalidRegState := ptr.To([]slurmapi.V0044NodeState{
		slurmapi.V0044NodeStateDOWN,
		slurmapi.V0044NodeStateINVALIDREG,
	})
	idleState := ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE})

	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		slurmNodeList         *slurmapi.V0044NodeObjectList
		wantNodeRecordDeleted bool
	}{
		{
			name: "running pod with INVALID_REG deletes node record",
			pod:  newRunningPod(0),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(newRunningPod(0))),
						State: invalidRegState,
					},
				},
			},
			wantNodeRecordDeleted: true,
		},
		{
			name: "running pod without INVALID_REG does not delete node record",
			pod:  newRunningPod(0),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(newRunningPod(0))),
						State: idleState,
					},
				},
			},
			wantNodeRecordDeleted: false,
		},
		{
			name: "pending pod with INVALID_REG does not delete node record",
			pod: func() *corev1.Pod {
				p := nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")
				return makePodCreated(p)
			}(),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(newRunningPod(0))),
						State: invalidRegState,
					},
				},
			},
			wantNodeRecordDeleted: false,
		},
		{
			name: "terminating pod with INVALID_REG does not delete node record",
			pod: func() *corev1.Pod {
				p := newRunningPod(0)
				now := metav1.Now()
				p.DeletionTimestamp = &now
				p.Finalizers = []string{"test"}
				return p
			}(),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(newRunningPod(0))),
						State: invalidRegState,
					},
				},
			},
			wantNodeRecordDeleted: false,
		},
		{
			name: "running-but-not-ready pod with INVALID_REG deletes node record",
			pod:  makePodRunningNotReady(nodesetutils.NewNodeSetStatefulSetPod(fake.NewFakeClient(), nodeset, controller, 0, "")),
			slurmNodeList: &slurmapi.V0044NodeObjectList{
				Items: []slurmapi.V0044Node{
					{
						Name:  ptr.To(nodesetutils.GetSlurmNodeName(newRunningPod(0))),
						State: invalidRegState,
					},
				},
			},
			wantNodeRecordDeleted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := tt.pod.DeepCopy()
			slurmClient := newFakeClientList(sinterceptor.Funcs{}, tt.slurmNodeList)
			clientMap := newClientMap(controller.Name, slurmClient)
			k8sClient := fake.NewFakeClient(nodeset.DeepCopy(), pod)
			r := newNodeSetController(k8sClient, clientMap)

			err := r.syncSlurmNodeRecordsAutoForInvalidReg(ctx, nodeset.DeepCopy(), []*corev1.Pod{pod})
			require.NoError(t, err)

			// Pod should never be deleted — remediation deletes the Slurm node record, not the pod.
			gotPod := &corev1.Pod{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), gotPod), "pod should not be deleted")

			// Verify whether the Slurm node record was deleted.
			nodeName := nodesetutils.GetSlurmNodeName(pod)
			slurmNode := &slurmapi.V0044Node{}
			getErr := slurmClient.Get(ctx, slurmobject.ObjectKey(nodeName), slurmNode)
			if tt.wantNodeRecordDeleted {
				require.True(t, errors.Is(getErr, slurmerrors.ErrNotFound), "Slurm node record should have been deleted (got : %v)", getErr)
			} else {
				require.NoError(t, getErr, "Slurm node record should not have been deleted")
			}
		})
	}
}

func TestNodeSetReconciler_syncSlurmNodeRecordsAlwaysForPodTermination(t *testing.T) {
	controller := &slinkyv1beta1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slurm",
		},
	}
	idleState := ptr.To([]slurmapi.V0044NodeState{slurmapi.V0044NodeStateIDLE})
	newNodeset := func() *slinkyv1beta1.NodeSet {
		ns := newNodeSet("foo", controller.Name, 2)
		ns.UID = types.UID("foo-uid")
		return ns
	}
	readyPod := func(ns *slinkyv1beta1.NodeSet, ordinal int) *corev1.Pod {
		return newNodeSetPodWithStatus(ns, controller, ordinal, corev1.PodRunning, []corev1.PodConditionType{corev1.PodReady})
	}
	terminatingPod := func(pod *corev1.Pod) *corev1.Pod {
		now := metav1.Now()
		pod.DeletionTimestamp = &now
		pod.Finalizers = []string{"test"}
		return pod
	}
	podInfo := func(ns *slinkyv1beta1.NodeSet, podName string) *string {
		return ptr.To((&podinfo.PodInfo{
			Namespace:   corev1.NamespaceDefault,
			PodName:     podName,
			Node:        "worker-a",
			NodeSetName: ns.Name,
			NodeSetUID:  string(ns.UID),
		}).ToString())
	}
	slurmNode := func(name string, comment *string) slurmapi.V0044Node {
		return slurmapi.V0044Node{Name: ptr.To(name), State: idleState, Comment: comment}
	}

	type testCase struct {
		name       string
		nodeset    *slinkyv1beta1.NodeSet
		pods       []*corev1.Pod
		kubeObjs   []runtime.Object
		failGet    bool
		funcs      sinterceptor.Funcs
		nodes      []slurmapi.V0044Node
		noClient   bool
		wantErr    string
		stillExist []string
		pruned     []string
	}
	tests := []testCase{
		{name: "no client", nodeset: newNodeset(), noClient: true},
		{name: "empty slurm node list", nodeset: newNodeset()},
		func() testCase {
			ns := newNodeset()
			return testCase{
				name:    "slurm list failure",
				nodeset: ns,
				funcs: sinterceptor.Funcs{List: func(context.Context, slurmobject.ObjectList, ...slurmclient.ListOption) error {
					return errors.New("slurm connection refused")
				}},
				nodes:      []slurmapi.V0044Node{slurmNode("gone-node", podInfo(ns, nodesetutils.GetOrdinalPodName(ns, 1)))},
				wantErr:    "slurm connection refused",
				stillExist: []string{"gone-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			pod := readyPod(ns, 0)
			return testCase{
				name:       "keeps node when backing pod is running",
				nodeset:    ns,
				kubeObjs:   []runtime.Object{pod},
				nodes:      []slurmapi.V0044Node{slurmNode("live-node", podInfo(ns, pod.Name))},
				stillExist: []string{"live-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			pod := readyPod(ns, 0)
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			pod.Finalizers = []string{"test"}
			return testCase{
				name:       "keeps node when backing pod is terminating",
				nodeset:    ns,
				kubeObjs:   []runtime.Object{pod},
				nodes:      []slurmapi.V0044Node{slurmNode("terminating-node", podInfo(ns, pod.Name))},
				stillExist: []string{"terminating-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			livePod := readyPod(ns, 0)
			return testCase{
				name:     "prunes nodes whose backing pod is gone and keeps the rest",
				nodeset:  ns,
				kubeObjs: []runtime.Object{livePod},
				nodes: []slurmapi.V0044Node{
					slurmNode("live-node", podInfo(ns, livePod.Name)),
					slurmNode("gone-node", podInfo(ns, nodesetutils.GetOrdinalPodName(ns, 1))),
					{Name: ptr.To("no-comment")},
					slurmNode("other-nodeset", ptr.To((&podinfo.PodInfo{
						Namespace: corev1.NamespaceDefault, PodName: "other-0", Node: "worker-z",
						NodeSetName: "other", NodeSetUID: "other-uid",
					}).ToString())),
				},
				stillExist: []string{"live-node", "no-comment", "other-nodeset"},
				pruned:     []string{"gone-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			namedPod := terminatingPod(readyPod(ns, 0))
			hostPod := terminatingPod(readyPod(ns, 1))
			hostPod.Spec.Hostname = "custom-host"
			namedNode := nodesetutils.GetSlurmNodeName(namedPod)
			hostNode := nodesetutils.GetSlurmNodeName(hostPod)
			return testCase{
				name:    "given pods keep matching slurm nodes that are absent from the API",
				nodeset: ns,
				pods:    []*corev1.Pod{namedPod, hostPod},
				nodes: []slurmapi.V0044Node{
					slurmNode(namedNode, podInfo(ns, namedPod.Name)),
					slurmNode(hostNode, podInfo(ns, hostPod.Name)),
					slurmNode("gone-node", podInfo(ns, nodesetutils.GetOrdinalPodName(ns, 2))),
				},
				stillExist: []string{namedNode, hostNode},
				pruned:     []string{"gone-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			pod := terminatingPod(readyPod(ns, 0))
			nodeName := nodesetutils.GetSlurmNodeName(pod)
			return testCase{
				name:       "given pod skips kubernetes lookup",
				nodeset:    ns,
				pods:       []*corev1.Pod{pod},
				failGet:    true,
				nodes:      []slurmapi.V0044Node{slurmNode(nodeName, podInfo(ns, pod.Name))},
				stillExist: []string{nodeName},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			pod := terminatingPod(readyPod(ns, 0))
			nodeName := nodesetutils.GetSlurmNodeName(pod)
			return testCase{
				name:    "given pod does not suppress lookup of a different node",
				nodeset: ns,
				pods:    []*corev1.Pod{pod},
				failGet: true,
				nodes: []slurmapi.V0044Node{
					slurmNode(nodeName, podInfo(ns, pod.Name)),
					slurmNode("gone-node", podInfo(ns, nodesetutils.GetOrdinalPodName(ns, 1))),
				},
				wantErr:    "kube get failed",
				stillExist: []string{nodeName, "gone-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			return testCase{
				name:    "error when slurm delete fails",
				nodeset: ns,
				funcs: sinterceptor.Funcs{Delete: func(context.Context, slurmobject.Object, ...slurmclient.DeleteOption) error {
					return errors.New("Node used by active reservation")
				}},
				nodes:      []slurmapi.V0044Node{slurmNode("gone-node", podInfo(ns, nodesetutils.GetOrdinalPodName(ns, 1)))},
				wantErr:    "failed to delete defunct Slurm node gone-node",
				stillExist: []string{"gone-node"},
			}
		}(),
		func() testCase {
			ns := newNodeset()
			return testCase{
				name:       "error when kubernetes pod get fails",
				nodeset:    ns,
				failGet:    true,
				nodes:      []slurmapi.V0044Node{slurmNode("gone-node", podInfo(ns, nodesetutils.GetOrdinalPodName(ns, 1)))},
				wantErr:    "kube get failed",
				stillExist: []string{"gone-node"},
			}
		}(),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			objs := append([]runtime.Object{tt.nodeset}, tt.kubeObjs...)
			var kclient client.Client
			if tt.failGet {
				kclient = fake.NewClientBuilder().
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
							return errors.New("kube get failed")
						},
					}).
					WithRuntimeObjects(objs...).
					Build()
			} else {
				kclient = fake.NewFakeClient(objs...)
			}
			clientMap := clientmap.NewClientMap()
			var sclient slurmclient.Client
			if !tt.noClient {
				sclient = newFakeClientList(tt.funcs, &slurmapi.V0044NodeObjectList{Items: tt.nodes})
				clientMap = newClientMap(controller.Name, sclient)
			}
			r := newNodeSetController(kclient, clientMap)

			err := r.syncSlurmNodeRecordsAlwaysForPodTermination(ctx, tt.nodeset, tt.pods)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if sclient == nil {
				return
			}
			for _, name := range tt.stillExist {
				require.NoError(t, sclient.Get(ctx, slurmclient.ObjectKey(name), &slurmapi.V0044Node{}), "expected Slurm node %q to remain", name)
			}
			for _, name := range tt.pruned {
				getErr := sclient.Get(ctx, slurmclient.ObjectKey(name), &slurmapi.V0044Node{})
				require.ErrorIs(t, getErr, slurmerrors.ErrNotFound, "expected Slurm node %q to be pruned", name)
			}
		})
	}
}
