package backend

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"strconv"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Request describes one inbound HTTP request to verify. The middleware in
// this package and the framework adapters fill it in; build one yourself only
// when integrating a framework that has no adapter.
type Request struct {
	Method string
	// Path is the request path exactly as it was sent: no host, no query, and
	// not percent-decoded.
	Path string
	// RawQuery is the query exactly as it was sent, without the leading "?".
	RawQuery string
	// Header returns the value of a request header and whether the header was
	// sent at all. Names are passed in lower case and must be matched without
	// regard to case.
	Header func(name string) (value string, present bool)
	// Body is the raw request body. Leave it nil when BodyExempt is true.
	Body []byte
	// BodyExempt says the body was not read because its content type is
	// exempt from hashing. See [BodyHashExempt].
	BodyExempt bool
	// Response lets usage reported before the response starts ride the
	// response headers. Without it, usage is delivered with a separate call.
	Response ResponseHeaders
}

// ResponseHeaders is the part of a framework's response that usage reporting
// needs. Implementations must be safe for concurrent use.
type ResponseHeaders interface {
	// Open reports whether response headers can still be set.
	Open() bool
	// Set sets the given response headers, replacing earlier values, and
	// reports whether it did. It must set all of them or none.
	Set(headers map[string]string) bool
}

// BodyHashExempt reports whether requests with this content type are verified
// without reading the body: text/event-stream, application/octet-stream and
// multipart/form-data. Matching ignores case and parameters such as a
// multipart boundary.
func BodyHashExempt(contentType string) bool { return wire.BodyHashExempt(contentType) }

// MaxBodyBytes is the largest request body that is hashed and buffered
// (10 MiB). A larger body is refused with body_too_large.
const MaxBodyBytes = wire.MaxBodyBytes

type verifier struct {
	environments  []EnvironmentLabel
	accepts       environmentAccepts
	serving       []EnvironmentSelector
	businessID    string
	backendIDs    map[string]bool
	routeIDs      map[string]bool
	policyVersion string
	clockSkew     int64
	replayWindow  int64

	keys    func(kid string) (ed25519.PublicKey, error)
	nonces  NonceStore
	limiter *refreshLimiter
	// refresh reloads the configuration. It runs only after the signature has
	// verified, so an unsigned request can never cause a platform call.
	refresh func() (*bootstrapResponse, error)
	age     func() (float64, bool)
	now     func() time.Time
	warn    func(string)
}

// signedHeaders are the request headers the gateway's signature covers.
type signedHeaders struct {
	signature, keyID, requestID string
	timestamp                   int64
	businessID, backendID       string
	environment, routeID        string
	policyVersion, bodyHash     string
	context                     string
}

// readSignedHeaders collects the signed headers, refusing a request that
// lacks any of them. The environment and policy version may be empty but
// must be present.
func readSignedHeaders(header func(string) (string, bool)) (signedHeaders, error) {
	get := func(name string) string {
		value, _ := header(name)
		return value
	}
	h := signedHeaders{
		signature: get(wire.HeaderSignature), keyID: get(wire.HeaderKeyID),
		requestID: get(wire.HeaderRequestID), businessID: get(wire.HeaderBusinessID),
		backendID: get(wire.HeaderBackendID), routeID: get(wire.HeaderRouteID),
		bodyHash: get(wire.HeaderBodyHash), context: get(wire.HeaderContext),
	}
	if h.signature == "" {
		return h, newError(CodeMissingSignature, "request is missing the x-fs-signature header")
	}
	var hasEnvironment, hasPolicyVersion bool
	h.environment, hasEnvironment = header(wire.HeaderEnvironmentID)
	h.policyVersion, hasPolicyVersion = header(wire.HeaderPolicyVersion)
	timestamp := get(wire.HeaderTimestamp)
	if h.keyID == "" || h.requestID == "" || timestamp == "" || h.businessID == "" ||
		h.backendID == "" || !hasEnvironment || !hasPolicyVersion || h.bodyHash == "" {
		return h, newError(CodeMalformedSignature, "request is missing one or more required x-fs-* headers")
	}
	var err error
	if h.timestamp, err = strconv.ParseInt(timestamp, 10, 64); err != nil {
		return h, newError(CodeMalformedSignature, "x-fs-timestamp is not an integer")
	}
	return h, nil
}

