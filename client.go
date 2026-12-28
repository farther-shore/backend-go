package backend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

const (
	// finishDeadline bounds usage delivered after a handler has returned.
	finishDeadline = postStreamDeliveryTimeout
)

// Keys of the attributes the client logs with.
const (
	logKeyRequestID = "request_id"
	logKeyRouteID   = "route_id"
	logKeyWebhookID = "webhook_id"
	logKeyEventType = "event_type"
	logKeyError     = "error"
	logKeyCode      = "code"
	logKeyReason    = "reason"
	logKeyMessage   = "message"
)

// Client verifies requests and reports usage for one backend. Create one
// with [New] and share it: it is safe for concurrent use.
type Client struct {
	secretKey string
	// secretKeySet records that [WithSecretKey] was given, so an explicitly
	// empty key is refused instead of replaced by the environment's.
	secretKeySet bool
	apiURL       string
	instanceID   string
	http         *http.Client
	nonces       NonceStore
	// sharedNonces records that the nonce store was passed in, so it is the
	// one every replica shares.
	sharedNonces bool
	logger       *slog.Logger
	now          func() time.Time

	bootstrap *bootstrapClient
	limiter   *refreshLimiter

	// roots are the platform roots signatures are checked against, and keyID
	// is the id signatures name this client's secret key by.
	roots []wire.Root
	keyID string

	retryDelays []time.Duration
	pending     deliveries

	webhooks webhookConfig

	// backendTarget and environment name the one deployment this client is
	// bound to. environment alone limits the client to that environment; its
	// zero value is no limit.
	backendTarget string
	environment   EnvironmentSelector
	// basePath is the prefix the app receives and the gateway does not sign.
	basePath  string
	configErr error
}

// Option configures a [Client].
type Option func(*Client)

// WithSecretKey sets the secret key. Without it, [New] reads the
// [SecretKeyEnv] environment variable.
func WithSecretKey(key string) Option {
	return func(c *Client) {
		c.secretKey = key
		c.secretKeySet = true
	}
}

// WithAPIURL sets the Farther Shore API base URL. The default is the
// production API. It is read from code only, never from the environment.
func WithAPIURL(url string) Option { return func(c *Client) { c.apiURL = url } }

// WithHTTPClient sets the HTTP client used to call the Farther Shore API.
// The default is [http.DefaultClient]. Every call carries its own deadline.
func WithHTTPClient(client *http.Client) Option { return func(c *Client) { c.http = client } }

// WithNonceStore sets where accepted request ids are remembered. The default
// is in memory, which protects a single process from replays. Use a shared
// store when running several replicas.
func WithNonceStore(store NonceStore) Option {
	return func(c *Client) { c.nonces, c.sharedNonces = store, store != nil }
}

// WithLogger sets the logger the client writes to: warnings, such as a signed
// request for a route this backend does not serve, a request that was refused,
// or usage that could not be delivered, and errors, such as a webhook handler or
// [WebhookStore] that failed. The default is [slog.Default]. Pass
// slog.New(slog.DiscardHandler) to discard them.
func WithLogger(logger *slog.Logger) Option {
	return func(c *Client) {
		if logger == nil {
			c.configErr = newError(ErrorCodeInvalidConfiguration,
				"WithLogger needs a logger; pass slog.New(slog.DiscardHandler) to discard the client's logs")
			return
		}
		c.logger = logger
	}
}

// WithInstanceID names this process in the health status it reports.
func WithInstanceID(id string) Option { return func(c *Client) { c.instanceID = id } }

