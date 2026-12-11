// SPDX-License-Identifier: Apache-2.0

// This file translates datastore errors into public API diagnostics.

package resource

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	strictjson "sigs.k8s.io/json"
)

const (
	namePointer                = "/metadata/name"
	uidPointer                 = "/metadata/uid"
	pageKeyParameter           = "pageKey"
	pageSizeParameter          = "pageSize"
	fieldSelectorParameter     = "fieldSelector"
	versionParameter           = "version"
	invalidPageKeyMessage      = "The page key is invalid."
	propagationPolicyParameter = "propagationPolicy"

	// Problem response codes.
	alreadyExistsCode        = "alreadyExists"
	bodyTooLargeCode         = "bodyTooLarge"
	conflictCode             = "conflict"
	forbiddenCode            = "forbidden"
	internalErrorCode        = "internalError"
	invalidRequestCode       = "invalidRequest"
	invalidResourceCode      = "invalidResource"
	methodNotAllowedCode     = "methodNotAllowed"
	notFoundCode             = "notFound"
	pageExpiredCode          = "pageExpired"
	preconditionFailedCode   = "preconditionFailed"
	preconditionRequiredCode = "preconditionRequired"
	requestTimeoutCode       = "requestTimeout"
	serviceUnavailableCode   = "serviceUnavailable"
	unauthorizedCode         = "unauthorized"
	unsupportedMediaTypeCode = "unsupportedMediaType"

	// Field diagnostic codes.
	identityMismatchCode    = "identityMismatch"
	invalidCode             = "invalid"
	invalidJSONCode         = "invalidJson"
	invalidPreconditionCode = "invalidPrecondition"
	invalidQueryCode        = "invalidQuery"
	readOnlyCode            = "readOnly"
	unexpectedBodyCode      = "unexpectedBody"
)

// ProblemCodes returns canonical problem identifiers for contract generation.
func ProblemCodes() []string {
	return []string{
		alreadyExistsCode, bodyTooLargeCode, conflictCode, forbiddenCode, internalErrorCode,
		invalidRequestCode, invalidResourceCode, methodNotAllowedCode, notFoundCode, pageExpiredCode,
		preconditionFailedCode, preconditionRequiredCode, requestTimeoutCode, serviceUnavailableCode,
		unauthorizedCode, unsupportedMediaTypeCode,
	}
}

// FieldErrorCodes returns canonical field diagnostic identifiers for contract generation.
func FieldErrorCodes() []string {
	return []string{
		identityMismatchCode, invalidCode, invalidJSONCode, invalidPreconditionCode,
		invalidQueryCode, readOnlyCode, unexpectedBodyCode,
	}
}

// FieldError identifies a public JSON field or query parameter with an approved diagnostic.
type FieldError struct {
	Field   string `json:"field,omitempty" description:"A JSON pointer into the body, or a query parameter name."`
	Code    string `json:"code" description:"A stable identifier for the kind of failure."`
	Message string `json:"message" description:"An explanation of the failure for a person."`
}

// Error is a sanitized problem response shared by direct and HTTP clients.
type Error struct {
	Status int          `json:"status" description:"The HTTP status code of the response."`
	Code   string       `json:"code" description:"A stable identifier for the kind of problem."`
	Title  string       `json:"title" description:"A summary of the problem for a person."`
	Errors []FieldError `json:"errors,omitempty" description:"The fields or query parameters that caused the problem."`
	cause  error
}

// Error returns the approved diagnostic without datastore details.
func (e *Error) Error() string { return e.Title }

// Unwrap retains the cause for direct callers without including it in public diagnostics.
func (e *Error) Unwrap() error { return e.cause }

// readFailure preserves the cause without mutating a shared public error.
func readFailure[E any](err error) *Error {
	public := *translate[E](err).(*Error)
	public.cause = err
	return &public
}

// listFailure distinguishes an unavailable backing collection from an absent named offering.
func listFailure[E any](err error) error {
	public := readFailure[E](err)
	if public.Status == http.StatusNotFound {
		public.Status = http.StatusServiceUnavailable
		public.Code, public.Title = serviceUnavailableCode, "The service is temporarily unavailable."
	}
	return public
}

// namespaceFailure reports a namespace create by the service identity as a service failure.
func namespaceFailure[E any](err error) error {
	public := readFailure[E](err)
	if public.Status == http.StatusForbidden || public.Status == http.StatusUnauthorized {
		public.Status = http.StatusServiceUnavailable
		public.Code, public.Title = serviceUnavailableCode, "The service is temporarily unavailable."
	}
	return public
}

// projectionFailure keeps conversion details out of public diagnostics.
func projectionFailure(err error) error {
	public := problem(http.StatusInternalServerError, internalErrorCode, "The resource could not be returned.")
	public.cause = err
	return public
}

// problem constructs an error from diagnostics approved for public responses.
func problem(status int, code, title string) *Error {
	return &Error{Status: status, Code: code, Title: title}
}

// Invalid reports public input validation failures.
func Invalid(fields ...FieldError) error {
	e := problem(http.StatusBadRequest, invalidRequestCode, "The request is invalid.")
	e.Errors = fields
	return e
}

// Unauthorized returns the public 401 response for scope-resolution or datastore authentication failures.
func Unauthorized() error {
	return problem(http.StatusUnauthorized, unauthorizedCode, "Authentication is required.")
}

// Forbidden reports a denied operation without exposing policy details.
func Forbidden() error {
	return problem(http.StatusForbidden, forbiddenCode, "The operation is not permitted.")
}

