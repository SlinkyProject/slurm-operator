## v1.2.6

### Fixed

- GO-2026-6974 GO-2026-6974 GO-2026-6975.
- NodeSet's default preStop no longer additionally marks the terminating Slurm
  node as drain.
- Fixed cases where the operator and slurmd preStop did not preserve the
  existing node reason if present.
- GO-2026-7037 GO-2026-7038 GO-2026-7039 GO-2026-7049 GO-2026-7051 GO-2026-7051
  GO-2026-7052 GO-2026-7052.
- Helm vendor patches no longer collapse NodeSet volumeMounts sharing a name.
- Allow slurmrestd to listen on IPv6 when EnableIPv6 is set.
- GO-2026-7138.

### Changed

- Building from source now requires Go 1.27.5 or later.

## v1.2.5

### Fixed

- Restapi PDB no longer sets both maxUnavailable and minAvailable.
- Allow Slurm node status sync for unhealthy pods.
- GO-2026-5932.
- GO-2026-6769 GO-2026-6783 GO-2026-6785 GO-2026-6789 GO-2026-6795 GO-2026-6800
  GO-2026-6804 GO-2026-6889.
- Respect accounting pod template metadata.
- GO-2026-6859.

## v1.2.4

### Fixed

- GO-2026-6505 GO-2026-6505 GO-2026-6505.
- Render GHFM alerts correctly in generated docs.
- GO-2026-6599 GO-2026-6600 GO-2026-6603 GO-2026-6603 GO-2026-6604 GO-2026-6605
  GO-2026-6607 GO-2026-6608 GO-2026-6609 GO-2026-6610 GO-2026-6610 GO-2026-6611
  GO-2026-6611 GO-2026-6612 GO-2026-6612 GO-2026-6613 GO-2026-6617 GO-2026-6617.
- Fixed cases where `doPodScale` would immediately error if `syncPodUncordon`
  errored instead of collecting the errors and attempting the rest of the pod
  operations.
- Fixed operator mutation request throughput via parallel batching instead of
  ramping parallel batching.
- Operator no longer crashes when a NodeSet pod has no annotations.
- Operator no longer runs out of memory on a NodeSet with very large replicas.
- GO-2026-6809.
- Drop the Accounting self-watch that reconciled the wrong objects.
- Skip empty object patches that wasted CPU and memory.
- Stop Kind setup when cluster discovery fails.
- Slurm nodes stay unschedulable while their NodeSet pod terminates.
- Slurmd keeps its spool directory across container restarts.
- GO-2026-6860 GO-2026-6866.

### Changed

- Changed max NodeSet pod creations tp 256, from 250.
- Changed Slurm client HTTP client timeout to 2 minute, from 5 minutes.
- Stop caching managed fields to reduce memory use.
- Webhook only caches metadata of pods, and do longer caches Pods (metadata
  only), Nodes, ConfigMaps, and PVCs.
- Look up controller and accounting references with field indexes.
- Pod who have their metadata or status patched are now only cache (e.g. slurmd,
  slurmctld, and login pods).
- Stop caching PVCs, PodDisruptionBudgets, and ServiceMonitors.

## v1.2.3

### Fixed

- GO-2026-6354 GO-2026-6355.
- Add CAP_SYS_RESOURCE to slurmd container.
- NodeSets no longer error-loop when their temporary MAINT reservation doesn't
  exist yet, working around a Slurm quirk where that GET reports HTTP 422
  instead of 404.
- Fixed case where a NodeSet in StatefulSet mode would count an out of band pod
  termination against the total when deciding to scale, causing spurious pod
  recreations.
- Updated DaemonSet node record pruning to match on labelselectors.
- GO-2026-6348 GO-2026-6441 GO-2026-6443.
- Add a 10 second idle connection timeout to all Slurm RESTAPI calls.
- Match Slurm host-list parsing for job nodes and reservations.
- A non-exec slurmd preStop handler rendered an invalid container.
- NodeSet extraConf and partition config are now quoted, so values containing
  YAML-significant characters no longer break the render or get silently
  truncated.
- Explicitly-set false/0 values in CR templates (e.g. allowPrivilegeEscalation:
  false) are no longer dropped from the built workload.
- Give DaemonSet-mode pods the standard daemon tolerations.
- Skip drain/undrain requests for Slurm nodes in INVALID_REG state.

### Changed

- Increase e2e nodeset timeout.
- Wait for generated workloads in e2e tests.

## v1.2.2

### Fixed

- Fixed scheme registration to be compatible with controller-runtime deprecation
  of scheme builder.
- Fixed end-to-end tests for new nodeset defaulting behavior.
- Reuse Helm-native serving cert on upgrade.
- Add a 5m timeout to all slurm rest calls.
- GO-2026-5026 GO-2026-5942 GO-2026-5972 GO-2026-6088 GO-2026-6089 GO-2026-6090
  GO-2026-6091 GO-2026-6179 GO-2026-6180 GO-2026-6218.
- Cross-namespace owner reference error on NodeSet Service/PDB sync.
- Fixed cases where an incorrect requeueAfter duration was applied to the
  reconcile request, causing the Token to stop being reconciled and its JWT
  could expire without refresh.
- Replace /readyz probe with StartedChecker instead of a ping.
- Make pods/binding webhook dry-run aware.
- Rolling update no longer flaps Slurm drain when replacement pod is
  unschedulable.
