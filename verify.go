package backend

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Request describes one inbound HTTP request to verify. The middleware in
// this package and the framework adapters fill it in; build one yourself only
// when integrating a framework that has no adapter. The SDK keeps Method,
// Path and the header values it reads until the request's usage and events
// are delivered, which can be after the handler has returned: pass copies
// when the framework reuses its buffers.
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

	// checked is what [Client.CheckSignature] proved, so [Client.VerifyRequest]
	// does not verify the same signature twice.
	checked *checkedSignature
}

// checkedSignature is the request a signature was proven for. A request that
// differs from it in any signed part is verified from scratch.
type checkedSignature struct {
	method, path, rawQuery string
	headers                signedHeaders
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

// ResponseHeaderRemover is implemented by a [ResponseHeaders] that can also
// take headers back while they are still open. [Context.Abandon] uses it to
// drop the usage it had attached when the handler failed. A response without
// it keeps the headers it was given.
type ResponseHeaderRemover interface {
	// Unset removes the named response headers and reports whether it did.
	Unset(names ...string) bool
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
	identity     deploymentIdentity
	environments []EnvironmentLabel
	accepts      environmentAccepts
	serving      EnvironmentSelector
	// resolved is whether the platform looked serving's name up.
	resolved      bool
	routeIDs      map[string]bool
	policyVersion string

	// keyID is the id of this client's own secret key.
	keyID   string
	roots   []wire.Root
	nonces  NonceStore
	limiter *refreshLimiter
	// refresh reloads the configuration. It runs only after the signature has
	// verified, so an unsigned request can never cause a platform call.
	refresh func(context.Context) (*bootstrapSnapshot, error)
	// briefly is refresh for a request the cached configuration can serve too.
	briefly func(context.Context) (*bootstrapSnapshot, error)
	age     func() (float64, bool)
	now     func() time.Time
	warn    func(string)
}

// signedHeaders are the request headers the gateway's signature covers, with
// the signature and its certificate.
type signedHeaders struct {
	signature, certificate string
	request                wire.SignedRequest
	context                string
}

// readSignedHeaders collects the signed headers, refusing a request that
// lacks any of them or has one no signature could cover. The environment and
// policy version may be empty but must be present.
func readSignedHeaders(header func(string) (string, bool)) (signedHeaders, error) {
	if header == nil {
		header = func(string) (string, bool) { return "", false }
	}
	get := func(name string) string {
		value, _ := header(name)
		return value
	}
	h := signedHeaders{
		signature: get(wire.HeaderSignature), certificate: get(wire.HeaderCertificate), context: get(wire.HeaderContext),
		request: wire.SignedRequest{
			RequestID: get(wire.HeaderRequestID), BusinessID: get(wire.HeaderBusinessID),
			BackendID: get(wire.HeaderBackendID), RouteID: get(wire.HeaderRouteID),
			BodyHash: get(wire.HeaderBodyHash), ReportURL: get(wire.HeaderReportURL),
		},
	}
	if h.signature == "" {
		return h, newError(ErrorCodeMissingSignature, "request is missing the %s header", wire.HeaderSignature)
	}
	signed := &h.request
	var hasEnvironment, hasPolicyVersion bool
	signed.EnvironmentID, hasEnvironment = header(wire.HeaderEnvironmentID)
	signed.PolicyVersion, hasPolicyVersion = header(wire.HeaderPolicyVersion)
	keyIDs, timestamp, epoch := get(wire.HeaderKeyIDs), get(wire.HeaderTimestamp), get(wire.HeaderEnvironmentEpoch)
	incomplete := slices.Contains([]string{
		h.certificate, keyIDs, epoch, timestamp, signed.ReportURL,
		signed.RequestID, signed.BusinessID, signed.BackendID, signed.BodyHash,
	}, "")
	if incomplete || !hasEnvironment || !hasPolicyVersion {
		return h, newError(ErrorCodeMalformedSignature, "request is missing one or more required %s* headers", wire.HeaderPrefix)
	}
	var okTimestamp, okEpoch, okKeyIDs bool
	signed.Timestamp, okTimestamp = wire.ParseInteger(timestamp)
	signed.EnvironmentEpoch, okEpoch = wire.ParseInteger(epoch)
	signed.KeyIDs, okKeyIDs = wire.ParseKeyIDs(keyIDs)
	if !okTimestamp || !okEpoch || !okKeyIDs {
		return h, newError(ErrorCodeMalformedSignature, "%s, %s or %s is malformed",
			wire.HeaderTimestamp, wire.HeaderEnvironmentEpoch, wire.HeaderKeyIDs)
	}
	return h, nil
}

// checkSignature proves the gateway signed exactly this request, for this
// client's key. It uses nothing but the request and what the client already
// holds.
func (v *verifier) checkSignature(req Request, bodyHash string, h signedHeaders) (signedHeaders, error) {
	if h.request.BusinessID != v.identity.businessID {
		return h, newError(ErrorCodeRouteMismatch, "signed business-id does not match this backend's business")
	}
	h.request.Method, h.request.Path, h.request.Query = req.Method, req.Path, req.RawQuery
	h.request.ContextHash = wire.HashBody([]byte(h.context))
	if checked := req.checked; checked != nil && checked.covers(req, h) {
		// The signature over these headers is already proven. It covers the
		// signed body hash, so what is left is that the body matches it, and
		// that the request did not go stale while its body arrived.
		if refusal := wire.StillCurrent(h.certificate, h.request.Timestamp, v.now()); refusal != wire.Accepted {
			return h, refuseSignature(refusal, req.RawQuery)
		}
		if bodyHash != h.request.BodyHash {
			return h, refuseSignature(wire.BodyHashMismatch, req.RawQuery)
		}
		return h, nil
	}
	refusal := wire.VerifyRequest(h.request, wire.Proof{
		Signature: h.signature, Certificate: h.certificate, BodyHash: bodyHash,
		KeyID: v.keyID, Roots: v.roots, Now: v.now(),
	})
	if refusal != wire.Accepted {
		return h, refuseSignature(refusal, req.RawQuery)
	}
	return h, nil
}

// covers reports whether the proven signature is for exactly this request.
func (c *checkedSignature) covers(req Request, h signedHeaders) bool {
	return c.method == req.Method && c.path == req.Path && c.rawQuery == req.RawQuery &&
		c.headers.signature == h.signature && c.headers.certificate == h.certificate &&
		c.headers.context == h.context && reflect.DeepEqual(c.headers.request, h.request)
}

func (v *verifier) verify(ctx context.Context, req Request, h signedHeaders) (*Context, error) {
	bodyHash, err := bodyHashOf(req)
	if err != nil {
		return nil, err
	}
	h, err = v.checkSignature(req, bodyHash, h)
	if err != nil {
		return nil, err
	}
	request := h.request

	var environmentID *string
	if request.EnvironmentID != "" {
		environmentID = &request.EnvironmentID
	}
	signed, err := signedContextOf(h.context, request.BusinessID)
	if err != nil {
		return nil, err
	}
	if signed != nil && !signed.environmentMatches(environmentID) {
		return nil, newError(ErrorCodeEnvironmentMismatch, "the signed context disagrees with the signed environment header")
	}
	if err := v.identity.check(request.BackendID, environmentID, request.EnvironmentEpoch); err != nil {
		return nil, err
	}
	if refused := v.accepts.check(environmentID); refused != nil {
		return nil, refused
	}

	// The environment and route checks share one configuration refresh.
	shared := &sharedRefresh{limiter: v.limiter}
	label, err := v.resolveEnvironment(ctx, environmentID, shared)
	if err != nil {
		return nil, err
	}
	// The key serves this environment; the client may be set up for another.
	if !v.serving.serves(label, v.environments, v.resolved) {
		return nil, newError(ErrorCodeEnvironmentMismatch, "the request is for an environment this client is not set up to serve")
	}
	if err := v.checkRoute(ctx, request.RouteID, request.PolicyVersion, shared); err != nil {
		return nil, err
	}

	// The request id is consumed only now, so a request refused above can be
	// retried unchanged, and unsigned traffic cannot fill the store.
	seen, err := v.nonces.CheckAndRemember(ctx, request.RequestID)
	if err != nil {
		return nil, newError(ErrorCodeReplayedNonce,
			"replay store is unavailable, refusing the request rather than skipping one-time-use enforcement: %w", err)
	}
	if seen {
		return nil, newError(ErrorCodeReplayedNonce, "%s has already been seen (replay)", wire.HeaderRequestID)
	}

	verified := &Context{
		Environment:      Environment{EnvironmentLabel: label, IsProduction: environmentID == nil},
		RequestID:        request.RequestID,
		BusinessID:       request.BusinessID,
		BackendID:        request.BackendID,
		RouteID:          request.RouteID,
		PolicyVersion:    request.PolicyVersion,
		SignedAt:         time.Unix(request.Timestamp, 0).UTC(),
		BodyHash:         request.BodyHash,
		ReportURL:        request.ReportURL,
		EnvironmentEpoch: request.EnvironmentEpoch,
	}
	if signed != nil {
		principal, ok := PrincipalFromContext(signed)
		if !ok {
			return nil, newError(ErrorCodeContextUnverified, "%s carried an invalid or incomplete consumer principal", wire.HeaderContext)
		}
		verified.Principal = principal
		verified.SignedContext = signed
		verified.Permissions = signed.Permissions
		verified.UnassignedProductPermissions = signed.UnassignedProductPermissions
		verified.Roles = signed.Roles
	}
	return verified, nil
}

// sharedRefresh is the one configuration refresh a request may cause. Once it
// has happened, a later check reads its result without asking the limiter
// again.
type sharedRefresh struct {
	limiter *refreshLimiter

	done     bool
	snapshot *bootstrapSnapshot
	err      error
}

// get returns the refreshed configuration. ok is false when the limiter does
// not allow a refresh for key now. An outage is not an error while the cached
// configuration is usable, so an error means that nothing may be served.
func (r *sharedRefresh) get(
	ctx context.Context, key string, load func(context.Context) (*bootstrapSnapshot, error),
) (snapshot *bootstrapSnapshot, ok bool, err error) {
	if !r.done {
		if !r.limiter.tryAcquire(key) {
			return nil, false, nil
		}
		r.snapshot, r.err = load(ctx)
		r.done = true
	}
	return r.snapshot, true, r.err
}

func bodyHashOf(req Request) (string, error) {
	switch {
	case req.BodyExempt:
		return wire.StreamingBodyHash, nil
	case len(req.Body) == 0:
		return wire.EmptyBodySHA256, nil
	case len(req.Body) > wire.MaxBodyBytes:
		return "", newError(ErrorCodeBodyTooLarge, "request body exceeds the %d-byte limit", wire.MaxBodyBytes)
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
		return nil, newError(ErrorCodeContextUnverified, "%s payload could not be parsed as a cv=2 claim", wire.HeaderContext)
	}
	if signed.BusinessID != businessID {
		return nil, newError(ErrorCodeContextUnverified, "%s was minted for a different business than the signed request", wire.HeaderContext)
	}
	return signed, nil
}

func (a environmentAccepts) check(environmentID *string) *Error {
	if a.Production && a.AllNonProduction {
		return nil
	}
	if environmentID == nil {
		if a.Production {
			return nil
		}
		return newError(ErrorCodeEnvironmentMismatch, "the request is for production, which this secret key does not serve")
	}
	if a.AllNonProduction {
		return nil
	}
	for _, id := range a.NonProduction {
		if id == *environmentID {
			return nil
		}
	}
	return newError(ErrorCodeEnvironmentMismatch, "the request is for an environment this secret key does not serve")
}

func findEnvironment(labels []EnvironmentLabel, id *string) (EnvironmentLabel, bool) {
	for _, label := range labels {
		if (label.ID == nil) == (id == nil) && (id == nil || *label.ID == *id) {
			return label, true
		}
	}
	return EnvironmentLabel{}, false
}

func (v *verifier) resolveEnvironment(ctx context.Context, id *string, refresh *sharedRefresh) (EnvironmentLabel, error) {
	if label, ok := findEnvironment(v.environments, id); ok {
		return label, nil
	}
	// A client that serves one environment has nothing new to learn.
	if !v.identity.oneEnvironment {
		key := environmentRefresh + string(EnvironmentKindProduction)
		if id != nil {
			key = environmentRefresh + *id
		}
		fresh, ok, err := refresh.get(ctx, key, v.refresh)
		if err != nil {
			return EnvironmentLabel{}, err
		}
		if ok {
			if label, ok := findEnvironment(fresh.config.Environments, id); ok {
				v.environments = fresh.config.Environments
				return label, nil
			}
		}
	}
	return EnvironmentLabel{}, newError(ErrorCodeEnvironmentUnknown, "the signed environment is unknown after bootstrap refresh")
}

// Prefixes of the refresh limiter's keys: what an unknown id was for.
const (
	environmentRefresh = "environment:"
	routeRefresh       = "route:"
	policyRefresh      = "policy:"
)

// checkRoute refuses a route this backend does not serve. A newly released
// route reaches the gateway before this process next refreshes its
// configuration, so an unknown route (or a changed policy version) triggers
// one rate-limited refresh before the request is refused. A known route waits
// for it only briefly, since it can be served either way.
func (v *verifier) checkRoute(ctx context.Context, routeID, policyVersion string, refresh *sharedRefresh) error {
	if routeID == "" {
		return nil
	}
	known := v.routeIDs
	stale := policyVersion != "" && policyVersion != v.policyVersion
	if known[routeID] && !stale {
		return nil
	}
	key, load := routeRefresh+routeID, v.refresh
	if known[routeID] {
		key, load = policyRefresh+policyVersion, v.briefly
	}
	fresh, ok, err := refresh.get(ctx, key, load)
	if err != nil {
		return err
	}
	if ok {
		known = fresh.config.routeSet
	}
	if known[routeID] {
		return nil
	}
	age := "<unknown>"
	if seconds, ok := v.age(); ok {
		age = strconv.Itoa(int(seconds+0.5)) + "s"
	}
	safeWarn(v.warn, fmt.Sprintf("signed route-id %q is not served by this backend (signed policyVersion=%s, cached policyVersion=%s, bootstrap age=%s)",
		routeID, orDefault(policyVersion, "<none>"), orDefault(v.policyVersion, "<unknown>"), age))
	refused := newError(ErrorCodeRouteUnknown, "signed route-id %q is not served by this backend", routeID)
	refused.Details = map[string]string{wire.FieldRouteID: routeID}
	return refused
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
