// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package inspecttest provides a fake management cluster for tests of provider inspection.
package inspecttest

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// The requests a Cluster answers.
const (
	ListCRDs        = "list crds"
	ListDeployments = "list deployments"
	GetSecret       = "get secret"
)

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// Cluster answers the requests of provider inspection by their kind, not by
// the order they arrive in.
type Cluster struct {
	// Responses maps a request to its answer. ListCRDs and ListDeployments
	// take the JSON list. GetSecret takes any text for a Secret that exists
	// and "" for one that does not.
	Responses map[string]string
	// Failures maps a request to the message of its error. A message that
	// holds "forbidden" becomes a Forbidden status.
	Failures map[string]string

	mu       sync.Mutex
	requests []string
}

// Requests returns every request made, with its selector or its Secret.
func (c *Cluster) Requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.requests...)
}

// Requested reports whether request was made. A GetSecret request reads
// "get secret <namespace>/<name>".
func (c *Cluster) Requested(request string) bool {
	for _, made := range c.Requests() {
		if strings.HasPrefix(made, request) {
			return true
		}
	}
	return false
}

// Kube returns the client that lists Deployments and reads Secrets.
func (c *Cluster) Kube() kubernetes.Interface {
	client := fake.NewClientset()
	client.PrependReactor("list", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
		list := action.(clienttesting.ListAction)
		out, err := c.answer(ListDeployments, ListDeployments+" in "+allIfEmpty(list.GetNamespace())+" with "+list.GetListRestrictions().Labels.String(), deploymentResource)
		if err != nil {
			return true, nil, err
		}
		deployments := &appsv1.DeploymentList{}
		return true, deployments, json.Unmarshal([]byte(out), deployments)
	})
	client.PrependReactor("get", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get := action.(clienttesting.GetAction)
		out, err := c.answer(GetSecret, GetSecret+" "+get.GetNamespace()+"/"+get.GetName(), secretResource)
		if err != nil {
			return true, nil, err
		}
		if out == "" {
			return true, nil, apierrors.NewNotFound(secretResource, get.GetName())
		}
		return true, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: get.GetNamespace(), Name: get.GetName()}}, nil
	})
	return client
}

// Dynamic returns the client that lists CRDs.
func (c *Cluster) Dynamic() dynamic.Interface {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{crdResource: "CustomResourceDefinitionList"})
	client.PrependReactor("list", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		out, err := c.answer(ListCRDs, ListCRDs, crdResource.GroupResource())
		if err != nil {
			return true, nil, err
		}
		crds := &unstructured.UnstructuredList{}
		crds.SetAPIVersion("apiextensions.k8s.io/v1")
		crds.SetKind("CustomResourceDefinitionList")
		var list struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			return true, nil, err
		}
		for _, item := range list.Items {
			crd := unstructured.Unstructured{Object: item}
			crd.SetAPIVersion("apiextensions.k8s.io/v1")
			crd.SetKind("CustomResourceDefinition")
			crds.Items = append(crds.Items, crd)
		}
		return true, crds, nil
	})
	return client
}

var (
	deploymentResource = schema.GroupResource{Group: "apps", Resource: "deployments"}
	secretResource     = schema.GroupResource{Resource: "secrets"}
)

func (c *Cluster) answer(request, made string, resource schema.GroupResource) (string, error) {
	c.mu.Lock()
	c.requests = append(c.requests, made)
	c.mu.Unlock()

	if message, ok := c.Failures[request]; ok {
		if strings.Contains(strings.ToLower(message), "forbidden") {
			return "", apierrors.NewForbidden(resource, "", errors.New(message))
		}
		return "", errors.New(message)
	}
	out, ok := c.Responses[request]
	if !ok {
		return "", errors.New("inspecttest: no response for: " + made)
	}
	return out, nil
}

func allIfEmpty(namespace string) string {
	if namespace == "" {
		return "all namespaces"
	}
	return namespace
}
