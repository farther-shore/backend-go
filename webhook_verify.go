package backend

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

type webhookDelivery struct {
	id       string
	signedAt time.Time
}

// webhookEnvironmentRefresh prefixes the refresh-limiter key of a webhook
// for an environment this client does not know yet.
const webhookEnvironmentRefresh = "webhook-environment:"

var webhookTimestampPattern = regexp.MustCompile(`^\d{1,12}$`)

// verifyWebhookSignature checks the delivery's signature against each
// secret. ok is true when one matches; otherwise failure says why not.
func verifyWebhookSignature(
	header func(string) string, body []byte, secrets []webhookSecret, now time.Time,
) (delivery webhookDelivery, failure WebhookVerificationReason, ok bool) {
	id := header(wire.HeaderWebhookID)
	timestampRaw := header(wire.HeaderWebhookTimestamp)
	signatures := header(wire.HeaderWebhookSignature)
	if id == "" || timestampRaw == "" || signatures == "" {
		return webhookDelivery{}, WebhookVerificationReasonMissingHeaders, false
	}
	if !webhookTimestampPattern.MatchString(timestampRaw) {
		return webhookDelivery{}, WebhookVerificationReasonInvalidTimestamp, false
	}
	timestamp, _ := strconv.ParseInt(timestampRaw, 10, 64)
	if delta := now.Unix() - timestamp; delta > webhookTolerance || delta < -webhookTolerance {
		return webhookDelivery{}, WebhookVerificationReasonTimestampOutOfTolerance, false
	}

	var presented [][]byte
	for _, entry := range strings.Split(signatures, wire.SignatureListSeparator) {
		version, mac, found := strings.Cut(entry, wire.WebhookSignatureSeparator)
		if !found || version != wire.WebhookSignatureVersion {
			continue
		}
		if decoded, ok := decodeLenientBase64(mac); ok {
			presented = append(presented, decoded)
		}
	}
	signed := make([]byte, 0, len(id)+len(timestampRaw)+len(body)+2)
	signed = append(signed, id...)
	signed = append(signed, '.')
	signed = strconv.AppendInt(signed, timestamp, 10)
	signed = append(signed, '.')
	signed = append(signed, body...)
	for _, secret := range secrets {
		key, ok := webhookSecretKey(secret.Secret)
		if !ok {
			continue
		}
		mac := hmac.New(sha256.New, key)
		mac.Write(signed)
		expected := mac.Sum(nil)
		for _, candidate := range presented {
			if hmac.Equal(candidate, expected) {
				return webhookDelivery{id: id, signedAt: time.Unix(timestamp, 0).UTC()}, "", true
			}
		}
	}
	return webhookDelivery{}, WebhookVerificationReasonNoMatchingSignature, false
}

// webhookSecretKey returns the signing key a secret stands for.
func webhookSecretKey(secret string) ([]byte, bool) {
	var key []byte
	switch {
	case strings.HasPrefix(secret, wire.WebhookSecretPrefix):
		key, _ = decodeLenientBase64(strings.TrimPrefix(secret, wire.WebhookSecretPrefix))
	case strings.HasPrefix(secret, wire.StandardWebhookSecretPrefix):
		key, _ = decodeLenientBase64(strings.TrimPrefix(secret, wire.StandardWebhookSecretPrefix))
	default:
		key = []byte(secret)
	}
	return key, len(key) > 0
}

func decodeLenientBase64(value string) ([]byte, bool) {
	value = strings.TrimRight(strings.TrimSpace(value), "=")
	for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
		if decoded, err := encoding.DecodeString(value); err == nil {
			return decoded, true
		}
	}
	return nil, false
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

// checkWebhookEnvelope refuses a correctly signed delivery that is for
// another business, or for an environment the secret key or the matching
// signing secret does not cover. A nil response lets the delivery through.
func (c *Client) checkWebhookEnvelope(body []byte, matching []webhookSecret, explicit bool) (*WebhookResponse, error) {
	var envelope webhookEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		// Not this check's concern: dispatch refuses a body that is not JSON.
		return nil, nil //nolint:nilerr // see above
	}
	refuse := func(code ErrorCode) (*WebhookResponse, error) {
		response := webhookError(code)
		return &response, nil
	}
	environmentID, ok := nullableString(envelope.EnvironmentID)
	if !ok {
		return refuse(ErrorCodeInvalidEnvelope)
	}
	label, ok := environmentLabelOf(envelope.Environment, environmentID)
	if !ok {
		return refuse(ErrorCodeInvalidEnvelope)
	}

	config, err := c.bootstrap.get()
	if err != nil {
		return nil, err
	}
	if _, listed := findEnvironment(config.Environments, environmentID); !listed {
		key := webhookEnvironmentRefresh + string(EnvironmentKindProduction)
		if environmentID != nil {
			key = webhookEnvironmentRefresh + *environmentID
		}
		if c.limiter.tryAcquire(key) {
			if config, err = c.bootstrap.refresh(); err != nil {
				return nil, err
			}
		}
	}

	listed, isListed := findEnvironment(config.Environments, environmentID)
	mismatch := environmentLabelConflicts(config.Environments, label, listed, isListed)
	if mismatch {
		return refuse(ErrorCodeEnvironmentMismatch)
	}

	// An environment that no longer exists is still accepted when the key's
	// scope covers its kind, so its last events are not lost.
	historical := environmentID != nil && !isListed
	if !explicit {
		covered := false
		for _, secret := range matching {
			for _, id := range secret.EnvironmentIDs {
				covered = covered || sameID(id, environmentID)
			}
			covered = covered || (historical && scopeCoversKind(secret.Scope, label.Kind))
		}
		if !covered {
			return refuse(ErrorCodeEnvironmentMismatch)
		}
	}
	if !historical || !scopeCoversKind(config.Environment.Scope, label.Kind) {
		if err := config.accepts().check(environmentID); err != nil {
			return nil, err
		}
	}
	// A live environment is matched as the platform names it now, the way a
	// request is; the event's own label is used only once it is gone.
	current := label
	if isListed {
		current = listed
	}
	if !servesEnvironment(c.serving, current) {
		return refuse(ErrorCodeEnvironmentMismatch)
	}
	var businessID string
	if json.Unmarshal(envelope.BusinessID, &businessID) != nil || businessID != config.Business.ID {
		return refuse(ErrorCodeBusinessMismatch)
	}
	return nil, nil
}
