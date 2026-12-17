// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/test/e2e/internal/site"
)

const (
	// kapsBenchTimeout bounds one recipe, and the token it is given outlasts it.
	kapsBenchTimeout = 30 * time.Minute
	// kapsBenchTokenLifetime is how long a recipe's token is asked to last.
	kapsBenchTokenLifetime = kapsBenchTimeout + 5*time.Minute
	// kapsBenchStopGrace is kaps-bench's time after SIGTERM to remove an unfinished install.
	kapsBenchStopGrace = 5 * time.Minute
	// kapsBenchResults is written next to qualify-e2e.log, so qualify local collects it with the run.
	kapsBenchResults = "kaps-bench-results.tar.gz"
	// prometheusNamespace is where the suite installs Prometheus and where kaps-bench looks for it.
	prometheusNamespace = "monitoring"
	// prometheusInstallTimeout is how long helm waits for kube-prometheus-stack to become ready.
	prometheusInstallTimeout = 10 * time.Minute
	// prometheusReadyTimeout is how long kubectl waits for Prometheus to be Available.
	prometheusReadyTimeout = 5 * time.Minute
	// prometheusSpecTimeout bounds the Prometheus spec, leaving helm and kubectl time to report timeouts.
	prometheusSpecTimeout = prometheusInstallTimeout + prometheusReadyTimeout + 2*time.Minute
	// prometheusPodSelector matches the pods the Prometheus Operator runs for each Prometheus.
	prometheusPodSelector = "app.kubernetes.io/name=prometheus,app.kubernetes.io/managed-by=prometheus-operator"
	// kapsBenchComponent and kapsBenchComponentRepo name the code a published run measured, with its commit.
	kapsBenchComponent     = "nvke"
	kapsBenchComponentRepo = "https://github.com/dsx-ai-factory/nvke"
)

// controllerCommitPattern is the commit kaps-bench accepts in a run's subject.
var controllerCommitPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// kubePrometheusStackValues is embedded so the compiled suite needs no checkout beside it.
//
//go:embed testdata/kube-prometheus-stack-values.yaml
var kubePrometheusStackValues []byte

// kapsBenchSetup is the one setup a tenant's recipes share.
type kapsBenchSetup struct {
	attempted bool
	// work holds the cluster context and kaps-bench's output dir, shared by every recipe.
	work string
	err  error
}

