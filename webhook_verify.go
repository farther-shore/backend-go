package backend

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type webhookDelivery struct {
	id       string
	signedAt time.Time
}

var webhookTimestampPattern = regexp.MustCompile(`^\d{1,12}$`)

// verifyWebhookSignature checks the delivery's signature against each
// secret. It returns a failure reason, or "" when one matches.
func verifyWebhookSignature(header func(string) string, body []byte, secrets []webhookSecret, now time.Time) (webhookDelivery, string) {
	id := header(webhookIDHeader)
	timestampRaw := header(webhookTimestampHeader)
	signatures := header(webhookSignatureHeader)
	if id == "" || timestampRaw == "" || signatures == "" {
		return webhookDelivery{}, "missing_headers"
	}
	if !webhookTimestampPattern.MatchString(timestampRaw) {
		return webhookDelivery{}, "invalid_timestamp"
	}
	timestamp, _ := strconv.ParseInt(timestampRaw, 10, 64)
	if delta := now.Unix() - timestamp; delta > webhookTolerance || delta < -webhookTolerance {
		return webhookDelivery{}, "timestamp_out_of_tolerance"
	}

	var presented [][]byte
	for _, entry := range strings.Split(signatures, " ") {
		version, mac, found := strings.Cut(entry, ",")
		if !found || version != "v1" {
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
				return webhookDelivery{id: id, signedAt: time.Unix(timestamp, 0).UTC()}, ""
			}
		}
	}
	return webhookDelivery{}, "no_matching_signature"
}

// webhookSecretKey returns the signing key a secret stands for.
func webhookSecretKey(secret string) ([]byte, bool) {
	var key []byte
	switch {
	case strings.HasPrefix(secret, "fswh_"):
		key, _ = decodeLenientBase64(strings.TrimPrefix(secret, "fswh_"))
	case strings.HasPrefix(secret, "whsec_"):
		key, _ = decodeLenientBase64(strings.TrimPrefix(secret, "whsec_"))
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
	id, okID := nullableString(fields["id"])
	slug, okSlug := nullableString(fields["slug"])
	name, okName := nullableString(fields["name"])
	kind, okKind := nullableString(fields["kind"])
	branch, okBranch := nullableString(fields["branch"])
	if !okID || !okSlug || !okName || !okKind || !okBranch ||
		slug == nil || *slug == "" || name == nil || *name == "" || kind == nil ||
		(*kind != "production" && *kind != "preview") ||
		!sameID(id, environmentID) || (*kind == "production") != (id == nil) {
		return EnvironmentLabel{}, false
	}
	return EnvironmentLabel{ID: id, Slug: *slug, Name: *name, Kind: *kind, Branch: branch}, true
}

func scopeCoversKind(scope, kind string) bool {
	return scope == "all" || scope == "kind:"+kind || (scope == "non-production" && kind != "production")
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
	refuse := func(status int, code string) (*WebhookResponse, error) {
		response := webhookError(status, code)
		return &response, nil
	}
	environmentID, ok := nullableString(envelope.EnvironmentID)
	if !ok {
		return refuse(http.StatusBadRequest, "invalid_envelope")
	}
	label, ok := environmentLabelOf(envelope.Environment, environmentID)
	if !ok {
		return refuse(http.StatusBadRequest, "invalid_envelope")
	}

	config, err := c.bootstrap.get()
	if err != nil {
		return nil, err
	}
	if _, listed := findEnvironment(config.Environments, environmentID); !listed {
		key := "webhook-environment:production"
		if environmentID != nil {
			key = "webhook-environment:" + *environmentID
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
		return refuse(http.StatusUnauthorized, "environment_mismatch")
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
			return refuse(http.StatusUnauthorized, "environment_mismatch")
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
		return refuse(http.StatusUnauthorized, "environment_mismatch")
	}
	var businessID string
	if json.Unmarshal(envelope.BusinessID, &businessID) != nil || businessID != config.Business.ID {
		return refuse(http.StatusUnauthorized, "business_mismatch")
	}
	return nil, nil
}
