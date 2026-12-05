// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
)

const testUID = "550e8400-e29b-41d4-a716-446655440000"

func TestItemIdentifierSyntax(t *testing.T) {
	for _, tc := range []struct {
		identifier string
		uid, valid bool
	}{
		{testUID, true, true},
		{"550e8400e29b41d4a716446655440000", false, true},
		{"prod-west", false, true},
		{"550E8400-E29B-41D4-A716-446655440000", false, false},
		{"{" + testUID + "}", false, false},
		{"urn:uuid:" + testUID, false, false},
		{"", false, false},
	} {
		t.Run(tc.identifier, func(t *testing.T) {
			require.Equal(t, tc.uid, canonicalUID.MatchString(tc.identifier))
			require.Equal(t, tc.valid, validIdentifier(tc.identifier) == nil)
			if tc.valid {
				require.Equal(t, !tc.uid, validName(tc.identifier) == nil)
			}
		})
	}
	client, err := New[widget, internalWidget](fixtureConfig(nil), widgetInfo(OpCreate))
	require.NoError(t, err)
	_, err = client.Create(t.Context(), input(testUID, "valid"))
	statusCode(t, err, http.StatusBadRequest)
}

func TestUIDLookup(t *testing.T) {
	for _, tc := range []struct {
		name                string
		pages, items, match int
		more                bool
		backend, want       int
		failure             error
		title               string
	}{
		{name: "exact-cap-exhausted", pages: 20, items: 500, want: 404},
		{name: "cap-incomplete", pages: 20, items: 500, more: true, want: 503},
		{name: "found-at-cap", pages: 20, items: 500, match: 10000, more: true, want: 200},
		{name: "oversized-final-within-budget", pages: 1, items: 501, want: 404},
		{name: "match-beyond-budget", pages: 1, items: 10001, match: 10001, want: 503},
		{
			name: "empty-continued-page", pages: 1, more: true, want: 503,
			title: "The lookup could not be completed. Retry the request.",
		},
		{name: "unauthorized", pages: 1, backend: 401, want: 401},
		{name: "forbidden", pages: 1, backend: 403, want: 403},
		{name: "missing-collection", pages: 1, backend: 404, want: 503},
		{name: "expired-continuation", pages: 1, backend: 410, want: 503},
		{name: "unavailable", pages: 1, backend: 503, want: 503},
		{name: "transport-deadline", pages: 1, failure: context.DeadlineExceeded, want: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, scopes := 0, 0
			cfg := fixtureConfig(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "/apis/example.test/v1/namespaces/org-a/widgets", r.URL.Path,
					"UID misses never fall back to a name GET")
				require.Equal(t, "500", r.URL.Query().Get("limit"))
				next := ""
				if calls > 1 {
					next = fmt.Sprintf("page-%d", calls)
				}
				require.Equal(t, next, r.URL.Query().Get("continue"))
				if tc.failure != nil {
					return nil, tc.failure
				}
				if tc.backend != 0 {
					return jsonResponse(r, tc.backend, &metav1.Status{Status: "Failure", Code: int32(tc.backend)})
				}
				page := &unstructured.UnstructuredList{
					Object: map[string]any{"apiVersion": "example.test/v1", "kind": "WidgetList"},
				}
				for i := range tc.items {
					obj := unstructured.Unstructured{Object: map[string]any{
						"metadata": map[string]any{"name": "other"}, "spec": map[string]any{"value": "public"},
					}}
					// A nonmatching object named like the UID must not become a fallback target.
					if i == 0 {
						obj.SetName(testUID)
					}
					if (calls-1)*tc.items+i+1 == tc.match {
						obj.SetUID(testUID)
					}
					page.Items = append(page.Items, obj)
				}
				if calls < tc.pages || tc.more {
					page.SetContinue(fmt.Sprintf("page-%d", calls+1))
				}
				return jsonResponse(r, http.StatusOK, page)
			}))
			cfg.Namespace = func(context.Context) (string, error) { scopes++; return "org-a", nil }
			client, err := New[widget, internalWidget](cfg, widgetInfo(OpGet))
			require.NoError(t, err)
			got, err := client.Get(t.Context(), testUID)
			if tc.want == http.StatusOK {
				require.NoError(t, err)
				require.Equal(t, testUID, got.Metadata.UID)
			} else {
				var public *Error
				require.ErrorAs(t, err, &public)
				require.Equal(t, tc.want, public.Status)
				if tc.want == http.StatusServiceUnavailable {
					require.Equal(t, serviceUnavailableCode, public.Code)
				}
				if tc.title != "" {
					require.Equal(t, tc.title, public.Title)
				}
			}
			require.Equal(t, tc.pages, calls, "lookup stops without retries or a name fallback")
			require.Equal(t, 1, scopes, "one scope resolution covers every internal page")
		})
	}
}

func TestGetOnlyCatalogUIDRoute(t *testing.T) {
	info := ResourceInfo{
		GVK: v1.SchemeGroupVersion.WithKind("ControlPlaneClass"), Resource: "controlplaneclasses",
		Scope: ClusterScoped, Verbs: []Operation{OpGet},
	}
	class := v1.ControlPlaneClass{
		Name: "standard", UID: testUID,
		Spec: v1.ControlPlaneClassSpec{ControlPlane: v1.ControlPlaneClassConfig{Replicas: new(int32(3))}},
	}
	class.SetGroupVersionKind(info.GVK)
	var lists int
	cfg := fixtureConfig(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/apis/"+v1.SchemeGroupVersion.String() {
			return jsonResponse(r, 200, &metav1.APIResourceList{
				GroupVersion: v1.SchemeGroupVersion.String(),
				APIResources: []metav1.APIResource{{Name: info.Resource, Kind: info.GVK.Kind, Verbs: []string{"get", "list"}}},
			})
		}
		lists++
		require.Equal(t, "/apis/"+v1.SchemeGroupVersion.String()+"/controlplaneclasses", r.URL.Path)
		return jsonResponse(r, 200, &v1.ControlPlaneClassList{
			APIVersion: v1.SchemeGroupVersion.String(), Kind: "ControlPlaneClassList", Items: []v1.ControlPlaneClass{class},
		})
	}))
	mux := http.NewServeMux()
	require.NoError(t, NewReadRegistration[v1.ControlPlaneClass]("/classes", "ControlPlaneClass", info).Mount(mux, cfg))
	response := requestHTTP(mux, t.Context(), "GET", "/classes/"+testUID, "", "")
	require.Equal(t, 200, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"uid":"`+testUID+`"`)
	require.Contains(t, response.Body.String(), `"name":"standard"`)
	require.Empty(t, response.Header().Get("ETag"), "catalog GET keeps its existing concurrency contract")
	response = requestHTTP(mux, t.Context(), "GET", "/classes", "", "")
	require.Equal(t, 405, response.Code)
	require.Equal(t, 1, lists, "internal UID scanning does not expose public LIST")
}
