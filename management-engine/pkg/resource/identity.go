// SPDX-License-Identifier: Apache-2.0

// This file resolves resource names and UIDs within the host-selected scope.

package resource

import (
	"context"
	"net/http"
	"regexp"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

// UID syntax is deliberately narrower than uuid.Parse: alternate encodings are not UIDs.
var canonicalUID = regexp.MustCompile(UIDPattern)

const (
	// UIDPattern reserves canonical lowercase UUIDs for UID lookup.
	UIDPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// maxUIDLookupItems bounds the collection scanned by one UID lookup. It is an internal safeguard, so it is
	// deliberately unexported and absent from the public API and OpenAPI descriptions.
	maxUIDLookupItems = 10000
	uidLookupPageSize = 500
)

// validIdentifier accepts either a canonical UID or a Kubernetes resource name.
func validIdentifier(identifier string) error {
	if canonicalUID.MatchString(identifier) {
		return nil
	}
	return validName(identifier)
}

// validName reserves the UID syntax so an item path can never identify two different resources.
func validName(name string) error {
	if len(validation.IsDNS1123Subdomain(name)) != 0 || canonicalUID.MatchString(name) {
		return Invalid(FieldError{
			Field: namePointer, Code: invalidCode,
			Message: "Use a valid resource name that is not a canonical lowercase UUID.",
		})
	}
	return nil
}

// resolve fetches one resource within an already authorized and scoped datastore handle.
// UID reads exhaust bounded snapshot pages, never falling back to a name after a UID miss.
func resolve(ctx context.Context, r dynamic.ResourceInterface, identifier string) (*unstructured.Unstructured, error) {
	if !canonicalUID.MatchString(identifier) {
		return r.Get(ctx, identifier, metav1.GetOptions{})
	}
	seen, next := 0, ""
	for {
		remaining := maxUIDLookupItems - seen
		page, err := r.List(ctx, metav1.ListOptions{Limit: int64(min(uidLookupPageSize, remaining)), Continue: next})
		if err != nil {
			if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
				return nil, err
			}
			// An unavailable collection, expired internal continuation or deadline cannot prove UID absence.
			return nil, problem(http.StatusServiceUnavailable, serviceUnavailableCode, "The service is temporarily unavailable.")
		}
		for i := range page.Items {
			if seen == maxUIDLookupItems {
				break
			}
			seen++
			if string(page.Items[i].GetUID()) == identifier {
				return &page.Items[i], nil
			}
		}
		next = page.GetContinue()
		// An oversized page proves absence only if every returned item fit within the remaining scan budget.
		if next == "" && len(page.Items) <= remaining {
			return nil, problem(http.StatusNotFound, notFoundCode, "The resource was not found.")
		}
		if len(page.Items) == 0 {
			return nil, problem(
				http.StatusServiceUnavailable, serviceUnavailableCode, "The lookup could not be completed. Retry the request.",
			)
		}
		if seen == maxUIDLookupItems {
			return nil, problem(
				http.StatusServiceUnavailable, serviceUnavailableCode,
				"The collection is too large to look up by UID. Use the resource name.",
			)
		}
	}
}
