// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

// Confirmation that the local kube-apiserver loaded an authentication
// configuration that the agent wrote while kube-apiserver kept running.
//
// kube-apiserver reloads the file that --authentication-config names by itself.
// It builds the new authenticators, checks their health every 10 seconds, and
// puts them in use once they are healthy. /readyz answers 200 before, during
// and after that, so it cannot show which content is in use.
//
// From Kubernetes 1.34 kube-apiserver publishes a hash of the content it has
// loaded. It sets the hash at its start, and again after it has put the
// authenticators of a reloaded file in use. The agent waits for the hash of the
// bytes it wrote.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const (
	// authenticationConfigFlag is the kube-apiserver flag that names the
	// authentication configuration file.
	authenticationConfigFlag = "authentication-config"

	// authenticationConfigLoadedMetric has one series. Its "hash" label is the
	// hash of the authentication configuration that kube-apiserver has loaded.
	authenticationConfigLoadedMetric = "apiserver_authentication_config_controller_last_config_info"

	// authenticationConfigReloadsMetric counts the reloads of the authentication
	// configuration. Its "status" label is "success" or "failure".
	authenticationConfigReloadsMetric = "apiserver_authentication_config_controller_automatic_reloads_total"

	// authenticationConfigReloadTimeout is how long the agent waits for
	// kube-apiserver to load an authentication configuration: the staged one
	// after the write, and the previous one after a rollback.
	//
	// kube-apiserver learns of a change from a file watch, and it also reads the
	// file once a minute in case the watch missed the change. It then gives the
	// new authenticators up to one minute to become healthy. Two minutes cover
	// both. A reload normally ends about 10 seconds after the write.
	//
	// Each of the two waits comes before a readiness wait. A readiness wait is
	// up to 11 probes of /readyz of at most 3s each with 10 sleeps of 10s, so
	// it can take 133s. A files-only change can therefore take 120s plus 133s,
	// and the same again for a restore. With the read of the metrics before
	// the write, which can take 30s, that is 536s. A manifest change can take
	// 466s plus its reads of the mirror pod, which have no time limit of their
	// own. The caller must give the call more time than that. The NVKE
	// controller gives it 10 minutes.
	authenticationConfigReloadTimeout = 2 * time.Minute
)

// errAuthenticationConfigHashNotExposed means that kube-apiserver does not
// publish the hash of its loaded authentication configuration. Kubernetes
// before 1.34 does not publish it.
var errAuthenticationConfigHashNotExposed = errors.New("kube-apiserver does not publish the hash of its loaded authentication configuration")

// authenticationConfigState is what the local kube-apiserver reports about its
// authentication configuration.
type authenticationConfigState struct {
	// loadedHash is the hash of the configuration that kube-apiserver has
	// loaded.
	loadedHash string
	// failedReloads is how many reloads kube-apiserver has given up on since
	// its start.
	failedReloads float64
}

// authenticationConfigReload is one staged authentication configuration that
// kube-apiserver must load.
type authenticationConfigReload struct {
	// path is the staged file, as the request names it.
	path string
	// hash is what kube-apiserver publishes once it has loaded the staged
	// content.
	hash string
	// failedReloadsBefore is the count of failed reloads before the write.
	failedReloadsBefore float64
	// hashBefore is what kube-apiserver had loaded before the write. After a
	// rollback, kube-apiserver must report it again, or restoredHash.
	hashBefore string
	// restoredHash is the hash of the file that a rollback writes back. It is
	// empty when the call creates the file, because a rollback then removes
	// it. It differs from hashBefore when kube-apiserver had not loaded the
	// file that was on the node.
	restoredHash string
}

// authenticationConfigHash returns the hash that kube-apiserver publishes for
// an authentication configuration file with this content. It is "sha256:"
// followed by the SHA-256 of the bytes of the file in hex.
func authenticationConfigHash(content []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(content))
}