// New returns a client. Every option is set in code. The one value read from
// the environment is the secret key, from [SecretKeyEnv], and only when
// [WithSecretKey] is not given.
//
// New makes no network call. The client loads its configuration on the first
// request; call [Client.Ready] at startup to load it eagerly and fail fast.
func New(options ...Option) (*Client, error) {
	c := &Client{
		apiURL:      wire.DefaultAPIURL,
		http:        http.DefaultClient,
		logger:      slog.Default(),
		now:         time.Now,
		limiter:     newRefreshLimiter(),
		roots:       wireRoots(PinnedPlatformRoots()),
		retryDelays: []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond},
	}
	for _, option := range options {
		option(c)
	}
	if c.configErr != nil {
		return nil, c.configErr
	}
	if c.backendTarget != "" && c.environment.kind == 0 {
		return nil, newError(ErrorCodeInvalidConfiguration,
			"WithBackend needs WithEnvironment beside it: together they name the one deployment this client serves")
	}
	if !c.secretKeySet {
		c.secretKey = os.Getenv(SecretKeyEnv)
	}
	if c.secretKey == "" {
		return nil, newError(ErrorCodeMissingToken, "%s is required", SecretKeyEnv)
	}
	if !wire.IsSecretKey(c.secretKey) {
		return nil, newError(ErrorCodeInvalidToken, "%s must start with %s or %s",
			SecretKeyEnv, wire.SecretKeyLivePrefix, wire.SecretKeyTestPrefix)
	}
	if c.apiURL == "" {
		c.apiURL = wire.DefaultAPIURL
	}
	c.apiURL = strings.TrimRight(c.apiURL, "/")
	if c.nonces == nil {
		c.nonces = NewMemoryNonceStore()
	}
	c.keyID = wire.SecretKeyID(c.secretKey)
	request := map[string]any{wire.FieldSDKVersion: Version, wire.FieldSDKLanguage: wire.SDKLanguage}
	if c.instanceID != "" {
		request[wire.FieldInstanceID] = c.instanceID
	}
	if c.backendTarget != "" {
		request[wire.FieldTarget] = map[string]string{
			wire.FieldBackend: c.backendTarget, wire.FieldEnvironment: c.environment.target(),
		}
	}
	body, _ := json.Marshal(request)
	c.bootstrap = &bootstrapClient{
		secretKey: c.secretKey,
		endpoint:  c.apiURL + wire.BootstrapPath,
		request:   body,
		http:      c.http,
		now:       c.now,
		hasTarget: c.backendTarget != "",

		dueDeadline: refreshDeadline,
	}
	return c, nil
}

// ReplayProtection says how far replay protection reaches:
// [ReplayModeSingleInstance] with the default in-memory store, which covers
// this process only, or [ReplayModeShared] with a store passed to
// [WithNonceStore], which covers every replica that shares it.
func (c *Client) ReplayProtection() ReplayMode {
	if c.sharedNonces {
		return ReplayModeShared
	}
	return ReplayModeSingleInstance
}

// Ready loads the client's configuration and tells the platform this process
// is ready to serve. Calling it is optional; it turns a bad secret key into a
// startup error instead of a failure on the first request. It returns when ctx
// ends, even if the configuration has not loaded by then.
//
// Use [Client.ReadyWithRoutes] to also check the routes this process serves.
func (c *Client) Ready(ctx context.Context) error {
	if _, err := c.bootstrap.get(ctx); err != nil {
		return err
	}
	c.reportHealth(ctx, wire.HealthReady)
	return nil
}

// IsReady reports whether the client has loaded its configuration, which it
// needs before it can verify a request. Use it for a readiness probe: a
// replica that is not ready refuses every request.
func (c *Client) IsReady() bool { return c.bootstrap.hasCache() }

// Shutdown waits for usage and analytics events still being delivered, then
// tells the platform this process is stopping. Call it after the HTTP server
// has shut down. It returns ctx's error if ctx ends first.
func (c *Client) Shutdown(ctx context.Context) error {
	// A delivery can start while this waits, so wait until none is left.
	for {
		waited, err := c.pending.wait(ctx)
		if err != nil {
			return err
		}
		if waited == 0 {
			break
		}
	}
	c.reportHealth(ctx, wire.HealthStopping)
	return nil
}

