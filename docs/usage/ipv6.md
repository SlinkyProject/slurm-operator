# IPv6 and Dual-Stack Networking

## Table of Contents

<!-- mdformat-toc start --slug=github --no-anchors --maxlevel=6 --minlevel=1 -->

- [IPv6 and Dual-Stack Networking](#ipv6-and-dual-stack-networking)
  - [Table of Contents](#table-of-contents)
  - [Overview](#overview)
  - [Pre-requisites](#pre-requisites)
  - [Enabling IPv6](#enabling-ipv6)
    - [Dual-Stack](#dual-stack)
    - [IPv6-Only](#ipv6-only)
    - [Accounting (slurmdbd)](#accounting-slurmdbd)
    - [Applying the Change](#applying-the-change)
  - [Kubernetes Services](#kubernetes-services)
  - [Reaching the RestAPI Over IPv6](#reaching-the-restapi-over-ipv6)
  - [Compatibility](#compatibility)

<!-- mdformat-toc end -->

## Overview

By default, Slurm only uses IPv4. IPv6 can be enabled using the
[CommunicationParameters] options `EnableIPv6` and `DisableIPv4` in
`slurm.conf`. These options apply to all Slurm daemons except [slurmdbd].
slurmdbd reads its own `slurmdbd.conf` and is configured separately.

The operator starts slurmrestd listening on `[::]:6820`, which accepts both IPv4
and IPv6 connections once Slurm is told to use IPv6.

Slurm keeps using IPv4 until one of these options is set.

## Pre-requisites

This guide assumes that the user has access to a Kubernetes cluster running
slurm-operator, with IPv6 or dual-stack networking configured. See the
[quickstart guide] for details on setting up slurm-operator.

Pods must have an IPv6 address. Setting `EnableIPv6` where IPv6 is disabled, or
where the pod has no IPv6 address, prevents slurmrestd from starting.

## Enabling IPv6

Set the options in `slurm.conf` using the Slurm chart's `controller.extraConf`
(or `extraConfMap`). This applies to all Slurm daemons except slurmdbd. When
accounting is enabled, set them in `slurmdbd.conf` as well, as described in
[Accounting (slurmdbd)](#accounting-slurmdbd).

The operator already sets `CommunicationParameters=block_null_hash` in
`slurm.conf`, and Slurm only uses the last `CommunicationParameters` line, so
keep `block_null_hash` in the value.

### Dual-Stack

```yaml
controller:
  extraConf: |
    CommunicationParameters=block_null_hash,EnableIPv6
```

Slurm daemons then use IPv6 as well as IPv4. When both are available, address
family preference is determined by `/etc/gai.conf`.

### IPv6-Only

```yaml
controller:
  extraConf: |
    CommunicationParameters=block_null_hash,DisableIPv4,EnableIPv6
```

`DisableIPv4` must be paired with `EnableIPv6`. Slurm refuses to start with both
address families disabled. For more information, refer to
[CommunicationParameters].

On a dual-stack Kubernetes cluster that lists IPv4 first, IPv6-only Slurm also
needs dual-stack controller and accounting Services. See
[Kubernetes Services](#kubernetes-services).

### Accounting (slurmdbd)

The [CommunicationParameters][communicationparametersdbd] options for slurmdbd
are set separately in `slurmdbd.conf`. Set them with the Slurm chart's
`accounting.extraConf`. For example, for IPv6-only:

```yaml
accounting:
  enabled: true
  extraConf: |
    CommunicationParameters=DisableIPv4,EnableIPv6
```

For dual-stack, use `CommunicationParameters=EnableIPv6` alone. The IPv6 options
should match those set in `slurm.conf`.

### Applying the Change

slurmrestd reads `slurm.conf` only at startup, and the operator does not restart
it when the configuration changes. After changing `CommunicationParameters`,
delete the RestAPI pod so that it is recreated:

```bash
kubectl -n slurm delete pod -l app.kubernetes.io/component=restapi
```

## Kubernetes Services

Slurm daemons reach each other through Kubernetes [Services]. A Service is
single-stack by default and only has addresses in the cluster's first IP family.
On a dual-stack cluster that lists IPv4 first, IPv6-only Slurm cannot use those
addresses, so the Services it depends on must be dual-stack.

Slurm does not depend on the NodeSet's headless Service to reach slurmd:
slurmctld uses the address slurmd registers with.

The controller and accounting Services are used for the `SlurmctldHost` address
and `AccountingStorageHost`. For IPv6-only Slurm on a dual-stack cluster that
lists IPv4 first, set their `ipFamilyPolicy`:

```yaml
controller:
  service:
    spec:
      ipFamilyPolicy: PreferDualStack
accounting:
  service:
    spec:
      ipFamilyPolicy: PreferDualStack
```

Without this, slurmctld cannot reach slurmdbd, and Slurm daemons and commands
cannot reach slurmctld.

This is not needed for dual-stack Slurm (`EnableIPv6` alone), which can still
use IPv4 addresses, or on a cluster whose first or only IP family is IPv6.

The operator creates the controller Service but does not update it afterwards.
On an existing cluster, delete it after changing its `ipFamilyPolicy` so that
the operator recreates it:

```bash
kubectl -n slurm delete service slurm-controller
```

## Reaching the RestAPI Over IPv6

slurmrestd listens on IPv6 inside the pod once `EnableIPv6` is set, but the
`slurm-restapi` Service is single-stack unless configured otherwise. To reach it
over IPv6 through the Service, set its `ipFamilyPolicy`:

```yaml
restapi:
  service:
    spec:
      ipFamilyPolicy: PreferDualStack
```

Use `RequireDualStack` to fail if the cluster cannot provide both families.

## Compatibility

Behavior of slurmrestd's listen address by configuration, tested with Slurm
25.11 and 26.05:

| Host                             | `CommunicationParameters` | Result                                              |
| -------------------------------- | ------------------------- | --------------------------------------------------- |
| IPv4-only or IPv6 available      | none                      | IPv4 only                                           |
| Dual-stack                       | `EnableIPv6`              | IPv4 and IPv6                                       |
| Dual-stack                       | `DisableIPv4,EnableIPv6`  | IPv4 and IPv6                                       |
| Any                              | `DisableIPv4`             | slurmrestd fails to start, both families disabled   |
| IPv6 disabled or no IPv6 address | `EnableIPv6`              | slurmrestd fails to start, no usable IPv6 available |

With `DisableIPv4,EnableIPv6`, IPv4 clients can still connect through
IPv4-mapped addresses on the dual-stack socket.

<!-- Links -->

[communicationparameters]: https://slurm.schedmd.com/slurm.conf.html#OPT_CommunicationParameters
[communicationparametersdbd]: https://slurm.schedmd.com/slurmdbd.conf.html#OPT_CommunicationParameters
[quickstart guide]: ../installation.md
[services]: https://kubernetes.io/docs/concepts/services-networking/dual-stack/#services
[slurmdbd]: https://slurm.schedmd.com/slurmdbd.html
