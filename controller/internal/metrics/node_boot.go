// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//nolint:gochecknoglobals // Prometheus metrics are conventionally package-level globals
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

var nodeBootGiveups = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "nvke_controller_node_boot_giveups_total",
		Help: "Total number of worker nodes recycled after their host was not ready to join within the boot timeout",
	},
	[]string{siteIDLabel, clusterIDLabel, nodePoolIDLabel, clusterNameLabel, nodePoolNameLabel},
)

func init() {
	prometheus.MustRegister(nodeBootGiveups)
}

func RecordNodeBootGiveup(siteID, clusterID, nodePoolID, clusterName, nodePoolName string) {
	nodeBootGiveups.WithLabelValues(
		siteID,
		clusterID,
		nodePoolID,
		metricLabelOrUnknown(clusterName),
		metricLabelOrUnknown(nodePoolName),
	).Inc()
}
