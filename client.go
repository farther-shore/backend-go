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
	"sync"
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

	jwksOnce sync.Once
	jwks     *jwksClient

	retryDelays []time.Duration
	pending     deliveries

	webhooks     webhookConfig
	webhookCache webhookSecretCache

	// serving limits the client to some environments; empty means no limit.
	serving   []EnvironmentSelector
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
// request for a route this backend does not serve, and errors, such as usage
// that could not be delivered or a webhook handler that failed. The default
// is [slog.Default]. Pass slog.New(slog.DiscardHandler) to discard them.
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
		retryDelays: []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond},
	}
	for _, option := range options {
		option(c)
	}
	if c.configErr != nil {
		return nil, c.configErr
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
	request := map[string]string{wire.FieldSDKVersion: Version, wire.FieldSDKLanguage: wire.SDKLanguage}
	if c.instanceID != "" {
		request[wire.FieldInstanceID] = c.instanceID
	}
	body, _ := json.Marshal(request)
	c.bootstrap = &bootstrapClient{
		secretKey: c.secretKey,
		endpoint:  c.apiURL + wire.BootstrapPath,
		request:   body,
		http:      c.http,
		now:       c.now,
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
// startup error instead of a failure on the first request.
func (c *Client) Ready(ctx context.Context) error {
	if _, err := c.bootstrap.get(); err != nil {
		return err
	}
	c.reportHealth(ctx, wire.HealthReady)
	return nil
}

// IsReady reports whether the client has loaded its configuration, which it
// needs before it can verify a request. Use it for a readiness probe: a
// replica that is not ready refuses every request.
func (c *Client) IsReady() bool { return c.bootstrap.hasCache() }

// Shutdown waits for usage still being delivered, then tells the platform
// this process is stopping. Call it after the HTTP server has shut down. It
// returns ctx's error if ctx ends first.
func (c *Client) Shutdown(ctx context.Context) error {
	if err := c.pending.wait(ctx); err != nil {
		return err
	}
	c.reportHealth(ctx, wire.HealthStopping)
	return nil
}

// spawnDelivery registers work synchronously, including its batching window.
func (c *Client) spawnDelivery(run func() func()) {
	c.pending.begin()
	go func() {
		warn := run()
		c.pending.end()
		if warn != nil {
			warn()
		}
	}()
}

// deliveries counts usage deliveries in flight, so Shutdown can wait for
// them. A sync.WaitGroup cannot be used: deliveries start at any time,
// including while Shutdown is waiting.
type deliveries struct {
	mu     sync.Mutex
	active int
	idle   chan struct{}
}

func (d *deliveries) begin() {
	d.mu.Lock()
	if d.active == 0 {
		d.idle = make(chan struct{})
	}
	d.active++
	d.mu.Unlock()
}

func (d *deliveries) end() {
	d.mu.Lock()
	d.active--
	if d.active == 0 {
		close(d.idle)
	}
	d.mu.Unlock()
}

func (d *deliveries) wait(ctx context.Context) error {
	for {
		d.mu.Lock()
		active, idle := d.active, d.idle
		d.mu.Unlock()
		if active == 0 {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *Client) reportHealth(ctx context.Context, status string) {
	payload := map[string]string{wire.FieldStatus: status}
	if c.instanceID != "" {
		payload[wire.FieldInstanceID] = c.instanceID
	}
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, healthDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+wire.HealthPath, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set(wire.HeaderAuthorization, wire.BearerPrefix+c.secretKey)
	req.Header.Set(wire.HeaderContentType, wire.ContentTypeJSON)
	if res, err := c.http.Do(req); err == nil {
		_ = res.Body.Close()
	}
}

// VerifyRequest verifies that a request was signed by the gateway and has not
// been changed or replayed. Every failure returns an [*Error]; there is no
// way for an unverified request to produce a [Context].
//
// Most backends use [Client.Middleware] or a framework adapter, which call
// this for you.
func (c *Client) VerifyRequest(ctx context.Context, req Request) (*Context, error) {
	if err := c.preflight(req.Header); err != nil {
		return nil, err
	}
	config, err := c.bootstrap.get()
	if err != nil {
		return nil, err
	}
	c.jwksOnce.Do(func() {
		c.jwks = newJWKSClient(config.Verification.JWKSURL, c.http, c.now)
	})
	v := &verifier{
		environments:  config.Environments,
		accepts:       config.accepts(),
		serving:       c.serving,
		businessID:    config.Business.ID,
		backendIDs:    config.backendSet,
		routeIDs:      config.routeSet,
		policyVersion: config.PolicyVersion,
		clockSkew:     config.Verification.ClockSkewSeconds,
		replayWindow:  config.Verification.ReplayWindowSeconds,
		keys:          c.jwks.getKey,
		nonces:        c.nonces,
		limiter:       c.limiter,
		refresh:       c.bootstrap.refresh,
		age:           c.bootstrap.ageSeconds,
		now:           c.now,
		warn:          func(message string) { c.logger.Warn(message) },
	}
	verified, err := v.verify(ctx, req)
	if err != nil {
		return nil, err
	}
	verified.client = c
	verified.reporter = &reporter{
		spawn:     c.spawnDelivery,
		onWarn:    func(message string) { c.logger.Warn(message) },
		secretKey: c.secretKey,
		method:    req.Method,
		path:      req.Path,
		response:  req.Response,
		deliver: func(ctx context.Context, measurements []measurement, units map[string]string) error {
			return c.deliverPostStream(ctx, verified, measurements, units)
		},
	}
	metering := config.Metering
	if metering.hasPostStreamRouteIDs && !slices.Contains(metering.PostStreamRouteIDs, verified.RouteID) {
		verified.streamWarning = "this route does not declare post-stream billing, so usage reported after the " +
			"response starts is not recorded; add postStream: true to the route's metering"
	}
	return verified, nil
}

// preflight refuses a request that cannot possibly verify, using only its
// headers: no signature, a required header missing, or a timestamp outside
// the window. Adapters run it before reading the body and the client runs it
// before loading its configuration, so such a request costs no memory and no
// call to the platform.
func (c *Client) preflight(header func(string) (string, bool)) error {
	if header == nil {
		return newError(ErrorCodeMissingSignature, "request is missing the %s header", wire.HeaderSignature)
	}
	h, err := readSignedHeaders(header)
	if err != nil {
		return err
	}
	window, skew := int64(wire.ReplayWindowSeconds), int64(wire.ClockSkewSeconds)
	if snapshot := c.bootstrap.current.Load(); snapshot != nil {
		window, skew = snapshot.config.Verification.ReplayWindowSeconds, snapshot.config.Verification.ClockSkewSeconds
	}
	return checkTimestamp(c.now().Unix(), h.timestamp, window, skew)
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
				safeWarn(func(message string) { c.logger.Warn(message) }, "stream usage was not recorded: "+code)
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
	c.pending.begin()
	// The request has ended, so its context is gone; the delivery gets its own.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), finishDeadline)
		defer cancel()
		warn := end(ctx)
		c.pending.end()
		if warn != nil {
			warn()
		}
	}()
}

type postStreamEvent struct {
	RequestID           string            `json:"requestId"`
	SubscriptionID      string            `json:"subscriptionId"`
	Nonce               string            `json:"nonce"`
	Meters              map[string]int64  `json:"meters"`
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
	c.pending.begin()
	defer c.pending.end()
	fail := notDelivered
	if verified.SignedContext == nil || verified.SignedContext.SubscriptionID == "" {
		return fail("this request carries no subscription, so usage reported after the response starts cannot be attributed; report before the response starts")
	}
	config, err := c.bootstrap.get()
	if err != nil {
		return fail("%w", err)
	}
	metering := config.Metering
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
	if len(measurements) > 0 {
		event.MeasurementsVersion = measurementsVersion
		event.Measurements = measurements
	}
	body, err := marshalJSON(event)
	if err != nil {
		return fail("%w", err)
	}
	endpoint := metering.Endpoint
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
			return fail("gave up before the platform accepted the usage: %w", ctx.Err())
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
