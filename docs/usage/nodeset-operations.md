# NodeSet Operations

This guide documents how external tools — health checkers, custom automation,
monitoring systems — can interact with NodeSets using Kubernetes-native
primitives. For design-level details, see
[NodeSet Controller](../concepts/nodeset-controller.md).

## Table of Contents

<!-- mdformat-toc start --slug=github --no-anchors --maxlevel=6 --minlevel=1 -->

- [NodeSet Operations](#nodeset-operations)
  - [Table of Contents](#table-of-contents)
  - [Querying Slurm State from Kubernetes](#querying-slurm-state-from-kubernetes)
  - [Cordoning Pods](#cordoning-pods)
  - [Custom Drain Reasons](#custom-drain-reasons)
    - [Dynamically from Node Conditions](#dynamically-from-node-conditions)
    - [Override with Node Annotation](#override-with-node-annotation)
  - [Influencing Scale-in Order](#influencing-scale-in-order)
    - [Pod Deletion Cost](#pod-deletion-cost)
    - [Pod Deadline](#pod-deadline)
  - [Workload Disruption Protection](#workload-disruption-protection)
  - [Customizing the slurmd preStop Hook](#customizing-the-slurmd-prestop-hook)
  - [External Drain Preservation](#external-drain-preservation)
  - [External Health Checker Integration Pattern](#external-health-checker-integration-pattern)
  - [Node Identity](#node-identity)
    - [StatefulSet Mode](#statefulset-mode)
      - [Node Pinning](#node-pinning)
    - [DaemonSet Mode](#daemonset-mode)

<!-- mdformat-toc end -->

## Querying Slurm State from Kubernetes

The operator projects Slurm node states onto pod conditions with the prefix
`SlurmNodeState`. You can query these without direct access to the Slurm REST
API.

Check if a Slurm node is drained:

```sh
kubectl get pod <pod> -o jsonpath='{.status.conditions[?(@.type=="SlurmNodeStateDrain")]}'
```

Get the drain reason:

```sh
kubectl get pod <pod> -o jsonpath='{.status.conditions[?(@.type=="SlurmNodeStateDrain")].message}'
```

Check if a Slurm node is idle:

```sh
kubectl get pod <pod> -o jsonpath='{.status.conditions[?(@.type=="SlurmNodeStateIdle")].status}'
```

To determine if a node is **busy** (running work), check whether any of the
`Allocated`, `Mixed`, or `Completing` conditions are `True`:

```sh
kubectl get pod <pod> -o jsonpath='{range .status.conditions[?(@.status=="True")]}{.type}{"\n"}{end}' \
  | grep -E 'SlurmNodeState(Allocated|Mixed|Completing)'
```

A node is **drained** when `SlurmNodeStateDrain` is `True`,
`SlurmNodeStateUndrain` is not `True`, and the node is not busy. A node is
**draining** when those same drain conditions hold but the node is still busy.

## Cordoning Pods

To trigger a Slurm drain from the Kubernetes side, set the
`pod-cordon-requested` annotation on a NodeSet pod:

```sh
kubectl annotate pod <pod> nodeset.slinky.slurm.net/pod-cordon-requested=true
```

The operator will detect this annotation, set
`nodeset.slinky.slurm.net/pod-cordon=true` on the pod, and drain the
corresponding Slurm node. To verify the drain took effect:

```sh
kubectl get pod <pod> -o jsonpath='{.status.conditions[?(@.type=="SlurmNodeStateDrain")].status}'
```

To reverse the drain, remove the annotation:

```sh
kubectl annotate pod <pod> nodeset.slinky.slurm.net/pod-cordon-requested-
```

The operator will remove `pod-cordon` and undrain the Slurm node, provided the
Kubernetes node is not cordoned and the drain reason was set by the operator.

## Custom Drain Reasons

When a Kubernetes node is cordoned, the operator cordons all NodeSet pods on the
Kubernetes node by setting the `pod-cordon` annotation and ensuring the Slurm
node is drained. By default, the drain reason propagated to Slurm is a generic
message.

It should be noted that the operator always prefixes the Slurm node drain reason
with `slurm-operator:`. This is done to indicate if the reason was set by the
operator, or some other source. If set by the operator, it can freely manage the
drain state, otherwise it will not make changes to drain state until cleared by
the other source.

To customize the drain reason, either configure the operator with
`propagatedNodeConditions`, or set the `node-cordon-reason` annotation on
Kubernetes nodes. See sections below for details.

### Dynamically from Node Conditions

It is common for tooling to set Kubernetes node conditions to indicate status of
the node, especially to report problems. Remediation tooling typically triggers
off of certain node conditions to take action, such as cordoning or draining the
node due to system instability or failure.

The operator can be configured to use those same node conditions when generating
the Slurm node drain reason, keeping Kubernetes and Slurm context in sync. When
installing or upgrading the slurm-operator helm chart, set a non-empty value for
`propagatedNodeConditions`, where the value is a list of Kubernetes
[node conditions][node-condition], by the type field. Each matching node
condition type is formatted and joined to generate the final Slurm node drain
reason.

For example, you have [Node Problem Detector][node-problem-detector] (NPD)
running in your Kubernetes cluster with a custom plugin for hardware monitoring
which defines a `CPUProblem` and `GPUProblem` condition type, and you want to
propagate them to Slurm automatically. In the slurm-operator's values.yaml, you
would add the node condition types `CPUProblem` and `GPUProblem` to the
`propagatedNodeConditions` list.

```yaml
propagatedNodeConditions:
  - CPUProblem
  - GPUProblem
```

Let's assume your NPD plugins each reported a CPU and GPU issue by updating the
Kubernetes node condition with the following.

```yaml
status:
  conditions:
  - type: CPUProblem
    reason: BadCPU
    message: "CPU 17: Machine Check Exception"
  - type: GPUProblem
    reason: GpuCountMismatch
    message: "GPU count mismatch detected: Node has 3, expected 4"
```

Then, when that Kubernetes node is cordoned, the Slurm node drain message would
be the following.

```console
$ scontrol show node node-0 | grep -Po "NodeName=[^ ]+|[ ]+Reason=[^\[\]]+"
NodeName=node-0
   Reason=slurm-operator: (BadCPU: CPU 17: Machine Check Exception); (GpuCountMismatch: GPU count mismatch detected: Node has 3, expected 4)
```

### Override with Node Annotation

To provide a custom reason, set the `node-cordon-reason` annotation on the
Kubernetes node **before** cordoning it:

```sh
kubectl annotate node <node> nodeset.slinky.slurm.net/node-cordon-reason="GPU ECC error detected"
kubectl cordon <node>
```

When the Kubernetes node is cordoned, the Slurm node drain message would be:

```console
$ scontrol show node node-0 | grep -Po "NodeName=[^ ]+|[ ]+Reason=[^\[\]]+"
NodeName=node-0
   Reason=slurm-operator: GPU ECC error detected
```

The operator only reads Kubernetes nodes, so the annotation stays until whoever
set it removes it. A leftover annotation becomes the drain reason of the node's
next cordon, in place of any propagated node conditions. To clean up after
uncordoning:

```sh
kubectl uncordon <node>
kubectl annotate node <node> nodeset.slinky.slurm.net/node-cordon-reason-
```

## Influencing Scale-in Order

When a NodeSet scales in, pods are sorted to determine which ones are deleted
first. The full sort order (first match wins):

1. Unassigned pods before assigned pods
1. `Pending` phase before `Unknown` before `Running`
1. Not-ready pods before ready pods
1. Lower `pod-deletion-cost` before higher
1. Cordoned pods (`pod-cordon`) before uncordoned pods
1. Condemned pods (`pod-condemned`) before non-condemned pods
1. Earlier `pod-deadline` before later
1. Higher ordinal before lower ordinal
1. More recently ready before longer-ready
1. More recently created before older

The following annotations are honored on a best-effort basis and do not
guarantee deletion order.

### Pod Deletion Cost

Using the `nodeset.slinky.slurm.net/pod-deletion-cost` annotation, users can set
a preference regarding which pods to remove first when downscaling a NodeSet.

The annotation should be set on the pod, the range is [-2147483648, 2147483647].
It represents the cost of deleting a pod compared to other pods belonging to the
same NodeSet. Pods with **lower** deletion cost are preferred to be deleted
before pods with higher deletion cost.

The implicit value for this annotation for pods that don't set it is 0; negative
values are permitted. The annotation is an ordinary string annotation, so the
API server does not validate it; the operator treats an invalid value as `0`.

```sh
# Protect this pod from early deletion
kubectl annotate pod <pod> nodeset.slinky.slurm.net/pod-deletion-cost=1000

# Mark this pod as expendable
kubectl annotate pod <pod> nodeset.slinky.slurm.net/pod-deletion-cost=-100
```

The implicit cost for pods without this annotation is `0`. Negative values are
permitted.

### Pod Deadline

The `nodeset.slinky.slurm.net/pod-deadline` is an RFC 3339 timestamp. The
operator updates this annotation based on the pod's running Slurm workload. Pods
with **earlier** deadlines are preferred to be deleted before pods with
**later** deadlines.

## Workload Disruption Protection

When `spec.workloadDisruptionProtection` is enabled on a NodeSet, the operator
dynamically labels busy pods with `nodeset.slinky.slurm.net/pod-protect`. A
PodDisruptionBudget (PDB) matches this label to prevent Kubernetes from evicting
pods that are actively running Slurm work.

A pod is considered **busy** when any of the following Slurm states are `True`:
`Allocated`, `Mixed`, or `Completing`.

When a busy pod's Slurm workload completes and the node returns to an idle
state, the operator removes the `pod-protect` label, allowing normal eviction.

To check if a specific pod is currently protected:

```sh
kubectl get pod <pod> -o jsonpath='{.metadata.labels.nodeset\.slinky\.slurm\.net/pod-protect}'
```

## Customizing the slurmd preStop Hook

When a NodeSet pod terminates, the slurmd container runs a `preStop` hook that
marks its Slurm node down, so the Slurm controller requeues running work and
stops assigning new work to the nodes that are going away:

```sh
scontrol update nodename=$(hostname) state=down reason='slurm-operator: Pod is terminating'
```

Set `spec.slurmd.lifecycle.preStop` on the NodeSet to run something else
instead. Your handler replaces the default outright — it does not run in
addition to it — so the replacement is responsible for whatever shutdown
behavior the node needs:

```yaml
apiVersion: slinky.slurm.net/v1beta1
kind: NodeSet
metadata:
  name: slurm-compute
spec:
  slurmd:
    lifecycle:
      preStop:
        exec:
          command:
            - /usr/bin/sh
            - -c
            - scontrol update nodename=$(hostname) state=drain reason='slurm-operator: Pod is terminating';
```

The equivalent through the `slurm` Helm chart:

```yaml
nodesets:
  slinky:
    slurmd:
      lifecycle:
        preStop:
          exec:
            command:
              - /usr/bin/sh
              - -c
              - scontrol update nodename=$(hostname) state=drain reason='slurm-operator: Pod is terminating';
```

Points to keep in mind:

- A handler may specify only one action. `exec`, `httpGet`, `tcpSocket`, and
  `sleep` are all accepted, but supplying more than one is rejected by
  Kubernetes.
- The hook shares the pod's `terminationGracePeriodSeconds` with slurmd's own
  shutdown. A hook that runs longer than the grace period is cut short when
  Kubernetes kills the container.
- To neutralize the hook without replacing its behavior, use a command that does
  nothing, such as `["/usr/bin/true"]`.
- This hook is a last-resort safety net, not the primary drain mechanism. On
  scale-in the controller drains each available Slurm node record and waits for
  it to finish before deleting the pod. A missing Slurm client or node record is
  treated as already drained. `spec.pruneSlurmNodeRecords` governs when the
  operator deletes defunct Slurm node records.

## External Drain Preservation

The operator prefixes all drain reasons it sets with `slurm-operator:`. When the
operator encounters a Slurm node whose drain reason does **not** have this
prefix, it treats the reason as externally owned and takes no action:

- The operator will **not** overwrite or clear the external drain.
- The operator will **not** uncordon pods whose Slurm nodes have external drain
  reasons.
- The external drain persists until the external tool or administrator clears it
  directly in Slurm.

This means that drains set via `scontrol` or other Slurm management tools are
preserved during normal cordon reconciliation. If the pod is selected for
scale-in or an update, the controller may replace the external reason because
that path must drain and retire the pod.

## External Health Checker Integration Pattern

External health checkers can integrate with NodeSets using Kubernetes node
annotations and cordon/uncordon operations. The operator handles the Slurm-side
drain lifecycle automatically. The health checker owns the `node-cordon-reason`
annotation it sets, and removes it after uncordoning the node.

The end-to-end flow for a hardware error detection and recovery cycle:

```mermaid
sequenceDiagram
    autonumber

    participant HC as Health Checker
    participant KAPI as Kubernetes API
    participant NS as NodeSet Controller
    participant SAPI as Slurm REST API

    note over HC: Detect hardware error
    HC->>KAPI: Annotate node with node-cordon-reason
    HC->>KAPI: Cordon node (set Unschedulable)
    KAPI-->>NS: Watch event triggers reconcile
    NS->>SAPI: Drain Slurm nodes (with custom reason)

    note over HC: Repair hardware
    HC->>KAPI: Uncordon node
    HC->>KAPI: Remove node-cordon-reason annotation
    KAPI-->>NS: Watch event triggers reconcile
    NS->>SAPI: Undrain Slurm nodes
```

See [Override with Node Annotation](#override-with-node-annotation) and
[Cordoning Pods](#cordoning-pods) for the kubectl commands used in each step.

The annotation holds one reason from one owner. When several tools report
problems on the same nodes, consider node conditions instead: each tool sets its
own condition type to `True` while its problem lasts and back to `False` once it
is fixed, and the operator joins the `True` conditions listed in
`propagatedNodeConditions` into the Slurm node drain reason. See
[Dynamically from Node Conditions](#dynamically-from-node-conditions).

## Node Identity

A Nodeset's scalingMode will determine whether its pods, which represent Slurm
nodes, are loosely or strictly mapped to the Kubernetes nodes they run on.

### StatefulSet Mode

When using `scalingMode=StatefulSet`, Nodeset pods are loosely mapped to
Kubernetes nodes and may be rescheduled freely.

If a stricter node mapping is preferred, node pinning can be enabled on the
NodeSet.

#### Node Pinning

When enabled, NodeSet pods are pinned to the Kubernetes node they were first
scheduled on. Once a pod is assigned to a node, subsequent recreations of that
pod (e.g. after eviction, deletion, or node maintenance) will always land on the
same physical node. If the node is unavailable, the pod remains in `Pending`
state until the node comes back. However, node pinnings will be removed under
specific conditions: if the node no longer exists; or if the new NodeSet pod no
longer matches the node it was pinned to (e.g. affinity, nodeSelector).

To use node pinning, set `pinToNode=true` on a NodeSet in the Slurm Helm chart:

```yaml
nodesets:
  slinky:
    pinToNode: true
```

Or directly in the NodeSet CR:

```yaml
apiVersion: slinky.slurm.net/v1beta1
kind: NodeSet
metadata:
  name: gpu-workers
spec:
  pinToNode: true
  replicas: 4
```

When enabled, the controller:

1. The pod is initially scheduled like normal.
1. Records the node-to-pod mapping in `status.nodeToOrdinal`.
1. On subsequent pod recreations, a [node affinity][node-affinity] is added to
   the pod such that it can only be scheduled to the recorded node.
1. Reset the node in the node-to-pod map if:
   - the Kubernetes node no longer exists
   - the NodeSet pod template no longer matches the recorded Kubernetes Node
     (e.g. affinity, nodeSelector).

### DaemonSet Mode

When using `scalingMode=DaemonSet`, NodeSet pods are strictly mapped to
Kubernetes nodes. By default, the pod hostname and Slurm node name are the first
DNS label of the Kubernetes node name. Set the Kubernetes node annotation
`nodeset.slinky.slurm.net/hostname-override` to use a different hostname.

<!-- Links -->

[node-affinity]: https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity
[node-condition]: https://kubernetes.io/docs/reference/node/node-status/#condition
[node-problem-detector]: https://github.com/kubernetes/node-problem-detector
