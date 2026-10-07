// SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
// SPDX-License-Identifier: Apache-2.0

package nodeset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	kubecontroller "k8s.io/kubernetes/pkg/controller"
	daemonutils "k8s.io/kubernetes/pkg/controller/daemon/util"
	"k8s.io/kubernetes/pkg/controller/history"
	"k8s.io/utils/ptr"
	"k8s.io/utils/set"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	slurmerrors "github.com/SlinkyProject/slurm-client/pkg/errors"

	slinkyv1beta1 "github.com/SlinkyProject/slurm-operator/api/v1beta1"
	"github.com/SlinkyProject/slurm-operator/internal/builder/labels"
	"github.com/SlinkyProject/slurm-operator/internal/controller/nodeset/slurmcontrol"
	nodesetutils "github.com/SlinkyProject/slurm-operator/internal/controller/nodeset/utils"
	"github.com/SlinkyProject/slurm-operator/internal/defaults"
	eventutils "github.com/SlinkyProject/slurm-operator/internal/events"
	"github.com/SlinkyProject/slurm-operator/internal/syncsteps"
	"github.com/SlinkyProject/slurm-operator/internal/utils/batch"
	"github.com/SlinkyProject/slurm-operator/internal/utils/historycontrol"
	"github.com/SlinkyProject/slurm-operator/internal/utils/mathutils"
	"github.com/SlinkyProject/slurm-operator/internal/utils/objectutils"
	"github.com/SlinkyProject/slurm-operator/internal/utils/podcontrol"
	"github.com/SlinkyProject/slurm-operator/internal/utils/podutils"
	"github.com/SlinkyProject/slurm-operator/internal/utils/structutils"
)

const (
	// BurstReplicas is a rate limiter for booting pods on a lot of pods across nodes.
	// If this value is too high, it can cause registry DoS issues.
	//
	// DaemonSet uses a value of 250.
	// ReplicaSet uses a value of 500.
	burstReplicas = 256
)

// Sync implements control logic for synchronizing a NodeSet and its derived Pods.
func (r *NodeSetReconciler) Sync(ctx context.Context, req reconcile.Request) error {
	logger := log.FromContext(ctx)

	nodeset := &slinkyv1beta1.NodeSet{}
	if err := r.Get(ctx, req.NamespacedName, nodeset); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(3).Info("NodeSet has been deleted.")
			r.expectations.DeleteExpectations(logger, req.String())
			return nil
		}
		return err
	}

	// Make a copy now to avoid client cache mutation.
	nodeset = nodeset.DeepCopy()
	defaults.SetNodeSetDefaults(nodeset)
	key := objectutils.KeyFunc(nodeset)

	if err := r.syncFinalizers(ctx, nodeset); err != nil {
		return err
	}

	if nodeset.DeletionTimestamp.IsZero() {
		durationStore.Push(key, 30*time.Second)
	}

	if err := r.adoptOrphanRevisions(ctx, nodeset); err != nil {
		return err
	}

	revisions, err := r.listRevisions(nodeset)
	if err != nil {
		return err
	}

	currentRevision, updateRevision, collisionCount, err := r.getNodeSetRevisions(nodeset, revisions)
	if err != nil {
		return err
	}
	hash := historycontrol.GetRevision(updateRevision.GetLabels())

	nodesetPods, err := r.getNodeSetPods(ctx, nodeset)
	if err != nil {
		return err
	}

	if !r.expectations.SatisfiedExpectations(logger, key) || nodeset.DeletionTimestamp != nil {
		return r.syncStatus(ctx, nodeset, nodesetPods, currentRevision, updateRevision, collisionCount, hash)
	}

	if err := r.sync(ctx, nodeset, nodesetPods, hash); err != nil {
		return r.syncStatus(ctx, nodeset, nodesetPods, currentRevision, updateRevision, collisionCount, hash, err)
	}

	if r.expectations.SatisfiedExpectations(logger, key) {
		if err := r.syncUpdate(ctx, nodeset, nodesetPods, hash); err != nil {
			return r.syncStatus(ctx, nodeset, nodesetPods, currentRevision, updateRevision, collisionCount, hash, err)
		}
		if err := r.truncateHistory(ctx, nodeset, revisions, currentRevision, updateRevision); err != nil {
			err = fmt.Errorf("failed to clean up revisions of NodeSet(%s): %w", klog.KObj(nodeset), err)
			return r.syncStatus(ctx, nodeset, nodesetPods, currentRevision, updateRevision, collisionCount, hash, err)
		}
	}

	return r.syncStatus(ctx, nodeset, nodesetPods, currentRevision, updateRevision, collisionCount, hash)
}

type SyncFinalizer struct {
	Name string
	Sync func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error
}

// syncFinalizers implements control logic for synchronizing a NodeSet's finalizers
func (r *NodeSetReconciler) syncFinalizers(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
	syncSteps := []SyncFinalizer{
		{
			Name: "Reservation",
			Sync: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncReservationFinalizer(ctx, nodeset)
			},
		},
	}

	for _, s := range syncSteps {
		if err := s.Sync(ctx, nodeset); err != nil {
			msg := fmt.Sprintf("Failed %q step: %v", s.Name, err)
			eventutils.Warning(r.eventRecorder, nodeset, nil, eventutils.ReasonSyncFinalizerFailed, eventutils.ActionSyncFinalizer, msg)
			return fmt.Errorf("failed %q step: %w", s.Name, err)
		}
	}

	return nil
}

func (r *NodeSetReconciler) syncReservationFinalizer(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
	logger := log.FromContext(ctx)

	// The finalizer is always added before the reservation is created. Without
	// it there is no reservation to manage, so avoid depending on the Slurm API.
	if !controllerutil.ContainsFinalizer(nodeset, slinkyv1beta1.FinalizerNodeSetReservation) {
		return nil
	}
	isDeleting := !nodeset.DeletionTimestamp.IsZero()

	// If the controller does not exist we cannot determine reservation status and must
	// remove the finalizer in order to permit NodeSet cleanup
	controller := new(slinkyv1beta1.Controller)
	key := client.ObjectKey{
		Name:      nodeset.Spec.ControllerRef.Name,
		Namespace: nodeset.Namespace,
	}
	if err := r.Get(ctx, key, controller); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		return r.removeReservationFinalizerIfNeeded(ctx, nodeset)
	}

	// Attempt to Get the reservation. If there is none, remove the finalizer.
	// Without a Slurm client there is no reservation management, hence no finalizer.
	reservationExists, err := r.slurmControl.CheckReservationForNodeSet(ctx, nodeset)
	if err != nil && !errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
		if isDeleting {
			return err
		}
		// The reservation state is unknown. Keep the finalizer so cleanup
		// stays protected, but do not block reconciling an active NodeSet.
		logger.Error(err, "Failed to check reservation, keeping finalizer", "NodeSet", klog.KObj(nodeset))
		return nil
	}
	if !reservationExists {
		return r.removeReservationFinalizerIfNeeded(ctx, nodeset)
	}

	// If the reservation exists and the NodeSet is being deleted, delete the reservation, then remove the finalizer
	if reservationExists && isDeleting {
		if err := r.slurmControl.DeleteReservationForNodeSet(ctx, nodeset); err != nil {
			if !errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
				return err
			}
		}
		if err := r.removeReservationFinalizerIfNeeded(ctx, nodeset); err != nil {
			return err
		}
		return nil
	}
	return nil
}

func (r *NodeSetReconciler) addReservationFinalizerIfNeeded(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
	if controllerutil.ContainsFinalizer(nodeset, slinkyv1beta1.FinalizerNodeSetReservation) {
		return nil
	}

	finalizersToAdd := slices.Concat(nodeset.Finalizers, []string{slinkyv1beta1.FinalizerNodeSetReservation})
	if err := r.updateNodeSetFinalizers(ctx, nodeset, finalizersToAdd); err != nil {
		return err
	}
	return nil
}

func (r *NodeSetReconciler) removeReservationFinalizerIfNeeded(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
	if !controllerutil.ContainsFinalizer(nodeset, slinkyv1beta1.FinalizerNodeSetReservation) {
		return nil
	}

	currentFinalizers := set.New(nodeset.Finalizers...)

	finalizersToRemove := set.New(slinkyv1beta1.FinalizerNodeSetReservation)
	finalizersToKeep := currentFinalizers.Difference(finalizersToRemove).SortedList()

	if err := r.updateNodeSetFinalizers(ctx, nodeset, finalizersToKeep); err != nil {
		return err
	}
	return nil
}

