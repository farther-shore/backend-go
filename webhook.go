package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/farther-shore/backend-go/internal/wire"
)

// WebhookHandler handles one event. Returning an error answers the delivery
// with 500, so Farther Shore delivers it again later.
//
// An event can be delivered more than once. Make handlers idempotent, or set
// a [WebhookStore] with [WithWebhookStore].
type WebhookHandler func(ctx context.Context, event *WebhookEvent) error

// WebhookStore remembers which events have been handled, so a redelivered
// event is acknowledged without running its handler again. Back it with
// storage every replica shares.
type WebhookStore interface {
	// Claim records that an event is being handled. Token identifies this
	// attempt and is passed back to Settle.
	Claim(ctx context.Context, id string) (WebhookClaim, error)
	// Settle ends a claim: processed keeps the event marked as handled, and
	// otherwise the claim is released so a redelivery runs the handler again.
	Settle(ctx context.Context, id, token string, processed bool) error
}

// WebhookClaim is the result of [WebhookStore.Claim].
type WebhookClaim struct {
	State WebhookClaimState
	Token string
}

type webhookConfig struct {
	handlers map[WebhookEventType]WebhookHandler
	unknown  WebhookHandler
	store    WebhookStore

	onRejected  func(ctx context.Context, rejection WebhookRejection)
	onDuplicate func(ctx context.Context, id string, eventType WebhookEventType)
}

// WebhookRejection says why a delivery was refused. Exactly one of
// Verification and Code is set, and it is the "error" of the answer.
type WebhookRejection struct {
	// Verification says why the signature was not accepted.
	Verification WebhookVerificationReason
	// Code says why a delivery was refused for anything else: it is too
	// large, malformed, or for another business or environment.
	Code ErrorCode
	// Detail says more, for your own logs. It is not in the answer.
	Detail string
}

// WithWebhookHandler handles events of one type, such as
// [WebhookEventTypeSubscriptionCanceled]. Events with no handler are
// acknowledged and ignored.
func WithWebhookHandler(eventType WebhookEventType, handler WebhookHandler) Option {
	return func(c *Client) {
		if c.webhooks.handlers == nil {
			c.webhooks.handlers = map[WebhookEventType]WebhookHandler{}
		}
		c.webhooks.handlers[eventType] = handler
	}
}

// WithUnknownWebhookHandler handles events whose type this version of the SDK
// does not know. Their Data is not validated.
func WithUnknownWebhookHandler(handler WebhookHandler) Option {
	return func(c *Client) { c.webhooks.unknown = handler }
}

// WithWebhookStore sets where handled events are remembered. Without one,
// every delivery runs its handler.
func WithWebhookStore(store WebhookStore) Option {
	return func(c *Client) { c.webhooks.store = store }
}

// WithRejectedWebhookHandler is told of every delivery the client refuses, to
// log or count it. It cannot change the answer, and a panic in it is
// swallowed. It runs before the answer is sent, so keep it quick.
func WithRejectedWebhookHandler(observe func(ctx context.Context, rejection WebhookRejection)) Option {
	return func(c *Client) { c.webhooks.onRejected = observe }
}

// WithDuplicateWebhookHandler is told of every delivery that is acknowledged
// without running its handler, because the [WebhookStore] says the event was
// already handled. Without a store it is never called. Like
// [WithRejectedWebhookHandler], it cannot change the answer.
func WithDuplicateWebhookHandler(observe func(ctx context.Context, id string, eventType WebhookEventType)) Option {
	return func(c *Client) { c.webhooks.onDuplicate = observe }
}

// WebhookRequest is a request for [WebhookPath], in a framework-neutral
// form.
type WebhookRequest struct {
	Method string
	// Header returns the value of a request header and whether the header was
	// sent at all, without regard to case.
	Header func(name string) (value string, present bool)
	// Body is the raw request body, exactly as it was sent.
	Body []byte
}

// WebhookResponse is the answer to a [WebhookRequest].
type WebhookResponse struct {
	Status int
	Header map[string]string
	Body   map[string]any
}

// observe runs an observer the builder passed. It never changes the outcome.
func observe(run func()) {
	defer func() { _ = recover() }()
	run()
}

// rejectWebhook tells the observer about a refused delivery and answers it.
func (c *Client) rejectWebhook(ctx context.Context, rejection WebhookRejection) WebhookResponse {
	if c.webhooks.onRejected != nil {
		observe(func() { c.webhooks.onRejected(ctx, rejection) })
	}
	if rejection.Verification == "" {
		return webhookError(rejection.Code)
	}
	status := http.StatusUnauthorized
	if rejection.Verification == WebhookVerificationReasonMissingHeaders {
		status = http.StatusBadRequest
	}
	return WebhookResponse{Status: status, Body: map[string]any{wire.FieldError: string(rejection.Verification)}}
}

