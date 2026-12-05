// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"
)

// serviceAPI speaks the public snake_case wire format through the supplied transport.
type serviceAPI struct {
	baseURL string
	client  *http.Client
}

type serviceHTTPError struct {
	method, path string
	status       int
	body         string
}

func (e *serviceHTTPError) Error() string {
	return fmt.Sprintf("%s %s returned %d: %s", e.method, e.path, e.status, e.body)
}

func serviceStatusIs(err error, status int) bool {
	var response *serviceHTTPError
	return errors.As(err, &response) && response.status == status
}

func (a serviceAPI) request(ctx context.Context, method, path string, body []byte, ifMatch string, want int, result any) (string, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", &serviceHTTPError{method: method, path: path, status: resp.StatusCode, body: string(detail)}
	}
	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return "", fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.Header.Get("ETag"), nil
}

func (a serviceAPI) get(ctx context.Context, path string, result any) (string, error) {
	return a.request(ctx, http.MethodGet, path, nil, "", http.StatusOK, result)
}

type serviceIdentity struct {
	Metadata struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
}

// create returns a cleanup path even if a successful write loses its response.
// Fixtures use a new run-specific name. An explicit rejection grants no ownership.
func (a serviceAPI) create(ctx context.Context, collection, name string, spec map[string]any) (serviceIdentity, string, error) {
	var created serviceIdentity
	if name == "" {
		return created, "", fmt.Errorf("fixture for %s must name a resource", collection)
	}
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"name": name},
		"spec":     spec,
	})
	if err != nil {
		return created, "", err
	}
	path := collection + "/" + name
	etag, err := a.request(ctx, http.MethodPost, collection, body, "", http.StatusCreated, &created)
	if err != nil {
		var response *serviceHTTPError
		if errors.As(err, &response) && response.status >= 400 && response.status < 500 {
			path = ""
		}
		return created, path, err
	}
	if created.Metadata.Name != name || created.Metadata.UID == "" || etag == "" {
		return created, path, fmt.Errorf("POST %s: expected name %q, UID and ETag; got %+v, ETag %q",
			collection, name, created.Metadata, etag)
	}
	return created, collection + "/" + created.Metadata.UID, nil
}

// listedCluster follows the public cursor so another run's clusters can precede ours.
func (a serviceAPI) listedCluster(ctx context.Context, uid string) (serviceIdentity, error) {
	path := "/v1/clusters"
	for {
		var page struct {
			Items   []serviceIdentity `json:"items"`
			PageKey string            `json:"page_key"`
			HasMore bool              `json:"has_more"`
		}
		if _, err := a.get(ctx, path, &page); err != nil {
			return serviceIdentity{}, err
		}
		for _, item := range page.Items {
			if item.Metadata.UID == uid {
				return item, nil
			}
		}
		if !page.HasMore || page.PageKey == "" {
			return serviceIdentity{}, fmt.Errorf("cluster %s missing from tenant list", uid)
		}
		path = "/v1/clusters?page_key=" + url.QueryEscape(page.PageKey)
	}
}

// deleteAndWait uses the latest ETag. A reconciler can update status between GET and DELETE.
func (a serviceAPI) deleteAndWait(ctx context.Context, path string) error {
	accepted := false
	err := wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		etag, err := a.get(ctx, path, nil)
		if serviceStatusIs(err, http.StatusNotFound) {
			return true, nil
		}
		if err != nil || accepted {
			return false, err
		}
		if etag == "" {
			return false, fmt.Errorf("GET %s returned an empty ETag", path)
		}
		_, err = a.request(ctx, http.MethodDelete, path, nil, etag, http.StatusAccepted, nil)
		switch {
		case serviceStatusIs(err, http.StatusNotFound):
			return true, nil
		case serviceStatusIs(err, http.StatusPreconditionFailed):
			return false, nil
		case err == nil:
			accepted = true
		}
		return false, err
	})
	if err != nil {
		return fmt.Errorf("delete %s: %w", path, err)
	}
	return nil
}

// Status updates race a teardown in a healthy run. Preserve the quotes around
// each ETag and only repeat DELETE when the server rejected the previous one.
func TestUnit_ServiceCleanupRefreshesStaleETag(t *testing.T) {
	var deletes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if len(deletes) == 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprint(len(deletes)+1)))
		case http.MethodDelete:
			deletes = append(deletes, r.Header.Get("If-Match"))
			if len(deletes) == 1 {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer server.Close()
	a := serviceAPI{baseURL: server.URL, client: server.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	require.NoError(t, a.deleteAndWait(ctx, "/v1/clusters/test"))
	require.Equal(t, []string{`"1"`, `"2"`}, deletes)
}