func (r *NodeSetReconciler) updateNodeSetFinalizers(ctx context.Context, nodeset *slinkyv1beta1.NodeSet, newFinalizers []string) error {
	logger := log.FromContext(ctx)

	logger.V(1).Info("Pending NodeSet Finalizer update", "newFinalizers", newFinalizers)

	mutateFn := func(nodeset *slinkyv1beta1.NodeSet) error {
		nodeset.Finalizers = newFinalizers
		return nil
	}

	if err := objectutils.PatchObject(r.Client, ctx, nodeset, mutateFn); err != nil &&
		!apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

// adoptOrphanRevisions adopts any orphaned ControllerRevisions that match nodeset's Selector. If all adoptions are
// successful the returned error is nil.
func (r *NodeSetReconciler) adoptOrphanRevisions(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
	revisions, err := r.listRevisions(nodeset)
	if err != nil {
		return err
	}
	orphanRevisions := make([]*appsv1.ControllerRevision, 0)
	for i := range revisions {
		if metav1.GetControllerOf(revisions[i]) == nil {
			orphanRevisions = append(orphanRevisions, revisions[i])
		}
		// Add the unique label if it iss not already added to the revision.
		// We use the revision name instead of computing hash, so that we do not
		// need to worry about hash collision
		if _, ok := revisions[i].Labels[history.ControllerRevisionHashLabel]; !ok {
			toUpdate := revisions[i].DeepCopy()
			toUpdate.Labels[history.ControllerRevisionHashLabel] = toUpdate.Name
			if err := r.Update(ctx, toUpdate); err != nil {
				return err
			}
		}
	}
	if len(orphanRevisions) > 0 {
		canAdoptErr := r.canAdoptFunc(nodeset)(ctx)
		if canAdoptErr != nil {
			return fmt.Errorf("cannot adopt ControllerRevisions: %w", canAdoptErr)
		}
		return r.doAdoptOrphanRevisions(nodeset, orphanRevisions)
	}
	return nil
}

func (r *NodeSetReconciler) doAdoptOrphanRevisions(
	nodeset *slinkyv1beta1.NodeSet,
	revisions []*appsv1.ControllerRevision,
) error {
	for i := range revisions {
		adopted, err := r.historyControl.AdoptControllerRevision(nodeset, slinkyv1beta1.NodeSetGVK, revisions[i])
		if err != nil {
			return err
		}
		revisions[i] = adopted
	}
	return nil
}

// listRevisions returns a array of the ControllerRevisions that represent the revisions of nodeset. If the returned
// error is nil, the returns slice of ControllerRevisions is valid.
func (r *NodeSetReconciler) listRevisions(nodeset *slinkyv1beta1.NodeSet) ([]*appsv1.ControllerRevision, error) {
	selectorLabels := labels.NewBuilder().WithWorkerSelectorLabels(nodeset).Build()
	selector := k8slabels.SelectorFromSet(k8slabels.Set(selectorLabels))
	return r.historyControl.ListControllerRevisions(nodeset, slinkyv1beta1.NodeSetGVK, selector)
}

// getNodeSetPods returns nodeset pods owned by the given nodeset.
// This also reconciles ControllerRef by adopting/orphaning.
// Note that returned histories are pointers to objects in the cache.
// If you want to modify one, you need to deep-copy it first.
func (r *NodeSetReconciler) getNodeSetPods(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
) ([]*corev1.Pod, error) {
	selectorLabels := labels.NewBuilder().WithWorkerSelectorLabels(nodeset).Build()
	selector := k8slabels.SelectorFromSet(k8slabels.Set(selectorLabels))

	// List all pods to include those that do not match the selector anymore but
	// have a ControllerRef pointing to this controller.
	opts := &client.ListOptions{
		Namespace:     nodeset.GetNamespace(),
		LabelSelector: k8slabels.Everything(),
	}
	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, opts); err != nil {
		return nil, err
	}
	pods := structutils.ReferenceList(podList.Items)

	filter := func(pod *corev1.Pod) bool {
		// Only claim if it matches our NodeSet name schema. Otherwise release/ignore.
		return nodesetutils.IsPodFromNodeSet(nodeset, pod)
	}

	podControl := podcontrol.NewPodControl(r.Client, r.eventRecorder)

	// Use ControllerRefManager to adopt/orphan as needed.
	cm := kubecontroller.NewPodControllerRefManager(podControl, nodeset, selector, slinkyv1beta1.NodeSetGVK, r.canAdoptFunc(nodeset))
	return cm.ClaimPods(ctx, pods, filter)
}

// If any adoptions are attempted, we should first recheck for deletion with
// an uncached quorum read sometime after listing Pods/ControllerRevisions.
func (r *NodeSetReconciler) canAdoptFunc(nodeset *slinkyv1beta1.NodeSet) func(ctx context.Context) error {
	return kubecontroller.RecheckDeletionTimestamp(func(ctx context.Context) (metav1.Object, error) {
		namespacedName := types.NamespacedName{
			Namespace: nodeset.GetNamespace(),
			Name:      nodeset.GetName(),
		}
		fresh := &slinkyv1beta1.NodeSet{}
		if err := r.Get(ctx, namespacedName, fresh); err != nil {
			return nil, err
		}
		if fresh.UID != nodeset.UID {
			return nil, fmt.Errorf("original NodeSet(%s) is gone: got UID(%v), wanted UID(%v)",
				klog.KObj(nodeset), fresh.UID, nodeset.UID)
		}
		return fresh, nil
	})
}

// sync is the main reconciliation logic.
func (r *NodeSetReconciler) sync(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
	hash string,
) error {
	steps := []syncsteps.Step[*slinkyv1beta1.NodeSet]{
		{
			Name: "ClusterWorkerService",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncClusterWorkerService(ctx, nodeset)
			},
		},
		{
			Name: "ClusterWorkerPDB",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncClusterWorkerPDB(ctx, nodeset)
			},
		},
		{
			Name: "SSHConfig",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSshConfig(ctx, nodeset)
			},
		},
		{
			Name: "SlurmDeadline",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSlurmDeadline(ctx, nodeset, pods)
			},
		},
		{
			Name: "Cordon",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncCordon(ctx, nodeset, pods)
			},
		},
		{
			Name: "NodeSetPods",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncNodeSetPods(ctx, nodeset, pods, hash)
			},
		},
		{
			Name: "SlurmNodeRecords",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSlurmNodeRecords(ctx, nodeset, pods)
			},
		},
		{
			Name: "SlurmNodes",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSlurmNodes(ctx, nodeset, pods)
			},
		},
		{
			Name: "SlurmTopology",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSlurmTopology(ctx, nodeset, pods)
			},
		},
		{
			Name: "SlurmReservation",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSlurmReservation(ctx, nodeset, pods)
			},
		},
		{
			Name: "SlurmFeatures",
			SyncFn: func(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
				return r.syncSlurmFeatures(ctx, nodeset, pods)
			},
		},
	}
	return syncsteps.Sync(ctx, r.eventRecorder, nodeset, steps)
}

// syncClusterWorkerService manages the cluster worker hostname service for the Slurm cluster.
func (r *NodeSetReconciler) syncClusterWorkerService(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) error {
	service, err := r.builder.BuildClusterWorkerService(nodeset)
	if err != nil {
		return fmt.Errorf("failed to build cluster worker service: %w", err)
	}

	serviceKey := client.ObjectKeyFromObject(service)
	if err := r.Get(ctx, serviceKey, service); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	}

	clusterName := nodeset.Spec.ControllerRef.Name
	if err := nodesetutils.SetOwnerReferences(r.Client, ctx, service, clusterName); err != nil {
		return err
	}

	if err := objectutils.SyncObject(r.Client, ctx, nil, nil, service, true); err != nil {
		return fmt.Errorf("failed to sync service (%s): %w", klog.KObj(service), err)
	}

	return nil
}

// maxSlurmReasonLength bounds the length of a Slurm node Reason string derived
// from untrusted input (e.g. a Kubernetes Node annotation).
const maxSlurmReasonLength = 256

// sanitizeSlurmReason makes an untrusted string safe to use as a Slurm node Reason
func sanitizeSlurmReason(reason string) string {
	sanitized := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, reason)
	sanitized = strings.TrimSpace(sanitized)

	if runes := []rune(sanitized); len(runes) > maxSlurmReasonLength {
		sanitized = strings.TrimSpace(string(runes[:maxSlurmReasonLength]))
	}

	return sanitized
}

// syncCordon handles propagating cordon/uncordon activity into the NodeSet pods.
//
// When the Kubernetes node is cordoned, the NodeSet pods on that node should have their Slurm node drained.
// Conversely, when the Kubernetes node is uncordoned, the NodeSet pods on that node should have their Slurm node be undrained.
// Otherwise the pods' pod-cordon label intent is propagated -- have the Slurm node drained or undrained.
func (r *NodeSetReconciler) syncCordon(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	syncCordonFn := func(i int) error {
		return r.syncPodCordon(ctx, nodeset, pods[i])
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), syncCordonFn); err != nil {
		return err
	}

	return nil
}

func (r *NodeSetReconciler) syncPodCordon(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pod *corev1.Pod,
) error {
	logger := log.FromContext(ctx)

	if podutils.IsTerminating(pod) {
		return nil
	}

	node := &corev1.Node{}
	nodeKey := types.NamespacedName{Name: pod.Spec.NodeName}
	if err := r.Get(ctx, nodeKey, node); err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	nodeIsCordoned := node.Spec.Unschedulable
	podIsCordonRequested := podutils.IsPodCordonRequested(pod)
	podIsCondemned := podutils.IsPodCondemned(pod)
	slurmNodeIsUnresponsive, err := r.slurmControl.IsNodeDownForUnresponsive(ctx, nodeset, pod)
	if err != nil &&
		!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
		!errors.Is(err, slurmerrors.ErrNotFound) {
		return err
	}
	ourReason, err := r.slurmControl.IsNodeReasonOurs(ctx, nodeset, pod)
	if err != nil &&
		!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
		!errors.Is(err, slurmerrors.ErrNotFound) {
		return err
	}

	switch {
	// If Slurm node was externally set into a state, preserve it
	case !ourReason, slurmNodeIsUnresponsive:
		return nil

	// If Kubernetes node is cordoned, drain the Slurm node
	case nodeIsCordoned:
		logger.Info("Kubernetes node cordoned externally, cordoning pod",
			"pod", klog.KObj(pod), "node", node.Name)
		reason := fmt.Sprintf("Node (%s) was cordoned, Pod (%s) must be cordoned",
			pod.Spec.NodeName, klog.KObj(pod))

		if value, ok := node.Annotations[slinkyv1beta1.AnnotationNodeCordonReason]; ok {
			sanitized := sanitizeSlurmReason(value)
			logger.V(1).Info("Slurm node drain reason overridden by Kubernetes node annotation",
				"reason", sanitized)
			reason = sanitized
		} else {
			var reasons []string
			for _, condType := range r.propagatedNodeConditions {
				for _, nodeCond := range node.Status.Conditions {
					if nodeCond.Type != condType || nodeCond.Status != corev1.ConditionTrue {
						continue
					}
					reasons = append(reasons, fmt.Sprintf("(%s: %s)", nodeCond.Reason, nodeCond.Message))
				}
			}
			if len(reasons) > 0 {
				logger.V(1).Info("Slurm node drain reason set by Kubernetes node conditions",
					"reasons", reasons)
				reason = strings.Join(reasons, "; ")
			}
		}

		// Override so the reason tracks node conditions and annotations; reasons
		// not set by the operator were already preserved by the !ourReason case.
		changed, err := r.makePodCordonAndDrain(ctx, nodeset, pod, reason, true)
		if changed {
			eventutils.Normal(r.eventRecorder, nodeset, pod, eventutils.ReasonNodeCordon, eventutils.ActionCordon,
				"Cordoned Pod %s because Kubernetes node %s was cordoned", klog.KObj(pod), node.Name)
		}
		if err != nil {
			return err
		}

	// If pod cordon was requested, drain the Slurm node
	case podIsCordonRequested:
		reason := fmt.Sprintf("Pod (%s) was cordoned", klog.KObj(pod))
		if _, err := r.makePodCordonAndDrain(ctx, nodeset, pod, reason, false); err != nil {
			return err
		}

	// If pod is condemned for scale-in or rolling update, keep the Slurm node drained
	case podIsCondemned:
		if err := r.makePodUncordon(ctx, pod); err != nil {
			return err
		}
		reason := fmt.Sprintf("Pod (%s) was condemned", klog.KObj(pod))
		if err := r.makePodCondemnedAndDrain(ctx, nodeset, pod, reason, false); err != nil {
			return err
		}

	// If pod is neither cordoned nor condemned, uncordon the pod and undrain the Slurm node
	default:
		reason := fmt.Sprintf("Pod (%s) was uncordoned", klog.KObj(pod))
		if err := r.makePodUncordonAndUndrain(ctx, nodeset, pod, reason); err != nil {
			return err
		}
	}

	return nil
}

