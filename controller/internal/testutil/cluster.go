// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func KubeVIPControlPlaneConfig(vip string) db.ControlPlaneConfig {
	return db.ControlPlaneConfig{ControlPlaneConfigSpec: WithKubeVIP(db.ControlPlaneConfigSpec{}, vip)}
}

func WithKubeVIP(spec db.ControlPlaneConfigSpec, vip string) db.ControlPlaneConfigSpec {
	if vip != "" {
		spec.LoadBalancer = &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: vip}}
	}
	return spec
}