// validateTenantKapsBench installs Prometheus on a tenant that has none and waits for it, then runs each recipe.
func validateTenantKapsBench(test *tenantTest, failed func() bool) {
	labels := Label("kaps-bench")
	It("installs Prometheus on the tenant unless it has one and waits for it to be Available", func(ctx context.Context) {
		skipAfterFailure(failed)
		// Ginkgo's spec context carries no deadline, so this one lets a capped token be reported.
		tokenCtx, cancel := context.WithTimeout(ctx, prometheusSpecTimeout)
		defer cancel()
		tools := newTenantToolRun(tokenCtx, test, prometheusSpecTimeout+5*time.Minute, "Prometheus install admin token")
		By("Installing kube-prometheus-stack into namespace monitoring unless the tenant has a Prometheus, then waiting for it to be Available")
		Expect(installPrometheus(ctx, tools)).To(Succeed(), "the tenant should have a Prometheus for kaps-bench")
	}, labels, NodeTimeout(prometheusSpecTimeout))
	var setup kapsBenchSetup
	for i, recipe := range kapsBenchRecipes {
		It("runs kaps-bench recipe "+recipe, func(ctx context.Context) {
			if i == len(kapsBenchRecipes)-1 {
				// Only the last recipe removes the work dir every recipe shares, so it goes at most once.
				DeferCleanup(func() { _ = os.RemoveAll(setup.work) })
			}
			if reason := setup.skipReason(failed()); reason != "" {
				Skip(reason)
			}
			work, err := setup.ensure(func() (string, error) {
				var dir string
				err := InterceptGomegaFailure(func() { dir = setUpKapsBench(ctx, test) })
				return dir, err
			})
			Expect(err).NotTo(HaveOccurred(), "kaps-bench should be set up for the tenant")
			// Rewrites the archive after every recipe, so an interrupted run keeps what finished.
			DeferCleanup(func() {
				Expect(keepKapsBenchResults(work, kapsBenchResults, CurrentSpecReport().Failed(), test.mgmt.Secrets...)).To(Succeed(),
					"kaps-bench's results should be archived")
			})
			tools := newKapsBenchToolRun(ctx, test)
			runCtx, cancel := context.WithDeadline(ctx, CurrentSpecReport().StartTime.Add(kapsBenchRunTimeout()))
			defer cancel()
			var publishArgs []string
			if len(tools.env) > 0 {
				// Read only when publishing: a run against the kube context may name no controller version.
				publishArgs = kapsBenchPublishArgs(expectSucceed(requireVersion(versionController)), controllerCommit, os.Getenv)
			}
			readyWorkers := test.readyWorkers
			if minWorkerReadyPercent < 100 {
				if live, err := countReadyWorkersInCluster(ctx, test); err != nil {
					GinkgoLogr.Info("could not refresh Ready worker count before kaps-bench recipe; using recorded count", "recipe", recipe, "err", err)
				} else {
					Expect(live).To(BeNumerically(">", 0), "no Ready worker nodes available for kaps-bench recipe %s", recipe)
					readyWorkers = live
					test.readyWorkers = live
				}
			}
			workers, workersErr := effectiveKapsBenchWorkers(tenantWorkers, readyWorkers, earlyReplaceAfter > 0)
			Expect(workersErr).NotTo(HaveOccurred(), "kaps-bench recipe %s should run on no more workers than the tenant requested", recipe)
			args := kapsBenchRunArgs(recipe, kapsBenchRecipesRoot, kapsBenchDir, tools.kubeconfig, filepath.Join(work, "cluster-context.yaml"), filepath.Join(work, "output"), workers, publishArgs)
			binary := filepath.Join(kapsBenchDir, "kaps-bench")
			Expect(tools.try(runCtx, kapsBenchDir, binary, args...)).To(Succeed(), "kaps-bench recipe %s should pass", recipe)
		}, labels, NodeTimeout(kapsBenchTimeout))
	}
}

// countReadyWorkersInCluster counts tenant Kubernetes worker nodes that are currently Ready.
func countReadyWorkersInCluster(ctx context.Context, test *tenantTest) (int, error) {
	admin, err := test.tenantClients.GetAdminClient(ctx, test.cluster.Name)
	if err != nil {
		return 0, err
	}
	var nodes corev1.NodeList
	if listErr := admin.List(ctx, &nodes); listErr != nil {
		return 0, listErr
	}
	pools, err := test.nvke.ListNodePools(ctx, test.cluster.ID)
	if err != nil {
		return 0, err
	}
	workerPoolIDs := make(map[string]bool, len(pools))
	for _, p := range pools {
		if p.Name != monitoringPoolName {
			workerPoolIDs[p.ID.String()] = true
		}
	}
	clusterNodes, err := test.nvke.ListClusterNodes(ctx, test.cluster.ID)
	if err != nil {
		return 0, err
	}
	workerNames := make(map[string]bool, len(clusterNodes))
	for _, n := range clusterNodes {
		if workerPoolIDs[n.NodePoolID.String()] {
			workerNames[n.Name] = true
		}
	}
	ready := 0
	for _, n := range nodes.Items {
		if workerNames[n.Name] && nodeReady(n) {
			ready++
		}
	}
	return ready, nil
}

// installPrometheus installs kube-prometheus-stack unless the tenant has its CRD, then waits for it.
func installPrometheus(ctx context.Context, r *tenantToolRun) error {
	crd, err := r.output(ctx, "kubectl", "get", "crd", "prometheuses.monitoring.coreos.com", "--ignore-not-found", "-o", "name")
	if err != nil {
		return err
	}
	if crd != "" {
		GinkgoLogr.Info("the tenant already has a Prometheus, so none is installed", "crd", crd)
	} else {
		values := filepath.Join(r.dir, "kube-prometheus-stack-values.yaml")
		if err := os.WriteFile(values, kubePrometheusStackValues, 0o600); err != nil {
			return fmt.Errorf("writing the kube-prometheus-stack values: %w", err)
		}
		if err := r.try(ctx, r.dir, "helm", prometheusInstallArgs(values)...); err != nil {
			return err
		}
	}
	return waitForPrometheus(ctx, r)
}