func (v *verifier) verify(ctx context.Context, req Request) (*Context, error) {
	if req.Header == nil {
		return nil, newError(CodeMissingSignature, "request is missing the x-fs-signature header")
	}
	h, err := readSignedHeaders(req.Header)
	if err != nil {
		return nil, err
	}
	signature, kid, requestID, timestamp := h.signature, h.keyID, h.requestID, h.timestamp
	businessID, backendID, environment := h.businessID, h.backendID, h.environment
	routeID, policyVersion, signedBodyHash := h.routeID, h.policyVersion, h.bodyHash
	if err := v.checkTimestamp(timestamp); err != nil {
		return nil, err
	}

	bodyHash, err := bodyHashOf(req)
	if err != nil {
		return nil, err
	}
	if signedBodyHash != bodyHash {
		return nil, newError(CodeBodyHashMismatch, "recomputed body hash does not match the signed x-fs-body-hash")
	}
	if v.businessID != "" && businessID != v.businessID {
		return nil, newError(CodeRouteMismatch, "signed business-id does not match this backend's business")
	}
	if len(v.backendIDs) > 0 && !v.backendIDs[backendID] {
		return nil, newError(CodeRouteMismatch, "signed backend-id is not one this deployment serves")
	}

	contextHeader := h.context
	canonical := wire.CanonicalString(wire.SigningInput{
		Method:        req.Method,
		Path:          req.Path,
		Query:         req.RawQuery,
		BodyHash:      bodyHash,
		RequestID:     requestID,
		Timestamp:     timestamp,
		BusinessID:    businessID,
		BackendID:     backendID,
		RouteID:       routeID,
		PolicyVersion: policyVersion,
		ContextHash:   wire.HashBody([]byte(contextHeader)),
		EnvironmentID: environment,
	})
	key, err := v.keys(kid)
	if err != nil {
		return nil, err
	}
	ok, err := wire.VerifyKey(canonical, signature, key)
	if err != nil {
		return nil, newError(CodeMalformedSignature, "x-fs-signature could not be decoded or verified")
	}
	if !ok {
		return nil, newError(CodeBadSignature, "Ed25519 signature verification failed")
	}

	var environmentID *string
	if environment != "" {
		environmentID = &environment
	}
	signed, err := signedContextOf(contextHeader, businessID)
	if err != nil {
		return nil, err
	}
	if signed != nil && !signed.environmentMatches(environmentID) {
		return nil, newError(CodeEnvironmentMismatch, "the signed context disagrees with the signed environment header")
	}
	if err := v.accepts.check(environmentID); err != nil {
		return nil, err
	}

	// The environment and route checks share one configuration refresh.
	var refreshed *bootstrapResponse
	var refreshErr error
	refreshDone := false
	refresh := func() (*bootstrapResponse, error) {
		if !refreshDone {
			refreshed, refreshErr = v.refresh()
			refreshDone = true
		}
		return refreshed, refreshErr
	}
	label, err := v.resolveEnvironment(environmentID, refresh)
	if err != nil {
		return nil, err
	}
	// The key serves this environment; the client may be set up for fewer.
	if !servesEnvironment(v.serving, label) {
		return nil, newError(CodeEnvironmentMismatch, "the request is for an environment this client is not set up to serve")
	}
	if err := v.checkRoute(routeID, policyVersion, refresh); err != nil {
		return nil, err
	}

	// The request id is consumed only now, so a request refused above can be
	// retried unchanged, and unsigned traffic cannot fill the store.
	seen, err := v.nonces.CheckAndRemember(ctx, requestID)
	if err != nil {
		return nil, newError(CodeReplayedNonce,
			"replay store is unavailable, refusing the request rather than skipping one-time-use enforcement: %v", err)
	}
	if seen {
		return nil, newError(CodeReplayedNonce, "x-fs-request-id has already been seen (replay)")
	}

	verified := &Context{
		Environment:   Environment{EnvironmentLabel: label, IsProduction: environmentID == nil},
		RequestID:     requestID,
		BusinessID:    businessID,
		BackendID:     backendID,
		RouteID:       routeID,
		PolicyVersion: policyVersion,
		SignedAt:      time.Unix(timestamp, 0).UTC(),
		BodyHash:      bodyHash,
	}
	if signed != nil {
		principal, ok := PrincipalFromContext(signed)
		if !ok {
			return nil, newError(CodeContextUnverified, "X-Fs-Context carried an invalid or incomplete consumer principal")
		}
		verified.Principal = principal
		verified.SignedContext = signed
		verified.Permissions = signed.Permissions
		verified.UnassignedProductPermissions = signed.UnassignedProductPermissions
		verified.Roles = signed.Roles
	}
	return verified, nil
}

func (v *verifier) checkTimestamp(timestamp int64) error {
	return checkTimestamp(v.now().Unix(), timestamp, v.replayWindow, v.clockSkew)
}

