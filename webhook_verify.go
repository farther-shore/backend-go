package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// VerifiedWebhook is what a webhook delivery's signature covers. The event
// itself is in the delivery's body.
type VerifiedWebhook struct {
	// ID is unique per event and the same across redeliveries of it.
	ID string
	// SignedAt is when the delivery was signed.
	SignedAt   time.Time
	BusinessID string
	// EnvironmentID is the event's environment, nil for production.
	EnvironmentID *string
	Type          WebhookEventType
}

// WebhookVerificationError is returned by [VerifyWebhook] for a delivery it
// did not accept.
type WebhookVerificationError struct {
	// Reason is stable. Answer missing_headers with 400 and any other reason
	// with 401.
	Reason WebhookVerificationReason
	// Detail says more, for your own logs.
	Detail string
}

// Error implements the error interface.
func (e *WebhookVerificationError) Error() string {
	return fmt.Sprintf("farthershore: webhook not verified: %s: %s", e.Reason, e.Detail)
}

// VerifyWebhook checks that Farther Shore signed a webhook delivery for the
// backend that holds secretKey, within the last 60 seconds. It makes no
// network call and the secret key never leaves the process.
//
// It is for a receiver of your own, such as a worker with no [Client]. A
// client answers deliveries itself; see [WithWebhookHandler]. VerifyWebhook
// checks only the signature: it is up to you to check that BusinessID and
// EnvironmentID are ones you serve.
//
// roots replaces [PinnedPlatformRoots], for tests. A refused delivery returns
// a [*WebhookVerificationError].
func VerifyWebhook(secretKey string, request WebhookRequest, roots ...PlatformRoot) (*VerifiedWebhook, error) {
	if len(roots) == 0 {
		roots = PinnedPlatformRoots()
	}
	verified, refused := verifyWebhookSignature(request, wire.SecretKeyID(secretKey), wireRoots(roots), time.Now())
	if refused != nil {
		return nil, refused
	}
	return verified, nil
}

var webhookTimestampPattern = regexp.MustCompile(`^\d{1,12}$`)

// webhookRefusalDetails says in words why a delivery's signature was refused.
var webhookRefusalDetails = map[wire.Refusal]string{
	wire.CertificateInvalid:  string(SignatureRefusalReasonCertificateInvalid),
	wire.UnknownPlatformRoot: string(SignatureRefusalReasonUnknownPlatformRoot),
	wire.CertificateExpired:  string(SignatureRefusalReasonCertificateExpired),
	wire.KeyNotAuthorized:    string(SignatureRefusalReasonKeyNotAuthorized),
}

