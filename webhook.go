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
	secrets  []string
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

// WithWebhookSecrets verifies webhooks with these signing secrets instead of
// the ones the client loads with its secret key. Most backends do not need
// it.
func WithWebhookSecrets(secrets ...string) Option {
	return func(c *Client) { c.webhooks.secrets = secrets }
}

// WebhookRequest is a request for [WebhookPath], in a framework-neutral
// form.
type WebhookRequest struct {
	Method string
	Header func(name string) (value string, present bool)
	Body   []byte
}

// WebhookResponse is the answer to a [WebhookRequest].
type WebhookResponse struct {
	Status int
	Header map[string]string
	Body   map[string]any
}

// webhookRefusal answers a delivery whose signature was not accepted.
func webhookRefusal(failure WebhookVerificationReason) WebhookResponse {
	status := http.StatusUnauthorized
	if failure == WebhookVerificationReasonMissingHeaders {
		status = http.StatusBadRequest
	}
	return WebhookResponse{Status: status, Body: map[string]any{wire.FieldError: string(failure)}}
}

// webhookError answers a delivery with an error code and its status.
func webhookError(code ErrorCode) WebhookResponse {
	status, _ := StatusForCode(code)
	return WebhookResponse{Status: status, Body: map[string]any{wire.FieldError: string(code)}}
}

// HandleWebhook answers a request for [WebhookPath]: it verifies the
// delivery, checks it is for this business and an environment the secret key
// serves, and runs the event's handler. The middleware and the framework
// adapters call it; an application never needs to.
func (c *Client) HandleWebhook(ctx context.Context, request WebhookRequest) WebhookResponse {
	if request.Method != http.MethodPost {
		response := webhookError(ErrorCodeMethodNotAllowed)
		response.Header = map[string]string{wire.HeaderAllow: http.MethodPost}
		return response
	}
	if len(request.Body) > MaxWebhookBodyBytes {
		return webhookError(ErrorCodePayloadTooLarge)
	}
	response, err := c.receiveWebhook(ctx, request)
	if err == nil {
		return response
	}
	var refused *Error
	if errors.As(err, &refused) {
		response = webhookError(refused.Code)
		if refused.Code == ErrorCodeWebhookSecretMissing {
			response.Body[wire.FieldMessage] = refused.Message
		}
		return response
	}
	return webhookError(ErrorCodeWebhookSecretsUnavailable)
}

type webhookSecret struct {
	Secret         string
	Scope          string
	EnvironmentIDs []*string
}

func (c *Client) receiveWebhook(ctx context.Context, request WebhookRequest) (WebhookResponse, error) {
	header := func(name string) string {
		if request.Header == nil {
			return ""
		}
		value, _ := request.Header(name)
		return value
	}
	// A delivery that can be refused without a secret (missing headers, a
	// malformed or stale timestamp) is refused before the signing secrets are
	// loaded, so it can never cause a call to the platform.
	now := c.now()
	if _, failure, _ := verifyWebhookSignature(header, request.Body, nil, now); failure != WebhookVerificationReasonNoMatchingSignature {
		return webhookRefusal(failure), nil
	}
	explicit := len(c.webhooks.secrets) > 0
	var secrets []webhookSecret
	if explicit {
		for _, secret := range c.webhooks.secrets {
			secrets = append(secrets, webhookSecret{Secret: secret})
		}
	} else {
		var err error
		if secrets, err = c.webhookSecrets(false); err != nil {
			return WebhookResponse{}, err
		}
	}

	delivery, failure, verified := verifyWebhookSignature(header, request.Body, secrets, now)
	// A signature that matches no known secret may have been made with one
	// rotated in since the secrets were loaded.
	if failure == WebhookVerificationReasonNoMatchingSignature && !explicit {
		refreshed, err := c.webhookSecrets(true)
		if err != nil {
			return WebhookResponse{}, err
		}
		secrets = refreshed
		delivery, failure, verified = verifyWebhookSignature(header, request.Body, secrets, now)
	}
	if !verified {
		return webhookRefusal(failure), nil
	}

	matching := func() []webhookSecret {
		if explicit {
			return nil
		}
		var matched []webhookSecret
		for _, secret := range secrets {
			if _, _, ok := verifyWebhookSignature(header, request.Body, []webhookSecret{secret}, now); ok {
				matched = append(matched, secret)
			}
		}
		return matched
	}
	rejected, err := c.checkWebhookEnvelope(request.Body, matching(), explicit)
	if err != nil {
		return WebhookResponse{}, err
	}
	if rejected != nil && rejected.Status == http.StatusUnauthorized && !explicit {
		refreshed, err := c.webhookSecrets(true)
		if err != nil {
			return WebhookResponse{}, err
		}
		secrets = refreshed
		if rejected, err = c.checkWebhookEnvelope(request.Body, matching(), explicit); err != nil {
			return WebhookResponse{}, err
		}
	}
	if rejected != nil {
		return *rejected, nil
	}
	return c.dispatchWebhook(ctx, request.Body, delivery), nil
}

func (c *Client) dispatchWebhook(ctx context.Context, body []byte, delivery webhookDelivery) WebhookResponse {
	var probe any
	if json.Unmarshal(body, &probe) != nil {
		return webhookError(ErrorCodeInvalidJSON)
	}
	var envelope webhookEnvelope
	if _, isObject := probe.(map[string]any); !isObject || json.Unmarshal(body, &envelope) != nil ||
		envelope.ID == nil || envelope.Type == nil || *envelope.ID != delivery.id {
		return webhookError(ErrorCodeInvalidEnvelope)
	}
	id, eventType := *envelope.ID, WebhookEventType(*envelope.Type)
	fields, known := webhookDataFields[eventType]
	event := &WebhookEvent{ID: id, Type: eventType, Data: envelope.Data, SignedAt: delivery.signedAt}
	if known {
		var ok bool
		if event, ok = knownWebhookEvent(envelope, fields, delivery); !ok {
			return webhookError(ErrorCodeInvalidEnvelope)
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
		claim, err := store.Claim(ctx, id)
		switch {
		case err != nil:
			return failed(ErrorCodeStoreUnavailable)
		case claim.State == WebhookClaimStateProcessed:
			return accepted(WebhookOutcomeDuplicate)
		case claim.State == WebhookClaimStateInFlight:
			return failed(ErrorCodeInFlight)
		case claim.State == WebhookClaimStateFresh && claim.Token != "":
			token, tracked = claim.Token, true
		}
	}
	settle := func(processed bool) {
		if tracked {
			_ = c.webhooks.store.Settle(context.WithoutCancel(ctx), id, token, processed)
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
	safeWarn(func(string) {
		c.logger.Error("farthershore: webhook handler failed", slog.String(logKeyWebhookID, id),
			slog.String(logKeyEventType, string(eventType)), slog.Any(logKeyError, err))
	}, "")
	if known {
		return failed(ErrorCodeHandlerError)
	}
	return accepted(outcome)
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
			response := webhookError(ErrorCodePayloadTooLarge)
			writeJSON(w, response.Status, response.Body)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBodyBytes+1))
		if err != nil {
			response := webhookError(ErrorCodeRawBodyUnavailable)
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