// syncSlurmNodeRecords prunes Slurm node records under certain conditions.
func (r *NodeSetReconciler) syncSlurmNodeRecords(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	switch nodeset.Spec.PruneSlurmNodeRecords {
	default:
		fallthrough
	case slinkyv1beta1.NodeSetPruneNodeRecordTypeNever:
		return nil
	case slinkyv1beta1.NodeSetPruneNodeRecordTypeNodeNotFound: //nolint:staticcheck // SA1019
		return r.syncSlurmNodeRecordsAutoForNodeNotFound(ctx, nodeset)
	case slinkyv1beta1.NodeSetPruneNodeRecordTypeAuto:
		return r.syncSlurmNodeRecordsAuto(ctx, nodeset, pods)
	case slinkyv1beta1.NodeSetPruneNodeRecordTypeAlways:
		return r.syncSlurmNodeRecordsAlways(ctx, nodeset, pods)
	}
}

// syncSlurmNodeRecordsAuto handles Slurm node record pruning for Auto.
func (r *NodeSetReconciler) syncSlurmNodeRecordsAuto(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	errs := []error{}

	if err := r.syncSlurmNodeRecordsAutoForNodeNotFound(ctx, nodeset); err != nil {
		errs = append(errs, err)
	}

	if err := r.syncSlurmNodeRecordsAutoForInvalidReg(ctx, nodeset, pods); err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

func (r *NodeSetReconciler) syncSlurmNodeRecordsAutoForNodeNotFound(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
) error {
	mainLogger := log.FromContext(ctx)
	daemonSet := nodeset.Spec.ScaleStrategy.Mode == slinkyv1beta1.ScalingModeDaemonset
	if !daemonSet && !ptr.Deref(nodeset.Spec.PreferKubernetesNodeName, true) {
		return nil
	}

	defunctNodes, err := r.slurmControl.GetDefunctNodesForNodeSet(ctx, nodeset)
	if err != nil {
		if errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
			return nil
		}
		return err
	}
	getPins := sync.OnceValues(func() (map[string]string, error) {
		return r.calculateOrdinalToNode(ctx, nodeset, nil)
	})

	syncSlurmNodeRecordsFn := func(index int) error {
		defunctNode := defunctNodes[index]
		podKey := types.NamespacedName{
			Namespace: defunctNode.PodInfo.Namespace,
			Name:      defunctNode.PodInfo.PodName,
		}
		kubeNodeKey := types.NamespacedName{Name: defunctNode.PodInfo.Node}
		logger := mainLogger.WithValues("slurmNode", defunctNode.Name, "pod", podKey, "kubeNode", kubeNodeKey.Name)

		pod := &corev1.Pod{}
		switch err := r.Get(ctx, podKey, pod); {
		case err == nil:
			if daemonSet ||
				!metav1.IsControlledBy(pod, nodeset) ||
				!podutils.IsRunning(pod) ||
				podutils.IsTerminating(pod) ||
				nodesetutils.GetSlurmNodeName(pod) == defunctNode.Name {
				return nil
			}
		case apierrors.IsNotFound(err):
			if daemonSet {
				if kubeNodeKey.Name == "" {
					logger.V(2).Info("Skipping defunct Slurm node deletion because PodInfo does not include a Kubernetes node")
					return nil
				}

				kubeNode := &corev1.Node{}
				switch err := r.Get(ctx, kubeNodeKey, kubeNode); {
				case apierrors.IsNotFound(err):
					// K8s node is gone -- let it be deleted.
				case err != nil:
					return err
				default:
					override := kubeNode.Annotations[slinkyv1beta1.AnnotationNodeHostnameOverride]
					expected := nodesetutils.GetDaemonSetPodHostname(kubeNodeKey.Name, override)

					// Kubernetes nodes that still exist but do not match the DaemonSet pod's NodeSelector
					// should be deleted
					selectorMatch := true
					for key, value := range nodeset.Spec.Template.PodSpecWrapper.NodeSelector {
						nodeValue, ok := kubeNode.Labels[key]
						if !ok || nodeValue != value {
							selectorMatch = false
							break
						}
					}

					if expected == defunctNode.Name && selectorMatch {
						logger.V(2).Info("Skipping defunct Slurm node deletion because the Kubernetes node still maps to it")
						return nil
					}
				}
			} else {
				pins, err := getPins()
				if err != nil {
					return err
				}
				ordinal := nodesetutils.GetOrdinal(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name}})
				if nodeName := pins[strconv.Itoa(ordinal)]; nodeName != "" || nodeset.Spec.EffectiveSlurmNodeNameMode() == slinkyv1beta1.SlurmNodeNameModePodHostname {
					expectedPod := nodesetutils.NewNodeSetStatefulSetPod(r.Client, nodeset, &slinkyv1beta1.Controller{}, ordinal, "")
					expectedPod.Spec.NodeName = nodeName
					if nodesetutils.GetSlurmNodeName(expectedPod) == defunctNode.Name {
						return nil
					}
				}
			}
		default:
			return err
		}

		logger.V(1).Info("Deleting defunct Slurm node whose backing worker no longer maps to its identity")
		if err := r.slurmControl.DeleteNode(ctx, nodeset, defunctNode.Name); err != nil {
			if errors.Is(err, slurmcontrol.ErrNoSlurmClient) || errors.Is(err, slurmerrors.ErrNotFound) {
				return nil
			}
			return fmt.Errorf("failed to delete defunct Slurm node %s for pod %s/%s on node %s: %w",
				defunctNode.Name, podKey.Namespace, podKey.Name, kubeNodeKey.Name, err)
		}
		eventutils.Normal(r.eventRecorder, nodeset, nil, eventutils.ReasonDefunctSlurmNodePruned, eventutils.ActionDelete,
			"Deleted defunct Slurm node %s: its backing worker no longer maps to this identity", defunctNode.Name)
		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(defunctNodes), syncSlurmNodeRecordsFn); err != nil {
		return err
	}
	return nil
}

func (r *NodeSetReconciler) syncSlurmNodeRecordsAutoForInvalidReg(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	logger := log.FromContext(ctx)

	syncSlurmNodeRecordsFn := func(i int) error {
		pod := pods[i]
		if !podutils.IsRunning(pod) || podutils.IsTerminating(pod) {
			return nil
		}
		isInvalidReg, err := r.slurmControl.IsNodeInvalidReg(ctx, nodeset, pod)
		if err != nil {
			if errors.Is(err, slurmcontrol.ErrNoSlurmClient) ||
				errors.Is(err, slurmerrors.ErrNotFound) {
				return nil
			}
			return err
		}
		if !isInvalidReg {
			return nil
		}
		invalidNode := nodesetutils.GetSlurmNodeName(pod)
		logger.Info("Slurm node has INVALID_REG state, deleting Slurm node record", "node", invalidNode)
		eventutils.Warning(r.eventRecorder, nodeset, nil, eventutils.ReasonSlurmNodeInvalidReg, eventutils.ActionDelete,
			"Deleting Slurm node record %s: node has INVALID_REG state.", invalidNode)
		if err := r.slurmControl.DeleteNode(ctx, nodeset, invalidNode); err != nil &&
			!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
			!errors.Is(err, slurmerrors.ErrNotFound) {
			return err
		}
		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), syncSlurmNodeRecordsFn); err != nil {
		return err
	}
	return nil
}

// syncSlurmNodeRecordsAlways handles Slurm node record pruning for Always.
func (r *NodeSetReconciler) syncSlurmNodeRecordsAlways(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	errs := []error{}

	if err := r.syncSlurmNodeRecordsAuto(ctx, nodeset, pods); err != nil {
		errs = append(errs, err)
	}

	if err := r.syncSlurmNodeRecordsAlwaysForPodTermination(ctx, nodeset, pods); err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

func (r *NodeSetReconciler) syncSlurmNodeRecordsAlwaysForPodTermination(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	logger := log.FromContext(ctx)

	slurmNodes, err := r.slurmControl.GetNodesForNodeSet(ctx, nodeset)
	if err != nil {
		if errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
			return nil
		}
		return err
	}

	slurmNodesFromPods := set.New[string]()
	for _, pod := range pods {
		if !podutils.IsRunning(pod) || !podutils.IsTerminating(pod) {
			continue
		}
		name := nodesetutils.GetSlurmNodeName(pod)
		slurmNodesFromPods.Insert(name)
	}

	syncPruneSlurmNodeRecordsFn := func(i int) error {
		slurmNode := slurmNodes[i]

		if slurmNodesFromPods.Has(slurmNode.Name) {
			return nil
		}

		pod := &corev1.Pod{}
		podKey := types.NamespacedName{
			Namespace: slurmNode.PodInfo.Namespace,
			Name:      slurmNode.PodInfo.PodName,
		}
		err := r.Get(ctx, podKey, pod)
		switch {
		case apierrors.IsNotFound(err):
			// Prune the Slurm node: its backing pod is gone
			logger.V(1).Info("Deleting defunct Slurm node without a corresponding Kubernetes Pod")
			if err := r.slurmControl.DeleteNode(ctx, nodeset, slurmNode.Name); err != nil {
				if errors.Is(err, slurmcontrol.ErrNoSlurmClient) || errors.Is(err, slurmerrors.ErrNotFound) {
					return nil
				}
				return fmt.Errorf("failed to delete defunct Slurm node %s for pod %s/%s: %w",
					slurmNode.Name, podKey.Namespace, podKey.Name, err)
			}
			eventutils.Normal(r.eventRecorder, nodeset, nil, eventutils.ReasonDefunctSlurmNodePruned, eventutils.ActionDelete,
				"Deleted defunct Slurm node %s: backing Pod %s/%s is gone",
				slurmNode.Name, podKey.Namespace, podKey.Name)
		case err != nil:
			return err
		}

		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(slurmNodes), syncPruneSlurmNodeRecordsFn); err != nil {
		return err
	}

	return nil
}