// verifyWebhookSignature checks a delivery's headers and signature. The
// business, environment and event type are signed but not sent as headers:
// they are read from the body the signature covers.
func verifyWebhookSignature(
	request WebhookRequest, keyID string, roots []wire.Root, now time.Time,
) (*VerifiedWebhook, *WebhookVerificationError) {
	refuse := func(reason WebhookVerificationReason, detail string) (*VerifiedWebhook, *WebhookVerificationError) {
		return nil, &WebhookVerificationError{Reason: reason, Detail: detail}
	}
	header := func(name string) string {
		if request.Header == nil {
			return ""
		}
		value, _ := request.Header(name)
		return value
	}
	signature, certificate := header(wire.HeaderWebhookSignature), header(wire.HeaderCertificate)
	id, sentAt, sentKeyIDs := header(wire.HeaderWebhookID), header(wire.HeaderWebhookTimestamp), header(wire.HeaderKeyIDs)
	if signature == "" || certificate == "" || id == "" || sentAt == "" || sentKeyIDs == "" {
		return refuse(WebhookVerificationReasonMissingHeaders, "a signature header is missing")
	}
	if !webhookTimestampPattern.MatchString(sentAt) {
		return refuse(WebhookVerificationReasonInvalidTimestamp, "the timestamp is not a number of seconds")
	}
	timestamp, _ := strconv.ParseInt(sentAt, 10, 64)
	keyIDs, ok := wire.ParseKeyIDs(sentKeyIDs)
	if !ok {
		return refuse(WebhookVerificationReasonMissingHeaders, "the key ids are malformed")
	}
	verified, ok := webhookClaims(request.Body)
	if !ok {
		return refuse(WebhookVerificationReasonNoMatchingSignature, "the body does not name a business, environment and event type")
	}
	verified.ID, verified.SignedAt = id, time.Unix(timestamp, 0).UTC()
	environmentID := ""
	if verified.EnvironmentID != nil {
		environmentID = *verified.EnvironmentID
	}
	bodyHash := wire.HashBody(request.Body)
	refusal := wire.VerifyWebhook(wire.SignedWebhook{
		WebhookID: id, Timestamp: timestamp, BusinessID: verified.BusinessID, EnvironmentID: environmentID,
		EventType: string(verified.Type), BodyHash: bodyHash, KeyIDs: keyIDs,
	}, wire.Proof{Signature: signature, Certificate: certificate, BodyHash: bodyHash, KeyID: keyID, Roots: roots, Now: now})
	switch refusal {
	case wire.Accepted:
		return verified, nil
	case wire.ExpiredSignature:
		return refuse(WebhookVerificationReasonTimestampOutOfTolerance, "the delivery was signed outside the signature window")
	default:
		detail := webhookRefusalDetails[refusal]
		if detail == "" {
			detail = string(ErrorCodeBadSignature)
		}
		return refuse(WebhookVerificationReasonNoMatchingSignature, detail)
	}
}

// webhookClaims reads the signed values a delivery carries in its body.
func webhookClaims(body []byte) (*VerifiedWebhook, bool) {
	var envelope webhookEnvelope
	if json.Unmarshal(body, &envelope) != nil || envelope.Type == nil {
		return nil, false
	}
	businessID, ok := nullableString(envelope.BusinessID)
	if !ok || businessID == nil {
		return nil, false
	}
	claims := &VerifiedWebhook{BusinessID: *businessID, Type: WebhookEventType(*envelope.Type)}
	if len(envelope.EnvironmentID) > 0 {
		if claims.EnvironmentID, ok = nullableString(envelope.EnvironmentID); !ok {
			return nil, false
		}
	}
	return claims, true
}

type webhookEnvelope struct {
	ID            *string         `json:"id"`
	Type          *string         `json:"type"`
	CreatedAt     json.RawMessage `json:"createdAt"`
	BusinessID    json.RawMessage `json:"businessId"`
	EnvironmentID json.RawMessage `json:"environmentId"`
	Environment   json.RawMessage `json:"environment"`
	Data          json.RawMessage `json:"data"`
}

// nullableString reads a JSON value that must be a string or null. ok is
// false for anything else, including an absent value.
func nullableString(raw json.RawMessage) (value *string, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	var text string
	if len(trimmed) == 0 || trimmed[0] != '"' || json.Unmarshal(trimmed, &text) != nil {
		return nil, false
	}
	return &text, true
}