// checkTimestamp compares without subtracting the two times, so a timestamp
// at the edge of the integer range cannot wrap around into the window.
func checkTimestamp(now, timestamp, window, skew int64) error {
	switch {
	case timestamp >= now-window && timestamp <= now+window:
		return nil
	case timestamp >= now-window-skew && timestamp <= now+window+skew:
		return newError(CodeClockSkew, "x-fs-timestamp is outside the replay window but within clock-skew tolerance")
	default:
		return newError(CodeExpiredSignature, "x-fs-timestamp is outside the replay window")
	}
}

func bodyHashOf(req Request) (string, error) {
	switch {
	case req.BodyExempt:
		return wire.StreamingBodyHash, nil
	case len(req.Body) == 0:
		return wire.EmptyBodySHA256, nil
	case len(req.Body) > wire.MaxBodyBytes:
		return "", newError(CodeBodyTooLarge, "request body exceeds the %d-byte limit", wire.MaxBodyBytes)
	default:
		return wire.HashBody(req.Body), nil
	}
}

func signedContextOf(header, businessID string) (*SignedContext, error) {
	if header == "" {
		return nil, nil
	}
	signed, ok := DecodeContext(header)
	if !ok {
		return nil, newError(CodeContextUnverified, "X-Fs-Context payload could not be parsed as a cv=2 claim")
	}
	if signed.BusinessID != businessID {
		return nil, newError(CodeContextUnverified, "X-Fs-Context was minted for a different business than the signed request")
	}
	return signed, nil
}

func (a environmentAccepts) check(environmentID *string) error {
	if a.Production && a.AllNonProduction {
		return nil
	}
	if environmentID == nil {
		if a.Production {
			return nil
		}
		return newError(CodeEnvironmentMismatch, "the request is for production, which this secret key does not serve")
	}
	if a.AllNonProduction {
		return nil
	}
	for _, id := range a.NonProduction {
		if id == *environmentID {
			return nil
		}
	}
	return newError(CodeEnvironmentMismatch, "the request is for an environment this secret key does not serve")
}

func findEnvironment(labels []EnvironmentLabel, id *string) (EnvironmentLabel, bool) {
	for _, label := range labels {
		if (label.ID == nil) == (id == nil) && (id == nil || *label.ID == *id) {
			return label, true
		}
	}
	return EnvironmentLabel{}, false
}

func (v *verifier) resolveEnvironment(id *string, refresh func() (*bootstrapResponse, error)) (EnvironmentLabel, error) {
	if label, ok := findEnvironment(v.environments, id); ok {
		return label, nil
	}
	key := "environment:production"
	if id != nil {
		key = "environment:" + *id
	}
	if v.limiter.tryAcquire(key) {
		if fresh, err := refresh(); err == nil && fresh != nil {
			if label, ok := findEnvironment(fresh.Environments, id); ok {
				return label, nil
			}
		}
	}
	return EnvironmentLabel{}, newError(CodeEnvironmentUnknown, "the signed environment is unknown after bootstrap refresh")
}

// checkRoute refuses a route this backend does not serve. A newly released
// route reaches the gateway before this process next refreshes its
// configuration, so an unknown route (or a changed policy version) triggers
// one rate-limited refresh before the request is refused.
func (v *verifier) checkRoute(routeID, policyVersion string, refresh func() (*bootstrapResponse, error)) error {
	if routeID == "" {
		return nil
	}
	known := v.routeIDs
	stale := policyVersion != "" && policyVersion != v.policyVersion
	if known[routeID] && !stale {
		return nil
	}
	key := "route:" + routeID
	if known[routeID] {
		key = "policy:" + policyVersion
	}
	if v.limiter.tryAcquire(key) {
		fresh, err := refresh()
		switch {
		case err != nil:
			v.warn(fmt.Sprintf("route-set refresh failed while resolving route %q: %v", routeID, err))
		case fresh != nil:
			known = fresh.routeSet
		}
	}
	if known[routeID] {
		return nil
	}
	age := "<unknown>"
	if seconds, ok := v.age(); ok {
		age = strconv.Itoa(int(seconds+0.5)) + "s"
	}
	v.warn(fmt.Sprintf("signed route-id %q is not served by this backend (signed policyVersion=%s, cached policyVersion=%s, bootstrap age=%s)",
		routeID, orDefault(policyVersion, "<none>"), orDefault(v.policyVersion, "<unknown>"), age))
	return &Error{
		Code:    CodeRouteUnknown,
		Status:  StatusForCode(CodeRouteUnknown),
		Message: fmt.Sprintf("signed route-id %q is not served by this backend", routeID),
		Details: map[string]string{"routeId": routeID},
	}
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