// waitForPrometheus returns once each Prometheus in the namespace is Available, all its pods Ready.
func waitForPrometheus(ctx context.Context, r *tenantToolRun) error {
	found, err := r.output(ctx, "kubectl", "get", "prometheuses.monitoring.coreos.com", "--namespace", prometheusNamespace, "-o", "name")
	if err != nil {
		return err
	}
	if found == "" {
		return fmt.Errorf("no Prometheus in namespace %s, where kaps-bench looks for one", prometheusNamespace)
	}
	if err := r.try(ctx, r.dir, "kubectl", prometheusWaitArgs()...); err != nil {
		return fmt.Errorf("%w\nPrometheus pods in namespace %s:\n%s", err, prometheusNamespace, prometheusPodStatus(ctx, r))
	}
	return nil
}

// prometheusWaitArgs returns kubectl's arguments to wait for each Prometheus to be Available.
func prometheusWaitArgs() []string {
	return []string{
		"wait", "prometheuses.monitoring.coreos.com", "--all", "--namespace", prometheusNamespace,
		"--for=condition=Available", "--timeout", prometheusReadyTimeout.String(),
	}
}

// prometheusPodStatus returns each Prometheus pod's phase and what keeps it from being Ready.
func prometheusPodStatus(ctx context.Context, r *tenantToolRun) string {
	out, err := r.output(ctx, "kubectl", "get", "pods", "--namespace", prometheusNamespace, "--selector", prometheusPodSelector, "-o", "json")
	if err != nil {
		return err.Error()
	}
	var pods corev1.PodList
	if err := json.Unmarshal([]byte(out), &pods); err != nil {
		return fmt.Sprintf("decoding the Prometheus pods: %v", err)
	}
	if len(pods.Items) == 0 {
		return "none"
	}
	lines := make([]string, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		lines = append(lines, fmt.Sprintf("%s phase %s, ready %t%s", pod.Name, pod.Status.Phase, podReady(pod), podDetails(pod)))
	}
	return strings.Join(lines, "\n")
}

// prometheusInstallArgs returns helm's arguments for the release, chart and values kaps-bench expects.
func prometheusInstallArgs(values string) []string {
	return []string{
		"install", "prometheus", "kube-prometheus-stack",
		"--repo", "https://prometheus-community.github.io/helm-charts", "--version", "76.5.0",
		"--namespace", prometheusNamespace, "--create-namespace",
		"--values", values,
		"--wait", "--timeout", prometheusInstallTimeout.String(),
	}
}

// ensure runs step on the first call only and returns its work dir and error on every call.
func (p *kapsBenchSetup) ensure(step func() (string, error)) (string, error) {
	if !p.attempted {
		p.attempted = true
		// Stays set if step panics, so no recipe reads a half-written work dir.
		p.err = errors.New("the kaps-bench setup did not finish")
		p.work, p.err = step()
	}
	return p.work, p.err
}

// skipReason returns why a recipe skips, or nothing when it runs.
func (p *kapsBenchSetup) skipReason(earlierFailure bool) string {
	switch {
	case !p.attempted && earlierFailure:
		return "an earlier check on this tenant failed"
	case p.attempted && p.err != nil:
		return "kaps-bench was not set up for the tenant: " + p.err.Error()
	}
	return ""
}

// setUpKapsBench returns a new work dir holding the cluster context kaps-bench records each run under.
func setUpKapsBench(ctx context.Context, test *tenantTest) string {
	Expect(requireKapsBenchTools(kapsBenchRecipes, kapsBenchDir, kapsBenchRecipesRoot)).To(Succeed())

	By("Writing the cluster context kaps-bench records each run under")
	admin := expectSucceed(test.tenantClients.GetAdminClient(ctx, test.cluster.Name))
	var kubeSystem corev1.Namespace
	Expect(admin.Get(ctx, client.ObjectKey{Name: kubeSystemNamespace}, &kubeSystem)).To(Succeed())
	document := expectSucceed(kapsBenchClusterContext(test.cluster.Name, string(kubeSystem.UID)))
	dir := expectSucceed(os.MkdirTemp("", "kaps-bench-"))
	Expect(os.WriteFile(filepath.Join(dir, "cluster-context.yaml"), document, 0o600)).To(Succeed())
	return dir
}