// translate maps datastore failures to public errors and exposes only fields in the public JSON shape.
// Raw datastore messages and rejected values are never copied into public diagnostics.
func translate[E any](err error) error {
	if public, ok := errors.AsType[*Error](err); ok {
		return public
	}
	switch {
	case apierrors.IsForbidden(err):
		return Forbidden()
	case apierrors.IsUnauthorized(err):
		return Unauthorized()
	case apierrors.IsNotFound(err):
		return problem(http.StatusNotFound, notFoundCode, "The resource was not found.")
	case apierrors.IsAlreadyExists(err):
		return problem(http.StatusConflict, alreadyExistsCode, "The resource already exists.")
	case apierrors.IsResourceExpired(err):
		return problem(http.StatusGone, pageExpiredCode, "The page has expired.")
	case apierrors.IsConflict(err):
		return problem(http.StatusConflict, conflictCode, "The write conflicts with current state.")
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		e := problem(http.StatusUnprocessableEntity, invalidResourceCode, "The desired state is invalid.")
		var status apierrors.APIStatus
		if errors.As(err, &status) && status.Status().Details != nil {
			for _, cause := range status.Status().Details.Causes {
				if p, ok := publicPath[E](cause.Field); ok {
					e.Errors = append(e.Errors, FieldError{
						Field: p, Code: invalidCode, Message: "The field does not satisfy the resource schema.",
					})
				} else if fieldError, ok := admissionPolicyError[E](cause); ok {
					e.Errors = append(e.Errors, fieldError)
				}
			}
		}
		return e
	default:
		return problem(http.StatusServiceUnavailable, serviceUnavailableCode, "The service is temporarily unavailable.")
	}
}

// admissionPolicyDiagnostic is the approved diagnostic for one admission policy's denials.
type admissionPolicyDiagnostic struct {
	// denial is the fixed start of the policy's messageExpression. The API server reports configuration
	// and evaluation failures under the same policy name with other messages, which stay unmapped.
	denial string
	// fieldError.Field is a datastore path, mapped to the public JSON shape like a schema cause.
	fieldError FieldError
}

// admissionPolicyDiagnostics holds the approved diagnostic for each policy in config/admission/policies, by name.
var admissionPolicyDiagnostics = map[string]admissionPolicyDiagnostic{
	"unique-node-profile.service.nvke.nvidia.com": {
		denial: "node profile ",
		fieldError: FieldError{
			Field: "spec.tag", Code: invalidCode, Message: "Another node profile already publishes this profile and tag.",
		},
	},
}

// admissionPolicyError maps a ValidatingAdmissionPolicy denial to its approved diagnostic.
// The API server reports a denial as a cause with no field and the message
// "ValidatingAdmissionPolicy '<name>' [with binding '<binding>'] denied request: <message>".
func admissionPolicyError[E any](cause metav1.StatusCause) (FieldError, bool) {
	if cause.Field != "" {
		return FieldError{}, false
	}
	rest, ok := strings.CutPrefix(cause.Message, "ValidatingAdmissionPolicy '")
	if !ok {
		return FieldError{}, false
	}
	name, rest, ok := strings.Cut(rest, "'")
	if !ok {
		return FieldError{}, false
	}
	diagnostic, ok := admissionPolicyDiagnostics[name]
	if !ok {
		return FieldError{}, false
	}
	_, message, ok := strings.Cut(rest, " denied request: ")
	if !ok || !strings.HasPrefix(message, diagnostic.denial) {
		return FieldError{}, false
	}
	field, ok := publicPath[E](diagnostic.fieldError.Field)
	if !ok {
		return FieldError{}, false
	}
	fieldError := diagnostic.fieldError
	fieldError.Field = field
	return fieldError, true
}

// publicPath checks a datastore field against the public JSON type using a null-valued probe.
// Matching JSON names make a separate resource-specific error-path mapping unnecessary.
func publicPath[E any](path string) (string, bool) {
	if path == "metadata.name" || path == "metadata.uid" {
		return "/" + strings.ReplaceAll(path, ".", "/"), true
	}
	if !strings.HasPrefix(path, "spec.") {
		return "", false
	}
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '.' || r == '[' || r == ']' })
	var probe any
	for _, part := range slices.Backward(parts) {
		if _, err := strconv.Atoi(part); err == nil {
			probe = []any{probe}
		} else {
			probe = map[string]any{part: probe}
		}
	}
	data, err := json.Marshal(probe)
	var value E
	if err != nil {
		return "", false
	}
	invalid, err := strictjson.UnmarshalStrict(data, &value)
	if err != nil || len(invalid) != 0 {
		return "", false
	}
	for i := range parts {
		parts[i] = strings.NewReplacer("~", "~0", "/", "~1").Replace(parts[i])
	}
	return "/" + strings.Join(parts, "/"), true
}

// resourceVersionConflict distinguishes resourceVersion or UID precondition failures from field ownership conflicts.
func resourceVersionConflict(err error) bool {
	if !apierrors.IsConflict(err) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	if details := status.Status().Details; details != nil {
		for _, cause := range details.Causes {
			if cause.Type == metav1.CauseTypeFieldManagerConflict {
				return false
			}
		}
	}
	return true
}

// duplicateApply recognizes rejection of create-only apply against an existing resource.
// Only Create uses this narrow cause check. Other admission failures must retain their validation response.
func duplicateApply(err error) bool {
	if !apierrors.IsInvalid(err) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	causes := status.Status().Details.Causes
	return len(causes) == 1 &&
		causes[0].Field == "metadata.resourceVersion" &&
		causes[0].Type == metav1.CauseTypeFieldValueInvalid
}
