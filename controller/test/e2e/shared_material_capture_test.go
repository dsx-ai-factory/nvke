// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/controller"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/kube"
)

const (
	// captureTimeout bounds one capture pod, image pull included.
	captureTimeout = 5 * time.Minute
	// workflowListLimit caps how many node workflow runs the history scan reads.
	workflowListLimit = 1000
	// controllerDBImage is the PostgreSQL image controller/deploy/charts/postgresql
	// pins, for its psql. E2E_PSQL_IMAGE overrides it.
	controllerDBImage = "docker.io/library/postgres:18.6@sha256:06cad38a5d9f5d24b4d83d86def30795d5e4b757fedbf5281172b576dedcd941"
	// postgresUID is the postgres user in controllerDBImage.
	postgresUID = 999
)

// Each capture script writes its output gzipped and base64-encoded to standard
// output, so output cut short fails to decode rather than passing as clean. It
// writes failures to the termination log, which the error reports in place of
// the output.
const (
	listNodeWorkflowsScript = `
temporal workflow list --address "$E2E_TEMPORAL_ADDRESS" --namespace "$E2E_TEMPORAL_NAMESPACE" \
  --query "$E2E_QUERY" --limit "$E2E_LIMIT" --output json >/tmp/workflows 2>/tmp/error || {
  head -c 2048 /tmp/error > /dev/termination-log
  exit 1
}
gzip -c /tmp/workflows | base64
`
	showNodeWorkflowsScript = `
printf '%s\n' "$E2E_WORKFLOWS" | while read -r id run; do
  temporal workflow show --address "$E2E_TEMPORAL_ADDRESS" --namespace "$E2E_TEMPORAL_NAMESPACE" \
    --workflow-id "$id" --run-id "$run" --output json 2>/tmp/error || {
    { printf 'showing workflow %s run %s: ' "$id" "$run"; head -c 2048 /tmp/error; } > /dev/termination-log
    exit 1
  }
done >/tmp/histories
gzip -c /tmp/histories | base64
`
	controllerDBRowsScript = `
psql "$DB_CONNECTION_STRING" -X -A -t -v ON_ERROR_STOP=1 -v cluster="$E2E_CLUSTER_ID" -v since="$E2E_SINCE" \
  >/tmp/rows 2>/tmp/error <<'SQL' || {
SELECT row_to_json(c) FROM clusters c WHERE c.id = :'cluster';
SELECT row_to_json(p) FROM node_pools p WHERE p.cluster_id = :'cluster';
SELECT row_to_json(n) FROM nodes n WHERE n.cluster_id = :'cluster';
SELECT row_to_json(o) FROM workflow_outbox o WHERE o.created_at >= :'since';
SQL
  head -c 2048 /tmp/error > /dev/termination-log
  exit 1
}
gzip -c /tmp/rows | base64
`
)

// nodeWorkflowHistories returns the Temporal histories, as JSON, of every run of
// a nodeWorkflowTypes workflow started since since. Rows run one at a time, so
// these are the test cluster's, a node it has since removed included.
func nodeWorkflowHistories(ctx context.Context, test *tenantTest, since time.Time) ([]byte, error) {
	types := make([]string, 0, len(nodeWorkflowTypes))
	for _, workflowType := range nodeWorkflowTypes {
		types = append(types, fmt.Sprintf("WorkflowType = '%s'", workflowType))
	}
	query := fmt.Sprintf("(%s) AND StartTime >= '%s'", strings.Join(types, " OR "), since.UTC().Format(time.RFC3339))

	listing, err := runTemporalCapture(ctx, test, "e2e-list-node-workflows-", listNodeWorkflowsScript,
		corev1.EnvVar{Name: "E2E_QUERY", Value: query},
		corev1.EnvVar{Name: "E2E_LIMIT", Value: fmt.Sprint(workflowListLimit)})
	if err != nil {
		return nil, fmt.Errorf("listing node workflows: %w", err)
	}
	runs, err := workflowRuns(listing)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("Temporal lists no node workflows for %s", query)
	}
	if len(runs) >= workflowListLimit {
		return nil, fmt.Errorf("Temporal lists %d node workflows, the most one scan reads", len(runs))
	}

	histories, err := runTemporalCapture(ctx, test, "e2e-show-node-workflows-", showNodeWorkflowsScript,
		corev1.EnvVar{Name: "E2E_WORKFLOWS", Value: strings.Join(runs, "\n")})
	if err != nil {
		return nil, fmt.Errorf("reading %d node workflow histories: %w", len(runs), err)
	}
	return histories, nil
}

// workflowRuns returns "workflowID runID" for every execution in listing, the
// output of temporal workflow list --output json: an array, or one object
// after another.
func workflowRuns(listing []byte) ([]string, error) {
	type execution struct {
		Execution struct {
			WorkflowID string `json:"workflowId"`
			RunID      string `json:"runId"`
		} `json:"execution"`
	}
	var executions []execution
	decoder := json.NewDecoder(bytes.NewReader(listing))
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decoding the workflow list: %w", err)
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' {
			var page []execution
			if err := json.Unmarshal(raw, &page); err != nil {
				return nil, fmt.Errorf("decoding the workflow list: %w", err)
			}
			executions = append(executions, page...)
			continue
		}
		var one execution
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, fmt.Errorf("decoding the workflow list: %w", err)
		}
		executions = append(executions, one)
	}

	runs := make([]string, 0, len(executions))
	for _, e := range executions {
		if e.Execution.WorkflowID == "" || e.Execution.RunID == "" {
			return nil, errors.New("the workflow list has an execution with no workflow ID or run ID")
		}
		runs = append(runs, e.Execution.WorkflowID+" "+e.Execution.RunID)
	}
	return runs, nil
}