// parseKapsBenchRecipes returns the comma separated recipes, refusing an empty one.
func parseKapsBenchRecipes(value string) ([]string, error) {
	recipes := strings.Split(value, ",")
	if slices.Contains(recipes, "") {
		return nil, fmt.Errorf("-e2e.kaps-bench-recipes %q has an empty recipe", value)
	}
	return recipes, nil
}

// parseControllerCommit returns value, refusing one kaps-bench would refuse only once a run is published.
func parseControllerCommit(value string) (string, error) {
	if value != "" && !controllerCommitPattern.MatchString(value) {
		return "", fmt.Errorf("-e2e.controller-commit %q is not a commit: kaps-bench takes 7 to 64 lowercase hex characters", value)
	}
	return value, nil
}

// requireKapsBenchTools returns an error naming each tool, folder or setting the recipes cannot run with.
func requireKapsBenchTools(recipes []string, dir, recipesRoot string) error {
	if len(recipes) == 0 {
		return nil
	}
	var errs []error
	if dir == "" {
		errs = append(errs, errors.New("-e2e.kaps-bench-dir names no kaps-bench folder, so set E2E_KAPS_BENCH_DIR"))
	} else if !filepath.IsAbs(dir) {
		// A run resolves a relative kaps-bench against this folder, not the process directory Stat uses.
		errs = append(errs, fmt.Errorf("-e2e.kaps-bench-dir %s is not an absolute path", dir))
	} else if info, err := os.Stat(dir); err != nil {
		errs = append(errs, fmt.Errorf("-e2e.kaps-bench-dir: %w", err))
	} else if !info.IsDir() {
		errs = append(errs, fmt.Errorf("-e2e.kaps-bench-dir %s is not a folder", dir))
	} else {
		if _, err := exec.LookPath(filepath.Join(dir, "kaps-bench")); err != nil {
			errs = append(errs, fmt.Errorf("kaps-bench folder %s has no kaps-bench to run: %w", dir, err))
		}
		if _, err := os.Stat(filepath.Join(dir, "cache")); err != nil {
			errs = append(errs, fmt.Errorf("kaps-bench folder %s has no package cache: %w", dir, err))
		}
	}
	if recipesRoot == "" {
		errs = append(errs, errors.New("-e2e.kaps-bench-recipes-root names no recipe package, so set E2E_KAPS_BENCH_RECIPES_ROOT"))
	}
	for _, tool := range []string{"helm", "kubectl"} {
		if _, err := exec.LookPath(tool); err != nil {
			errs = append(errs, fmt.Errorf("%s is not on PATH; the suite installs Prometheus with it: %w", tool, err))
		}
	}
	short := func(line string) bool { return len(line) < site.MinRedactable }
	if os.Getenv("KB_OPENSEARCH_URL") != "" && slices.ContainsFunc(passwordLines(os.Getenv("KB_OPENSEARCH_PASS")), short) {
		errs = append(errs, fmt.Errorf("KB_OPENSEARCH_PASS has a line shorter than %d bytes, which the archive redaction cannot hide", site.MinRedactable))
	}
	return errors.Join(errs...)
}

// kapsBenchRunArgs returns the run arguments for recipe, read from dir's package cache.
func kapsBenchRunArgs(recipe, recipesRoot, dir, kubeconfig, clusterContext, outputDir string, nodeCount int, publishArgs []string) []string {
	return append([]string{
		"run", recipe,
		"--recipes-root", recipesRoot,
		"--cache-dir", filepath.Join(dir, "cache"),
		"--kubeconfig", kubeconfig,
		"--cluster-context", clusterContext,
		"--output-dir", outputDir,
		"--env", fmt.Sprintf("NODE_COUNT=%d", nodeCount),
		"--prometheus-namespace", prometheusNamespace,
		// A KPI miss stays in the run's verdict, so only a run that breaks fails the spec.
		"--non-blocking",
	}, publishArgs...)
}

