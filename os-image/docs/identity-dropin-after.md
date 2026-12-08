<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Why the identity drop-in has no `After=` reset

The `nvke-node-identity` drop-in adds `After=spire-agent.service` and nothing else.

The copy `provision.sh` used to install began with an empty `After=` and a comment
saying it replaced the unit's `After=multi-user.target`, to avoid an ordering cycle
with the target that enables the service. It never did that. On systemd 255 (Ubuntu
24.04) and 259 (26.04) an empty `After=` in a drop-in does not clear dependencies
that the unit already has, so `multi-user.target` stays in the unit's ordering with
or without the line. The packaged file leaves the line out, and a node's ordering is
the same as before.