- SyncScheduledUpdate now passes full pod list to splitUpdatePods.
- Scale-in no longer flip-flops candidate pods between reconciles.
- GO-2026-6094 GO-2026-6095 GO-2026-6112 GO-2026-6253 GO-2026-6274 GO-2026-6275.
- NodeSet status no longer goes stale while terminating.
- Scale-down no longer uncordons a drain-backlog pod.
- Correct durationStore cleanup key on panic recovery.
- NodeSet current-revision replica status was never tracked.
- Webhook ClusterRoleBinding now binds to the webhook ClusterRole.
- Fixed cases where `inplaceReconfigure=false` did not properly restart the
  controller pod when additional config files changed.

## v1.2.1

### Added

- Annotation describing Slinky minimum supported Slurm version.

### Fixed

- Do not emit error when service monitor GVK is not registered.
- Fixed cases where status updates would cause continuous reconciles under
  certain conditions.
- Fixed NodeSet pod deletion ordering so equally cordoned pods are ordered by
  the remaining tiebreakers instead of arbitrarily.
- Fixed NodeSet rolling and scheduled updates that could delete healthy old pods
  instead of unhealthy ones, by partitioning pods on health rather than creation
  timestamp.
- Aggregate syncNodeSetPodStatus errors in syncStatus.
- Grant secrets/finalizers RBAC to token-controller.
- Adds sanitization when setting Slurm node drain reason from Node annotation.
- Fixed NodeSet PVC creation events reporting a misleading not found failure for
  successfully created claims.
- Fixed NodeSet rolling updates condemning old pods past maxUnavailable while
  replacement pods were still unavailable, which could drain a NodeSet to zero
  available workers on a slow or broken image pull.
- Fixed a panic in the NodeSet, RestApi, and LoginSet event handlers when
  listing referenced CRs failed.
- Fix security vulnerabilities.
- GO-2026-4970 GO-2026-5856.
- Fixed the metrics-secure flag being accepted but never applied; setting it now
  serves metrics via HTTPS with authentication and authorization. Also fixed
  metricsPort 0 not disabling the operator metrics endpoint.
- GO-2026-5942 GO-2026-5970.
- Fixed slurmrestd not being restricted to the slurmctld openapi plugin when the
  Controller has no accountingRef.
- GO-2026-5158.
- GO-2026-5841 GO-2026-6061.
- Align Helm AppVersion and Version with Slinky Version.

### Changed

- Update helm, kubernetes, and controller-runtime to be compatible with a newer
  slurm-client.

## v1.2.0

### Added

- Added optional PodDisruptionBudget for RestAPI.

## v1.2.0-rc1

### Added

- Adds securityContext and podSecurityContext to the Helm chart for the
  slurm-operator and slurm-operator-webhook deployments.
- Added documentation on IMEX configuration.
- Helm chart fields `operator.nodeSelector` and `webhook.nodeSelector` for
  `slurm-operator`, mirroring the existing `affinity` and `tolerations` fields.
- Added namespace scoped watching to webhook.
- Added new variable to set global NodeSet and LoginSet object defaults, which
  cab be overwritten in the nodesets and loginsets map.
- Added `image.digest` field.
- Enabled live Go profiling using pprof for Slurm-operator.
- Added NodeSet oversubscribeNode option to allow more than one NodeSet Pod to a
  Kubernetes Node (useful for testing).
- Adds ScheduledUpdate UpdateStrategy for NodeSets.
- Added basic support for Google GKE A3 Mega instance type in the Slurm chart.

### Fixed

- GO-2026-4864 GO-2026-4865 GO-2026-4866 GO-2026-4869 GO-2026-4870 GO-2026-4946
  GO-2026-4947.
- Adds slurm-operator prefix to slurmd container preStop hook.
- Honor service.nodePort on Accountings, Controllers, and RestAPI CRs.
- Adds a Watch on RestAPIs to the SlurmClient Controller.
- Delete SlurmClient when RestAPI not found.
- Implemented deterministic RestAPI selection for SlurmClient reconciliation.
- Exposes webhook failurePolicy and matchPolicy for both validating and mutating
  webhooks.
- Prevent modification of ServiceSpec.externalIP for accountings, controllers,
  loginsets, and restapis.
- Removed TaintKubeNodes feature from NodeSets.
- GO-2026-5037 GO-2026-5038 GO-2026-5039.
- Prevent Token from being able to reference a JWT key secret outside of its
  namespace.
- Fixed cases where a Patch request was issued with an empty patch, causing
  needless interactions.
- Fixed cases where a Status Patch request was issued with an empty patch,
  causing needless interactions.
- Update Slurm conditions on pods such that status patch thrashing does not
  occur.
- Reduce object patch skew by using in memory object to generate patch from.
- Improved chart traversal over nested nullable objects.
- Fixed cases where CRs could reference and use other CRs in other namespaces.
- Fixed cases where the NodeSet partition config string could be used inject
  arbitrary slurm.conf lines, circumventing the intention of the partition
  config field.
- Fixed exploit where pod hostname could be used to write arbitrary slurm.conf
  lines.
- Fixed logfile containers blocking quick terminating of the pod.
- Fixed cases where slurmctld would get blocked by fifo_open on an unlinked
  inode from logfile sidecar.
- Fixed case where the node reason would be overwritten on subsequent reconcile
  despite already being drained for a different reason.
- Updated default Helm SSSD configuration for newer SSSD releases.

### Changed

- Raised the default RSA bit length for the Login pod SSH host key to 4096 bits.
- Improved PDB handling for operator and webhook.
- Pruned default `slurm.conf` of all non-required options.

### Removed

- Removed default configured NodeSet and LoginSet.
- Removed the default partition "all".
- Omit non-required `gres.conf`.

### Miscellaneous

- Updated images to default to 26.05-ubuntu26.04.