// syncSlurmNodes handles Slurm node drift where nodes may become unregistered but its pod is running and healthy.
func (r *NodeSetReconciler) syncSlurmNodes(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	logger := log.FromContext(ctx)

	registeredSlurmNodes, err := r.slurmControl.GetNodesForPods(ctx, nodeset, pods)
	if err != nil {
		if errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
			return nil
		}
		return err
	}
	registeredSlurmNodeSet := set.New(registeredSlurmNodes...)

	syncSlurmNodesFn := func(i int) error {
		pod := pods[i]
		isRegistered := registeredSlurmNodeSet.Has(nodesetutils.GetSlurmNodeName(pod))
		if isRegistered ||
			!podutils.IsRunningAndAvailable(pod, nodeset.Spec.MinReadySeconds) ||
			!podutils.IsHealthy(pod) {
			// Cannot determine if Slurm node should be registered at this time.
			return nil
		}

		isRegistered, err := r.slurmControl.IsNodeRegistered(ctx, nodeset, pod, true)
		if err != nil {
			if errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
				isRegistered = false
			} else if errors.Is(err, slurmerrors.ErrNotFound) {
				isRegistered = true
			} else {
				return err
			}
		}
		if isRegistered {
			return nil
		}

		logger.Info("Deleting NodeSet pod, Slurm node is not registered but pod is healthy",
			"pod", klog.KObj(pod))
		if err := r.Delete(ctx, pod); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		eventutils.Warning(r.eventRecorder, nodeset, pod, eventutils.ReasonSlurmNodeNotRegistered, eventutils.ActionDelete,
			"Deleted Pod %s because its Slurm node was not registered while the Pod was healthy", klog.KObj(pod))
		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), syncSlurmNodesFn); err != nil {
		return err
	}

	return nil
}

// syncSlurmDeadline handles the Slurm Node's workload completion deadline.
func (r *NodeSetReconciler) syncSlurmDeadline(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	nodeDeadlines, err := r.slurmControl.GetNodeDeadlines(ctx, nodeset, pods)
	if err != nil && !errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
		return err
	}

	syncSlurmDeadlineFn := func(i int) error {
		pod := pods[i]
		slurmNodeName := nodesetutils.GetSlurmNodeName(pod)
		deadline := nodeDeadlines.Peek(slurmNodeName)

		mutateFn := func(pod *corev1.Pod) error {
			if deadline.IsZero() {
				delete(pod.Annotations, slinkyv1beta1.AnnotationPodDeadline)
			} else {
				metav1.SetMetaDataAnnotation(&pod.ObjectMeta, slinkyv1beta1.AnnotationPodDeadline, deadline.Format(time.RFC3339))
			}
			return nil
		}
		if err := objectutils.PatchObject(r.Client, ctx, pod, mutateFn); err != nil &&
			!apierrors.IsNotFound(err) {
			return err
		}

		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), syncSlurmDeadlineFn); err != nil {
		return err
	}

	return nil
}

// syncSlurmTopology handles the Slurm Node's topology.
func (r *NodeSetReconciler) syncSlurmTopology(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	if !ptr.Deref(nodeset.Spec.SyncTopology, defaults.DefaultNodeSetSyncTopology) {
		return nil
	}

	syncSlurmTopologyFn := func(i int) error {
		pod := pods[i]

		if pod.Spec.NodeName == "" {
			// Skip if Pod has not been allocated to a Node.
			return nil
		}

		node := &corev1.Node{}
		nodeKey := types.NamespacedName{Name: pod.Spec.NodeName}
		if err := r.Get(ctx, nodeKey, node); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		topologySpec := node.Annotations[slinkyv1beta1.AnnotationNodeTopologySpec]
		mutateFn := func(pod *corev1.Pod) error {
			metav1.SetMetaDataAnnotation(&pod.ObjectMeta, slinkyv1beta1.AnnotationNodeTopologySpec, topologySpec)
			return nil
		}
		if err := objectutils.PatchObject(r.Client, ctx, pod, mutateFn); err != nil &&
			!apierrors.IsNotFound(err) {
			return err
		}

		if err := r.slurmControl.UpdateNodeTopology(ctx, nodeset, pod, topologySpec); err != nil &&
			!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
			!errors.Is(err, slurmerrors.ErrNotFound) {
			return fmt.Errorf("failed to update Slurm node topology: %w", err)
		}

		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), syncSlurmTopologyFn); err != nil {
		return err
	}

	return nil
}

// syncSlurmFeatures reconciles the NodeFeaturePrefix-namespaced Slurm node features of
// each pod from its K8s Node's AnnotationNodeFeaturesSpec. The operator owns only
// that namespace: it replaces the prefixed features with the (prefixed) annotation
// values and preserves all other features, including the NodeSet baseline (seeded
// at slurmd registration via --conf), ExtraConf features, and externally-managed
// features such as those from NodeFeaturesPlugins. Removing the annotation clears
// the node's prefixed features.
//
// Features are applied through the reconcile loop and are eventually consistent: a
// Node annotation change re-enqueues the NodeSet, after which the prefixed features
// are reconciled to match.
func (r *NodeSetReconciler) syncSlurmFeatures(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	syncSlurmFeaturesFn := func(i int) error {
		pod := pods[i]

		if pod.Spec.NodeName == "" {
			// Skip if Pod has not been allocated to a Node.
			return nil
		}

		node := &corev1.Node{}
		nodeKey := types.NamespacedName{Name: pod.Spec.NodeName}
		if err := r.Get(ctx, nodeKey, node); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		// An absent annotation yields an empty feature set, which clears any
		// previously applied prefixed features on the Slurm node.
		annotation := node.Annotations[slinkyv1beta1.AnnotationNodeFeaturesSpec]
		features := structutils.SortedDedup(strings.Split(annotation, ","))

		if err := r.slurmControl.UpdateNodeFeatures(ctx, nodeset, pod, slinkyv1beta1.NodeFeaturePrefix, features); err != nil &&
			!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
			!errors.Is(err, slurmerrors.ErrNotFound) {
			return fmt.Errorf("failed to update Slurm node features: %w", err)
		}

		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), syncSlurmFeaturesFn); err != nil {
		return err
	}

	return nil
}

// EnqueueNodeSetAfter schedules a reconcile of the NodeSet after the given delay.
// It uses the shared durationStore so that the next Reconcile result will have RequeueAfter set.
func (r *NodeSetReconciler) EnqueueNodeSetAfter(nodeset *slinkyv1beta1.NodeSet, after time.Duration) {
	key := objectutils.KeyFunc(nodeset)
	durationStore.Push(key, after)
}

func (r *NodeSetReconciler) getDesiredNodeCountForDaemonSet(ctx context.Context, nodeset *slinkyv1beta1.NodeSet) (int32, error) {
	nodeList := &corev1.NodeList{}
	if err := r.List(ctx, nodeList); err != nil {
		return 0, err
	}
	var count int32
	for i := range nodeList.Items {
		shouldRun, _ := r.NodeShouldRunDaemonPod(ctx, &nodeList.Items[i], nodeset)
		if shouldRun {
			count++
		}
	}
	return count, nil
}

func (r *NodeSetReconciler) getNodesToDaemonPods(ctx context.Context, nodeset *slinkyv1beta1.NodeSet, pods []*corev1.Pod, includeDeletedTerminal bool) map[string][]*corev1.Pod {
	// Group Pods by Node name.
	nodeToDaemonPods := make(map[string][]*corev1.Pod)
	logger := klog.FromContext(ctx)
	for _, pod := range pods {
		if !includeDeletedTerminal && podutil.IsPodTerminal(pod) && pod.DeletionTimestamp != nil {
			// This Pod has a finalizer or is already scheduled for deletion from the
			// store by the kubelet or the Pod GC. The DS controller doesn't have
			// anything else to do with it.
			continue
		}
		nodeName, err := daemonutils.GetTargetNodeName(pod)
		if err != nil {
			logger.V(4).Info("Failed to get target node name of Pod in NodeSet",
				"pod", klog.KObj(pod), "daemonset", klog.KObj(nodeset))
			continue
		}

		nodeToDaemonPods[nodeName] = append(nodeToDaemonPods[nodeName], pod)
	}

	return nodeToDaemonPods
}

func (r *NodeSetReconciler) NodeShouldRunDaemonPod(ctx context.Context, node *corev1.Node, nodeset *slinkyv1beta1.NodeSet) (bool, bool) {
	pod, err := newSimulatedDaemonPod(r.Client, ctx, nodeset, node.Name)
	if err != nil {
		return false, false
	}
	return nodesetutils.PodShouldRunOnNode(ctx, pod, node)
}

func failedPodsBackoffKey(nodeset *slinkyv1beta1.NodeSet, nodeName string) string {
	return fmt.Sprintf("%s/%d/%s", nodeset.UID, nodeset.Status.ObservedGeneration, nodeName)
}

