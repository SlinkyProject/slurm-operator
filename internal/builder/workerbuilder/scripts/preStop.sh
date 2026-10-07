#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -eu

REASON="slurm-operator: Pod is terminating"
TIMEOUT=5s

nodename="${SLURM_NODE_NAME:-$(hostname)}"

node_info="$(timeout "${TIMEOUT}" scontrol show node "${nodename}" 2>/dev/null)" || true
reason="$(printf '%s\n' "${node_info}" | sed -n 's/^.*Reason=//p' | sed -E 's/ \[[^]]*@[^]]*\]$//')"
[ -n "$reason" ] || reason="${REASON}"

exec scontrol update nodename="${nodename}" state=down reason="${reason}"