// Flush waits for the usage and analytics events being delivered when it is
// called, and for none that start later, so a handler never waits for what
// another request sends. It leaves the client open, so it can be called after
// every request. Use it on a host that freezes or stops the process once a
// response is sent, as the last step before returning: it does not wait for
// the response, so it is safe inside a handler. It returns ctx's error if ctx
// ends first; the deliveries carry on regardless.
func (c *Client) Flush(ctx context.Context) error {
	_, err := c.pending.wait(ctx)
	return err
}

// spawnDelivery registers work synchronously, including its batching window.
func (c *Client) spawnDelivery(run func() func()) {
	end := c.pending.begin()
	go func() {
		warn := run()
		end()
		if warn != nil {
			warn()
		}
	}()
}

func (c *Client) reportHealth(ctx context.Context, status string) {
	payload := map[string]string{wire.FieldStatus: status}
	if c.instanceID != "" {
		payload[wire.FieldInstanceID] = c.instanceID
	}
	// Best effort: a health report that fails never stops the process.
	_ = c.postRuntime(ctx, wire.HealthPath, payload)
}

// postRuntime tells the platform something about this process.
func (c *Client) postRuntime(ctx context.Context, path string, payload any) error {
	body, err := marshalJSON(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, runtimeReportDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(wire.HeaderAuthorization, wire.BearerPrefix+c.secretKey)
	req.Header.Set(wire.HeaderContentType, wire.ContentTypeJSON)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("the platform returned HTTP %d", res.StatusCode)
	}
	return nil
}

// CheckSignature proves, from the headers alone, that the gateway signed this
// request for this client's key and business and that the signature has not
// expired. It reads no body, so an adapter runs it before it buffers one: a
// sender with no valid signature then costs nothing but its headers. req.Body
// is not looked at.
//
// It is the first half of [Client.VerifyRequest], which must still run with
// the body and does not repeat the work done here. [Client.VerifyHTTP] calls
// both.
func (c *Client) CheckSignature(ctx context.Context, req *Request) error {
	// A request that lacks a signature is refused before the configuration
	// loads, so it never causes a call to the platform.
	headers, err := readSignedHeaders(req.Header)
	if err != nil {
		return err
	}
	snapshot, err := c.bootstrap.get(ctx)
	if err != nil {
		return err
	}
	if headers.request.BusinessID != snapshot.identity.businessID {
		return newError(ErrorCodeRouteMismatch, "signed business-id does not match this backend's business")
	}
	path := c.PublicPath(req.Path)
	signed := headers.request
	signed.Method, signed.Path, signed.Query = req.Method, path, req.RawQuery
	signed.ContextHash = wire.HashBody([]byte(headers.context))
	refusal := wire.VerifyRequest(signed, wire.Proof{
		Signature: headers.signature, Certificate: headers.certificate, BodyHash: signed.BodyHash,
		KeyID: c.keyID, Roots: c.roots, Now: c.now(),
	})
	if refusal != wire.Accepted {
		return refuseSignature(refusal, req.RawQuery)
	}
	headers.request = signed
	req.checked = &checkedSignature{method: req.Method, path: path, rawQuery: req.RawQuery, headers: headers}
	return nil
}