func (r *NodeSetReconciler) podsShouldBeOnNode(
	ctx context.Context,
	node *corev1.Node,
	nodeToDaemonPods map[string][]*corev1.Pod,
	nodeset *slinkyv1beta1.NodeSet,
) (nodesNeedingDaemonPods []string, podsToDelete []*corev1.Pod) {

	mainLogger := log.FromContext(ctx)
	shouldRun, shouldContinueRunning := r.NodeShouldRunDaemonPod(ctx, node, nodeset)
	daemonPods, exists := nodeToDaemonPods[node.Name]

	switch {
	case shouldRun && !exists:
		// If daemon pod is supposed to be running on node, but isn't, create daemon pod.
		nodesNeedingDaemonPods = append(nodesNeedingDaemonPods, node.Name)
	case shouldContinueRunning:
		// If a daemon pod failed, delete it
		// If there's non-daemon pods left on this node, we will create it in the next sync loop
		var daemonPodsRunning []*corev1.Pod
		for _, pod := range daemonPods {
			switch {
			case pod.DeletionTimestamp != nil:
				continue

			case pod.Status.Phase == corev1.PodFailed:
				logger := mainLogger.WithValues("pod", klog.KObj(pod), "node", klog.KObj(node))
				// This is a critical place where the controller often fights with kubelet that rejects pods.
				// We need to avoid hot looping and backoff.
				backoffKey := failedPodsBackoffKey(nodeset, node.Name)

				now := failedPodsBackoff.Clock.Now()
				inBackoff := failedPodsBackoff.IsInBackOffSinceUpdate(backoffKey, now)
				if inBackoff {
					delay := failedPodsBackoff.Get(backoffKey)
					logger.V(4).Info("Deleting failed pod on node has been limited by backoff",
						"currentDelay", delay)
					r.EnqueueNodeSetAfter(nodeset, delay)
					continue
				}

				failedPodsBackoff.Next(backoffKey, now)

				msg := fmt.Sprintf("Found failed daemon pod %s/%s on node %s, will try to kill it", pod.Namespace, pod.Name, node.Name)
				logger.V(2).Info("Found failed daemon pod on node, will try to kill it")
				// Emit an event so that it's discoverable to users.
				eventutils.Warning(r.eventRecorder, nodeset, pod, eventutils.ReasonFailedDaemonPod, eventutils.ActionDelete, msg)
				podsToDelete = append(podsToDelete, pod)

			case pod.Status.Phase == corev1.PodSucceeded:
				msg := fmt.Sprintf("Found succeeded daemon pod %s/%s on node %s, will try to delete it", pod.Namespace, pod.Name, node.Name)
				mainLogger.V(2).Info("Found succeeded daemon pod on node, will try to delete it", "pod", klog.KObj(pod), "node", klog.KObj(node))
				// Emit an event so that it's discoverable to users.
				eventutils.Normal(r.eventRecorder, nodeset, pod, eventutils.ReasonSucceededDaemonPod, eventutils.ActionDelete, msg)
				podsToDelete = append(podsToDelete, pod)

			default:
				daemonPodsRunning = append(daemonPodsRunning, pod)
			}
		}

		// NodeSet allows at most one pod per node. If there is more than one running pod, delete all but the oldest.
		if len(daemonPodsRunning) <= 1 {
			break
		}
		sort.Sort(nodesetutils.ActivePods(daemonPodsRunning))
		for i := 1; i < len(daemonPodsRunning); i++ {
			podsToDelete = append(podsToDelete, daemonPodsRunning[i])
		}

	case !shouldContinueRunning && exists:
		// If daemon pod isn't supposed to run on node, but it is, delete all daemon pods on node.
		for _, pod := range daemonPods {
			if pod.DeletionTimestamp != nil {
				continue
			}
			podsToDelete = append(podsToDelete, pod)
		}
	}

	return nodesNeedingDaemonPods, podsToDelete
}

func (r *NodeSetReconciler) getHostnameMismatches(ctx context.Context, nodeset *slinkyv1beta1.NodeSet, pods []*corev1.Pod) ([]*corev1.Pod, error) {
	var mismatches []*corev1.Pod
	if nodeset.Spec.EffectiveSlurmNodeNameMode() != slinkyv1beta1.SlurmNodeNameModeKubernetesNode {
		return mismatches, nil
	}
	daemonSet := nodeset.Spec.ScaleStrategy.Mode == slinkyv1beta1.ScalingModeDaemonset
	pins, err := r.calculateOrdinalToNode(ctx, nodeset, nil)
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		if podutils.IsTerminating(pod) {
			continue
		}
		nodeName := pod.Spec.NodeName
		if daemonSet {
			if podutils.IsFailed(pod) || podutils.IsSucceeded(pod) {
				continue
			}
			targetNodeName, err := daemonutils.GetTargetNodeName(pod)
			if err != nil {
				continue
			}
			nodeName = targetNodeName
		} else {
			if pod.Labels[slinkyv1beta1.LabelNodeSetSlurmNodeNameMode] != string(slinkyv1beta1.SlurmNodeNameModeKubernetesNode) {
				continue
			}
			ordinal := nodesetutils.GetOrdinal(pod)
			if !podutils.IsRunning(pod) || nodeName == "" || pins[strconv.Itoa(ordinal)] != nodeName {
				continue
			}
		}
		node := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
			if daemonSet && apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if daemonSet {
			if _, shouldContinueRunning := r.NodeShouldRunDaemonPod(ctx, node, nodeset); !shouldContinueRunning {
				continue
			}
		}
		expectedName := nodesetutils.GetDaemonSetPodHostname(node.Name, node.Annotations[slinkyv1beta1.AnnotationNodeHostnameOverride])
		if !daemonSet {
			if problems := utilvalidation.IsDNS1123Label(expectedName); len(problems) > 0 {
				return nil, fmt.Errorf("invalid hostname override or node name on node %s: %v", nodeName, problems)
			}
		}
		currentHostname := pod.Labels[slinkyv1beta1.LabelNodeSetPodHostname]
		if currentHostname != expectedName {
			log.FromContext(ctx).V(2).Info("Pod hostname mismatch detected, will recreate",
				"pod", klog.KObj(pod), "node", klog.KObj(node),
				"currentHostname", currentHostname, "expectedHostname", expectedName)
			eventutils.Normal(r.eventRecorder, nodeset, pod, eventutils.ReasonHostnameMismatch, eventutils.ActionDelete,
				"Recreating %s pod %s/%s: Slurm name changed from %q to %q",
				nodeset.Spec.ScaleStrategy.Mode, pod.Namespace, pod.Name, currentHostname, expectedName)
			mismatches = append(mismatches, pod)
		}
	}
	return mismatches, nil
}

// syncNodeSetPods will reconcile NodeSet pod replica counts.
// Pods will be:
//   - Scaled out when: `replicaCount < replicasWant“
//   - Scaled in when: `replicaCount > replicasWant“
//   - Processed when: `replicaCount == replicasWant“
func (r *NodeSetReconciler) syncNodeSetPods(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
	hash string,
) error {
	logger := log.FromContext(ctx)

	// Delete pods that were created for a different ScalingMode
	// (e.g. after switching nodeset from statefulset to daemonset or vice versa).
	var podsOldScaling, podsNewScaling []*corev1.Pod
	for _, pod := range pods {
		podMode := slinkyv1beta1.ScalingModeType(pod.Labels[slinkyv1beta1.LabelNodeSetScalingMode])
		if podMode != nodeset.Spec.ScaleStrategy.Mode {
			podsOldScaling = append(podsOldScaling, pod)
		} else {
			podsNewScaling = append(podsNewScaling, pod)
		}
	}

	mismatches, err := r.getHostnameMismatches(ctx, nodeset, podsNewScaling)
	if err != nil {
		return err
	}

	if nodeset.Spec.ScaleStrategy.Mode == slinkyv1beta1.ScalingModeDaemonset {
		logger.V(2).Info("Processing NodeSet pods in DaemonSet mode")
		nodeList := &corev1.NodeList{}
		if err := r.List(ctx, nodeList); err != nil {
			return err
		}
		nodeToDaemonPods := r.getNodesToDaemonPods(ctx, nodeset, podsNewScaling, false)
		for nodeName, daemonPods := range nodeToDaemonPods {
			nodeToDaemonPods[nodeName] = nodesetutils.ExcludePods(daemonPods, mismatches)
		}
		var nodesNeedingDaemonPods []string
		podsToDelete := mismatches
		for _, node := range nodeList.Items {
			nodesNeedingDaemonPodsOnNode, podsToDeleteOnNode := r.podsShouldBeOnNode(
				ctx, &node, nodeToDaemonPods, nodeset)

			nodesNeedingDaemonPods = append(nodesNeedingDaemonPods, nodesNeedingDaemonPodsOnNode...)
			podsToDelete = append(podsToDelete, podsToDeleteOnNode...)
		}
		podsToCreate := make([]*corev1.Pod, len(nodesNeedingDaemonPods))
		for i := range len(nodesNeedingDaemonPods) {
			pod, err := r.newNodeSetPodDaemon(r.Client, ctx, nodeset, nodesNeedingDaemonPods[i], hash)
			if err != nil {
				return err
			}
			podsToCreate[i] = pod
		}
		if len(podsToDelete) > 0 || len(podsToCreate) > 0 {
			logger.V(2).Info("Scaling daemon NodeSet pods",
				"creating", len(podsToCreate), "deleting", len(podsToDelete))
			// Don't uncordon existing pods during scale; syncRollingUpdate may be
			// draining them, and syncUpdate will uncordon survivors once counts stabilize.
			return r.doPodScale(ctx, nodeset, podsToDelete, podsToCreate)
		}
	} else {
		logger.V(2).Info("Processing NodeSet pods in StatefulSet mode")
		if len(mismatches) > 0 {
			return r.doPodScale(ctx, nodeset, mismatches, nil)
		}

		// Handle replica scaling by comparing the known pods to the target number of replicas.
		// Create or delete pods as needed to reach the target number.
		replicaCount := int(ptr.Deref(nodeset.Spec.Replicas, defaults.DefaultNodeSetReplicas))
		// ReplicaSet: terminating/failed/succeeded pods are not active and do not count
		// toward surplus. StatefulSet: they still occupy their ordinal, so scale-up
		// uses the full list (usedOrdinals below) rather than len(activePods).
		activePods := kubecontroller.FilterActivePods(klog.FromContext(ctx), podsNewScaling)
		if diff := replicaCount - len(podsNewScaling); diff > 0 {
			// doPodScale only creates burstReplicas per pass, so build no more than that.
			diff = min(diff, burstReplicas)
			podsToCreate := make([]*corev1.Pod, diff)
			usedOrdinals := set.New[int]()
			for _, pod := range pods {
				usedOrdinals.Insert(nodesetutils.GetOrdinal(pod))
			}
			ordinal := 0
			for i := range diff {
				for usedOrdinals.Has(ordinal) {
					ordinal++
				}
				pod, err := r.newNodeSetPodOrdinal(r.Client, ctx, nodeset, ordinal, hash)
				if err != nil {
					return err
				}
				usedOrdinals.Insert(ordinal)
				podsToCreate[i] = pod
			}
			logger.V(2).Info("Too few NodeSet pods", "need", replicaCount, "creating", diff)
			// Don't uncordon existing pods during scale-up; syncRollingUpdate may be
			// draining them, and syncUpdate will uncordon survivors once counts stabilize.
			return r.doPodScale(ctx, nodeset, nil, podsToCreate)
		}
		if diff := len(activePods) - replicaCount; diff > 0 {
			// doPodScale only deletes burstReplicas per pass, so pass no more than that.
			diff = min(diff, burstReplicas)
			logger.V(2).Info("Too many NodeSet pods", "need", replicaCount, "deleting", diff)
			podsToDelete, _ := nodesetutils.SplitActivePods(activePods, diff)
			// Don't uncordon existing pods during scale-down. SplitActivePods prefers
			// cordoned pods for deletion, but if more pods are already cordoned/draining
			// than diff can delete this reconcile, the overflow lands in the keep set;
			// syncUpdate will uncordon survivors once counts stabilize.
			return r.doPodScale(ctx, nodeset, podsToDelete, nil)
		}
	}

	logger.V(2).Info("Processing NodeSet pods", "number of pods to process", len(podsNewScaling), "number of pods to delete", len(podsOldScaling))
	return r.doPodProcessing(ctx, nodeset, podsNewScaling, podsOldScaling)
}

