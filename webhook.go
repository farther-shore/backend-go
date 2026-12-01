package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// WebhookClaimState says what a [WebhookStore] knows about an event.
type WebhookClaimState int

const (
	// WebhookFresh means the event has not been seen: handle it.
	WebhookFresh WebhookClaimState = iota
	// WebhookInFlight means another delivery of the event is being handled.
	WebhookInFlight
	// WebhookProcessed means the event was already handled.
	WebhookProcessed
	// WebhookSaturated means the store is full: handle the event untracked.
	WebhookSaturated
)

type webhookConfig struct {
	handlers map[string]WebhookHandler
	unknown  WebhookHandler
	store    WebhookStore
	secrets  []string
}

// WithWebhookHandler handles events of one type, such as
// [EventSubscriptionCanceled]. Events with no handler are acknowledged and
// ignored.
func WithWebhookHandler(eventType string, handler WebhookHandler) Option {
	return func(c *Client) {
		if c.webhooks.handlers == nil {
			c.webhooks.handlers = map[string]WebhookHandler{}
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

func webhookFailureStatus(failure string) int {
	if failure == "missing_headers" {
		return http.StatusBadRequest
	}
	return http.StatusUnauthorized
}

func webhookError(status int, code string) WebhookResponse {
	return WebhookResponse{Status: status, Body: map[string]any{"error": code}}
}

// HandleWebhook answers a request for [WebhookPath]: it verifies the
// delivery, checks it is for this business and an environment the secret key
// serves, and runs the event's handler. The middleware and the framework
// adapters call it; an application never needs to.
func (c *Client) HandleWebhook(ctx context.Context, request WebhookRequest) WebhookResponse {
	if request.Method != http.MethodPost {
		return WebhookResponse{
			Status: http.StatusMethodNotAllowed,
			Header: map[string]string{"Allow": http.MethodPost},
			Body:   map[string]any{"error": "method_not_allowed"},
		}
	}
	if len(request.Body) > MaxWebhookBodyBytes {
		return webhookError(http.StatusRequestEntityTooLarge, "payload_too_large")
	}
	response, err := c.receiveWebhook(ctx, request)
	if err == nil {
		return response
	}
	var refused *Error
	if errors.As(err, &refused) {
		response = webhookError(refused.Status, string(refused.Code))
		if refused.Code == codeWebhookSecretMissing {
			response.Body["message"] = refused.Message
		}
		return response
	}
	return webhookError(http.StatusServiceUnavailable, string(codeWebhookSecretsUnavailable))
}

const (
	codeWebhookSecretsUnavailable Code = "webhook_secrets_unavailable"
	codeWebhookSecretMissing      Code = "webhook_secret_missing"
)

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
	if _, failure := verifyWebhookSignature(header, request.Body, nil, now); failure != "" && failure != "no_matching_signature" {
		return webhookError(webhookFailureStatus(failure), failure), nil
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

	delivery, failure := verifyWebhookSignature(header, request.Body, secrets, now)
	// A signature that matches no known secret may have been made with one
	// rotated in since the secrets were loaded.
	if failure == "no_matching_signature" && !explicit {
		refreshed, err := c.webhookSecrets(true)
		if err != nil {
			return WebhookResponse{}, err
		}
		secrets = refreshed
		delivery, failure = verifyWebhookSignature(header, request.Body, secrets, now)
	}
	if failure != "" {
		return webhookError(webhookFailureStatus(failure), failure), nil
	}

	matching := func() []webhookSecret {
		if explicit {
			return nil
		}
		var matched []webhookSecret
		for _, secret := range secrets {
			if _, failure := verifyWebhookSignature(header, request.Body, []webhookSecret{secret}, now); failure == "" {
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
	invalid := func(code string) WebhookResponse { return webhookError(http.StatusBadRequest, code) }

	var probe any
	if json.Unmarshal(body, &probe) != nil {
		return invalid("invalid_json")
	}
	var envelope webhookEnvelope
	if _, isObject := probe.(map[string]any); !isObject || json.Unmarshal(body, &envelope) != nil ||
		envelope.ID == nil || envelope.Type == nil || *envelope.ID != delivery.id {
		return invalid("invalid_envelope")
	}
	id, eventType := *envelope.ID, *envelope.Type
	fields, known := webhookDataFields[eventType]
	event := &WebhookEvent{ID: id, Type: eventType, Data: envelope.Data, SignedAt: delivery.signedAt}
	if known {
		var ok bool
		if event, ok = knownWebhookEvent(envelope, fields, delivery); !ok {
			return invalid("invalid_envelope")
		}
	}

	outcome := func(status int, kind string) WebhookResponse {
		if status == http.StatusOK {
			return WebhookResponse{Status: status, Body: map[string]any{"ok": true, "kind": kind, "id": id}}
		}
		return WebhookResponse{Status: status, Body: map[string]any{"error": kind, "id": id}}
	}
	token, tracked := "", false
	if store := c.webhooks.store; store != nil {
		claim, err := store.Claim(ctx, id)
		switch {
		case err != nil:
			return outcome(http.StatusServiceUnavailable, "store_unavailable")
		case claim.State == WebhookProcessed:
			return outcome(http.StatusOK, "duplicate")
		case claim.State == WebhookInFlight:
			return outcome(http.StatusServiceUnavailable, "in_flight")
		case claim.State == WebhookFresh && claim.Token != "":
			token, tracked = claim.Token, true
		}
	}
	settle := func(processed bool) {
		if tracked {
			_ = c.webhooks.store.Settle(context.WithoutCancel(ctx), id, token, processed)
		}
	}

	handler, kind := c.webhooks.handlers[eventType], "handled"
	switch {
	case !known:
		handler, kind = c.webhooks.unknown, "unknown_type"
	case handler == nil:
		kind = "ignored"
	}
	if handler != nil {
		if err := runWebhookHandler(ctx, handler, event); err != nil {
			if known {
				settle(false)
				c.logf("webhook %s (%s) failed: %v", id, eventType, err)
				return outcome(http.StatusInternalServerError, "handler_error")
			}
			c.logf("webhook %s of unknown type %s failed: %v", id, eventType, err)
		}
	}
	settle(true)
	return outcome(http.StatusOK, kind)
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
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "payload_too_large"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBodyBytes+1))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "raw_body_unavailable"})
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
		if label.Kind == "production" {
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