// VerifyRequest verifies that a request was signed by the gateway and has not
// been changed or replayed. Every failure returns an [*Error]; there is no
// way for an unverified request to produce a [Context].
//
// Most backends use [Client.Middleware] or a framework adapter, which call
// this for you.
func (c *Client) VerifyRequest(ctx context.Context, req Request) (*Context, error) {
	// A request that lacks a signature is refused before the configuration
	// loads, so it never causes a call to the platform.
	headers, err := readSignedHeaders(req.Header)
	if err != nil {
		return nil, err
	}
	snapshot, err := c.bootstrap.get(ctx)
	if err != nil {
		return nil, err
	}
	config := snapshot.config
	req.Path = c.PublicPath(req.Path)
	v := &verifier{
		identity:      snapshot.identity,
		environments:  config.Environments,
		accepts:       config.accepts(),
		serving:       c.environment,
		resolved:      c.backendTarget != "",
		routeIDs:      config.routeSet,
		policyVersion: config.PolicyVersion,
		keyID:         c.keyID,
		roots:         c.roots,
		nonces:        c.nonces,
		limiter:       c.limiter,
		refresh:       c.bootstrap.refresh,
		briefly:       c.bootstrap.refreshBriefly,
		age:           c.bootstrap.ageSeconds,
		now:           c.now,
		warn:          func(message string) { c.logger.Warn(message) },
	}
	verified, err := v.verify(ctx, req, headers)
	if err != nil {
		return nil, err
	}
	verified.client = c
	verified.reporter = c.reporterFor(verified, req.Method, req.Path, req.Response)
	metering := config.Metering
	if metering.hasPostStreamRouteIDs && !slices.Contains(metering.PostStreamRouteIDs, verified.RouteID) {
		verified.streamWarning = "this route does not declare post-stream billing, so usage reported after the " +
			"response starts is not recorded; add postStream: true to the route's metering"
	}
	return verified, nil
}

// reporterFor returns the reporter of a verified request: what carries its
// usage and its tracked events to the platform.
func (c *Client) reporterFor(verified *Context, method, path string, response ResponseHeaders) *reporter {
	// Empty when the request names no customer: it then records no event.
	subscriberID := ""
	if verified.SignedContext != nil {
		subscriberID = verified.SignedContext.SubscriberID
	}
	return &reporter{
		spawn:        c.spawnDelivery,
		eventFactory: eventFactory{customer: &subscriberID},
		onWarn:       func(message string) { c.warnRequest(verified, message) },
		secretKey:    c.secretKey,
		method:       method,
		path:         path,
		response:     response,
		deliver: func(ctx context.Context, measurements []measurement, units map[string]string) error {
			return c.deliverPostStream(ctx, verified, measurements, units)
		},
		postEvents: func(ctx context.Context, events []productEvent) error {
			return c.sendRequestEvents(ctx, verified, subscriberID, events)
		},
	}
}

// warnRequest logs a warning about one verified request.
func (c *Client) warnRequest(verified *Context, message string) {
	c.logger.Warn(message, slog.String(logKeyRequestID, verified.RequestID), slog.String(logKeyRouteID, verified.RouteID))
}

// LogRefusal logs a request that did not verify, as one warning with the
// error's code, its reason when it has one, and its message. The caller sees
// only the code and reason, so this is where to find out what was wrong.
//
// The middleware and the framework adapters call it after they have answered;
// call it yourself only when integrating a framework that has no adapter. It
// never logs a header's value, a key or a body.
func (c *Client) LogRefusal(err error) {
	code, attributes := ErrorCodeInternalError, []any{}
	message := err.Error()
	var refused *Error
	if errors.As(err, &refused) {
		code, message = refused.Code, refused.Message
		if reason := refused.Details[wire.FieldReason]; reason != "" {
			attributes = append(attributes, slog.String(logKeyReason, reason))
		}
	}
	attributes = append(attributes, slog.String(logKeyCode, string(code)), slog.String(logKeyMessage, message))
	safeWarn(func(text string) { c.logger.Warn(text, attributes...) }, "farthershore: request refused")
}

// deliveryOwnsFailure reports whether err belongs to the owned background
// delivery, which logs its own terminal failure: the waiter ran out of time
// while delivery was pending, or delivery already finished with this error.
func (r *reporter) deliveryOwnsFailure(err error) bool {
	r.mu.Lock()
	done := r.pendingDone
	r.mu.Unlock()
	if done == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	select {
	case <-done:
		return errors.Is(err, r.pendingErr)
	default:
		return false
	}
}