// doPodScale manages NodeSet pod creation and deletion
// podsToDelete - should be cordoned and drained, then deleted.
// podsToCreate - should be newly created.
// initiated by processCondemned.
func (r *NodeSetReconciler) doPodScale(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	podsToDelete, podsToCreate []*corev1.Pod,
) error {
	logger := log.FromContext(ctx)
	key := objectutils.KeyFunc(nodeset)
	errs := []error{}

	numDelete := mathutils.Clamp(len(podsToDelete), 0, burstReplicas)
	numCreate := mathutils.Clamp(len(podsToCreate), 0, burstReplicas)

	// Snapshot the UIDs (namespace/name) of the pods we're expecting to see
	// deleted, so we know to record their expectations exactly once either
	// when we see it as an update of the deletion timestamp, or as a delete.
	// Note that if the labels on a pod/nodeset change in a way that the pod gets
	// orphaned, the nodeset will only wake up after the expectations have
	// expired even if other pods are deleted.
	if err := r.expectations.ExpectDeletions(logger, key, getPodKeys(podsToDelete[:numDelete])); err != nil {
		return err
	}

	// TODO: Track UIDs of creates just like deletes. The problem currently
	// is we'd need to wait on the result of a create to record the pod's
	// UID, which would require locking *across* the create, which will turn
	// into a performance bottleneck. We should generate a UID for the pod
	// beforehand and store it via ExpectCreations.
	r.expectations.RaiseExpectations(logger, key, len(podsToCreate[:numCreate]), 0)

	// Batch the pod creates. Batch sizes start at SlowStartInitialBatchSize
	// and double with each successful iteration in a kind of "slow start".
	// This handles attempts to start large numbers of pods that would
	// likely all fail with the same error. For example a project with a
	// low quota that attempts to create a large number of pods will be
	// prevented from spamming the API service with the pod create requests
	// after one of its pods fails. Conveniently, this also prevents the
	// event spam that those failures would generate.
	createPodFn := func(i int) error {
		pod := podsToCreate[i]
		if err := r.podControl.CreateNodeSetPod(ctx, nodeset, pod); err != nil {
			if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
				// if the namespace is being terminated, we don't have to do
				// anything because any creation will fail
				return nil
			}
			return err
		}
		return nil
	}
	successfulCreations, err := batch.SlowStartBatchDefault(numCreate, createPodFn)
	if err != nil {
		errs = append(errs, err)
	}

	// Any skipped pods that we never attempted to start shouldn't be expected.
	// The skipped pods will be retried later. The next controller resync will
	// retry the slow start process.
	if skippedPods := numCreate - successfulCreations; skippedPods > 0 {
		logger.V(2).Info("Slow-start failure. Skipping creation of pods, decrementing expectations",
			"podsSkipped", skippedPods, "kind", slinkyv1beta1.NodeSetGVK)
		for range skippedPods {
			// Decrement the expected number of creates because the informer won't observe this pod
			r.expectations.CreationObserved(logger, key)
		}
	}

	fixPodPVCsFn := func(i int) error {
		pod := podsToDelete[i]
		if matchPolicy, err := r.podControl.PodPVCsMatchRetentionPolicy(ctx, nodeset, pod); err != nil {
			return err
		} else if !matchPolicy {
			if err := r.podControl.UpdatePodPVCsForRetentionPolicy(ctx, nodeset, pod); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := batch.SlowStartBatchDefault(len(podsToDelete), fixPodPVCsFn); err != nil {
		errs = append(errs, err)
	}

	deletePodFn := func(i int) error {
		pod := podsToDelete[i]
		podKey := kubecontroller.PodKey(pod)
		if err := r.processCondemned(ctx, nodeset, podsToDelete, i); err != nil {
			// Decrement the expected number of deletes because the informer won't observe this deletion
			r.expectations.DeletionObserved(logger, key, podKey)
			if !apierrors.IsNotFound(err) {
				logger.V(2).Info("Failed to delete pod, decremented expectations",
					"pod", podKey, "kind", slinkyv1beta1.NodeSetGVK)
				return err
			}
		}
		return nil
	}
	if _, err := batch.SlowStartBatchDefault(numDelete, deletePodFn); err != nil {
		errs = append(errs, err)
	}

	return utilerrors.NewAggregate(errs)
}

func (r *NodeSetReconciler) newNodeSetPodDaemon(
	client client.Client,
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	nodeName string,
	revisionHash string,
) (*corev1.Pod, error) {
	controller := &slinkyv1beta1.Controller{}
	key := types.NamespacedName{
		Namespace: nodeset.Namespace,
		Name:      nodeset.Spec.ControllerRef.Name,
	}
	if err := r.Get(ctx, key, controller); err != nil {
		eventutils.Warning(r.eventRecorder, nodeset, nil, eventutils.ReasonControllerRefFailed, eventutils.ActionResolveReference,
			"Failed to get Controller (%s): %v", key, err)
		return nil, err
	}
	if nodeName == "" {
		return nil, fmt.Errorf("nodeName must not be empty")
	}

	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		return nil, err
	}
	hostnameOverride := node.Annotations[slinkyv1beta1.AnnotationNodeHostnameOverride]

	pod := nodesetutils.NewNodeSetDaemonSetPod(client, nodeset, controller, nodeName, hostnameOverride, revisionHash)

	return pod, nil
}

// newSimulatedDaemonPod builds a pod for predicate evaluation that preserves
// the user's node affinity. This avoids ReplaceDaemonSetPodNodeNameNodeAffinity
// which overwrites RequiredDuringSchedulingIgnoredDuringExecution terms.
func newSimulatedDaemonPod(
	client client.Client,
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	nodeName string,
) (*corev1.Pod, error) {
	controller := &slinkyv1beta1.Controller{}
	key := types.NamespacedName{
		Namespace: nodeset.Namespace,
		Name:      nodeset.Spec.ControllerRef.Name,
	}
	if err := client.Get(ctx, key, controller); err != nil {
		return nil, err
	}
	if nodeName == "" {
		return nil, fmt.Errorf("nodeName must not be empty")
	}

	pod := nodesetutils.NewNodeSetSimulatedPod(client, nodeset, controller, nodeName)

	return pod, nil
}

func (r *NodeSetReconciler) newNodeSetPodOrdinal(
	client client.Client,
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	ordinal int,
	revisionHash string,
) (*corev1.Pod, error) {
	controller := &slinkyv1beta1.Controller{}
	key := types.NamespacedName{
		Namespace: nodeset.Namespace,
		Name:      nodeset.Spec.ControllerRef.Name,
	}
	if err := r.Get(ctx, key, controller); err != nil {
		eventutils.Warning(r.eventRecorder, nodeset, nil, eventutils.ReasonControllerRefFailed, eventutils.ActionResolveReference,
			"Failed to get Controller (%s): %v", key, err)
		return nil, err
	}

	pod := nodesetutils.NewNodeSetStatefulSetPod(client, nodeset, controller, ordinal, revisionHash)

	return pod, nil
}

func getPodKeys(pods []*corev1.Pod) []string {
	podKeys := make([]string, 0, len(pods))
	for _, pod := range pods {
		podKeys = append(podKeys, kubecontroller.PodKey(pod))
	}
	return podKeys
}