// runTemporalCapture runs script in a copy of the Temporal admin-tools pod and
// returns what it captured.
func runTemporalCapture(ctx context.Context, test *tenantTest, generateName, script string, env ...corev1.EnvVar) ([]byte, error) {
	pod, operator, err := temporalAdminToolsPod(ctx, test.k8sClient, generateName)
	if err != nil {
		return nil, err
	}
	temporalNamespace := envOrDefault("TEMPORAL_K8S_NAMESPACE", "temporal")
	operator.Command = []string{"sh", "-euc"}
	operator.Args = []string{script}
	operator.Env = append(operator.Env, env...)
	operator.Env = append(operator.Env,
		corev1.EnvVar{Name: "E2E_TEMPORAL_ADDRESS", Value: envOrDefault("E2E_TEMPORAL_ADDRESS", "temporal-frontend."+temporalNamespace+".svc.cluster.local:7233")},
		corev1.EnvVar{Name: "E2E_TEMPORAL_NAMESPACE", Value: envOrDefault("E2E_TEMPORAL_NAMESPACE", "nvke-controller")})
	operator.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	return capturePodOutput(ctx, test.k8sClient, test.k8sClientset, pod, operator.Name)
}

// controllerDBRows returns the controller database's rows for the test cluster,
// its node pools and its nodes, and the workflow outbox rows written since
// since, one JSON object per line. It runs psql in the controller's namespace
// with the controller's own connection string.
func controllerDBRows(ctx context.Context, test *tenantTest, since time.Time) ([]byte, error) {
	namespace := controller.Namespace()
	deployment, err := test.k8sClientset.AppsV1().Deployments(namespace).Get(ctx, controller.Deployment(), metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting the controller deployment: %w", err)
	}
	var connection *corev1.EnvVar
	for _, container := range deployment.Spec.Template.Spec.Containers {
		for i := range container.Env {
			if container.Name == controller.Deployment() && container.Env[i].Name == "DB_CONNECTION_STRING" {
				connection = container.Env[i].DeepCopy()
			}
		}
	}
	if connection == nil {
		return nil, fmt.Errorf("the controller container in deployment %s/%s sets no DB_CONNECTION_STRING", namespace, controller.Deployment())
	}

	image := envOrDefault("E2E_PSQL_IMAGE", controllerDBImage)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "e2e-controller-db-rows-", Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy:    corev1.RestartPolicyNever,
			ImagePullSecrets: deployment.Spec.Template.Spec.ImagePullSecrets,
			Containers: []corev1.Container{{
				Name:    "psql",
				Image:   image,
				Command: []string{"sh", "-euc"},
				Args:    []string{controllerDBRowsScript},
				Env: []corev1.EnvVar{
					*connection,
					{Name: "E2E_CLUSTER_ID", Value: test.cluster.ID.String()},
					{Name: "E2E_SINCE", Value: since.UTC().Format(time.RFC3339)},
				},
				TerminationMessagePolicy: corev1.TerminationMessageReadFile,
				SecurityContext: &corev1.SecurityContext{
					RunAsNonRoot:             ptr.To(true),
					RunAsUser:                ptr.To[int64](postgresUID),
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
			}},
		},
	}
	rows, err := capturePodOutput(ctx, test.k8sClient, test.k8sClientset, pod, "psql")
	if err != nil {
		return nil, fmt.Errorf("reading the controller database rows with %s: %w", image, err)
	}
	if len(bytes.TrimSpace(rows)) == 0 {
		return nil, fmt.Errorf("the controller database has no rows for cluster %s", test.cluster.ID)
	}
	return rows, nil
}

// capturePodOutput runs pod to completion and returns what container wrote to
// standard output, gzipped and base64-encoded. A failure reports the pod's
// status and termination message, never its output, which may hold a key.
func capturePodOutput(ctx context.Context, c client.Client, clientset kubernetes.Interface, pod *corev1.Pod, container string) ([]byte, error) {
	if err := c.Create(ctx, pod); err != nil {
		return nil, fmt.Errorf("creating pod in %s: %w", pod.Namespace, err)
	}
	defer func() {
		deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = c.Delete(deleteCtx, pod)
	}()

	finished, err := kube.WaitForPod(ctx, c, client.ObjectKeyFromObject(pod), captureTimeout)
	if err != nil {
		return nil, err
	}
	if finished.Status.Phase == corev1.PodFailed {
		return nil, fmt.Errorf("pod %s/%s failed: %s", pod.Namespace, pod.Name, strings.Join(kube.ContainerDetails(finished), "; "))
	}

	limit := int64(controllerLogLimit)
	encoded, err := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container:  container,
		LimitBytes: &limit,
	}).DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the output of pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	output, err := decodeCapture(encoded)
	if err != nil {
		return nil, fmt.Errorf("decoding the output of pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return output, nil
}

// decodeCapture reverses a capture script's gzip and base64. Output that was
// cut short fails here.
func decodeCapture(encoded []byte) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(encoded)), ""))
	if err != nil {
		return nil, fmt.Errorf("decoding base64: %w", err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("opening gzip: %w", err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("reading gzip: %w", err)
	}
	return output, nil
}