// finish reports unreported stream usage once a handler has returned. With
// the response headers still open it is immediate and makes no network call;
// otherwise delivery continues in the background so the response is not held
// open, and [Client.Shutdown] waits for it.
func (c *Client) finish(verified *Context, headersOpen bool) {
	meter := verified.currentMeter()
	if meter == nil || meter.Ended() {
		return
	}
	end := func(ctx context.Context) func() {
		if _, err := meter.End(ctx); err != nil {
			// The owned delivery logs its own terminal failure, even if this
			// waiter times out first. Only failures before delivery belong here.
			var invalid *UsageError
			code := "not_recorded"
			if errors.As(err, &invalid) {
				code = string(invalid.Code)
			} else if verified.reporter.deliveryOwnsFailure(err) {
				return nil
			}
			return func() {
				safeWarn(func(message string) { c.warnRequest(verified, message) }, "stream usage was not recorded: "+code)
			}
		}
		return nil
	}
	if headersOpen {
		if warn := end(context.Background()); warn != nil {
			warn()
		}
		return
	}
	delivered := c.pending.begin()
	// The request has ended, so its context is gone; the delivery gets its own.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), finishDeadline)
		defer cancel()
		warn := end(ctx)
		delivered()
		if warn != nil {
			warn()
		}
	}()
}

// postStreamEvent is the body of usage reported after the response started.
// Field order is part of the documented format.
type postStreamEvent struct {
	RequestID      string           `json:"requestId"`
	SubscriptionID string           `json:"subscriptionId"`
	Nonce          string           `json:"nonce"`
	Meters         map[string]int64 `json:"meters"`
	// SubscriberID is the customer, so analytics can count the usage for
	// them, RouteID and CompiledPlanID the route and plan it was served on,
	// and OccurredAt when it was reported, the same on every retry. All are
	// left out of the usage of a request that names no customer.
	SubscriberID        string            `json:"subscriberId,omitempty"`
	RouteID             string            `json:"routeId,omitempty"`
	CompiledPlanID      string            `json:"compiledPlanId,omitempty"`
	OccurredAt          string            `json:"occurredAt,omitempty"`
	UnitsConsumed       map[string]string `json:"unitsConsumed,omitempty"`
	MeasurementsVersion int               `json:"measurementsVersion,omitempty"`
	Measurements        []measurement     `json:"measurements,omitempty"`
}

// deliverPostStream sends usage reported after the response started. Its
// caller detaches ctx from the request (context.WithoutCancel), so neither a
// disconnect nor the request's deadline ends delivery: a caller that
// disconnects is still billed. Each try is bounded by postStreamDeadline and
// the tries by the client's retry delays.
func (c *Client) deliverPostStream(ctx context.Context, verified *Context, measurements []measurement, units map[string]string) error {
	defer c.pending.begin()()
	fail := notDelivered
	if verified.SignedContext == nil || verified.SignedContext.SubscriptionID == "" {
		return fail("this request carries no subscription, so usage reported after the response starts cannot be attributed; report before the response starts")
	}
	snapshot, err := c.bootstrap.get(ctx)
	if err != nil {
		return fail("%w", err)
	}
	metering := snapshot.config.Metering
	if !metering.Enabled {
		return fail("metering is not enabled")
	}
	meters := meterTotals(measurements)
	for meter, quantity := range meters {
		if len(metering.AllowedMeters) > 0 && !slices.Contains(metering.AllowedMeters, meter) {
			return fail("meter %q is not one this secret key may report", meter)
		}
		if metering.PerEventMax > 0 && float64(quantity) > metering.PerEventMax {
			return fail("meter %q quantity %d exceeds the per-report maximum", meter, quantity)
		}
	}
	event := postStreamEvent{
		RequestID:      verified.RequestID,
		SubscriptionID: verified.SignedContext.SubscriptionID,
		Nonce:          newNonce(),
		Meters:         meters,
		UnitsConsumed:  units,
	}
	// Only the address the gateway signed takes the customer.
	if verified.ReportURL != "" && verified.SignedContext.SubscriberID != "" {
		event.SubscriberID = verified.SignedContext.SubscriberID
		event.RouteID = verified.RouteID
		event.CompiledPlanID = verified.SignedContext.CompiledPlanID
		event.OccurredAt = c.now().UTC().Format(instantFormat)
	}
	if len(measurements) > 0 {
		event.MeasurementsVersion = measurementsVersion
		event.Measurements = measurements
	}
	body, err := marshalJSON(event)
	if err != nil {
		return fail("%w", err)
	}
	// The gateway signed where this request's usage goes. The configured
	// address is only for a context that has none.
	endpoint := verified.ReportURL
	if endpoint == "" {
		endpoint = metering.Endpoint
	}
	if !strings.HasPrefix(endpoint, wire.SchemeHTTP) && !strings.HasPrefix(endpoint, wire.SchemeHTTPS) {
		endpoint = c.apiURL + endpoint
	}
	return c.deliverUsage(ctx, endpoint, metering.Credential, body, func([]byte) error { return nil })
}

