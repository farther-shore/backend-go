package wire

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The cases every backend SDK verifies identically. testdata/request-signing-v2.json
// is a copy of the shared file; see testdata's sync script.

type vectorKey struct {
	KeyID     string `json:"kid"`
	Seed      string `json:"seed"`
	PublicKey string `json:"publicKey"`
}

type vectorProof struct {
	Name        string `json:"name"`
	Now         int64  `json:"now"`
	Certificate string `json:"certificate"`
	Signature   string `json:"signature"`
	BodyHash    string `json:"recomputedBodyHash"`
	OwnKeyID    string `json:"ownKeyId"`
	Canonical   string `json:"expectedCanonicalString"`
	Expected    string `json:"expected"`
}

type signingVectors struct {
	Constants struct {
		WindowSeconds                 int64             `json:"windowSeconds"`
		ClockSkewSeconds              int64             `json:"clockSkewSeconds"`
		CertificateMaxLifetimeSeconds int64             `json:"certificateMaxLifetimeSeconds"`
		MaxKeyIDs                     int               `json:"maxKeyIds"`
		RequestHeaders                map[string]string `json:"requestHeaders"`
		WebhookHeaders                map[string]string `json:"webhookHeaders"`
	} `json:"constants"`
	Roots []struct {
		KeyID     string `json:"kid"`
		PublicKey string `json:"publicKey"`
	} `json:"roots"`
	TestKeys struct {
		Roots   []vectorKey `json:"roots"`
		Request vectorKey   `json:"request"`
		Webhook vectorKey   `json:"webhook"`
	} `json:"testKeys"`
	Secrets []struct {
		Name   string `json:"name"`
		Secret string `json:"secret"`
		KeyID  string `json:"keyId"`
	} `json:"secrets"`
	Requests []struct {
		vectorProof
		Signed struct {
			SignedRequest
			CertificateKid string `json:"certificateKid"`
		} `json:"signed"`
	} `json:"requests"`
	Webhooks []struct {
		vectorProof
		Signed struct {
			SignedWebhook
			CertificateKid string `json:"certificateKid"`
		} `json:"signed"`
	} `json:"webhooks"`
}

// verdicts maps the shared file's codes to this package's. The last three
// have a good signature: which backend, environment and business a request is
// for is the client's check, and the client's own vector test covers it.
var verdicts = map[string]Refusal{
	"ok":                    Accepted,
	"certificate_invalid":   CertificateInvalid,
	"unknown_platform_root": UnknownPlatformRoot,
	"certificate_expired":   CertificateExpired,
	"bad_signature":         BadSignature,
	"expired_signature":     ExpiredSignature,
	"body_hash_mismatch":    BodyHashMismatch,
	"key_not_authorized":    KeyNotAuthorized,
	"backend_mismatch":      Accepted,
	"environment_mismatch":  Accepted,
	"business_mismatch":     Accepted,
}

func loadVectors(t testing.TB) (signingVectors, []Root) {
	t.Helper()
	data, err := os.ReadFile("testdata/request-signing-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors signingVectors
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Requests) < 21 || len(vectors.Webhooks) < 4 || len(vectors.Roots) != 2 {
		t.Fatalf("the vector file is short: %d requests, %d webhooks, %d roots",
			len(vectors.Requests), len(vectors.Webhooks), len(vectors.Roots))
	}
	var roots []Root
	for _, root := range vectors.Roots {
		roots = append(roots, Root{KeyID: root.KeyID, PublicKey: root.PublicKey})
	}
	return vectors, roots
}

func (v vectorProof) proof(roots []Root) Proof {
	return Proof{Signature: v.Signature, Certificate: v.Certificate, BodyHash: v.BodyHash, KeyID: v.OwnKeyID, Roots: roots, Now: time.Unix(v.Now, 0)}
}