// webhookError answers a delivery with an error code and its status.
func webhookError(code ErrorCode) WebhookResponse {
	status, _ := StatusForCode(code)
	return WebhookResponse{Status: status, Body: map[string]any{wire.FieldError: string(code)}}
}

// HandleWebhook answers a request for [WebhookPath]: it verifies the
// delivery, checks it is for this business and an environment this client
// serves, and runs the event's handler. The middleware and the framework
// adapters call it; an application never needs to. An adapter of your own
// calls it when [Client.PublicPath] of the path it received is [WebhookPath].
func (c *Client) HandleWebhook(ctx context.Context, request WebhookRequest) WebhookResponse {
	if request.Method != http.MethodPost {
		response := webhookError(ErrorCodeMethodNotAllowed)
		response.Header = map[string]string{wire.HeaderAllow: http.MethodPost}
		return response
	}
	if len(request.Body) > MaxWebhookBodyBytes {
		return c.rejectWebhook(ctx, webhookTooLarge)
	}
	// The signature needs nothing from the platform, so a forged delivery
	// never causes a call to it.
	verified, unverified := verifyWebhookSignature(request, c.keyID, c.roots, c.now())
	if unverified != nil {
		return c.rejectWebhook(ctx, WebhookRejection{Verification: unverified.Reason, Detail: unverified.Detail})
	}
	refused, err := c.checkWebhookEnvelope(ctx, request.Body)
	if err != nil {
		return c.webhookUnchecked(verified.ID, err)
	}
	if refused != nil {
		return c.rejectWebhook(ctx, WebhookRejection{Code: refused.Code, Detail: refused.Message})
	}
	return c.dispatchWebhook(ctx, request.Body, verified)
}

var webhookTooLarge = WebhookRejection{
	Code: ErrorCodePayloadTooLarge, Detail: fmt.Sprintf("the body exceeds %d bytes", MaxWebhookBodyBytes),
}

// webhookUnchecked answers a delivery that could not be checked because the
// client's configuration did not load. Farther Shore delivers it again.
func (c *Client) webhookUnchecked(id string, err error) WebhookResponse {
	safeWarn(func(message string) {
		c.logger.Warn(message, slog.String(logKeyWebhookID, id), slog.Any(logKeyError, err))
	}, "farthershore: webhook not handled, the client's configuration is unavailable")
	var failed *Error
	if errors.As(err, &failed) && failed.Status != 0 {
		return webhookError(failed.Code)
	}
	return webhookError(ErrorCodeInternalError)
}

func (c *Client) dispatchWebhook(ctx context.Context, body []byte, verified *VerifiedWebhook) WebhookResponse {
	invalid := func(detail string) WebhookResponse {
		return c.rejectWebhook(ctx, WebhookRejection{Code: ErrorCodeInvalidEnvelope, Detail: detail})
	}
	var envelope webhookEnvelope
	if json.Unmarshal(body, &envelope) != nil || envelope.ID == nil || envelope.Type == nil {
		return invalid("the body must be an object with a string id and type")
	}
	if *envelope.ID != verified.ID {
		return invalid("the event's id does not match the signed delivery's")
	}
	id, eventType := *envelope.ID, WebhookEventType(*envelope.Type)
	fields, known := webhookDataFields[eventType]
	event := &WebhookEvent{ID: id, Type: eventType, Data: envelope.Data, SignedAt: verified.SignedAt}
	if known {
		var ok bool
		if event, ok = knownWebhookEvent(envelope, fields, verified.SignedAt); !ok {
			return invalid("the event does not have the fields its type promises")
		}
	}

	accepted := func(outcome WebhookOutcome) WebhookResponse {
		return WebhookResponse{Status: http.StatusOK, Body: map[string]any{
			wire.FieldOK: true, wire.FieldKind: string(outcome), wire.FieldID: id,
		}}
	}
	failed := func(code ErrorCode) WebhookResponse {
		response := webhookError(code)
		response.Body[wire.FieldID] = id
		return response
	}
	token, tracked := "", false
	if store := c.webhooks.store; store != nil {
		claim, err := claimWebhook(ctx, store, id)
		switch {
		case err != nil:
			c.logWebhookFailure("farthershore: webhook store could not claim an event", id, eventType, err)
			return failed(ErrorCodeStoreUnavailable)
		case claim.State == WebhookClaimStateProcessed:
			if c.webhooks.onDuplicate != nil {
				observe(func() { c.webhooks.onDuplicate(ctx, id, eventType) })
			}
			return accepted(WebhookOutcomeDuplicate)
		case claim.State == WebhookClaimStateInFlight:
			return failed(ErrorCodeInFlight)
		case claim.State == WebhookClaimStateFresh && claim.Token != "":
			token, tracked = claim.Token, true
		}
	}
	settle := func(processed bool) {
		if !tracked {
			return
		}
		// This delivery's answer stands: at worst a later one runs the handler
		// once more.
		if err := settleWebhook(context.WithoutCancel(ctx), c.webhooks.store, id, token, processed); err != nil {
			c.logWebhookFailure("farthershore: webhook store could not settle an event", id, eventType, err)
		}
	}

	handler, outcome := c.webhooks.handlers[eventType], WebhookOutcomeHandled
	switch {
	case !known:
		handler, outcome = c.webhooks.unknown, WebhookOutcomeUnknownType
	case handler == nil:
		outcome = WebhookOutcomeIgnored
	}
	var err error
	if handler != nil {
		err = runWebhookHandler(ctx, handler, event)
	}
	if err == nil {
		settle(true)
		return accepted(outcome)
	}
	// A failed known event is retried; an unknown type is never redelivered.
	settle(!known)
	c.logWebhookFailure("farthershore: webhook handler failed", id, eventType, err)
	if known {
		return failed(ErrorCodeHandlerError)
	}
	return accepted(outcome)
}

