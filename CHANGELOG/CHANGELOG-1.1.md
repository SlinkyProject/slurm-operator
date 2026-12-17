## v1.1.7

### Fixed

- GO-2026-6974 GO-2026-6974 GO-2026-6975.
- NodeSet's default preStop no longer additionally marks the terminating Slurm
  node as drain.
- Fixed cases where the operator and slurmd preStop did not preserve the
  existing node reason if present.
- GO-2026-7037 GO-2026-7038 GO-2026-7039 GO-2026-7049 GO-2026-7051 GO-2026-7051
  GO-2026-7052 GO-2026-7052.
- Allow slurmrestd to listen on IPv6 when EnableIPv6 is set.
- GO-2026-7138.

### Changed

- Building from source now requires Go 1.27.5 or later.

## v1.1.6

### Fixed

- Allow Slurm node status sync for unhealthy pods.
- GO-2026-5932.
- GO-2026-6769 GO-2026-6783 GO-2026-6785 GO-2026-6789 GO-2026-6795 GO-2026-6800
  GO-2026-6804 GO-2026-6889.
- Respect accounting pod template metadata.
- GO-2026-6859.

## v1.1.5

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

## v1.1.4

### Fixed

- GO-2026-6354 GO-2026-6355.
- Add CAP_SYS_RESOURCE to slurmd container.
- Rolling update no longer flaps Slurm drain when replacement pod is
  unschedulable.
- Scale-in no longer flip-flops candidate pods between reconciles.
- Scale-down no longer uncordons a drain-backlog pod.
- Fixed case where a NodeSet in StatefulSet mode would count an out of band pod
  termination against the total when deciding to scale, causing spurious pod
  recreations.
- GO-2026-6348 GO-2026-6441 GO-2026-6443.
- Add a 10 second idle connection timeout to all Slurm RESTAPI calls.
- Match Slurm host-list expansion when calculating node deadlines.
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

## v1.1.3

### Fixed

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
- GO-2026-6094 GO-2026-6095 GO-2026-6112 GO-2026-6253 GO-2026-6274 GO-2026-6275.
- Webhook ClusterRoleBinding now binds to the webhook ClusterRole.

## v1.1.2

### Added

- Annotation describing Slinky minimum supported Slurm version.

### Fixed

- Fixed logfile containers blocking quick terminating of the pod.
- Fixed cases where slurmctld would get blocked by fifo_open on an unlinked
  inode from logfile sidecar.
- Fixed case where the node reason would be overwritten on subsequent reconcile
  despite already being drained for a different reason.
- Do not emit error when service monitor GVK is not registered.
- Fixed cases where status updates would cause continuous reconciles under
  certain conditions.
- Fixed NodeSet pod deletion ordering so equally cordoned pods are ordered by
  the remaining tiebreakers instead of arbitrarily.
- Fixed NodeSet rolling and scheduled updates that could delete healthy old pods
  instead of unhealthy ones, by partitioning pods on health rather than creation
  timestamp.
- Aggregate syncNodeSetPodStatus errors in syncStatus.
- Fixed NodeSet PVC creation events reporting a misleading not found failure for
  successfully created claims.
- Grant secrets/finalizers RBAC to token-controller.
- Adds sanitization when setting Slurm node drain reason from Node annotation.
- Fixed NodeSet rolling updates condemning old pods past maxUnavailable while
  replacement pods were still unavailable, which could drain a NodeSet to zero
  available workers on a slow or broken image pull.
- Fixed a panic in the NodeSet, RestApi, and LoginSet event handlers when
  listing referenced CRs failed.
- Fix security vulnerabilities.
- GO-2026-4970 GO-2026-5856.
- GO-2026-5942 GO-2026-5970.
- Fixed slurmrestd not being restricted to the slurmctld openapi plugin when the
  Controller has no accountingRef.
- GO-2026-5158.
- Fixed the metrics-secure flag being accepted but never applied; setting it now
  serves metrics via HTTPS with authentication and authorization. Also fixed
  metricsPort 0 not disabling the operator metrics endpoint.
- GO-2026-5841 GO-2026-6061.
- Align Helm AppVersion and Version with Slinky Version.

## v1.1.1

### Added

- Use cosign to sign image artifacts.
- Generate an SBOM that is included in OCI artifacts.
- Add `--namespaces` flag to both the operator and exposed via the Helm Chart.
- Added namespace scoped watching to webhook.

### Fixed

- Fix LoginSet deletion by skipping reconciliation when DeletionTimestamp is
  set.