func (v vectorProof) check(t *testing.T, canonical string, err error, got Refusal) {
	t.Helper()
	if err != nil || canonical != v.Canonical {
		t.Errorf("canonical text (%v):\n got %q\nwant %q", err, canonical, v.Canonical)
	}
	want, known := verdicts[v.Expected]
	if !known || got != want {
		t.Errorf("verdict = %d, want %d (%s)", got, want, v.Expected)
	}
}

func TestSigningVectors(t *testing.T) {
	vectors, roots := loadVectors(t)
	for _, vector := range vectors.Requests {
		t.Run("request/"+vector.Name, func(t *testing.T) {
			signed := vector.Signed.SignedRequest
			canonical, err := signed.Canonical(vector.Signed.CertificateKid)
			vector.check(t, canonical, err, VerifyRequest(signed, vector.proof(roots)))
		})
	}
	for _, vector := range vectors.Webhooks {
		t.Run("webhook/"+vector.Name, func(t *testing.T) {
			signed := vector.Signed.SignedWebhook
			canonical, err := signed.Canonical(vector.Signed.CertificateKid)
			vector.check(t, canonical, err, VerifyWebhook(signed, vector.proof(roots)))
		})
	}
}

func TestSigningConstantsMatchTheSharedFile(t *testing.T) {
	vectors, _ := loadVectors(t)
	c := vectors.Constants
	if c.WindowSeconds != SignatureWindowSeconds || c.ClockSkewSeconds != ClockSkewSeconds ||
		c.CertificateMaxLifetimeSeconds != CertificateMaxLifetimeSeconds || c.MaxKeyIDs != MaxKeyIDs {
		t.Errorf("constants differ from the shared file: %+v", c)
	}
	if want := map[string]string{
		"signature": HeaderSignature, "certificate": HeaderCertificate, "keyIds": HeaderKeyIDs,
		"environmentEpoch": HeaderEnvironmentEpoch, "reportUrl": HeaderReportURL,
	}; !reflect.DeepEqual(c.RequestHeaders, want) {
		t.Errorf("request headers = %v, want %v", c.RequestHeaders, want)
	}
	if want := map[string]string{
		"signature": HeaderWebhookSignature, "certificate": HeaderCertificate, "webhookId": HeaderWebhookID,
		"timestamp": HeaderWebhookTimestamp, "keyIds": HeaderKeyIDs,
	}; !reflect.DeepEqual(c.WebhookHeaders, want) {
		t.Errorf("webhook headers = %v, want %v", c.WebhookHeaders, want)
	}
	for _, secret := range vectors.Secrets {
		if got := SecretKeyID(secret.Secret); got != secret.KeyID {
			t.Errorf("SecretKeyID(%s) = %s, want %s", secret.Name, got, secret.KeyID)
		}
	}
}

func signingKey(t testing.TB, key vectorKey) ed25519.PrivateKey {
	t.Helper()
	seed, err := hex.DecodeString(key.Seed)
	if err != nil {
		t.Fatal(err)
	}
	return ed25519.NewKeyFromSeed(seed)
}

// Signing the vectors again gives the same bytes, so the test kit signs what
// the platform would.
func TestSigningReproducesTheVectors(t *testing.T) {
	vectors, _ := loadVectors(t)
	accepted := vectors.Requests[0]
	if got := SignText(signingKey(t, vectors.TestKeys.Request), accepted.Canonical); got != accepted.Signature {
		t.Errorf("request signature = %s, want %s", got, accepted.Signature)
	}
	certificate, _, _, ok := parseCertificate(accepted.Certificate)
	if !ok {
		t.Fatal("the accepted vector's certificate did not parse")
	}
	issued, err := certificate.Issue(signingKey(t, vectors.TestKeys.Roots[0]))
	if err != nil || issued != accepted.Certificate {
		t.Errorf("Issue = %q, %v; want the vector's certificate", issued, err)
	}
}

