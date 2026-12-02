package backend

import (
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Signatures produced by the platform's own signer, for the three forms a
// signing secret can take and for a delivery signed with two secrets.
func TestWebhookSignatureVectors(t *testing.T) {
	const (
		id        = "evt_1"
		timestamp = "1750000000"
		body      = `{"id":"evt_1","type":"webhook.test","note":"café ☕"}`
		primary   = "fswh_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	)
	now := time.Unix(1750000000, 0)
	vectors := []struct {
		name, secret, signature string
	}{
		{"platform secret", primary, "v1,4qX67Rc9/HN9TQ/XMS+P96yPneadwoa6z99dcbYDrn8="},
		{"whsec secret", "whsec_YW5vdGhlci1zaWduaW5nLWtleS1vZi0zMi1ieXRlcyE=", "v1,a0ZALfSohA8L3w8xKWCLW9hYSPjHO4X5W9OhcZ3xc1c="},
		{"plain secret", "plain-utf8-secret", "v1,mBMAZfxpPANHoZcnS3NcGlcWYEzX+gmoXZtv0K+fj/4="},
		{"two signatures", primary, "v1,mBMAZfxpPANHoZcnS3NcGlcWYEzX+gmoXZtv0K+fj/4= v1,4qX67Rc9/HN9TQ/XMS+P96yPneadwoa6z99dcbYDrn8="},
	}
	verify := func(signature, signedBody string, at time.Time, secrets ...string) string {
		headers := map[string]string{wire.HeaderWebhookID: id, wire.HeaderWebhookTimestamp: timestamp, wire.HeaderWebhookSignature: signature}
		var candidates []webhookSecret
		for _, secret := range secrets {
			candidates = append(candidates, webhookSecret{Secret: secret})
		}
		_, failure, _ := verifyWebhookSignature(func(name string) string { return headers[name] }, []byte(signedBody), candidates, at)
		return string(failure)
	}
	for _, v := range vectors {
		t.Run(v.name, func(t *testing.T) {
			if failure := verify(v.signature, body, now, v.secret); failure != "" {
				t.Errorf("a valid signature was refused: %s", failure)
			}
			if failure := verify(v.signature, body, now, "fswh_b3RoZXI=", v.secret); failure != "" {
				t.Errorf("a valid signature was refused when another secret is tried first: %s", failure)
			}
			if failure := verify(v.signature, body+" ", now, v.secret); failure != string(WebhookVerificationReasonNoMatchingSignature) {
				t.Errorf("a changed body: %q", failure)
			}
			if failure := verify(v.signature, body, now, "fswh_b3RoZXI="); failure != string(WebhookVerificationReasonNoMatchingSignature) {
				t.Errorf("another secret: %q", failure)
			}
		})
	}

	signature := vectors[0].signature
	for name, tc := range map[string]struct {
		signature string
		at        time.Time
		want      string
	}{
		"at the edge of tolerance": {signature, now.Add(300 * time.Second), ""},
		"too old":                  {signature, now.Add(301 * time.Second), string(WebhookVerificationReasonTimestampOutOfTolerance)},
		"from the future":          {signature, now.Add(-301 * time.Second), string(WebhookVerificationReasonTimestampOutOfTolerance)},
		"unknown version":          {"v2," + signature[3:], now, string(WebhookVerificationReasonNoMatchingSignature)},
		"no version":               {signature[3:], now, string(WebhookVerificationReasonNoMatchingSignature)},
		"empty secret":             {signature, now, string(WebhookVerificationReasonNoMatchingSignature)},
	} {
		secret := primary
		if name == "empty secret" {
			secret = "fswh_"
		}
		if failure := verify(tc.signature, body, tc.at, secret); failure != tc.want {
			t.Errorf("%s: got %q, want %q", name, failure, tc.want)
		}
	}

	headers := map[string]string{wire.HeaderWebhookID: id, wire.HeaderWebhookTimestamp: "17500000000000", wire.HeaderWebhookSignature: signature}
	if _, failure, _ := verifyWebhookSignature(func(name string) string { return headers[name] }, []byte(body), nil, now); failure != WebhookVerificationReasonInvalidTimestamp {
		t.Errorf("a 14-digit timestamp: %q", failure)
	}
	delete(headers, wire.HeaderWebhookID)
	if _, failure, _ := verifyWebhookSignature(func(name string) string { return headers[name] }, []byte(body), nil, now); failure != WebhookVerificationReasonMissingHeaders {
		t.Errorf("no id header: %q", failure)
	}
}
