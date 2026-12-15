// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// HTTP client the Cluster Service specs use for the tenant and operator APIs.
// It carries the ETag retries, cursor paging and teardown polling those APIs need.

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/authtoken"
)

// clusterServiceClient speaks the public snake_case wire format through the supplied transport.
type clusterServiceClient struct {
	baseURL    string
	httpClient *http.Client
	tokens     *authtoken.Source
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
	var httpErr *serviceHTTPError
	return errors.As(err, &httpErr) && httpErr.status == status
}

func (c clusterServiceClient) request(ctx context.Context, method, path string, body []byte, ifMatch string, wantStatus int, result any) (string, error) {
	// A stalled response must leave time for another attempt during teardown.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	if c.tokens != nil {
		token, tokenErr := c.tokens.Token(ctx)
		if tokenErr != nil {
			return "", fmt.Errorf("get Cluster Service caller token: %w", tokenErr)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	// Closing an unread body resets the connection, which the port-forward logs as an error.
	defer func() { _, _ = io.Copy(io.Discard, resp.Body) }()
	if resp.StatusCode != wantStatus {
		errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", &serviceHTTPError{method: method, path: path, status: resp.StatusCode, body: string(errorBody)}
	}
	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return "", fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.Header.Get("ETag"), nil
}

type serviceIdentity struct {
	Metadata struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
}

// create returns a cleanup path even if a successful write loses its response.
// Fixtures use a new run-specific name. An explicit rejection grants no ownership.
func (c clusterServiceClient) create(ctx context.Context, collection, name string, spec map[string]any) (serviceIdentity, string, error) {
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
	etag, err := c.request(ctx, http.MethodPost, collection, body, "", http.StatusCreated, &created)
	if err != nil {
		var httpErr *serviceHTTPError
		if errors.As(err, &httpErr) && httpErr.status >= 400 && httpErr.status < 500 {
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

type serviceItem struct {
	serviceIdentity
	Spec json.RawMessage `json:"spec"`
}

// listedResource follows the public cursor so other runs' resources can precede ours.
func (c clusterServiceClient) listedResource(ctx context.Context, collection, uid string) (serviceItem, error) {
	path := collection
	seenPageKeys := map[string]bool{}
	for {
		var page struct {
			Items   []serviceItem `json:"items"`
			PageKey string        `json:"page_key"`
			HasMore bool          `json:"has_more"`
		}
		if _, err := c.request(ctx, http.MethodGet, path, nil, "", http.StatusOK, &page); err != nil {
			return serviceItem{}, err
		}
		if page.HasMore {
			if page.PageKey == "" {
				return serviceItem{}, fmt.Errorf("list %s: has_more is true with an empty page_key", collection)
			}
			if seenPageKeys[page.PageKey] {
				return serviceItem{}, fmt.Errorf("list %s: repeated page_key", collection)
			}
			seenPageKeys[page.PageKey] = true
		}
		for _, item := range page.Items {
			if item.Metadata.UID == uid {
				return item, nil
			}
		}
		if !page.HasMore {
			return serviceItem{}, fmt.Errorf("resource %s missing from tenant list %s", uid, collection)
		}
		path = collection + "?page_key=" + url.QueryEscape(page.PageKey)
	}
}

// replacement returns the PUT body for a resource after mutate edits its spec, with the ETag that body was read at.
func (c clusterServiceClient) replacement(ctx context.Context, path string, mutate func(spec map[string]any) error) ([]byte, string, error) {
	var current struct {
		serviceIdentity
		Spec map[string]any `json:"spec"`
	}
	etag, err := c.request(ctx, http.MethodGet, path, nil, "", http.StatusOK, &current)
	if err != nil {
		return nil, "", err
	}
	if etag == "" {
		return nil, "", fmt.Errorf("GET %s returned an empty ETag", path)
	}
	if err = mutate(current.Spec); err != nil {
		return nil, "", fmt.Errorf("edit %s: %w", path, err)
	}
	body, err := json.Marshal(map[string]any{"metadata": current.Metadata, "spec": current.Spec})
	return body, etag, err
}

// update returns the ETag of the accepted write. A reconciler can update status between GET and PUT.
func (c clusterServiceClient) update(ctx context.Context, path string, pollInterval time.Duration, mutate func(spec map[string]any) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var acceptedETag string
	err := wait.PollUntilContextCancel(ctx, pollInterval, true, func(ctx context.Context) (bool, error) {
		body, etag, err := c.replacement(ctx, path, mutate)
		if err == nil {
			acceptedETag, err = c.request(ctx, http.MethodPut, path, body, etag, http.StatusOK, nil)
		}
		if serviceStatusIs(err, http.StatusPreconditionFailed) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		return "", fmt.Errorf("update %s: %w", path, err)
	}
	return acceptedETag, nil
}

// deleteAndWait uses the latest ETag. A reconciler can update status between GET and DELETE.
func (c clusterServiceClient) deleteAndWait(ctx context.Context, path string, pollInterval time.Duration) error {
	deleteAccepted := false
	var lastRetryErr error
	err := wait.PollUntilContextCancel(ctx, pollInterval, true, func(ctx context.Context) (bool, error) {
		etag, err := c.request(ctx, http.MethodGet, path, nil, "", http.StatusOK, nil)
		if err == nil && !deleteAccepted {
			if etag == "" {
				return false, fmt.Errorf("GET %s returned an empty ETag", path)
			}
			_, err = c.request(ctx, http.MethodDelete, path, nil, etag, http.StatusAccepted, nil)
			deleteAccepted = err == nil
			if serviceStatusIs(err, http.StatusPreconditionFailed) {
				lastRetryErr = err
				return false, nil
			}
		}
		var transportErr *url.Error
		var httpErr *serviceHTTPError
		switch {
		case err == nil:
			return false, nil
		case serviceStatusIs(err, http.StatusNotFound):
			return true, nil
		case ctx.Err() != nil:
			return false, ctx.Err()
		case errors.As(err, &transportErr),
			errors.As(err, &httpErr) && (httpErr.status >= 500 || httpErr.status == http.StatusTooManyRequests):
			lastRetryErr = err
			return false, nil
		default:
			return false, err
		}
	})
	if err != nil {
		if ctx.Err() != nil && lastRetryErr != nil {
			return fmt.Errorf("delete %s: %w (last retry: %w)", path, err, lastRetryErr)
		}
		return fmt.Errorf("delete %s: %w", path, err)
	}
	return nil
}