// deliverUsage posts one signed usage report until the platform answers it,
// and passes the accepting answer to read. An answer read refuses is sent
// again like a broken connection: every try sends the same bytes, which never
// count twice.
func (c *Client) deliverUsage(ctx context.Context, endpoint, credential string, body []byte, read func(answer []byte) error) error {
	fail := notDelivered
	signature := wire.HMAC(body, credential)

	for attempt := 0; ; attempt++ {
		status, retryAfter, answer, err := c.postUsage(ctx, endpoint, credential, signature, body)
		if err == nil && status >= 200 && status <= 299 {
			if err = read(answer); err == nil {
				return nil
			}
		}
		retryable := err != nil || status == http.StatusTooManyRequests || status >= 500
		if !retryable || attempt >= len(c.retryDelays) {
			if err != nil {
				return fail("%w", err)
			}
			var platform platformError
			_ = json.Unmarshal(answer, &platform)
			reason := fmt.Sprintf("the platform returned HTTP %d", status)
			if platform.Error.Code != "" {
				reason += " " + platform.Error.Code
			}
			return &ReportError{Transport: TransportPostStream, Reason: reason,
				Code: platform.Error.Code, Message: platform.Error.Message, Status: status}
		}
		delay := c.retryDelays[attempt]
		if retryAfter >= 0 {
			delay = min(retryAfter, 10*time.Second)
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fail("gave up before the platform accepted it: %w", ctx.Err())
		}
	}
}

func (c *Client) postUsage(
	ctx context.Context, endpoint, credential, signature string, body []byte,
) (status int, retryAfter time.Duration, answer []byte, err error) {
	retryAfter = -1
	ctx, cancel := context.WithTimeout(ctx, postStreamDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, retryAfter, nil, err
	}
	req.Header.Set(wire.HeaderAuthorization, wire.BearerPrefix+credential)
	req.Header.Set(wire.HeaderContentType, wire.ContentTypeJSON)
	req.Header.Set(wire.HeaderAccept, wire.ContentTypeJSON)
	req.Header.Set(wire.HeaderMeteringSignature, signature)
	res, err := c.http.Do(req)
	if err != nil {
		return 0, retryAfter, nil, err
	}
	defer res.Body.Close()
	answer, _ = readBounded(res.Body)
	if raw := res.Header.Get(wire.HeaderRetryAfter); raw != "" {
		if seconds, parseErr := strconv.ParseFloat(raw, 64); parseErr == nil && seconds >= 0 {
			retryAfter = time.Duration(seconds * float64(time.Second))
		} else if at, parseErr := http.ParseTime(raw); parseErr == nil {
			retryAfter = max(0, at.Sub(c.now()))
		}
	}
	return res.StatusCode, retryAfter, answer, nil
}

func newNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