func TestMalformedCertificatesAreRefused(t *testing.T) {
	vectors, roots := loadVectors(t)
	accepted := vectors.Requests[0]
	root := signingKey(t, vectors.TestKeys.Roots[0])
	encoded, signature, _ := strings.Cut(accepted.Certificate, ".")
	raw, _ := base64.RawURLEncoding.DecodeString(encoded)
	text := string(raw)
	// signedText is a certificate a root really signed, over text that is not
	// a certificate this format allows.
	signedText := func(text string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(text)) + "." + SignText(root, text)
	}
	for name, certificate := range map[string]string{
		"empty":                  "",
		"one part":               encoded,
		"three parts":            accepted.Certificate + ".AAAA",
		"padded":                 encoded + "=." + signature,
		"standard base64":        "+/+/." + signature,
		"line break in encoding": encoded[:8] + "\n" + encoded[8:] + "." + signature,
		"invalid UTF-8":          signedText(text[:len(text)-1] + "\xff"),
		"missing field":          signedText(strings.Join(strings.Split(text, "\n")[:6], "\n")),
		"extra field":            signedText(text + "\nextra:1"),
		"fields out of order":    signedText(strings.Replace(text, "purpose:request\nkid:", "kid:x\npurpose:", 1)),
		"carriage return":        signedText(strings.Replace(text, "\nkid:", "\r\nkid:", 1)),
		"another version":        signedText(strings.Replace(text, "fs-certificate:1", "fs-certificate:2", 1)),
		"unknown purpose":        signedText(strings.Replace(text, "purpose:request", "purpose:other", 1)),
		"leading zero":           signedText(strings.Replace(text, "not-before:", "not-before:0", 1)),
		"signed number":          signedText(strings.Replace(text, "not-before:", "not-before:+", 1)),
		"huge number":            signedText(strings.Replace(text, "not-after:", "not-after:99999999999999999999", 1)),
		"short public key":       signedText(strings.Replace(text, "public-key:", "public-key:AAAA\x00", 1)),
		"signature of nothing":   encoded + ".",
	} {
		t.Run(name, func(t *testing.T) {
			proof := accepted.proof(roots)
			proof.Certificate = certificate
			if got := VerifyRequest(accepted.Signed.SignedRequest, proof); got != CertificateInvalid {
				t.Errorf("verdict = %d, want %d", got, CertificateInvalid)
			}
		})
	}
}

func TestCanonicalRefusesValuesNoSignatureCovers(t *testing.T) {
	vectors, roots := loadVectors(t)
	accepted := vectors.Requests[0]
	for name, change := range map[string]func(*SignedRequest){
		"line break":         func(r *SignedRequest) { r.Path += "\nquery:" },
		"carriage return":    func(r *SignedRequest) { r.RouteID = "a\rb" },
		"negative timestamp": func(r *SignedRequest) { r.Timestamp = -1 },
		"unsafe timestamp":   func(r *SignedRequest) { r.Timestamp = maxSafeInteger + 1 },
		"epoch zero":         func(r *SignedRequest) { r.EnvironmentEpoch = 0 },
		"http report URL":    func(r *SignedRequest) { r.ReportURL = "http://api.example.com/x" },
		"relative URL":       func(r *SignedRequest) { r.ReportURL = "/x" },
		"URL with user info": func(r *SignedRequest) { r.ReportURL = "https://a:b@api.example.com/x" },
		"URL with no host":   func(r *SignedRequest) { r.ReportURL = "https:///x" },
		"no key ids":         func(r *SignedRequest) { r.KeyIDs = nil },
	} {
		t.Run(name, func(t *testing.T) {
			signed := accepted.Signed.SignedRequest
			change(&signed)
			if text, err := signed.Canonical(accepted.Signed.CertificateKid); err == nil {
				t.Errorf("Canonical accepted it: %q", text)
			}
			if got := VerifyRequest(signed, accepted.proof(roots)); got != BadSignature {
				t.Errorf("verdict = %d, want %d", got, BadSignature)
			}
		})
	}
	webhook := vectors.Webhooks[0].Signed
	for name, change := range map[string]func(*SignedWebhook){
		"line break":         func(w *SignedWebhook) { w.EventType += "\n" },
		"negative timestamp": func(w *SignedWebhook) { w.Timestamp = -1 },
		"body hash":          func(w *SignedWebhook) { w.BodyHash = StreamingBodyHash },
	} {
		signed := webhook.SignedWebhook
		change(&signed)
		if text, err := signed.Canonical(webhook.CertificateKid); err == nil {
			t.Errorf("webhook %s: Canonical accepted it: %q", name, text)
		}
	}
	if _, err := webhook.Canonical("not a key name"); err == nil {
		t.Error("a malformed certificate key id was accepted")
	}
}

