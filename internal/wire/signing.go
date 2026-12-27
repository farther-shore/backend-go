package wire

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Platform signatures, version 2. A platform root, pinned in the release,
// signs a short-lived certificate for a signing key; that key signs each
// request or webhook. Everything needed to verify one is in its headers, so
// verification makes no network call.

const (
	// SignatureWindowSeconds is how long a signature is good for, and
	// ClockSkewSeconds how far apart the two clocks may be.
	SignatureWindowSeconds = 60
	ClockSkewSeconds       = 5

	// CertificateMaxLifetimeSeconds is the longest validity a certificate may
	// claim: seven days.
	CertificateMaxLifetimeSeconds = 7 * 24 * 60 * 60
	// MaxKeyIDs is the most key ids one signature may name.
	MaxKeyIDs = 16

	certificateVersion = "1"
	signatureVersion   = "2"
	keyIDSeparator     = ","
	schemeHTTPS        = "https"

	// maxSafeInteger is the largest integer every SDK's language holds
	// exactly.
	maxSafeInteger = 1<<53 - 1
)

// Purpose is what a certificate's key may sign.
type Purpose string

// The certificate purposes.
const (
	PurposeRequest Purpose = "request"
	PurposeWebhook Purpose = "webhook"
)

// Refusal is why a signature was not accepted.
type Refusal int

// The refusals. Accepted, the zero value, is none.
const (
	Accepted Refusal = iota
	CertificateInvalid
	UnknownPlatformRoot
	CertificateExpired
	BadSignature
	ExpiredSignature
	BodyHashMismatch
	KeyNotAuthorized
)

var (
	keyNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	keyIDPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	integerPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

// Root is a platform root key: its id and its raw public key in base64url.
type Root struct {
	KeyID     string
	PublicKey string
}

// field is one "name:value" line of a signed text.
type field struct{ name, value string }

// errLineBreak refuses a value that would add a line to a signed text.
var errLineBreak = errors.New("wire: a signed value must not contain a line break")

func joinFields(fields []field) (string, error) {
	var b strings.Builder
	for i, f := range fields {
		if strings.ContainsAny(f.value, "\r\n") {
			return "", errLineBreak
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(f.name)
		b.WriteByte(':')
		b.WriteString(f.value)
	}
	return b.String(), nil
}

// SecretKeyID returns the id of a secret key: the lowercase hex SHA-256 of it.
// A signature names the keys it is for by these ids, so a secret key is never
// sent.
func SecretKeyID(secret string) string { return HashBody([]byte(secret)) }

// ParseInteger parses an integer in its one accepted form: no sign, no
// leading zero, and at most 2^53-1.
func ParseInteger(text string) (int64, bool) {
	if !integerPattern.MatchString(text) {
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 64)
	return value, err == nil && value <= maxSafeInteger
}

// JoinKeyIDs returns the signed form of a set of key ids: sorted and joined
// with commas. It refuses none, more than [MaxKeyIDs], a duplicate, or an id
// that is not 64 lowercase hex digits.
func JoinKeyIDs(ids []string) (string, error) {
	if len(ids) == 0 || len(ids) > MaxKeyIDs {
		return "", errors.New("wire: a signature names 1 to 16 key ids")
	}
	sorted := slices.Sorted(slices.Values(ids))
	for i, id := range sorted {
		if !keyIDPattern.MatchString(id) {
			return "", errors.New("wire: malformed key id")
		}
		if i > 0 && sorted[i-1] == id {
			return "", errors.New("wire: duplicate key id")
		}
	}
	return strings.Join(sorted, keyIDSeparator), nil
}

// ParseKeyIDs reads the key ids header, which must already be in the form
// [JoinKeyIDs] writes.
func ParseKeyIDs(header string) ([]string, bool) {
	// Bounds the split: no accepted header has more separators than this.
	if strings.Count(header, keyIDSeparator) >= MaxKeyIDs {
		return nil, false
	}
	ids := strings.Split(header, keyIDSeparator)
	canonical, err := JoinKeyIDs(ids)
	return ids, err == nil && canonical == header
}

// decodeStrict decodes base64url in its one accepted form: no padding, no
// stray characters, no loose trailing bits.
func decodeStrict(text string) ([]byte, bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(decoded) == 0 || base64.RawURLEncoding.EncodeToString(decoded) != text {
		return nil, false
	}
	return decoded, true
}

func publicKeyOf(text string) (ed25519.PublicKey, bool) {
	raw, ok := decodeStrict(text)
	return raw, ok && len(raw) == ed25519.PublicKeySize
}

func verifyText(publicKey, signature, text string) bool {
	key, ok := publicKeyOf(publicKey)
	if !ok {
		return false
	}
	raw, ok := decodeStrict(signature)
	return ok && len(raw) == ed25519.SignatureSize && ed25519.Verify(key, []byte(text), raw)
}

// SignText signs a canonical text. The SDK itself never signs with a platform
// key; the test kit does, with a key of its own.
func SignText(key ed25519.PrivateKey, text string) string {
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(text)))
}