// stagedAuthenticationConfig returns the staged file that the
// --authentication-config flag of the kube-apiserver manifest names. It returns
// nil when the manifest has no such flag, and when no staged file is that file.
//
// The flag holds a path in the kube-apiserver pod. NVKE mounts the directory of
// the file at the same path in the pod, so the flag is also the path on the
// node.
func stagedAuthenticationConfig(manifestJSON []byte, files []*pb.File) (*pb.File, error) {
	flagPath, found, err := readFlagValue(manifestJSON, kubeAPIServerContainerName, authenticationConfigFlag)
	if err != nil {
		return nil, fmt.Errorf("reading --%s from the kube-apiserver manifest: %w", authenticationConfigFlag, err)
	}
	if !found || flagPath == "" {
		return nil, nil
	}
	for _, file := range files {
		if filepath.Clean(file.GetPath()) == filepath.Clean(flagPath) {
			return file, nil
		}
	}
	return nil, nil
}

// parseAuthenticationConfigState reads the state of the authentication
// configuration from the Prometheus text of kube-apiserver. The error does not
// quote the text.
func parseAuthenticationConfigState(raw []byte) (authenticationConfigState, error) {
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(raw))
	if err != nil {
		return authenticationConfigState{}, errors.New("kube-apiserver metrics are not valid Prometheus text")
	}

	// The label and value helpers are the ones of the encryption reload, which
	// reads the same endpoint.
	loaded := families[authenticationConfigLoadedMetric].GetMetric()
	if len(loaded) != 1 {
		return authenticationConfigState{}, errAuthenticationConfigHashNotExposed
	}
	loadedLabels, ok := encryptionMetricLabels(loaded[0])
	if !ok || loadedLabels["hash"] == "" {
		return authenticationConfigState{}, errAuthenticationConfigHashNotExposed
	}
	state := authenticationConfigState{loadedHash: loadedLabels["hash"]}

	// kube-apiserver creates the series of a status with the first reload that
	// ends in that status. No series means that no reload has failed.
	for _, reloads := range families[authenticationConfigReloadsMetric].GetMetric() {
		reloadLabels, ok := encryptionMetricLabels(reloads)
		if !ok || reloadLabels["status"] != "failure" {
			continue
		}
		if count, ok := encryptionMetricValue(reloads); ok {
			state.failedReloads += count
		}
	}
	return state, nil
}

// readAuthenticationConfigState asks the kube-apiserver of this node for the
// state of its authentication configuration. It uses the client of the
// readiness probe, which carries the client certificate of the kubeadm admin
// kubeconfig. A reload of the authentication configuration does not change how
// kube-apiserver checks that certificate.
func (s *NodeAgentServer) readAuthenticationConfigState(ctx context.Context) (authenticationConfigState, error) {
	if s.clientRegistry == nil {
		return authenticationConfigState{}, errors.New("k8s client registry is not configured")
	}
	client, err := s.clientRegistry.LocalClient()
	if err != nil {
		return authenticationConfigState{}, fmt.Errorf("building the client of the local kube-apiserver: %w", err)
	}
	if client == nil {
		return authenticationConfigState{}, errors.New("the client of the local kube-apiserver is nil")
	}
	ctx, cancel := context.WithTimeout(ctx, apiserverMetricsProbeTimeout)
	defer cancel()
	raw, err := client.RESTClient().Get().AbsPath("/metrics").DoRaw(ctx)
	if err != nil {
		return authenticationConfigState{}, fmt.Errorf("reading the metrics of the local kube-apiserver: %w", err)
	}
	return parseAuthenticationConfigState(raw)
}