// processCondemned will gracefully terminate the condemned NodeSet pod.
func (r *NodeSetReconciler) processCondemned(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	condemned []*corev1.Pod,
	i int,
) error {
	pod := condemned[i]
	logger := klog.FromContext(ctx).WithValues("pod", klog.KObj(pod))

	podKey := client.ObjectKeyFromObject(pod)
	if err := r.Get(ctx, podKey, pod); err != nil {
		return err
	}

	if podutils.IsTerminating(pod) {
		logger.V(3).Info("NodeSet Pod is terminating, skipping further processing")
		return nil
	}

	isDrained, err := r.slurmControl.IsNodeDrained(ctx, nodeset, pod, false)
	switch {
	case errors.Is(err, slurmcontrol.ErrNoSlurmClient):
		fallthrough
	case errors.Is(err, slurmerrors.ErrNotFound):
		isDrained = true
	case err != nil:
		return err
	}
	drainRequested := !isDrained
	reason := fmt.Sprintf("Pod (%s) is pending termination for scale-in", klog.KObj(pod))
	if !isDrained {
		logger.V(2).Info("NodeSet Pod is draining, pending termination for scale-in")
		err := r.makePodCondemnedAndDrain(ctx, nodeset, pod, reason, false)
		if err != nil {
			return err
		}
	}

	isDrained, err = r.slurmControl.IsNodeDrained(ctx, nodeset, pod, true)
	switch {
	case errors.Is(err, slurmcontrol.ErrNoSlurmClient):
		fallthrough
	case errors.Is(err, slurmerrors.ErrNotFound):
		isDrained = true
	case err != nil:
		return err
	}
	if !isDrained {
		if !drainRequested {
			if err := r.makePodCondemnedAndDrain(ctx, nodeset, pod, reason, false); err != nil {
				return err
			}
		}
		nodesetKey := objectutils.KeyFunc(nodeset)
		durationStore.Push(nodesetKey, 30*time.Second)
		// Decrement expectations and requeue reconcile because the Slurm node is not drained yet.
		// We must wait until fully drained to terminate the pod.
		r.expectations.DeletionObserved(logger, nodesetKey, kubecontroller.PodKey(pod))
		return nil
	}

	logger.V(2).Info("NodeSet Pod is terminating for scale-in")
	if err := r.podControl.DeleteNodeSetPod(ctx, nodeset, pod); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// doPodProcessing handles batch processing of NodeSet pods.
func (r *NodeSetReconciler) doPodProcessing(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods, podsToDelete []*corev1.Pod,
) error {
	var errs []error
	logger := log.FromContext(ctx)
	key := objectutils.KeyFunc(nodeset)

	if err := r.expectations.SetExpectations(logger, key, 0, 0); err != nil {
		return err
	}

	deletePodFn := func(i int) error {
		pod := podsToDelete[i]
		podKey := kubecontroller.PodKey(pod)
		if err := r.processCondemned(ctx, nodeset, podsToDelete, i); err != nil {
			// Decrement the expected number of deletes because the informer won't observe this deletion
			r.expectations.DeletionObserved(logger, key, podKey)
			if !apierrors.IsNotFound(err) {
				logger.V(2).Info("Failed to delete pod, decremented expectations",
					"pod", podKey, "kind", slinkyv1beta1.NodeSetGVK)
				return err
			}
		}
		return nil
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(podsToDelete), deletePodFn); err != nil {
		errs = append(errs, err)
	}

	processNodeSetPodFn := func(i int) error {
		pod := pods[i]
		return r.processNodeSetPod(ctx, nodeset, pod)
	}
	if _, err := batch.ConcurrentStartBatchDefault(ctx, len(pods), processNodeSetPodFn); err != nil {
		errs = append(errs, err)
	}

	return utilerrors.NewAggregate(errs)
}

// processNodeSetPod will ensure the NodeSet pod can be scheduled and cleanup errant pods.
func (r *NodeSetReconciler) processNodeSetPod(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pod *corev1.Pod,
) error {
	// Note that pods with phase Succeeded will also trigger this event. This is
	// because final pod phase of evicted or otherwise forcibly stopped pods
	// (e.g. terminated on node reboot) is determined by the exit code of the
	// container, not by the reason for pod termination. We should restart the
	// pod regardless of the exit code.
	if podutils.IsFailed(pod) || podutils.IsSucceeded(pod) {
		if !podutils.IsTerminating(pod) {
			if err := r.podControl.DeleteNodeSetPod(ctx, nodeset, pod); err != nil {
				return err
			}
		}
		// New pod should be generated on the next sync after the current pod is removed from etcd.
		return nil
	}

	return r.podControl.UpdateNodeSetPod(ctx, nodeset, pod)
}

// makePodCondemnedAndDrain will mark the pod as condemned for scale-in and drain the corresponding Slurm node.
func (r *NodeSetReconciler) makePodCondemnedAndDrain(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pod *corev1.Pod,
	reason string,
	overrideReason bool,
) error {
	if err := r.makePodCondemned(ctx, pod); err != nil {
		return err
	}

	if reason == "" {
		reason = "unknown"
	}

	if err := r.slurmControl.MakeNodeDrain(ctx, nodeset, pod, reason, overrideReason); err != nil &&
		!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
		!errors.Is(err, slurmerrors.ErrNotFound) &&
		!errors.Is(err, slurmcontrol.ErrNodeInvalidReg) {
		return err
	}

	return nil
}

// makePodCondemned will mark the pod as condemned for scale-in.
func (r *NodeSetReconciler) makePodCondemned(
	ctx context.Context,
	pod *corev1.Pod,
) error {
	logger := log.FromContext(ctx)

	if podutils.IsPodCondemned(pod) {
		return nil
	}

	logger.Info("Condemn Pod, pending deletion", "Pod", klog.KObj(pod))
	condemnedAt := time.Now().UTC().Format(time.RFC3339)
	mutateFn := func(pod *corev1.Pod) error {
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, slinkyv1beta1.AnnotationPodCondemned, condemnedAt)
		return nil
	}
	if err := objectutils.PatchObject(r.Client, ctx, pod, mutateFn); err != nil &&
		!apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

// makePodUncondemned will clear the condemned annotation from the pod.
func (r *NodeSetReconciler) makePodUncondemned(ctx context.Context, pod *corev1.Pod) error {
	logger := log.FromContext(ctx)

	if !podutils.IsPodCondemned(pod) {
		return nil
	}

	logger.Info("Uncondemn Pod", "Pod", klog.KObj(pod))
	mutateFn := func(pod *corev1.Pod) error {
		delete(pod.Annotations, slinkyv1beta1.AnnotationPodCondemned)
		return nil
	}
	if err := objectutils.PatchObject(r.Client, ctx, pod, mutateFn); err != nil &&
		!apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

// makePodCordonAndDrain will cordon the pod and drain the corresponding Slurm node.
func (r *NodeSetReconciler) makePodCordonAndDrain(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pod *corev1.Pod,
	reason string,
	overrideReason bool,
) (bool, error) {
	changed, err := r.makePodCordon(ctx, pod)
	if err != nil {
		return false, err
	}

	err = r.drainSlurmNode(ctx, nodeset, pod, reason, overrideReason)
	if err != nil {
		return changed, err
	}

	return changed, nil
}

func (r *NodeSetReconciler) drainSlurmNode(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pod *corev1.Pod,
	reason string,
	overrideReason bool,
) error {
	if reason == "" {
		reason = "unknown"
	}

	if err := r.slurmControl.MakeNodeDrain(ctx, nodeset, pod, reason, overrideReason); err != nil &&
		!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
		!errors.Is(err, slurmerrors.ErrNotFound) &&
		!errors.Is(err, slurmcontrol.ErrNodeInvalidReg) {
		return err
	}

	return nil
}

// makePodCordon cordons the pod and reports whether the cordon annotation changed successfully.
func (r *NodeSetReconciler) makePodCordon(
	ctx context.Context,
	pod *corev1.Pod,
) (bool, error) {
	logger := log.FromContext(ctx)

	if podutils.IsPodCordon(pod) {
		return false, nil
	}

	logger.Info("Cordon Pod, pending deletion", "Pod", klog.KObj(pod))
	mutateFn := func(pod *corev1.Pod) error {
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, slinkyv1beta1.AnnotationPodCordon, "true")
		return nil
	}
	if err := objectutils.PatchObject(r.Client, ctx, pod, mutateFn); err != nil &&
		!apierrors.IsNotFound(err) {
		return false, err
	}

	return true, nil
}

// makePodUncordonAndUndrain will uncordon the pod and undrain the corresponding Slurm node.
func (r *NodeSetReconciler) makePodUncordonAndUndrain(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pod *corev1.Pod,
	reason string,
) error {
	if err := r.makePodUncordon(ctx, pod); err != nil {
		return err
	}

	if err := r.slurmControl.MakeNodeUndrain(ctx, nodeset, pod, reason); err != nil &&
		!errors.Is(err, slurmcontrol.ErrNoSlurmClient) &&
		!errors.Is(err, slurmerrors.ErrNotFound) &&
		!errors.Is(err, slurmcontrol.ErrNodeInvalidReg) {
		return err
	}

	return nil
}

// makePodUncordon will clear the cordon annotation from the pod.
func (r *NodeSetReconciler) makePodUncordon(ctx context.Context, pod *corev1.Pod) error {
	logger := log.FromContext(ctx)

	if !podutils.IsPodCordon(pod) {
		return nil
	}

	logger.Info("Uncordon Pod", "Pod", klog.KObj(pod))
	mutateFn := func(pod *corev1.Pod) error {
		delete(pod.Annotations, slinkyv1beta1.AnnotationPodCordon)
		return nil
	}
	if err := objectutils.PatchObject(r.Client, ctx, pod, mutateFn); err != nil &&
		!apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

// syncUpdate will synchronize NodeSet pod version updates based on update type.
func (r *NodeSetReconciler) syncUpdate(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
	hash string,
) error {
	switch nodeset.Spec.UpdateStrategy.Type {
	default:
		fallthrough
	case slinkyv1beta1.RollingUpdateNodeSetStrategyType:
		return r.syncRollingUpdate(ctx, nodeset, pods, hash)
	case slinkyv1beta1.ScheduledUpdateNodeSetStrategyType:
		return r.syncScheduledUpdate(ctx, nodeset, pods, hash)
	case slinkyv1beta1.OnDeleteNodeSetStrategyType:
		// r.syncNodeSet() will handled it on the next reconcile
		return r.syncPodUncondemn(ctx, nodeset, pods)
	}
}

// syncPodUncondemn clears the condemned annotation on pods kept by the update
// strategy and re-syncs their cordon/drain state.
func (r *NodeSetReconciler) syncPodUncondemn(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	podsToKeep []*corev1.Pod,
) error {
	now := time.Now()
	uncondemnFn := func(i int) error {
		pod := podsToKeep[i]
		if !podutils.IsPodCondemned(pod) || !podutils.IsPodCondemnedSettled(pod, now) {
			return nil
		}
		if err := r.makePodUncondemned(ctx, pod); err != nil {
			return err
		}
		return r.syncPodCordon(ctx, nodeset, pod)
	}
	_, err := batch.ConcurrentStartBatchDefault(ctx, len(podsToKeep), uncondemnFn)
	return err
}

// syncRollingUpdate will synchronize rolling updates for NodeSet pods.
func (r *NodeSetReconciler) syncRollingUpdate(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
	hash string,
) error {
	logger := log.FromContext(ctx)

	_, oldPods := findUpdatedPods(pods, hash)

	unhealthyPods, _ := nodesetutils.SplitUnhealthyPods(oldPods)
	if len(unhealthyPods) > 0 {
		logger.V(1).Info("Delete unhealthy pods for Rolling Update",
			"unhealthyPods", len(unhealthyPods))
		if err := r.doPodScale(ctx, nodeset, unhealthyPods, nil); err != nil {
			return err
		}
	}

	podsToDelete, podsToKeep := r.splitUpdatePods(ctx, nodeset, pods, hash)
	if len(podsToDelete) > 0 {
		logger.V(1).Info("Scale-in pods for Rolling Update",
			"delete", len(podsToDelete))
		if err := r.doPodScale(ctx, nodeset, podsToDelete, nil); err != nil {
			return err
		}
	}

	podsToKeep = nodesetutils.ExcludePods(podsToKeep, unhealthyPods)
	return r.syncPodUncondemn(ctx, nodeset, podsToKeep)
}

// splitUpdatePods returns two pod lists based on UpdateStrategy type.
// For RollingUpdate, unavailable new pods and replica slots with no live pod
// count against maxUnavailable, while unhealthy old pods neither consume the
// budget nor become deletion candidates (callers condemn them separately).
func (r *NodeSetReconciler) splitUpdatePods(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
	hash string,
) (podsToDelete, podsToKeep []*corev1.Pod) {
	logger := log.FromContext(ctx)

	switch nodeset.Spec.UpdateStrategy.Type {
	default:
		fallthrough
	case slinkyv1beta1.RollingUpdateNodeSetStrategyType:
		newPods, oldPods := findUpdatedPods(pods, hash)
		_, healthyOldPods := nodesetutils.SplitUnhealthyPods(oldPods)

		total := int(ptr.Deref(nodeset.Spec.Replicas, defaults.DefaultNodeSetReplicas))
		if nodeset.Spec.ScaleStrategy.Mode == slinkyv1beta1.ScalingModeDaemonset {
			total = len(pods)
		}

		// Replica slots with no live pod at either revision (e.g. a
		// terminating pod awaiting its replacement) are unavailable capacity.
		// In daemonset mode the node set is not bounded by Replicas, so
		// remnants on removed nodes must not consume the budget.
		var numUnavailable int
		if nodeset.Spec.ScaleStrategy.Mode != slinkyv1beta1.ScalingModeDaemonset {
			numUnavailable = mathutils.Clamp(total-len(newPods)-len(oldPods), 0, total)
		}
		now := metav1.Now()
		for _, pod := range newPods {
			if !podutil.IsPodAvailable(pod, nodeset.Spec.MinReadySeconds, now) {
				numUnavailable++
			}
		}

		maxUnavailable := mathutils.GetScaledValueFromIntOrPercent(nodeset.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable, total, true, 1)
		remainingUnavailable := mathutils.Clamp((maxUnavailable - numUnavailable), 0, maxUnavailable)
		podsToDelete, remainingOldPods := nodesetutils.SplitActivePods(healthyOldPods, remainingUnavailable)

		remainingPods := make([]*corev1.Pod, len(newPods))
		copy(remainingPods, newPods)
		remainingPods = append(remainingPods, remainingOldPods...)

		logger.V(1).Info("calculated pod lists for update",
			"maxUnavailable", maxUnavailable,
			"updatePods", len(podsToDelete),
			"remainingPods", len(remainingPods))
		return podsToDelete, remainingPods
	case slinkyv1beta1.ScheduledUpdateNodeSetStrategyType:
		eligiblePods, err := r.slurmControl.GetPodsUnderReservation(ctx, nodeset, pods)
		if err != nil {
			if !errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
				logger.Error(err, "failed to determine pods under reservation", "NodeSet", klog.KObj(nodeset))
			}
			return nil, nil
		}

		podsToDelete = append(podsToDelete, eligiblePods...)

		return podsToDelete, nodesetutils.ExcludePods(pods, podsToDelete)

	case slinkyv1beta1.OnDeleteNodeSetStrategyType:
		return nil, pods
	}
}

// findUpdatedPods looks at non-deleted pods and returns two lists, new and old pods, given the hash.
func findUpdatedPods(pods []*corev1.Pod, hash string) (newPods, oldPods []*corev1.Pod) {
	for _, pod := range pods {
		if podutils.IsTerminating(pod) {
			continue
		}
		if historycontrol.GetRevision(pod.GetLabels()) == hash {
			newPods = append(newPods, pod)
		} else {
			oldPods = append(oldPods, pod)
		}
	}
	return newPods, oldPods
}

// syncClusterWorkerPDB will reconcile the cluster's PodDisruptionBudget
func (r *NodeSetReconciler) syncClusterWorkerPDB(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
) error {

	podDisruptionBudget, err := r.builder.BuildClusterWorkerPodDisruptionBudget(nodeset)
	if err != nil {
		return fmt.Errorf("failed to build cluster worker PDB: %w", err)
	}

	pdbKey := client.ObjectKeyFromObject(podDisruptionBudget)
	if err := r.Get(ctx, pdbKey, podDisruptionBudget); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	}

	clusterName := nodeset.Spec.ControllerRef.Name
	if err := nodesetutils.SetOwnerReferences(r.Client, ctx, podDisruptionBudget, clusterName); err != nil {
		return err
	}

	// Sync the PodDisruptionBudget for each cluster
	if err := objectutils.SyncObject(r.Client, ctx, nil, nil, podDisruptionBudget, true); err != nil {
		return fmt.Errorf("failed to sync object (%s): %w", klog.KObj(podDisruptionBudget), err)
	}

	return nil
}

