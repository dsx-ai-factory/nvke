// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/dsx-ai-factory/nvke/test/e2e/internal/controller"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
)

// nvkeControllerMetricsPort is the port name the metrics listener is published on. A name
// and not 9090, because the chart renders the number from .Values.metrics.port.
const nvkeControllerMetricsPort = "metrics"

const metricsPath = "/metrics"

// controllerMetricsForwarder reaches the NVKE controller's metrics listener.
// The listener is a second server on a second port, reachable only because the
// Service publishes `metrics` alongside `http`. The probe makes a missing port
// say so rather than read as a dead NVKE.
func controllerMetricsForwarder(ctx context.Context, restConfig *rest.Config) *kube.ServiceForwarder {
	GinkgoHelper()
	tctx, cancel := context.WithTimeout(ctx, authnTimeout)
	defer cancel()

	metrics, err := kube.SharedServiceForwarder(restConfig, controller.Namespace(), controller.Service(), nvkeControllerMetricsPort)
	Expect(err).NotTo(HaveOccurred(), "build a port-forward to the metrics listener")

	_, _, err = metrics.Get(tctx, metricsPath)
	Expect(err).NotTo(HaveOccurred(),
		"could not reach %s on the %q port of Service %s/%s; the chart publishes it from .Values.metrics.port and a Service without it makes the counters unassertable",
		metricsPath, nvkeControllerMetricsPort, controller.Namespace(), controller.Service())
	return metrics
}

// metricsExposition returns the metrics listener's exposition output. It
// returns an error rather than failing, so a poll retries a dropped
// port-forward.
func metricsExposition(ctx context.Context, metrics *kube.ServiceForwarder) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, authnTimeout)
	defer cancel()

	status, body, err := metrics.Get(tctx, metricsPath)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", metricsPath, err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("GET %s returned %d: %s", metricsPath, status, body)
	}
	return string(body), nil
}

// controllerMetric reads the metrics listener and sums the samples of metric
// carrying every one of labels.
func controllerMetric(ctx context.Context, metrics *kube.ServiceForwarder, metric string, labels ...string) (int, error) {
	exposition, err := metricsExposition(ctx, metrics)
	if err != nil {
		return 0, err
	}
	total, err := sumCounter(exposition, metric, labels...)
	if err != nil {
		return 0, fmt.Errorf("parsing %s%v from the exposition output: %w", metric, labels, err)
	}
	return total, nil
}

// sumCounter adds up every sample of metric, a counter or a gauge, whose labels
// carry every one of labels, each written `name="value"`. Substring, because
// client_golang sorts label pairs, so a wanted pair can sit between any others.
// No matching series is zero: a fresh pod has none.
func sumCounter(exposition, metric string, labels ...string) (int, error) {
	total := 0
	for _, line := range strings.Split(exposition, "\n") {
		openIdx := strings.Index(line, "{")
		closeIdx := strings.LastIndex(line, "}")
		if openIdx < 0 || closeIdx < openIdx || line[:openIdx] != metric {
			continue
		}
		matched := true
		for _, label := range labels {
			if !strings.Contains(line[openIdx+1:closeIdx], label) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		// `name{labels} value [timestamp]`, and counters are floats on the wire.
		fields := strings.Fields(line[closeIdx+1:])
		if len(fields) == 0 {
			return 0, fmt.Errorf("malformed exposition line %q", line)
		}
		value, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return 0, fmt.Errorf("parsing the value of %q: %w", line, err)
		}
		total += int(value)
	}
	return total, nil
}

// controllerLogs returns the NVKE controller container's log from every pod of
// its Deployment, read with options, one pod after another. With
// options.Previous, a pod whose container never restarted has no previous log
// and adds nothing.
func controllerLogs(ctx context.Context, clientset kubernetes.Interface, options corev1.PodLogOptions) ([]byte, error) {
	podLogs, err := controllerPodLogs(ctx, clientset, options)
	if err != nil {
		return nil, err
	}
	var logs []byte
	for _, podLog := range podLogs {
		logs = append(logs, podLog.logs...)
		logs = append(logs, '\n')
	}
	return logs, nil
}

// controllerPodLog is one NVKE controller container's log.
type controllerPodLog struct {
	source string
	logs   []byte
	// truncated is true when the log reached options.LimitBytes, so lines
	// after the limit were not read.
	truncated bool
}

// controllerPodLogs is controllerLogs with each pod's log kept apart.
func controllerPodLogs(ctx context.Context, clientset kubernetes.Interface, options corev1.PodLogOptions) ([]controllerPodLog, error) {
	namespace := controller.Namespace()
	deployment, err := clientset.AppsV1().Deployments(namespace).Get(ctx, controller.Deployment(), metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting the NVKE controller deployment: %w", err)
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("building the NVKE controller pod selector: %w", err)
	}
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, fmt.Errorf("listing NVKE controller pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return nil, errors.New("the NVKE controller deployment has no pods")
	}

	options.Container = controller.Deployment()
	var logs []controllerPodLog
	for i := range pods.Items {
		raw, err := clientset.CoreV1().Pods(namespace).GetLogs(pods.Items[i].Name, &options).DoRaw(ctx)
		if err != nil {
			if options.Previous {
				continue
			}
			return nil, fmt.Errorf("reading the log of NVKE controller pod %s/%s: %w", namespace, pods.Items[i].Name, err)
		}
		source := "controller pod " + pods.Items[i].Name
		if options.Previous {
			source += " (previous container)"
		}
		truncated := options.LimitBytes != nil && int64(len(raw)) >= *options.LimitBytes
		logs = append(logs, controllerPodLog{source: source, logs: raw, truncated: truncated})
	}
	return logs, nil
}

// A parser that matched one label of several would count another action's
// refusals, and the per-action deltas would pass for the wrong reason.
func TestSumCounterMatchesEveryLabel(t *testing.T) {
	const exposition = `# TYPE nvke_authz_decisions_total counter
nvke_authz_decisions_total{action="getCluster",outcome="allow"} 5
nvke_authz_decisions_total{action="getCluster",outcome="deny"} 2
nvke_authz_decisions_total{action="getClusterSpireServer",outcome="deny"} 7
nvke_authz_decisions_total{action="deleteCluster",outcome="deny"} 1
`
	tests := []struct {
		name   string
		labels []string
		want   int
	}{
		{name: "both labels", labels: []string{`outcome="deny"`, `action="getCluster"`}, want: 2},
		{name: "an action that prefixes another is not summed with it", labels: []string{`action="getCluster"`}, want: 7},
		{name: "one label sums every series carrying it", labels: []string{`outcome="deny"`}, want: 10},
		{name: "no match is zero", labels: []string{`action="listNodes"`}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sumCounter(exposition, authzDecisionsMetricName, tt.labels...)
			if err != nil {
				t.Fatalf("sumCounter: %v", err)
			}
			if got != tt.want {
				t.Fatalf("sumCounter(%v) = %d, want %d", tt.labels, got, tt.want)
			}
		})
	}
}