// planAuthenticationConfigReload runs before the staged files are written. It
// returns what waitForAuthenticationConfigReload and
// waitForAuthenticationConfigRestore need when one of the files is the
// authentication configuration of kube-apiserver, and nil otherwise.
//
// It also returns nil when kube-apiserver does not say which configuration it
// has loaded: Kubernetes before 1.34 does not publish the hash, and the
// credentials of the agent may not be allowed to read the metrics. The agent
// then has nothing to wait for, so the caller keeps the readiness wait alone,
// as it did before this wait existed. Reading the state before the write is
// what tells this case apart from a kube-apiserver that does not load the file.
func (s *NodeAgentServer) planAuthenticationConfigReload(ctx context.Context, manifestJSON []byte, staging fileStaging) *authenticationConfigReload {
	file, err := stagedAuthenticationConfig(manifestJSON, staging.toWrite)
	if err != nil {
		slog.Warn("PatchAPIServerManifest: cannot tell whether a staged file is the kube-apiserver authentication config; not waiting for its reload", "err", err)
		return nil
	}
	if file == nil {
		return nil
	}
	state, err := s.readAuthenticationConfigState(ctx)
	if err != nil {
		slog.Warn("PatchAPIServerManifest: kube-apiserver does not report its loaded authentication config; not waiting for its reload, only for /readyz",
			"path", file.GetPath(), "err", err)
		return nil
	}
	reload := &authenticationConfigReload{
		path:                file.GetPath(),
		hash:                authenticationConfigHash(file.GetContent()),
		failedReloadsBefore: state.failedReloads,
		hashBefore:          state.loadedHash,
	}
	// planFileStaging keeps the file that the write replaces under the same
	// resolved path. No entry means that the call creates the file.
	if prior, overwritten := staging.overwritten[s.resolveFilePath(file.GetPath())]; overwritten {
		reload.restoredHash = authenticationConfigHash(prior.content)
	}
	return reload
}

// waitForAuthenticationConfigReload blocks until the local kube-apiserver
// reports the staged authentication configuration as loaded. A nil reload means
// that there is nothing to wait for.
//
// Only the hash ends the wait with success. kube-apiserver handles one change of
// the file at a time, so a reload that fails during the wait can be a reload of
// the content that was there before. kube-apiserver reads the file again after
// it. A failed reload therefore does not end the wait. It decides what the error
// says when the limit passes.
func (s *NodeAgentServer) waitForAuthenticationConfigReload(ctx context.Context, reload *authenticationConfigReload) error {
	if reload == nil {
		return nil
	}
	limit := s.authenticationConfigReloadLimit()
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	slog.Info("PatchAPIServerManifest: waiting for kube-apiserver to load the staged authentication config",
		"path", reload.path, "hash", reload.hash, "limit", limit)
	start := time.Now()
	loaded, last, readErr := s.pollAuthenticationConfigUntilLoaded(waitCtx, reload.path, reload.hash)
	if loaded {
		slog.Info("PatchAPIServerManifest: kube-apiserver loaded the staged authentication config",
			"path", reload.path, "hash", reload.hash, "waited", time.Since(start).Round(time.Millisecond))
		return nil
	}
	return authenticationConfigReloadError(ctx, reload.path, limit, last.failedReloads-reload.failedReloadsBefore, readErr)
}

// waitForAuthenticationConfigRestore runs after the staged files are rolled
// back. It blocks until the local kube-apiserver no longer has the staged
// authentication configuration: it reports the configuration that it had
// loaded before the write, or the file that the rollback wrote back. A nil
// reload means that there is nothing to confirm.
//
// When kube-apiserver never loaded the staged content, it still reports the
// configuration from before the write, and the wait ends with the first read.
// When it had loaded the staged content, the rollback starts another reload.
// The staged authenticators stay in use until that reload ends, and /readyz
// answers 200 all the time.
//
// The two hashes are the same when kube-apiserver had loaded the file that
// was on the node. When it had not, the reload after the rollback leaves it
// with the restored file and not with what it had loaded before, so the hash
// of the restored file counts too. When the call created the file, the
// rollback removes it, and only the hash from before the write counts.
//
// The wait cannot see a reload of the staged content that kube-apiserver
// started before the rollback and that ends after this wait. kube-apiserver
// then loads the restored file again by itself.
func (s *NodeAgentServer) waitForAuthenticationConfigRestore(ctx context.Context, reload *authenticationConfigReload) error {
	if reload == nil {
		return nil
	}
	limit := s.authenticationConfigReloadLimit()
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	accepted := []string{reload.hashBefore}
	if reload.restoredHash != "" {
		accepted = append(accepted, reload.restoredHash)
	}
	slog.Info("PatchAPIServerManifest: waiting for kube-apiserver to report its previous authentication config after the rollback",
		"path", reload.path, "hash", reload.hashBefore, "restoredFileHash", reload.restoredHash, "limit", limit)
	start := time.Now()
	loaded, state, readErr := s.pollAuthenticationConfigUntilLoaded(waitCtx, reload.path, accepted...)
	switch {
	case loaded && state.loadedHash == reload.hashBefore:
		slog.Info("PatchAPIServerManifest: kube-apiserver reports its previous authentication config",
			"path", reload.path, "hash", state.loadedHash, "waited", time.Since(start).Round(time.Millisecond))
		return nil
	case loaded:
		slog.Info("PatchAPIServerManifest: kube-apiserver loaded the authentication config file that the rollback wrote back",
			"path", reload.path, "hash", state.loadedHash, "waited", time.Since(start).Round(time.Millisecond))
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("waiting for kube-apiserver to report its previous authentication config: %w", ctx.Err())
	case readErr != nil:
		return fmt.Errorf("cannot read which authentication config kube-apiserver has loaded within %s: %w", limit, readErr)
	default:
		return fmt.Errorf("kube-apiserver did not report its previous authentication config within %s", limit)
	}
}