// EncodePublicKey returns a public key as certificates and roots carry it.
func EncodePublicKey(key ed25519.PublicKey) string { return base64.RawURLEncoding.EncodeToString(key) }

// Certificate says that a root vouches for one signing key, for one purpose,
// for a limited time.
type Certificate struct {
	Purpose   Purpose
	KeyID     string
	PublicKey string
	NotBefore int64
	NotAfter  int64
	RootKeyID string
}

func (c Certificate) fields() []field {
	return []field{
		{"fs-certificate", certificateVersion},
		{"purpose", string(c.Purpose)},
		{"kid", c.KeyID},
		{"public-key", c.PublicKey},
		{"not-before", strconv.FormatInt(c.NotBefore, 10)},
		{"not-after", strconv.FormatInt(c.NotAfter, 10)},
		{"root-kid", c.RootKeyID},
	}
}

// Issue returns the certificate as it is sent, signed by a root's key. Only
// the test kit issues certificates.
func (c Certificate) Issue(root ed25519.PrivateKey) (string, error) {
	text, err := joinFields(c.fields())
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString([]byte(text)) + "." + SignText(root, text), nil
}

// parseCertificate reads a certificate without checking its signature.
func parseCertificate(sent string) (certificate Certificate, text, signature string, ok bool) {
	encoded, signature, found := strings.Cut(sent, ".")
	if !found || strings.Contains(signature, ".") {
		return Certificate{}, "", "", false
	}
	raw, ok := decodeStrict(encoded)
	if !ok || !utf8.Valid(raw) || bytes.IndexByte(raw, '\r') >= 0 {
		return Certificate{}, "", "", false
	}
	text = string(raw)
	expected := Certificate{}.fields()
	lines := strings.Split(text, "\n")
	if len(lines) != len(expected) {
		return Certificate{}, "", "", false
	}
	values := make([]string, len(lines))
	for i, line := range lines {
		value, named := strings.CutPrefix(line, expected[i].name+":")
		if !named {
			return Certificate{}, "", "", false
		}
		values[i] = value
	}
	notBefore, okBefore := ParseInteger(values[4])
	notAfter, okAfter := ParseInteger(values[5])
	certificate = Certificate{
		Purpose: Purpose(values[1]), KeyID: values[2], PublicKey: values[3],
		NotBefore: notBefore, NotAfter: notAfter, RootKeyID: values[6],
	}
	ok = values[0] == certificateVersion && okBefore && okAfter &&
		(certificate.Purpose == PurposeRequest || certificate.Purpose == PurposeWebhook) &&
		keyNamePattern.MatchString(certificate.KeyID) && keyNamePattern.MatchString(certificate.RootKeyID)
	return certificate, text, signature, ok
}