func TestParseKeyIDs(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var many []string
	for i := range MaxKeyIDs + 1 {
		many = append(many, SecretKeyID(string(rune('a'+i))))
	}
	most, err := JoinKeyIDs(many[:MaxKeyIDs])
	if err != nil {
		t.Fatal(err)
	}
	for header, want := range map[string]bool{
		a: true, a + "," + b: true, most: true,
		"": false, b + "," + a: false, a + "," + a: false, a + ", " + b: false, a + ",": false,
		strings.ToUpper(a): false, a[1:]: false, most + "," + strings.Repeat("f", 64): false,
	} {
		if _, ok := ParseKeyIDs(header); ok != want {
			t.Errorf("ParseKeyIDs(%.80q) = %v, want %v", header, ok, want)
		}
	}
}

func TestParseInteger(t *testing.T) {
	for text, want := range map[string]bool{
		"0": true, "1": true, "9007199254740991": true,
		"": false, "-1": false, "+1": false, "01": false, "1.0": false, "1e3": false, " 1": false,
		"9007199254740992": false, "99999999999999999999": false,
	} {
		if _, ok := ParseInteger(text); ok != want {
			t.Errorf("ParseInteger(%q) = %v, want %v", text, ok, want)
		}
	}
}

// Whatever a caller sends, a refusal is the only outcome: never a panic.
func FuzzVerifyRequestNeverPanics(f *testing.F) {
	vectors, roots := loadVectors(f)
	accepted := vectors.Requests[0]
	f.Add(accepted.Certificate, accepted.Signature, accepted.Signed.ReportURL, accepted.Signed.Path)
	f.Add("..", "=", "https://[::1", "\x00")
	f.Fuzz(func(t *testing.T, certificate, signature, reportURL, path string) {
		signed := accepted.Signed.SignedRequest
		signed.ReportURL, signed.Path = reportURL, path
		proof := accepted.proof(roots)
		proof.Certificate, proof.Signature = certificate, signature
		if VerifyRequest(signed, proof) == Accepted &&
			(certificate != accepted.Certificate || signature != accepted.Signature || signed.Path != accepted.Signed.Path ||
				reportURL != accepted.Signed.ReportURL) {
			t.Error("changed input was accepted")
		}
	})
}

// A shared replay store keeps an id for the window plus the skew on both
// sides, so a signature must not be good for a fraction of a second longer.
func TestSignatureWindowCountsFractionsOfASecond(t *testing.T) {
	vectors, roots := loadVectors(t)
	v := vectors.Requests[0]
	signedAt := time.Unix(v.Signed.Timestamp, 0)
	for offset, want := range map[time.Duration]Refusal{
		-ClockSkewSeconds*time.Second - time.Millisecond:                         ExpiredSignature,
		-ClockSkewSeconds * time.Second:                                          Accepted,
		(SignatureWindowSeconds + ClockSkewSeconds) * time.Second:                Accepted,
		(SignatureWindowSeconds+ClockSkewSeconds)*time.Second + time.Millisecond: ExpiredSignature,
	} {
		proof := v.proof(roots)
		proof.Now = signedAt.Add(offset)
		if got := VerifyRequest(v.Signed.SignedRequest, proof); got != want {
			t.Errorf("signed %s ago: got %v, want %v", offset, got, want)
		}
	}
}
