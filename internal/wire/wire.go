// Package wire implements the request-signing format shared by every Farther
// Shore backend SDK. The vectors in testdata pin it byte for byte.
package wire

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

const (
	MaxBodyBytes      = 10 * 1024 * 1024
	EmptyBodySHA256   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	StreamingBodyHash = "STREAM"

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

// IsSecretKey reports whether key has the prefix of a live or test secret
// key.
func IsSecretKey(key string) bool {
	return strings.HasPrefix(key, SecretKeyLivePrefix) || strings.HasPrefix(key, SecretKeyTestPrefix)
}