// kapsBenchPublishArgs returns a published run's tag and subject flags, ci_job_url only in GitHub Actions.
// The component is named only with its commit: kaps-bench takes a repo and a commit together, and the
// commit is what gives kaps-insight a code range to read.
func kapsBenchPublishArgs(release, commit string, getenv func(string) string) []string {
	var args []string
	server, repo, runID := getenv("GITHUB_SERVER_URL"), getenv("GITHUB_REPOSITORY"), getenv("GITHUB_RUN_ID")
	if server != "" && repo != "" && runID != "" {
		runURL := server + "/" + repo + "/actions/runs/" + runID
		if attempt := getenv("GITHUB_RUN_ATTEMPT"); attempt != "" {
			runURL += "/attempts/" + attempt
		}
		args = append(args, "--tag", "ci_job_url="+runURL)
	}
	args = append(args, "--subject", "kind=release", "--subject", "release.version="+release, "--subject", "release.source=nvke")
	if commit == "" {
		return args
	}
	return append(args,
		"--subject", "component.name="+kapsBenchComponent,
		"--subject", "component.repo="+kapsBenchComponentRepo,
		"--subject", "component.commit="+commit)
}

// kapsBenchClusterContext returns the cluster context kaps-bench records a tenant's runs under.
func kapsBenchClusterContext(name, uid string) ([]byte, error) {
	return yaml.Marshal(map[string]map[string]string{"cluster": {"name": name, "uuid": uid}})
}

// newKapsBenchToolRun returns a temp dir holding a relayed admin kubeconfig whose token outlasts a recipe.
func newKapsBenchToolRun(ctx context.Context, test *tenantTest) *tenantToolRun {
	// Ginkgo's spec context carries no deadline, so this one lets a capped token be reported.
	ctx, cancel := context.WithTimeout(ctx, kapsBenchTimeout)
	defer cancel()
	run := newTenantToolRun(ctx, test, kapsBenchTokenLifetime, "kaps-bench admin token")
	run.stopGrace = kapsBenchStopGrace
	run.env = kapsBenchOpenSearchEnv(os.Getenv)
	return run
}

// kapsBenchOpenSearchEnv returns the KB_OPENSEARCH_* settings that are set, nil with no endpoint.
func kapsBenchOpenSearchEnv(getenv func(string) string) []string {
	if getenv("KB_OPENSEARCH_URL") == "" {
		return nil
	}
	var env []string
	for _, name := range []string{"KB_OPENSEARCH_URL", "KB_OPENSEARCH_USER", "KB_OPENSEARCH_PASS"} {
		if value := getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// kapsBenchRunTimeout returns how long a recipe runs kaps-bench so its stop ends by the limit.
func kapsBenchRunTimeout() time.Duration {
	stopping := tenantToolRun{stopGrace: kapsBenchStopGrace}
	// aicrKillGrace also bounds the process listing that comes before SIGTERM.
	return kapsBenchTimeout - aicrKillGrace - stopping.waitDelay()
}

// keepKapsBenchResults archives work's output dir into dest, returning the error only when the spec passed.
func keepKapsBenchResults(work, dest string, specFailed bool, secrets ...string) error {
	if work == "" {
		return nil
	}
	err := archiveKapsBenchResults(filepath.Join(work, "output"), dest, secrets...)
	switch {
	case err == nil:
		GinkgoLogr.Info("archived kaps-bench's results", "path", dest)
	case specFailed:
		GinkgoLogr.Error(err, "could not archive kaps-bench's results after the recipe failed")
		return nil
	}
	return err
}

// archiveKapsBenchResults replaces dest with a tar.gz of dir less secrets, keeping dest on failure.
func archiveKapsBenchResults(dir, dest string, secrets ...string) error {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := errors.Join(tw.AddFS(os.DirFS(dir)), tw.Close(), gz.Close()); err != nil {
		return fmt.Errorf("archiving %s into %s: %w", dir, dest, err)
	}
	redacted, err := site.RedactArchive(archive.Bytes(), secrets...)
	if err != nil {
		return fmt.Errorf("redacting the archive of %s: %w", dir, err)
	}
	f, err := os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+"-*")
	if err != nil {
		return fmt.Errorf("creating an archive beside %s: %w", dest, err)
	}
	_, err = f.Write(redacted)
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), dest)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("archiving %s into %s: %w", dir, dest, err), os.Remove(f.Name()))
	}
	return nil
}
