// Package wire implements the request-signing format shared by every Farther
// Shore backend SDK. The signing vectors in testdata pin it byte for byte.
package wire

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

const (
	HeaderSignature     = "x-fs-signature"
	HeaderKeyID         = "x-fs-key-id"
	HeaderRequestID     = "x-fs-request-id"
	HeaderTimestamp     = "x-fs-timestamp"
	HeaderBusinessID    = "x-fs-business-id"
	HeaderEnvironmentID = "x-fs-environment-id"
	HeaderBackendID     = "x-fs-backend-id"
	HeaderRouteID       = "x-fs-route-id"
	HeaderPolicyVersion = "x-fs-policy-version"
	HeaderBodyHash      = "x-fs-body-hash"
	HeaderContext       = "x-fs-context"

	HeaderMetering          = "x-fs-metering"
	HeaderMeteringSignature = "x-fs-metering-sig"
	HeaderMeteringToken     = "x-fs-metering-token"

	// HeaderPrefix is the prefix of every header the platform owns.
	HeaderPrefix = "x-fs-"

	MaxBodyBytes      = 10 * 1024 * 1024
	EmptyBodySHA256   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	StreamingBodyHash = "STREAM"

	ClockSkewSeconds    = 5
	ReplayWindowSeconds = 300

	contextPrefix    = "fsctx."
	contextSuffix    = ".v1"
	maxContextLength = 16 * 1024
)

var exemptContentTypes = map[string]bool{
	"text/event-stream":        true,
	"application/octet-stream": true,
	"multipart/form-data":      true,
}

// BodyHashExempt reports whether a content type is signed with the streaming
// marker instead of a body hash.
func BodyHashExempt(contentType string) bool {
	base, _, _ := strings.Cut(contentType, ";")
	return exemptContentTypes[strings.ToLower(strings.TrimSpace(base))]
}

// HashBody returns the lowercase hex SHA-256 of b.
func HashBody(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SigningInput is the set of request fields the gateway signs.
type SigningInput struct {
	Method        string
	Path          string
	Query         string
	BodyHash      string
	RequestID     string
	Timestamp     int64
	BusinessID    string
	BackendID     string
	RouteID       string
	PolicyVersion string
	ContextHash   string
	EnvironmentID string
}

// CanonicalString builds the exact string the gateway signs.
func CanonicalString(in SigningInput) string {
	fields := [...][2]string{
		{"method", strings.ToUpper(in.Method)},
		{"path", in.Path},
		{"query", in.Query},
		{"body-hash", in.BodyHash},
		{"request-id", in.RequestID},
		{"timestamp", strconv.FormatInt(in.Timestamp, 10)},
		{"business-id", in.BusinessID},
		{"backend-id", in.BackendID},
		{"route-id", in.RouteID},
		{"policy-version", in.PolicyVersion},
		{"context-hash", in.ContextHash},
		{"environment-id", in.EnvironmentID},
	}
	var b strings.Builder
	for i, field := range fields {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(field[0])
		b.WriteByte(':')
		b.WriteString(field[1])
	}
	return b.String()
}

// JWK is an Ed25519 key in JSON Web Key form.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	D   string `json:"d,omitempty"`
	Kid string `json:"kid,omitempty"`
}

// PublicKey returns the Ed25519 public key the JWK holds.
func (k JWK) PublicKey() (ed25519.PublicKey, error) {
	if k.Kty != "OKP" || k.Crv != "Ed25519" {
		return nil, errors.New("wire: not an Ed25519 key")
	}
	raw, err := DecodeBase64URL(k.X)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("wire: malformed public key")
	}
	return raw, nil
}

// Verify checks a base64url Ed25519 signature over canonical. An undecodable
// key or signature is an error; a well-formed signature that does not match
// is (false, nil).
func Verify(canonical, signature string, key JWK) (bool, error) {
	public, err := key.PublicKey()
	if err != nil {
		return false, err
	}
	return VerifyKey(canonical, signature, public)
}

// VerifyKey is [Verify] for a key that has already been parsed.
func VerifyKey(canonical, signature string, public ed25519.PublicKey) (bool, error) {
	if len(public) != ed25519.PublicKeySize {
		return false, errors.New("wire: malformed public key")
	}
	sig, err := DecodeBase64URL(signature)
	if err != nil {
		return false, err
	}
	if len(sig) != ed25519.SignatureSize {
		return false, nil
	}
	return ed25519.Verify(public, []byte(canonical), sig), nil
}

// Sign signs canonical with an Ed25519 private JWK.
func Sign(canonical string, key JWK) (string, error) {
	seed, err := DecodeBase64URL(key.D)
	if err != nil || len(seed) != ed25519.SeedSize {
		return "", errors.New("wire: malformed private key")
	}
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), []byte(canonical))
	return base64.RawURLEncoding.EncodeToString(sig), nil
}

// HMAC returns the base64url HMAC-SHA256 of payload under secret.
func HMAC(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// DecodeBase64URL decodes unpadded or padded base64url.
func DecodeBase64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

var base64URLSegment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// DecodeContext decodes an x-fs-context header value into its claims. It
// performs no authentication: the request signature covers the header's hash.
func DecodeContext(header string) (map[string]any, bool) {
	if header == "" || len(header) > maxContextLength ||
		!strings.HasPrefix(header, contextPrefix) || !strings.HasSuffix(header, contextSuffix) {
		return nil, false
	}
	segment := header[len(contextPrefix) : len(header)-len(contextSuffix)]
	if !base64URLSegment.MatchString(segment) {
		return nil, false
	}
	decoded, err := DecodeBase64URL(segment)
	if err != nil {
		return nil, false
	}
	var value any
	if json.Unmarshal(decoded, &value) != nil {
		return nil, false
	}
	claims, ok := value.(map[string]any)
	return claims, ok
}

// EncodeContext encodes claims as an x-fs-context header value.
func EncodeContext(claims map[string]any) (string, error) {
	data, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return contextPrefix + base64.RawURLEncoding.EncodeToString(data) + contextSuffix, nil
}

// SecretKeyKind returns "live" or "test" from a secret key's prefix, or "".
func SecretKeyKind(key string) string {
	switch {
	case strings.HasPrefix(key, "fsrt_live_"):
		return "live"
	case strings.HasPrefix(key, "fsrt_test_"):
		return "test"
	}
	return ""
}