// authenticationConfigReloadLimit returns the limit of one wait for
// kube-apiserver to load an authentication configuration.
func (s *NodeAgentServer) authenticationConfigReloadLimit() time.Duration {
	if s.authenticationConfigReloadTimeout > 0 {
		return s.authenticationConfigReloadTimeout
	}
	return authenticationConfigReloadTimeout
}

// pollAuthenticationConfigUntilLoaded reads the state of the local
// kube-apiserver at the poll interval until kube-apiserver reports one of
// hashes as its loaded authentication configuration, or until ctx ends. The
// bool says whether kube-apiserver reported one of them, and the state then
// says which.
//
// When ctx ends first, the state is the one of the last read that succeeded,
// and the error is why no read has succeeded. The error is nil once one has.
func (s *NodeAgentServer) pollAuthenticationConfigUntilLoaded(ctx context.Context, path string, hashes ...string) (bool, authenticationConfigState, error) {
	var (
		// observed means that a read has succeeded.
		observed bool
		// last is the state of the last read that succeeded.
		last authenticationConfigState
		// readErr is why no read has succeeded. It stays nil once one has.
		readErr error
	)
	for {
		state, err := s.readAuthenticationConfigState(ctx)
		switch {
		case err == nil && slices.Contains(hashes, state.loadedHash):
			return true, state, nil
		case err == nil:
			observed = true
			last = state
			readErr = nil
		case ctx.Err() == nil:
			// A read that the end of the wait cut short says nothing about
			// kube-apiserver, so only a read that failed by itself counts here.
			slog.Warn("PatchAPIServerManifest: cannot read the loaded authentication config from kube-apiserver (will retry)",
				"path", path, "err", err)
			if !observed {
				readErr = err
			}
		}

		timer := time.NewTimer(s.reloadPoll())
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, last, readErr
		case <-timer.C:
		}
	}
}

// authenticationConfigReloadError says why the wait for the staged
// authentication configuration ended without success. ctx is the context of the
// caller, not the context that carries the limit of the wait. failedReloads is
// how many reloads failed after the write. readErr is set when the agent could
// not read the state of kube-apiserver at all after the write.
func authenticationConfigReloadError(ctx context.Context, path string, limit time.Duration, failedReloads float64, readErr error) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("waiting for kube-apiserver to load the authentication config %s: %w", path, ctx.Err())
	case failedReloads > 0:
		return fmt.Errorf(
			"kube-apiserver rejected the authentication config %s: its count of failed reloads rose by %.0f after the write and it did not load the file within %s; the kube-apiserver log has the reason",
			path, failedReloads, limit,
		)
	case readErr != nil:
		return fmt.Errorf("cannot confirm that kube-apiserver loaded the authentication config %s within %s: %w", path, limit, readErr)
	default:
		return fmt.Errorf("kube-apiserver did not load the authentication config %s within %s", path, limit)
	}
}
