package backend

import (
	"errors"
	"fmt"
)

// Every error this SDK returns is one of four types, each with a typed
// [ErrorCode] where it has one:
//
//   - [*Error]: a request is refused, a caller or permission is missing, or
//     the client cannot start. Status is the HTTP status to answer with.
//   - [*UsageError]: usage passed to [Context.Report] or a [StreamMeter] is
//     malformed.
//   - [*ReportError]: usage was well formed but was not recorded.
//   - [*WebhookVerificationError]: [VerifyWebhook] did not accept a delivery.
//
// Match a type with [errors.As], and an [*Error] code with [errors.Is]:
//
//	errors.Is(err, &backend.Error{Code: backend.ErrorCodePermissionDenied})

// Error is returned when a request fails verification, when a caller or
// permission is required and missing, or when the SDK cannot start. Code is
// stable; Status is the HTTP status to respond with, from [StatusForCode],
// and is 0 for a code that is never an HTTP answer.
//
// The middleware and [WriteError] turn it into the JSON body
// {"error": "<code>"} with that status.
type Error struct {
	Code    ErrorCode
	Status  int
	Message string
	// Details are extra string fields merged into the response body. A
	// route_unknown error names the routeId that was not served, and a refused
	// signature may carry a [SignatureRefusalReason] as its reason.
	Details map[string]string
	// RequiredPermission is the permission a permission_denied error was
	// raised for. It is not sent in the response.
	RequiredPermission string

	cause error
}

// Error implements the error interface.
func (e *Error) Error() string {
	return fmt.Sprintf("farthershore: %s: %s", e.Code, e.Message)
}

// Unwrap returns the error that caused this one, such as a network error
// while loading the client's configuration, or nil.
func (e *Error) Unwrap() error { return e.cause }

// Is reports whether target is an [*Error] with the same code, so
// errors.Is(err, &backend.Error{Code: backend.ErrorCodeRouteUnknown}) matches
// any route_unknown error.
func (e *Error) Is(target error) bool {
	other, ok := target.(*Error)
	return ok && other != nil && other.Code == e.Code
}

// newError builds an [*Error] whose status comes from [StatusForCode]. A %w
// verb in format records its operand as the cause.
func newError(code ErrorCode, format string, args ...any) *Error {
	wrapped := fmt.Errorf(format, args...)
	status, _ := StatusForCode(code)
	return &Error{Code: code, Status: status, Message: wrapped.Error(), cause: errors.Unwrap(wrapped)}
}

// UsageError is returned by Report and the stream meter when the usage itself
// is malformed. Code says what is wrong.
type UsageError struct {
	Code    ErrorCode
	Message string

	cause error
}

// Error implements the error interface.
func (e *UsageError) Error() string {
	return fmt.Sprintf("farthershore: %s: %s", e.Code, e.Message)
}

// Unwrap returns the error that caused this one, or nil.
func (e *UsageError) Unwrap() error { return e.cause }

// usageError builds a [*UsageError]. A %w verb in format records its operand
// as the cause.
func usageError(code ErrorCode, format string, args ...any) *UsageError {
	wrapped := fmt.Errorf(format, args...)
	return &UsageError{Code: code, Message: wrapped.Error(), cause: errors.Unwrap(wrapped)}
}