// verifyCertificate checks a certificate against the trusted roots, for one
// purpose, at now in Unix seconds.
func verifyCertificate(sent string, roots []Root, purpose Purpose, now time.Time) (Certificate, Refusal) {
	certificate, text, signature, ok := parseCertificate(sent)
	if !ok {
		return Certificate{}, CertificateInvalid
	}
	trusted := slices.IndexFunc(roots, func(root Root) bool { return root.KeyID == certificate.RootKeyID })
	if trusted < 0 {
		return Certificate{}, UnknownPlatformRoot
	}
	if !verifyText(roots[trusted].PublicKey, signature, text) || certificate.Purpose != purpose {
		return Certificate{}, CertificateInvalid
	}
	if _, ok := publicKeyOf(certificate.PublicKey); !ok {
		return Certificate{}, CertificateInvalid
	}
	if certificate.NotAfter <= certificate.NotBefore ||
		certificate.NotAfter-certificate.NotBefore > CertificateMaxLifetimeSeconds ||
		now.Before(time.Unix(certificate.NotBefore-ClockSkewSeconds, 0)) ||
		now.After(time.Unix(certificate.NotAfter+ClockSkewSeconds, 0)) {
		return Certificate{}, CertificateExpired
	}
	return certificate, Accepted
}

// SignedRequest holds the values the gateway signs for one request.
type SignedRequest struct {
	Method           string
	Path             string
	Query            string
	BodyHash         string
	RequestID        string
	Timestamp        int64
	BusinessID       string
	BackendID        string
	EnvironmentID    string
	EnvironmentEpoch int64
	RouteID          string
	PolicyVersion    string
	ContextHash      string
	KeyIDs           []string
	ReportURL        string
}

// Canonical returns the exact text the gateway signs. An error means no such
// text exists, so no signature over it can be good.
func (r SignedRequest) Canonical(certificateKeyID string) (string, error) {
	if r.Timestamp < 0 || r.Timestamp > maxSafeInteger || r.EnvironmentEpoch < 1 || r.EnvironmentEpoch > maxSafeInteger {
		return "", errors.New("wire: a signed number is out of range")
	}
	if !keyNamePattern.MatchString(certificateKeyID) {
		return "", errors.New("wire: malformed certificate key id")
	}
	report, err := url.Parse(r.ReportURL)
	if err != nil || report.Scheme != schemeHTTPS || report.Host == "" || report.User != nil {
		return "", errors.New("wire: the report URL must be https with no user info")
	}
	keyIDs, err := JoinKeyIDs(r.KeyIDs)
	if err != nil {
		return "", err
	}
	return joinFields([]field{
		{"fs-request", signatureVersion},
		{"method", strings.ToUpper(r.Method)},
		{"path", r.Path},
		{"query", r.Query},
		{"body-hash", r.BodyHash},
		{"request-id", r.RequestID},
		{"timestamp", strconv.FormatInt(r.Timestamp, 10)},
		{"business-id", r.BusinessID},
		{"backend-id", r.BackendID},
		{"environment-id", r.EnvironmentID},
		{"environment-epoch", strconv.FormatInt(r.EnvironmentEpoch, 10)},
		{"route-id", r.RouteID},
		{"policy-version", r.PolicyVersion},
		{"context-hash", r.ContextHash},
		{"key-ids", keyIDs},
		{"report-url", r.ReportURL},
		{"certificate-kid", certificateKeyID},
	})
}

// SignedWebhook holds the values the platform signs for one webhook delivery.
type SignedWebhook struct {
	WebhookID     string
	Timestamp     int64
	BusinessID    string
	EnvironmentID string
	EventType     string
	BodyHash      string
	KeyIDs        []string
}

