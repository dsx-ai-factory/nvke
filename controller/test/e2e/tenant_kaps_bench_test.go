// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/site"
)

const (
	// kapsBenchTimeout bounds one run spec, and the token it is given outlasts it.
	kapsBenchTimeout = 30 * time.Minute
	// kapsBenchTokenLifetime is how long a run spec's token is asked to last.
	kapsBenchTokenLifetime = kapsBenchTimeout + 5*time.Minute
	// kapsBenchStopGrace is kaps-bench's time after SIGTERM to remove an unfinished install.
	kapsBenchStopGrace = 5 * time.Minute
	// kapsBenchResults is written next to qualify-e2e.log, so qualify local collects it with the run.
	kapsBenchResults = "kaps-bench-results.tar.gz"
	// prometheusInstallTimeout is how long helm waits for kube-prometheus-stack to become ready.
	prometheusInstallTimeout = 10 * time.Minute
	// prometheusSpecTimeout bounds the Prometheus spec, leaving helm time to report its own timeout.
	prometheusSpecTimeout = prometheusInstallTimeout + 5*time.Minute
)

// kubePrometheusStackValues is embedded so the compiled suite needs no checkout beside it.
//
//go:embed testdata/kube-prometheus-stack-values.yaml
var kubePrometheusStackValues []byte

// kapsBenchSetup is the one setup a tenant's run specs share.
type kapsBenchSetup struct {
	attempted bool
	// work holds the cluster context and kaps-bench's output dir, shared by every run spec.
	work string
	err  error
}

// validateTenantKapsBench installs Prometheus on a tenant that has none, then runs each run spec as its own spec.
func validateTenantKapsBench(test *tenantTest, failed func() bool) {
	labels := Label("kaps-bench")
	It("installs Prometheus on the tenant unless it has one", func(ctx context.Context) {
		skipAfterFailure(failed)
		// Ginkgo's spec context carries no deadline, so this one lets a capped token be reported.
		tokenCtx, cancel := context.WithTimeout(ctx, prometheusSpecTimeout)
		defer cancel()
		tools := newTenantToolRun(tokenCtx, test, prometheusSpecTimeout+5*time.Minute, "Prometheus install admin token")
		By("Installing kube-prometheus-stack into namespace monitoring unless the tenant has a Prometheus")
		Expect(installPrometheus(ctx, tools)).To(Succeed(), "the tenant should have a Prometheus for kaps-bench")
	}, labels, NodeTimeout(prometheusSpecTimeout))
	var setup kapsBenchSetup
	for i, spec := range kapsBenchRunSpecs {
		It("runs kaps-bench run spec "+spec, func(ctx context.Context) {
			if i == len(kapsBenchRunSpecs)-1 {
				// Only the last run spec removes the work dir every run spec shares, so it goes at most once.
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
			// Rewrites the archive after every run spec, so an interrupted run keeps what finished.
			DeferCleanup(func() {
				Expect(keepKapsBenchResults(work, kapsBenchResults, CurrentSpecReport().Failed(), test.mgmt.Secrets...)).To(Succeed(),
					"kaps-bench's results should be archived")
			})
			tools := newKapsBenchToolRun(ctx, test)
			runCtx, cancel := context.WithDeadline(ctx, CurrentSpecReport().StartTime.Add(kapsBenchRunTimeout()))
			defer cancel()
			var publishTags []string
			if len(tools.env) > 0 {
				// Read only when publishing: a run against the kube context may name no controller version.
				publishTags = kapsBenchTags(expectSucceed(requireVersion(versionController)), os.Getenv)
			}
			args := kapsBenchRunArgs(spec, tools.kubeconfig, filepath.Join(work, "cluster-context.yaml"), filepath.Join(work, "output"), tenantWorkers, publishTags)
			binary := filepath.Join(kapsBenchDir, "kaps-bench")
			Expect(tools.try(runCtx, kapsBenchDir, binary, args...)).To(Succeed(), "kaps-bench run spec %s should pass", spec)
		}, labels, NodeTimeout(kapsBenchTimeout))
	}
}

// installPrometheus installs kube-prometheus-stack with helm unless the tenant has the Prometheus CRD.
func installPrometheus(ctx context.Context, r *tenantToolRun) error {
	crd, err := r.output(ctx, "kubectl", "get", "crd", "prometheuses.monitoring.coreos.com", "--ignore-not-found", "-o", "name")
	if err != nil {
		return err
	}
	if crd != "" {
		GinkgoLogr.Info("the tenant already has a Prometheus, so none is installed", "crd", crd)
		return nil
	}
	values := filepath.Join(r.dir, "kube-prometheus-stack-values.yaml")
	if err := os.WriteFile(values, kubePrometheusStackValues, 0o600); err != nil {
		return fmt.Errorf("writing the kube-prometheus-stack values: %w", err)
	}
	return r.try(ctx, r.dir, "helm", prometheusInstallArgs(values)...)
}

// prometheusInstallArgs returns helm's arguments for the release, chart and values kaps-bench expects.
func prometheusInstallArgs(values string) []string {
	return []string{
		"install", "prometheus", "kube-prometheus-stack",
		"--repo", "https://prometheus-community.github.io/helm-charts", "--version", "76.5.0",
		"--namespace", "monitoring", "--create-namespace",
		"--values", values,
		"--wait", "--timeout", prometheusInstallTimeout.String(),
	}
}

// ensure runs step on the first call only and returns its work dir and error on every call.
func (p *kapsBenchSetup) ensure(step func() (string, error)) (string, error) {
	if !p.attempted {
		p.attempted = true
		// Stays set if step panics, so no run spec reads a half-written work dir.
		p.err = errors.New("the kaps-bench setup did not finish")
		p.work, p.err = step()
	}
	return p.work, p.err
}

// skipReason returns why a run spec skips, or nothing when it runs.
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
	Expect(requireKapsBenchTools(kapsBenchRunSpecs, kapsBenchDir)).To(Succeed())

	By("Writing the cluster context kaps-bench records each run under")
	admin := expectSucceed(test.tenantClients.GetAdminClient(ctx, test.cluster.Name))
	var kubeSystem corev1.Namespace
	Expect(admin.Get(ctx, client.ObjectKey{Name: kubeSystemNamespace}, &kubeSystem)).To(Succeed())
	document := expectSucceed(kapsBenchClusterContext(test.cluster.Name, string(kubeSystem.UID)))
	dir := expectSucceed(os.MkdirTemp("", "kaps-bench-"))
	Expect(os.WriteFile(filepath.Join(dir, "cluster-context.yaml"), document, 0o600)).To(Succeed())
	return dir
}

