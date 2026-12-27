package backendtest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/internal/wire"
)

// WebhookOption changes the webhook [Platform.Webhook] builds.
type WebhookOption func(*webhook)

type webhook struct {
	id          string
	businessID  string
	environment string
	at          time.Time
	secretKey   string
	change      func(map[string]any)
}

// WebhookID sets the event id. The default is unique per call. Deliver two
// webhooks with the same id to model a redelivery.
func WebhookID(id string) WebhookOption { return func(w *webhook) { w.id = id } }

// WebhookBusiness sends the event for a business other than [BusinessID].
func WebhookBusiness(id string) WebhookOption { return func(w *webhook) { w.businessID = id } }

// WebhookEnvironment sends the event for a preview environment instead of
// production.
func WebhookEnvironment(id string) WebhookOption { return func(w *webhook) { w.environment = id } }

// WebhookAt sets when the delivery is signed. The default is now.
func WebhookAt(t time.Time) WebhookOption { return func(w *webhook) { w.at = t } }

// WebhookForSecretKey signs the delivery for the backend that holds another
// secret key than [SecretKey], which a client refuses.
func WebhookForSecretKey(secretKey string) WebhookOption {
	return func(w *webhook) { w.secretKey = secretKey }
}

// WebhookEnvelope changes the event's envelope before it is signed, to model
// an event the platform would not send today: for example one that still
// carries an environment's old slug, or one for an environment since deleted.
func WebhookEnvelope(change func(envelope map[string]any)) WebhookOption {
	return func(w *webhook) { w.change = change }
}

// Webhook returns a signed webhook delivery for the backend, as Farther Shore
// would send it: a POST to [backend.WebhookPath] carrying an event of the
// given type, such as [backend.WebhookEventTypeSubscriptionCanceled], with
// data as its payload. Serve it with the backend's handler.
func (p *Platform) Webhook(eventType backend.WebhookEventType, data any, options ...WebhookOption) *http.Request {
	p.t.Helper()
	w := webhook{businessID: BusinessID, at: time.Now(), secretKey: SecretKey}
	for _, option := range options {
		option(&w)
	}
	if w.id == "" {
		w.id = uniqueID("evt_")
	}
	label := p.environmentLabel(w.environment)
	envelope := map[string]any{
		"id": w.id, "type": string(eventType), "createdAt": w.at.UTC().Format(time.RFC3339),
		"businessId": w.businessID, "environmentId": label[wire.LabelID], "environment": label,
		"data": data,
	}
	if w.change != nil {
		w.change(envelope)
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		p.t.Fatalf("backendtest: encode the event: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, backend.WebhookPath, bytes.NewReader(body))
	req.Header.Set(wire.HeaderContentType, wire.ContentTypeJSON)
	p.SignWebhook(req, body, WebhookID(w.id), WebhookAt(w.at), WebhookForSecretKey(w.secretKey))
	req.Header.Set(wire.HeaderWebhookEvent, string(eventType))
	return req
}

// SignWebhook signs a webhook delivery you built yourself, with body as its
// exact bytes. The business, environment and event type are signed as body
// states them. Only the [WebhookID], [WebhookAt] and [WebhookForSecretKey]
// options apply: the others change an event that [Platform.Webhook] builds.
func (p *Platform) SignWebhook(r *http.Request, body []byte, options ...WebhookOption) {
	p.t.Helper()
	w := webhook{at: time.Now(), secretKey: SecretKey}
	for _, option := range options {
		option(&w)
	}
	if w.id == "" {
		w.id = uniqueID("evt_")
	}
	var claims struct {
		Type          string `json:"type"`
		BusinessID    string `json:"businessId"`
		EnvironmentID string `json:"environmentId"`
	}
	// A body that is not an event is signed too, so a test can check that the
	// client refuses it.
	_ = json.Unmarshal(body, &claims)
	delivery := wire.SignedWebhook{
		WebhookID: w.id, Timestamp: w.at.Unix(), BusinessID: claims.BusinessID, EnvironmentID: claims.EnvironmentID,
		EventType: claims.Type, BodyHash: wire.HashBody(body), KeyIDs: []string{wire.SecretKeyID(w.secretKey)},
	}
	canonical, err := delivery.Canonical(webhookKeyID)
	if err != nil {
		p.t.Fatalf("backendtest: sign the webhook: %v", err)
	}
	r.Header.Set(wire.HeaderWebhookID, w.id)
	r.Header.Set(wire.HeaderWebhookTimestamp, strconv.FormatInt(delivery.Timestamp, 10))
	r.Header.Set(wire.HeaderWebhookSignature, wire.SignText(p.keys.webhook, canonical))
	r.Header.Set(wire.HeaderCertificate, p.certificate(wire.PurposeWebhook, w.at))
	r.Header.Set(wire.HeaderKeyIDs, p.keyIDs(delivery.KeyIDs))
}