func sameID(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// environmentLabelOf reads the envelope's environment, which must carry
// exactly the five label fields and agree with environmentID.
func environmentLabelOf(raw json.RawMessage, environmentID *string) (EnvironmentLabel, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 5 {
		return EnvironmentLabel{}, false
	}
	id, okID := nullableString(fields[wire.LabelID])
	slug, okSlug := nullableString(fields[wire.LabelSlug])
	name, okName := nullableString(fields[wire.LabelName])
	kind, okKind := nullableString(fields[wire.LabelKind])
	branch, okBranch := nullableString(fields[wire.LabelBranch])
	if !okID || !okSlug || !okName || !okKind || !okBranch ||
		slug == nil || *slug == "" || name == nil || *name == "" || kind == nil {
		return EnvironmentLabel{}, false
	}
	environmentKind := EnvironmentKind(*kind)
	if (environmentKind != EnvironmentKindProduction && environmentKind != EnvironmentKindPreview) ||
		!sameID(id, environmentID) || (environmentKind == EnvironmentKindProduction) != (id == nil) {
		return EnvironmentLabel{}, false
	}
	return EnvironmentLabel{ID: id, Slug: *slug, Name: *name, Kind: environmentKind, Branch: branch}, true
}

func scopeCoversKind(scope string, kind EnvironmentKind) bool {
	return scope == wire.ScopeAll || scope == wire.ScopeKindPrefix+string(kind) ||
		(scope == wire.ScopeNonProduction && kind != EnvironmentKindProduction)
}

// webhookEnvironmentRefresh prefixes the refresh-limiter key of a webhook
// for an environment this client does not know yet.
const webhookEnvironmentRefresh = "webhook-environment:"

// webhookConfiguration returns the configuration to check a verified delivery
// against, refreshed once when it does not list the event's environment yet.
func (c *Client) webhookConfiguration(ctx context.Context, environmentID *string) (*bootstrapSnapshot, error) {
	snapshot, err := c.bootstrap.get(ctx)
	if err != nil {
		return nil, err
	}
	// A client that serves one environment has nothing new to learn.
	if snapshot.identity.oneEnvironment {
		return snapshot, nil
	}
	if _, listed := findEnvironment(snapshot.config.Environments, environmentID); listed {
		return snapshot, nil
	}
	key := webhookEnvironmentRefresh + string(EnvironmentKindProduction)
	if environmentID != nil {
		key = webhookEnvironmentRefresh + *environmentID
	}
	if !c.limiter.tryAcquire(key) {
		return snapshot, nil
	}
	return c.bootstrap.refresh(ctx)
}

// checkWebhookEnvelope refuses a correctly signed delivery that is for
// another business, or for an environment this client does not serve. Both
// results are nil when the delivery may go through; err says the check itself
// could not be made.
func (c *Client) checkWebhookEnvelope(ctx context.Context, body []byte) (refused *Error, err error) {
	var envelope webhookEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return newError(ErrorCodeInvalidEnvelope, "the body is not an event: %w", err), nil
	}
	environmentID, ok := nullableString(envelope.EnvironmentID)
	if !ok {
		return newError(ErrorCodeInvalidEnvelope, "the event has no valid environmentId"), nil
	}
	label, ok := environmentLabelOf(envelope.Environment, environmentID)
	if !ok {
		return newError(ErrorCodeInvalidEnvelope, "the event has no valid environment"), nil
	}
	snapshot, err := c.webhookConfiguration(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	config, identity := snapshot.config, snapshot.identity

	listed, isListed := findEnvironment(config.Environments, environmentID)
	if environmentLabelConflicts(config.Environments, label, listed, isListed) {
		return newError(ErrorCodeEnvironmentMismatch, "the event's environment contradicts the ones this business has"), nil
	}
	// An environment that no longer exists is still accepted when the key's
	// scope covers its kind, so its last events are not lost.
	historical := environmentID != nil && !isListed
	if !historical || !scopeCoversKind(config.Environment.Scope, label.Kind) {
		if refused := config.accepts().check(environmentID); refused != nil {
			return refused, nil
		}
	}
	// A live environment is matched as the platform names it now, the way a
	// request is; the event's own label is used only once it is gone.
	current := label
	if isListed {
		current = listed
	}
	if (identity.oneEnvironment && !sameID(environmentID, identity.environmentID)) || !c.environment.serves(current, config.Environments, c.backendTarget != "") {
		return newError(ErrorCodeEnvironmentMismatch, "the event is for an environment this client is not set up to serve"), nil
	}
	if businessID, ok := nullableString(envelope.BusinessID); !ok || businessID == nil || *businessID != identity.businessID {
		return newError(ErrorCodeBusinessMismatch, "the event is for another business"), nil
	}
	return nil, nil
}