// parseKapsBenchRunSpecs returns the comma separated run specs, refusing an empty one.
func parseKapsBenchRunSpecs(value string) ([]string, error) {
	specs := strings.Split(value, ",")
	if slices.Contains(specs, "") {
		return nil, fmt.Errorf("-e2e.kaps-bench-run-specs %q has an empty run spec", value)
	}
	return specs, nil
}

// requireKapsBenchTools returns an error naming each tool, folder or setting the run specs cannot run with.
func requireKapsBenchTools(specs []string, dir string) error {
	if len(specs) == 0 {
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
		for _, spec := range specs {
			if _, err := os.Stat(filepath.Join(dir, "run-specs", spec)); err != nil {
				errs = append(errs, fmt.Errorf("kaps-bench has no run spec %s: %w", spec, err))
			}
		}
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

// kapsBenchRunArgs returns run arguments publishing to OpenSearch under publishTags, else locally.
func kapsBenchRunArgs(spec, kubeconfig, clusterContext, outputDir string, nodeCount int, publishTags []string) []string {
	args := []string{
		"run", spec,
		"--kubeconfig", kubeconfig,
		"--cluster-context", clusterContext,
		"--output-dir", outputDir,
		"--param", fmt.Sprintf("NODE_COUNT=%d", nodeCount),
	}
	if len(publishTags) == 0 {
		return append(args, "--local-publisher")
	}
	for _, tag := range publishTags {
		args = append(args, "--tags", tag)
	}
	return args
}

// kapsBenchTags returns a published run's tags, ci_job_url only inside a GitHub Actions run.
func kapsBenchTags(release string, getenv func(string) string) []string {
	var tags []string
	server, repo, runID := getenv("GITHUB_SERVER_URL"), getenv("GITHUB_REPOSITORY"), getenv("GITHUB_RUN_ID")
	if server != "" && repo != "" && runID != "" {
		runURL := server + "/" + repo + "/actions/runs/" + runID
		if attempt := getenv("GITHUB_RUN_ATTEMPT"); attempt != "" {
			runURL += "/attempts/" + attempt
		}
		tags = append(tags, "ci_job_url="+runURL)
	}
	return append(tags, "release_version="+release, "release_source=nvke")
}

// kapsBenchClusterContext returns the cluster context kaps-bench records a tenant's runs under.
func kapsBenchClusterContext(name, uid string) ([]byte, error) {
	return yaml.Marshal(map[string]map[string]string{"cluster": {"name": name, "uuid": uid}})
}

// newKapsBenchToolRun returns a temp dir holding a relayed admin kubeconfig whose token outlasts a run spec.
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

// kapsBenchRunTimeout returns how long a run spec runs kaps-bench so its stop ends by the limit.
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
		GinkgoLogr.Error(err, "could not archive kaps-bench's results after the run spec failed")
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