- Implemented early exit for accounting, controller, and restapi controllers.
- Fixed DaemonSet scale-down where condemned pods were simultaneously
  uncordoned, preventing deletion.
- Update spdystream to resolve CVE-2026-35469.
- Update helm to resolve CVE-2026-35206.
- Fixed Helm logic that caused dcgm.enabled=false to enable dcgm.
- Skip ServiceMonitor deletion when v1.ServiceMonitor is not installed.
- Adds slurm-operator prefix to slurmd container preStop hook.
- Fixed token-controller not passing --token-workers when initializing the
  controller.
- Fixed display of controller and restapi connection info in Helm charting.
- Fix corner case in IsPodFromNodeSet to guard against future callers using the
  function without additional checking.
- Honor service.nodePort on Accountings, Controllers, and RestAPI CRs.
- Adds a Watch on RestAPIs to the SlurmClient Controller.
- Delete SlurmClient when RestAPI not found.
- Implemented deterministic RestAPI selection for SlurmClient reconciliation.
- Exposes webhook failurePolicy and matchPolicy for both validating and mutating
  webhooks.
- GO-2026-5037 GO-2026-5038 GO-2026-5039.
- Prevent modification of ServiceSpec.externalIP for accountings, controllers,
  loginsets, and restapis.
- Fixed cases where a Patch request was issued with an empty patch, causing
  needless interactions.
- Fixed cases where a Status Patch request was issued with an empty patch,
  causing needless interactions.
- Update Slurm conditions on pods such that status patch thrashing does not
  occur.
- Reduce object patch skew by using in memory object to generate patch from.
- Prevent Token from being able to reference a JWT key secret outside of its
  namespace.
- Fixed cases where CRs could reference and use other CRs in other namespaces.
- Fixed cases where the NodeSet partition config string could be used inject
  arbitrary slurm.conf lines, circumventing the intention of the partition
  config field.
- Fixed exploit where pod hostname could be used to write arbitrary slurm.conf
  lines.
- Force disablement of TaintKubeNodes feature for NodeSets.

## v1.1.0

### Fixed

- Fixed case where Token with old jwtHs256Key would return incorrect value from
  CRD helper.
- Controller CRD only requires slurmKey when `external=false`, just like
  Accounting CRD.
- Correctly compute sssd.conf hash to trigger pod updates.
- Corrected the AnnotationAuthJwtKeyHash string to jwt-key-hash.
- Fixes duplicate SlurmNodeState pod conditions.
- Updated google.golang.org/grpc to v1.79.3 to address CVE-2026-33186.
- Fixed case where a NodeSet pod's status was redundantly patched twice.
- Fixed cases where NotFound errors were not handled, causing NodeSet
  reconciliation to prematurely error.
- Fixed shared objects properly applying multiple owners.
- Fixed error caused from a race of multiple NodeSets attempting to create the
  same shared resource.

### Changed

- Hostnames for daemonset scalingMode pods are no longer prefixed with the
  nodeset name or podSpec.Hostname.

### Removed

- Removed webhook validation for `Controller.Spec.ClusterName` with regards to
  valid database table characters.

## v1.1.0-rc1

### Added

- Added flag to expose webhook server address.
- Exposes the Slurm-operator webhook server port via the Helm chart.
- Added command-line flag to expose the namespace in which lease objects are
  created for leader election.
- Exposes control of leader election for slurm-operator and
  slurm-operator-webhook deployments via Helm charting.
- Added PodDisruptionBudget support for slurm-operator and
  slurm-operator-webhook pods.
- JobAcctGatherType will default to `jobacct_gather/linux` when accounting is
  enabled but cgroups is disabled.
- Adds warning to installation guide for Helm 4 bug.
- Added documentation for deploying JupyterLab.
- Implements toggle for NodeSet worker pod PDB creation.
- Adds end-to-end tests for slurm-operator.
- The operator will update Slurm nodes with their topology based on the
  Kubernetes node which the NodeSet pod is allocated to.
- The NodeSet pod's env will now contain POD_TOPOLOGY, which allows the slurmd
  container to start with a topology.
- Adds defaulting behavior for `gres.conf`.
- Added NodeSet `ordinalPadding`, which indicates how many digits to zero pad
  the ordinal with, for better Slurm hostlist compression when replicas are
  greater than 10 (e.g. `slinky-[000-999]`).
- Container images can be expressed as either a string or object.
- Added documentation on using Slurm-operator with SR-IOV
- Added option to enable/disable creation of SlurmKey and jwtHs256Key
- Added support for JWKS through auth/jwt
- Add `app.kubernetes.io/part-of=slurm-operator` to slurm-operator chart
  components.
