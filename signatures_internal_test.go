package backend

import (
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// The shared request vectors, through the client's own checks: reading the
// headers, the signature, and which business, backend and environment the
// request is for. internal/wire checks the signed text and the webhooks.
func TestRequestVectorsThroughTheClientsChecks(t *testing.T) {
	raw, err := os.ReadFile("internal/wire/testdata/request-signing-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Roots []struct {
			KeyID     string `json:"kid"`
			PublicKey string `json:"publicKey"`
		} `json:"roots"`
		Requests []struct {
			Name        string             `json:"name"`
			Now         int64              `json:"now"`
			Certificate string             `json:"certificate"`
			Signature   string             `json:"signature"`
			BodyHash    string             `json:"recomputedBodyHash"`
			OwnKeyID    string             `json:"ownKeyId"`
			Signed      wire.SignedRequest `json:"signed"`
			Configured  struct {
				BusinessID    string `json:"businessId"`
				BackendID     string `json:"backendId"`
				EnvironmentID string `json:"environmentId"`
			} `json:"configured"`
			Expected string `json:"expected"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Requests) == 0 {
		t.Fatal("no vectors")
	}
	var roots []wire.Root
	for _, root := range vectors.Roots {
		roots = append(roots, wire.Root{KeyID: root.KeyID, PublicKey: root.PublicKey})
	}
	// How each verdict of the shared file is answered: "code" or "code reason".
	answers := map[string]string{
		"ok":                    "",
		"unknown_platform_root": "bad_signature unknown_platform_root",
		"certificate_invalid":   "bad_signature certificate_invalid",
		"certificate_expired":   "expired_signature certificate_expired",
		"bad_signature":         "bad_signature",
		"expired_signature":     "expired_signature",
		"body_hash_mismatch":    "body_hash_mismatch",
		"key_not_authorized":    "unknown_key_id key_not_authorized",
		"backend_mismatch":      "route_mismatch",
		"environment_mismatch":  "environment_mismatch",
		"business_mismatch":     "route_mismatch",
	}
	for _, vector := range vectors.Requests {
		t.Run(vector.Name, func(t *testing.T) {
			signed := vector.Signed
			keyIDs, err := wire.JoinKeyIDs(signed.KeyIDs)
			if err != nil {
				t.Fatal(err)
			}
			values := map[string]string{
				wire.HeaderSignature: vector.Signature, wire.HeaderCertificate: vector.Certificate,
				wire.HeaderKeyIDs: keyIDs, wire.HeaderReportURL: signed.ReportURL,
				wire.HeaderEnvironmentEpoch: strconv.FormatInt(signed.EnvironmentEpoch, 10),
				wire.HeaderRequestID:        signed.RequestID, wire.HeaderTimestamp: strconv.FormatInt(signed.Timestamp, 10),
				wire.HeaderBusinessID: signed.BusinessID, wire.HeaderBackendID: signed.BackendID,
				wire.HeaderEnvironmentID: signed.EnvironmentID, wire.HeaderRouteID: signed.RouteID,
				wire.HeaderPolicyVersion: signed.PolicyVersion, wire.HeaderBodyHash: signed.BodyHash,
			}
			configured := vector.Configured
			if configured.BusinessID == "" {
				configured.BusinessID = signed.BusinessID
			}
			identity := deploymentIdentity{
				businessID: configured.BusinessID, backendID: configured.BackendID,
				oneEnvironment: true, environmentID: &configured.EnvironmentID,
			}
			v := &verifier{
				identity: identity, keyID: vector.OwnKeyID, roots: roots,
				now: func() time.Time { return time.Unix(vector.Now, 0) },
			}
			check := func() error {
				headers, err := readSignedHeaders(func(name string) (string, bool) {
					value, ok := values[name]
					return value, ok
				})
				if err != nil {
					return err
				}
				request := Request{Method: signed.Method, Path: signed.Path, RawQuery: signed.Query}
				if headers, err = v.checkSignature(request, vector.BodyHash, headers); err != nil {
					return err
				}
				return identity.check(headers.request.BackendID, &headers.request.EnvironmentID, headers.request.EnvironmentEpoch)
			}
			var refused *Error
			got := ""
			if errors.As(check(), &refused) {
				got = strings.TrimSpace(string(refused.Code) + " " + refused.Details[wire.FieldReason])
			}
			if want, known := answers[vector.Expected]; !known || got != want {
				t.Errorf("answered %q, want %q (%s)", got, want, vector.Expected)
			}
		})
	}
}

// A builder who passes the "?" with the query gets a hint, because nothing
// else about the refusal would say so.
func TestABadSignatureMentionsALeadingQuestionMark(t *testing.T) {
	if err := refuseSignature(wire.BadSignature, "?a=1"); !strings.Contains(err.Message, "RawQuery") {
		t.Errorf("message = %q", err.Message)
	}
	if err := refuseSignature(wire.BadSignature, "a=1"); strings.Contains(err.Message, "RawQuery") {
		t.Errorf("message = %q", err.Message)
	}
}