// Canonical returns the exact text the platform signs, as
// [SignedRequest.Canonical] does for a request.
func (w SignedWebhook) Canonical(certificateKeyID string) (string, error) {
	if w.Timestamp < 0 || w.Timestamp > maxSafeInteger {
		return "", errors.New("wire: a signed number is out of range")
	}
	if !keyIDPattern.MatchString(w.BodyHash) {
		return "", errors.New("wire: malformed body hash")
	}
	if !keyNamePattern.MatchString(certificateKeyID) {
		return "", errors.New("wire: malformed certificate key id")
	}
	keyIDs, err := JoinKeyIDs(w.KeyIDs)
	if err != nil {
		return "", err
	}
	return joinFields([]field{
		{"fs-webhook", signatureVersion},
		// A field is named like its header, without the prefix.
		{strings.TrimPrefix(HeaderWebhookID, HeaderPrefix), w.WebhookID},
		{"timestamp", strconv.FormatInt(w.Timestamp, 10)},
		{"business-id", w.BusinessID},
		{"environment-id", w.EnvironmentID},
		{"event-type", w.EventType},
		{"body-hash", w.BodyHash},
		{"key-ids", keyIDs},
		{"certificate-kid", certificateKeyID},
	})
}

// Proof is what a signature is checked with: the values sent beside it, and
// what this process trusts and is.
type Proof struct {
	Signature   string
	Certificate string
	// BodyHash is the hash of the body as received.
	BodyHash string
	// KeyID is the id of this process's own secret key.
	KeyID string
	Roots []Root
	Now   time.Time
}

// VerifyRequest checks a request's signature, in the order every SDK uses:
// certificate, signature, window, body, key id. It says nothing about which
// backend or environment the request is for.
func VerifyRequest(signed SignedRequest, proof Proof) Refusal {
	return proof.check(PurposeRequest, signed.Canonical, signed.Timestamp, signed.BodyHash, signed.KeyIDs)
}

// VerifyWebhook is [VerifyRequest] for a webhook delivery.
func VerifyWebhook(signed SignedWebhook, proof Proof) Refusal {
	return proof.check(PurposeWebhook, signed.Canonical, signed.Timestamp, signed.BodyHash, signed.KeyIDs)
}

func (p Proof) check(
	purpose Purpose, canonical func(certificateKeyID string) (string, error), timestamp int64, bodyHash string, keyIDs []string,
) Refusal {
	certificate, refusal := verifyCertificate(p.Certificate, p.Roots, purpose, p.Now)
	if refusal != Accepted {
		return refusal
	}
	// The certificate's key id is part of the signed text, so a signature
	// cannot be moved to another certificate.
	text, err := canonical(certificate.KeyID)
	if err != nil || !verifyText(certificate.PublicKey, p.Signature, text) {
		return BadSignature
	}
	if outsideWindow(timestamp, p.Now) {
		return ExpiredSignature
	}
	if p.BodyHash != bodyHash {
		return BodyHashMismatch
	}
	if !slices.Contains(keyIDs, p.KeyID) {
		return KeyNotAuthorized
	}
	return Accepted
}

// StillCurrent re-checks the two clocks of a request whose signature is
// already proven: the certificate's validity and the signature's window. A
// body can take longer to arrive than the window lasts, and a request id is
// remembered only that long, so both are read again once the body is in.
func StillCurrent(sent string, timestamp int64, now time.Time) Refusal {
	certificate, _, _, ok := parseCertificate(sent)
	if !ok {
		return CertificateInvalid
	}
	if now.Before(time.Unix(certificate.NotBefore-ClockSkewSeconds, 0)) ||
		now.After(time.Unix(certificate.NotAfter+ClockSkewSeconds, 0)) {
		return CertificateExpired
	}
	if outsideWindow(timestamp, now) {
		return ExpiredSignature
	}
	return Accepted
}

// outsideWindow reports whether now is outside a signature's window. A
// fraction of a second counts. Dropping it would accept a request for longer
// than its id is remembered.
func outsideWindow(timestamp int64, now time.Time) bool {
	return now.Before(time.Unix(timestamp-ClockSkewSeconds, 0)) ||
		now.After(time.Unix(timestamp+SignatureWindowSeconds+ClockSkewSeconds, 0))
}

// Valid reports whether the root has a well-formed id and an Ed25519 public
// key.
func (r Root) Valid() bool {
	_, ok := publicKeyOf(r.PublicKey)
	return ok && keyNamePattern.MatchString(r.KeyID)
}
