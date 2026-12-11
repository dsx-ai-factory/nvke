// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	nethttp "net/http"
	"slices"
	"sync"

	nicosdk "github.com/NVIDIA/infra-controller/rest-api/sdk/standard"
)

type TopologyConfig struct {
	LabelKey string   `json:"labelKey"`
	Domains  []string `json:"domains"`
}

func (c TopologyConfig) validate() error {
	if len(c.Domains) > 0 && c.LabelKey == "" {
		return errors.New("labelKey is required when domains are set")
	}
	for i, domain := range c.Domains {
		if domain == "" || slices.Contains(c.Domains[:i], domain) {
			return fmt.Errorf("domains must be unique and non-empty, got %q", c.Domains)
		}
	}
	return nil
}

type topology struct {
	mu     sync.Mutex
	config TopologyConfig
}

func (t *topology) set(config TopologyConfig) error {
	if err := config.validate(); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.config = TopologyConfig{LabelKey: config.LabelKey, Domains: slices.Clone(config.Domains)}
	return nil
}

func (t *topology) get() TopologyConfig {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TopologyConfig{LabelKey: t.config.LabelKey, Domains: slices.Clone(t.config.Domains)}
}

func (t *topology) machines(siteID string) []nicosdk.Machine {
	config := t.get()
	out := make([]nicosdk.Machine, 0, len(config.Domains))
	for _, domain := range config.Domains {
		machine := nicosdk.NewMachine()
		machine.SetId("topology-machine-" + domain)
		machine.SetSiteId(siteID)
		machine.SetLabels(map[string]string{config.LabelKey: domain})
		out = append(out, *machine)
	}
	return out
}

func (t *topology) place(selector map[string]string) (labels, rest map[string]string, ok bool) {
	config := t.get()
	if len(config.Domains) == 0 {
		return nil, selector, true
	}
	rest = maps.Clone(selector)
	delete(rest, config.LabelKey)
	domain, pinned := selector[config.LabelKey]
	if !pinned {
		domain = config.Domains[rand.IntN(len(config.Domains))]
	}
	if !slices.Contains(config.Domains, domain) {
		return nil, nil, false
	}
	return map[string]string{config.LabelKey: domain}, rest, true
}

func (s *Server) placeMachine(selector map[string]string) (map[string]string, bool) {
	topologyLabels, rest, ok := s.topology.place(selector)
	if !ok {
		return nil, false
	}
	failureDomainLabels, ok := s.failureDomains.admit(rest)
	if !ok {
		return nil, false
	}
	labels := make(map[string]string, len(topologyLabels)+len(failureDomainLabels))
	maps.Copy(labels, topologyLabels)
	maps.Copy(labels, failureDomainLabels)
	return labels, true
}

func (s *Server) handleSimGetTopology(w nethttp.ResponseWriter, _ *nethttp.Request) {
	writeJSON(w, nethttp.StatusOK, s.topology.get())
}

func (s *Server) handleSimPutTopology(w nethttp.ResponseWriter, r *nethttp.Request) {
	r.Body = nethttp.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var config TopologyConfig
	if err := json.NewDecoder(r.Body).Decode(&config); err != nil {
		writeForgeError(w, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	if len(config.Domains) > 0 && config.LabelKey == s.failureDomains.get().LabelKey && len(s.failureDomains.get().Domains) > 0 {
		writeForgeError(w, nethttp.StatusBadRequest, "labelKey is already used by the failure domains")
		return
	}
	if err := s.topology.set(config); err != nil {
		writeForgeError(w, nethttp.StatusBadRequest, err.Error())
		return
	}
	s.logger.Info("topology configured", "labelKey", config.LabelKey, "domains", config.Domains)
	writeJSON(w, nethttp.StatusOK, s.topology.get())
}
