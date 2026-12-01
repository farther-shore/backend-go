package backend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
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
	apiURLEnv     = "FS_CORE_URL"
	defaultAPIURL = "https://core.farthershore.com"
	healthPath    = "/v1/runtime/health"

	// finishDeadline bounds usage delivered after a handler has returned.
	finishDeadline = time.Minute
)

// Client verifies requests and reports usage for one backend. Create one
// with [New] and share it: it is safe for concurrent use.
type Client struct {
	secretKey  string
	apiURL     string
	instanceID string
	http       *http.Client
	nonces     NonceStore
	logf       func(format string, args ...any)
	now        func() time.Time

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

// WithSecretKey sets the secret key. The default is the FS_SECRET_KEY
// environment variable.
func WithSecretKey(key string) Option { return func(c *Client) { c.secretKey = key } }

// WithAPIURL sets the Farther Shore API base URL. The default is the
// FS_CORE_URL environment variable, then the production API.
func WithAPIURL(url string) Option { return func(c *Client) { c.apiURL = url } }

// WithHTTPClient sets the HTTP client used to call the Farther Shore API.
// The default is [http.DefaultClient]. Every call carries its own deadline.
func WithHTTPClient(client *http.Client) Option { return func(c *Client) { c.http = client } }

// WithNonceStore sets where accepted request ids are remembered. The default
// is in memory, which protects a single process from replays. Use a shared
// store when running several replicas.
func WithNonceStore(store NonceStore) Option { return func(c *Client) { c.nonces = store } }

// WithLogger sets where the client writes warnings, such as a signed request
// for a route this backend does not serve. The default is the standard
// logger.
func WithLogger(logf func(format string, args ...any)) Option {
	return func(c *Client) { c.logf = logf }
}

// WithInstanceID names this process in the health status it reports.
func WithInstanceID(id string) Option { return func(c *Client) { c.instanceID = id } }

// New returns a client. With no options it reads the secret key from the
// FS_SECRET_KEY environment variable.
//
// New makes no network call. The client loads its configuration on the first
// request; call [Client.Ready] at startup to load it eagerly and fail fast.
func New(options ...Option) (*Client, error) {
	c := &Client{
		secretKey:   os.Getenv(SecretKeyEnv),
		apiURL:      os.Getenv(apiURLEnv),
		http:        http.DefaultClient,
		logf:        defaultLogf,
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
	if c.secretKey == "" {
		return nil, newError(CodeMissingToken, "%s is required", SecretKeyEnv)
	}
	if wire.SecretKeyKind(c.secretKey) == "" {
		return nil, newError(CodeInvalidToken, "%s must start with fsrt_live_ or fsrt_test_", SecretKeyEnv)
	}
	if c.apiURL == "" {
		c.apiURL = defaultAPIURL
	}
	c.apiURL = strings.TrimRight(c.apiURL, "/")
	if c.nonces == nil {
		c.nonces = NewMemoryNonceStore()
	}
	request := map[string]string{"sdkVersion": Version, "sdkLanguage": "go"}
	if c.instanceID != "" {
		request["instanceId"] = c.instanceID
	}
	body, _ := json.Marshal(request)
	c.bootstrap = &bootstrapClient{
		secretKey: c.secretKey,
		endpoint:  c.apiURL + bootstrapPath,
		request:   body,
		http:      c.http,
		now:       c.now,
	}
	return c, nil
}

func defaultLogf(format string, args ...any) {
	// Values that came from a request are quoted where they are formatted.
	log.Printf("farthershore: "+format, args...) //nolint:gosec // G706: see above
}

// SecretKeyEnv is the environment variable [New] reads the secret key from.
const SecretKeyEnv = "FS_SECRET_KEY"

// Ready loads the client's configuration and tells the platform this process
// is ready to serve. Calling it is optional; it turns a bad secret key into a
// startup error instead of a failure on the first request.
func (c *Client) Ready(ctx context.Context) error {
	if _, err := c.bootstrap.get(); err != nil {
		return err
	}
	c.reportHealth(ctx, "ready")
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
	c.reportHealth(ctx, "stopping")
	return nil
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
	payload := map[string]string{"status": status}
	if c.instanceID != "" {
		payload["instanceId"] = c.instanceID
	}
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, healthDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+healthPath, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.secretKey)
	req.Header.Set("Content-Type", "application/json")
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
		warn:          func(message string) { c.logf("%s", message) },
	}
	verified, err := v.verify(ctx, req)
	if err != nil {
		return nil, err
	}
	verified.client = c
	verified.reporter = &reporter{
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
		return newError(CodeMissingSignature, "request is missing the x-fs-signature header")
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

// finish reports unreported stream usage once a handler has returned. With
// the response headers still open it is immediate and makes no network call;
// otherwise delivery continues in the background so the response is not held
// open, and [Client.Shutdown] waits for it.
func (c *Client) finish(verified *Context, headersOpen bool) {
	meter := verified.currentMeter()
	if meter == nil || meter.Ended() {
		return
	}
	end := func(ctx context.Context) {
		if _, err := meter.End(ctx); err != nil {
			c.logf("stream usage for request %s was not recorded: %v", verified.RequestID, err)
		}
	}
	if headersOpen {
		end(context.Background())
		return
	}
	c.pending.begin()
	// The request has ended, so its context is gone; the delivery gets its own.
	go func() {
		defer c.pending.end()
		ctx, cancel := context.WithTimeout(context.Background(), finishDeadline)
		defer cancel()
		end(ctx)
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

// deliverPostStream sends usage reported after the response started. It
// stops at ctx's deadline but not on cancellation alone: a caller that
// disconnects is still billed.
func (c *Client) deliverPostStream(ctx context.Context, verified *Context, measurements []measurement, units map[string]string) error {
	c.pending.begin()
	defer c.pending.end()
	fail := func(format string, args ...any) error {
		return &ReportError{Transport: TransportPostStream, Reason: fmt.Sprintf(format, args...)}
	}
	if verified.SignedContext == nil || verified.SignedContext.SubscriptionID == "" {
		return fail("this request carries no subscription, so usage reported after the response starts cannot be attributed; report before the response starts")
	}
	config, err := c.bootstrap.get()
	if err != nil {
		return fail("%v", err)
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
		return fail("%v", err)
	}
	endpoint := metering.Endpoint
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = c.apiURL + endpoint
	}
	signature := wire.HMAC(body, metering.Credential)
	deadline, hasDeadline := ctx.Deadline()
	ctx = context.WithoutCancel(ctx)
	if hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	for attempt := 0; ; attempt++ {
		status, retryAfter, platform, err := c.postUsage(ctx, endpoint, metering.Credential, signature, body)
		if err == nil && status >= 200 && status <= 299 {
			return nil
		}
		retryable := err != nil || status == http.StatusTooManyRequests || status >= 500
		if !retryable || attempt >= len(c.retryDelays) {
			if err != nil {
				return fail("%v", err)
			}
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
			return fail("gave up before the platform accepted the usage: %v", ctx.Err())
		}
	}
}

func (c *Client) postUsage(
	ctx context.Context, endpoint, credential, signature string, body []byte,
) (status int, retryAfter time.Duration, platform platformError, err error) {
	retryAfter = -1
	ctx, cancel := context.WithTimeout(ctx, postStreamDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, retryAfter, platform, err
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(wire.HeaderMeteringSignature, signature)
	res, err := c.http.Do(req)
	if err != nil {
		return 0, retryAfter, platform, err
	}
	defer res.Body.Close()
	if data, readErr := readBounded(res.Body); readErr == nil {
		_ = json.Unmarshal(data, &platform)
	}
	if raw := res.Header.Get("Retry-After"); raw != "" {
		if seconds, parseErr := strconv.ParseFloat(raw, 64); parseErr == nil && seconds >= 0 {
			retryAfter = time.Duration(seconds * float64(time.Second))
		} else if at, parseErr := http.ParseTime(raw); parseErr == nil {
			retryAfter = max(0, at.Sub(c.now()))
		}
	}
	return res.StatusCode, retryAfter, platform, nil
}

func newNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
