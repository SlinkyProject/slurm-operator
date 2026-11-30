#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -eu

REASON="slurm-operator: Pod is terminating"
nodename="$(hostname)"

scontrol update nodename="${nodename}" state=down reason="${REASON}"
