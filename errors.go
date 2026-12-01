package backend

import (
	"fmt"
	"net/http"
)

// Code is a stable, machine-readable reason a request was refused. The same
// codes are used by every Farther Shore backend SDK.
type Code string

// Codes raised when a request fails verification.
const (
	CodeMissingSignature       Code = "missing_signature"
	CodeMalformedSignature     Code = "malformed_signature"
	CodeUnknownKeyID           Code = "unknown_key_id"
	CodeJWKSUnavailable        Code = "jwks_unavailable"
	CodeBadSignature           Code = "bad_signature"
	CodeBodyHashMismatch       Code = "body_hash_mismatch"
	CodeRouteMismatch          Code = "route_mismatch"
	CodeClockSkew              Code = "clock_skew"
	CodeExpiredSignature       Code = "expired_signature"
	CodeReplayedNonce          Code = "replayed_nonce"
	CodeBodyTooLarge           Code = "body_too_large"
	CodeEnvironmentMismatch    Code = "environment_mismatch"
	CodeEnvironmentUnknown     Code = "environment_unknown"
	CodeMissingToken           Code = "missing_token"
	CodeInvalidToken           Code = "invalid_token"
	CodeContextUnverified      Code = "context_unverified"
	CodeMemberSubjectRequired  Code = "member_subject_required"
	CodeServiceSubjectRequired Code = "service_subject_required"
	CodeSurfaceNotAllowed      Code = "surface_not_allowed"
)

// Codes raised by this SDK about a request that did verify.
const (
	// CodeRouteUnknown means the signature is valid but this backend does not
	// serve the signed route, even after refreshing its configuration.
	CodeRouteUnknown Code = "route_unknown"
	// CodePrincipalRequired means the request is verified but carries no
	// caller, on a route that needs one.
	CodePrincipalRequired Code = "principal_required"
	// CodePermissionDenied means the caller lacks a required permission.
	CodePermissionDenied Code = "permission_denied"
	// CodeInvalidConfiguration is returned by [New] for an option that
	// cannot be honoured. It is never the answer to a request.
	CodeInvalidConfiguration Code = "invalid_configuration"
)

// Codes raised when usage passed to Report is malformed.
const (
	CodeInvalidMeterKey      Code = "invalid_meter_key"
	CodeInvalidMeterValue    Code = "invalid_meter_value"
	CodeInvalidUnitsConsumed Code = "invalid_units_consumed"
)

// Error is returned when a request fails verification, when a caller or
// permission is required and missing, or when the SDK cannot start. Code is
// stable; Status is the HTTP status to respond with.
//
// The middleware and [WriteError] turn it into the JSON body
// {"error": "<code>"} with that status.
type Error struct {
	Code    Code
	Status  int
	Message string
	// Details are extra string fields merged into the response body. A
	// route_unknown error names the routeId that was not served.
	Details map[string]string
	// RequiredPermission is the permission a permission_denied error was
	// raised for. It is not sent in the response.
	RequiredPermission string
}

// Error implements the error interface.
func (e *Error) Error() string {
	return fmt.Sprintf("farthershore: %s: %s", e.Code, e.Message)
}

// StatusForCode returns the HTTP status for a verification error code:
// 413 for body_too_large, 403 for surface_not_allowed and route_unknown, and
// 401 for every other code.
func StatusForCode(code Code) int {
	switch code {
	case CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeSurfaceNotAllowed, CodeRouteUnknown:
		return http.StatusForbidden
	default:
		return http.StatusUnauthorized
	}
}

func newError(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Status: StatusForCode(code), Message: fmt.Sprintf(format, args...)}
}

func newErrorStatus(code Code, status int, format string, args ...any) *Error {
	return &Error{Code: code, Status: status, Message: fmt.Sprintf(format, args...)}
}

// UsageError is returned by Report and the stream meter when the usage itself
// is malformed, or when it could not be recorded. Code is set for malformed
// input.
type UsageError struct {
	Code    Code
	Message string
}

// Error implements the error interface.
func (e *UsageError) Error() string {
	if e.Code == "" {
		return "farthershore: usage not recorded: " + e.Message
	}
	return fmt.Sprintf("farthershore: %s: %s", e.Code, e.Message)
}

func usageError(code Code, format string, args ...any) *UsageError {
	return &UsageError{Code: code, Message: fmt.Sprintf(format, args...)}
}