- Added namespace.yaml as a known Slurm config file in the webhook.
- Add a new field ScalingMode, to control scaling NodeSet Pods like a DaemonSet
  (replica count will be ignored in this mode) or a Statefulset.
- The operator will now recreate NodeSet pods whom either failed to register on
  startup or were unregistered by admin.
- Added Nodeset `persistentVolumeClaimRetentionPolicy` defaults and validation.
- Added configurable deployment strategy to LoginSet.
- Added field JwtKeyRef to accounting, controller, and token CRDs.
- Added upgrade guide.

### Fixed

- Fixes Helm templates for Helm 4.0.
- The `slurmrestd.imagePullPolicy` field properly overrides the global
  `imagePullPolicy`.
- Custom metadata is properly applied to CR and pod template.
- Fixed installing charts with Helm 4, which has stricter syntax requirements
  than Helm 3.
- Fixed key mapping for RSA and ECDSA keys.
- Fixes slurm-operator RBAC configuration to permit leader-election.
- Differentiated operator and webhook LeaderElectionID to fix lease creation
  when using leader election.
- Fixed misconfiguration of `ProctrackType` when `CgroupPlugin=disabled`.
- Configure LoginSet /etc/slurm for SlurmUser access.
- Avoid `storageClassName=null` error, which occurs when using the Slurm chart
  default `values.yaml`, implicitly used by helm.
- prolog/epilog scripts being overwritten instead of merged when multiple
  ConfigMaps are referenced.
- Modified SlurmClient behavior to prevent job termination on Slurm job lookup
  failures.
- Upgrade containerd dependencies to at least v1.7.29 to avoid CVE-2024-25621
  and CVE-2025-64329.
- Upgrade k8s.io/kubernetes to at least v1.34.2 to avoid CVE-2025-13281.
- Upgrade golang.org/x/crypto to at least v0.45.0 to avoid CVE-2025-58181 and
  CVE-2025-47914.
- Update go toolchain to 1.25.5 to fix vulnerabilities.
- Incorrect MemSpecLimit calculation when useResourceLimits=true
- Fixed case where non-alpine images for initconf container would fail to
  execute script.
- Fixed reliance on adduser and addgroup for initconf script, hence any image
  with basic OS utils should work (e.g. Alpine, Ubuntu, Rocky Linux, Alma
  Linux).
- Fixed cases where NodeSets and their Pods were not up to date (replicas,
  status) due to Kubernetes API dropping requests.
- Fixed case where an expired JWT would never be refreshed.
- Fixed idempotency of slurmctld pod volume projection generation.
- Fixed unstable generation of NodeSet and Partition lines in slurm.conf,
  causing unwanted reconfigures.
- Fixed NodeSet and LoginSet templating logic to allow minimal objects to be
  given.
- Fixed case where NodeSet pod scale-in would stall because the controller was
  handling expectations based on stale Slurm client after draining the node.
- Fixed case where a NodeSet pod attempting to be deleted but not drained yet
  would not correctly have its reconcile requeued to try again after it was
  marked DRAIN in Slurm.
- Fixed case where deletion expectations were set incorrectly when above 250
  pods in a single deletion cycle.
- Fixed bug where Helm templates would fail to render multiple loginsets
- Fixed cases where chart values were omitted because they were falsy but a
  valid input.
- Properly default `NodeSet.UpdateStrategy.Type=RollingUpdate` with enum
  validation.
- Fixed case where a rolling update could dereference a nil pointer.
- Fixed template error when ref is nil.

### Changed

- Custom Resource (CR) metadata to its derived objects (e.g. pods, service).
- Moved LoginSet sssd.conf configuration to a top level object for cluster-wide
  configuration.
- Token requests are requeued with a duration based on their refresh time, which
  reduces unnecessary reconcile cycles.
- Changed the Token's default JWT expiration to 1 hour to improve security.
- Do not render unset NodeSet fields.
- Allow NodeSet `updateStrategy.type=""` to better allow minimal NodeSet objects
  to be applied.
- Converted Slurm and JWT key references to objects containing secretRefs.
- Renamed jwtHs256Key to jwtKey in Slurm Helm chart.
- Move the setting of slurmd pod resource limit environment variables into
  slurm-operator from Helm chart.
- Default slurm.key and jwt_hs256.key are no longer kept upon chart
  uninstallation by default.
- Change default of `NodeSet.RollingUpdate.MaxUnavailable` to `25%`.
- NodeSet `partition.enabled` now defaults to `false`.
- Switched Helm Charting to use generic JwtKey fields.