// logWebhookFailure logs that the builder's own handler or store failed on a
// delivery.
func (c *Client) logWebhookFailure(message, id string, eventType WebhookEventType, err error) {
	safeWarn(func(message string) {
		c.logger.Error(message, slog.String(logKeyWebhookID, id),
			slog.String(logKeyEventType, string(eventType)), slog.Any(logKeyError, err))
	}, message)
}

// claimWebhook reports a store that panics as one that failed, so the delivery
// is answered and retried rather than ending the process.
func claimWebhook(ctx context.Context, store WebhookStore, id string) (claim WebhookClaim, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("webhook store panicked: %v", recovered)
		}
	}()
	return store.Claim(ctx, id)
}

// settleWebhook reports a store that panics as one that failed.
func settleWebhook(ctx context.Context, store WebhookStore, id, token string, processed bool) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("webhook store panicked: %v", recovered)
		}
	}()
	return store.Settle(ctx, id, token, processed)
}

func runWebhookHandler(ctx context.Context, handler WebhookHandler, event *WebhookEvent) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("webhook handler panicked: %v", recovered)
		}
	}()
	return handler(ctx, event)
}

// ServeWebhook is [Client.HandleWebhook] for net/http.
func (c *Client) ServeWebhook(w http.ResponseWriter, r *http.Request) {
	request := WebhookRequest{
		Method: r.Method,
		Header: func(name string) (string, bool) {
			values := r.Header.Values(name)
			if len(values) == 0 {
				return "", false
			}
			return values[0], true
		},
	}
	if r.Method == http.MethodPost {
		if r.ContentLength > MaxWebhookBodyBytes {
			response := c.rejectWebhook(r.Context(), webhookTooLarge)
			writeJSON(w, response.Status, response.Body)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBodyBytes+1))
		if err != nil {
			response := c.rejectWebhook(r.Context(), WebhookRejection{
				Code: ErrorCodeRawBodyUnavailable, Detail: "the body could not be read",
			})
			writeJSON(w, response.Status, response.Body)
			return
		}
		request.Body = body
	}
	response := c.HandleWebhook(r.Context(), request)
	for name, value := range response.Header {
		w.Header().Set(name, value)
	}
	writeJSON(w, response.Status, response.Body)
}

// environmentLabelConflicts reports whether the environment a delivery
// describes contradicts the environments this business has: a different kind
// for a known id, or the slug, name or branch of another environment.
func environmentLabelConflicts(known []EnvironmentLabel, label, listed EnvironmentLabel, isListed bool) bool {
	if !isListed {
		if label.Kind == EnvironmentKindProduction {
			return true
		}
		for _, other := range known {
			if other.Slug == label.Slug || sameID(other.Branch, label.Branch) {
				return true
			}
		}
		return false
	}
	if listed.Kind != label.Kind {
		return true
	}
	for _, other := range known {
		if sameID(other.ID, listed.ID) {
			continue
		}
		if (listed.Slug != label.Slug && other.Slug == label.Slug) ||
			(listed.Name != label.Name && other.Name == label.Name) ||
			(!sameID(listed.Branch, label.Branch) && sameID(other.Branch, label.Branch)) {
			return true
		}
	}
	return false
}