// syncSshConfig manages SSH config for the NodeSet if SSH is enabled
func (r *NodeSetReconciler) syncSshConfig(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
) error {
	if !nodeset.Spec.Ssh.Enabled || nodeset.Spec.Ssh.ExtraSshdConfig == nil { //nolint:staticcheck // SA1019
		return nil
	}

	config, err := r.builder.BuildWorkerSshConfig(nodeset)
	if err != nil {
		return fmt.Errorf("failed to build SSH config: %w", err)
	}

	if err := objectutils.SyncObject(r.Client, ctx, r.eventRecorder, nodeset, config, true); err != nil {
		return fmt.Errorf("failed to sync SSH config (%s): %w", klog.KObj(config), err)
	}

	return nil
}

// syncScheduledUpdate will synchronize rolling updates for NodeSet pods
// based on reservations
func (r *NodeSetReconciler) syncScheduledUpdate(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
	hash string,
) error {
	logger := log.FromContext(ctx)

	_, oldPods := findUpdatedPods(pods, hash)

	// Replace all unhealthy pods
	unhealthyPods, _ := nodesetutils.SplitUnhealthyPods(oldPods)
	if len(unhealthyPods) > 0 {
		logger.V(1).Info("Delete unhealthy pods for Scheduled Update",
			"unhealthyPods", len(unhealthyPods))
		if err := r.doPodScale(ctx, nodeset, unhealthyPods, nil); err != nil {
			return err
		}
	}

	// If reservation is ongoing, handle updates
	podsToDelete, podsToKeep := r.splitUpdatePods(ctx, nodeset, pods, hash)

	// Handle pod scale-down
	if len(podsToDelete) > 0 {
		logger.V(1).Info("Scale-in pods for Scheduled Update",
			"delete", len(podsToDelete))
		if err := r.doPodScale(ctx, nodeset, podsToDelete, nil); err != nil {
			return err
		}
	}

	podsToKeep = nodesetutils.ExcludePods(podsToKeep, unhealthyPods)
	return r.syncPodUncondemn(ctx, nodeset, podsToKeep)
}

// syncReservation will synchronize the reservation created for NodeSets using the
// Scheduled UpdateStrategy
func (r *NodeSetReconciler) syncSlurmReservation(
	ctx context.Context,
	nodeset *slinkyv1beta1.NodeSet,
	pods []*corev1.Pod,
) error {
	nodesetIsScheduled := nodeset.Spec.UpdateStrategy.Type == slinkyv1beta1.ScheduledUpdateNodeSetStrategyType
	nodeSetHasReplicas := ptr.Deref(nodeset.Spec.Replicas, defaults.DefaultNodeSetReplicas) > 0
	nodeSetHasIdlePods := (nodeset.Status.SlurmAllocated + nodeset.Status.SlurmIdle) > 0

	// Reservation should only be created for NodeSets that are using the Scheduled Update strategy.
	// Creating the Reservation should be delayed until after the nodeset has a healthy replica count
	// otherwise NodeSet creation will be blocked due to an early failure of the reconcile loop due to
	// an error returned here
	if nodesetIsScheduled && nodeSetHasReplicas && nodeSetHasIdlePods {
		err := r.addReservationFinalizerIfNeeded(ctx, nodeset)
		if err != nil {
			return err
		}

		err = r.slurmControl.SyncReservationForNodeSet(ctx, nodeset, pods)
		if err != nil && !errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
			return err
		}
	}

	// Reservations should be removed if the NodeSet UpdateStrategy is not ScheduledUpdate or if there are no NodeSet replicas
	if !nodesetIsScheduled || !nodeSetHasReplicas {
		// Reservations are only managed while the finalizer is present.
		if !controllerutil.ContainsFinalizer(nodeset, slinkyv1beta1.FinalizerNodeSetReservation) {
			return nil
		}
		err := r.slurmControl.DeleteReservationForNodeSet(ctx, nodeset)
		if err != nil && !errors.Is(err, slurmcontrol.ErrNoSlurmClient) {
			return err
		}
		return r.removeReservationFinalizerIfNeeded(ctx, nodeset)
	}

	return nil
}
