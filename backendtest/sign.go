package backendtest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/internal/wire"
)

// Names of the platform's throwaway keys.
const (
	rootKeyID    = "backendtest-root"
	requestKeyID = "backendtest-request"
	webhookKeyID = "backendtest-webhook"
)

// signingKeys are one platform's own keys, new for every test. A real
// platform root can never sign here: nobody outside Farther Shore has one.
type signingKeys struct {
	root, request, webhook ed25519.PrivateKey
	rootPublic             string
}

func newSigningKeys(t testing.TB) signingKeys {
	t.Helper()
	generate := func() ed25519.PrivateKey {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("backendtest: generate key: %v", err)
		}
		return private
	}
	keys := signingKeys{root: generate(), request: generate(), webhook: generate()}
	keys.rootPublic = publicKey(keys.root)
	return keys
}

func publicKey(private ed25519.PrivateKey) string {
	public, _ := private.Public().(ed25519.PublicKey)
	return wire.EncodePublicKey(public)
}

// certificate vouches for one of the platform's signing keys, around the time
// something is signed with it.
func (p *Platform) certificate(purpose wire.Purpose, at time.Time) string {
	p.t.Helper()
	keyID, key := requestKeyID, p.keys.request
	if purpose == wire.PurposeWebhook {
		keyID, key = webhookKeyID, p.keys.webhook
	}
	issued, err := wire.Certificate{
		Purpose: purpose, KeyID: keyID, PublicKey: publicKey(key),
		NotBefore: at.Add(-time.Minute).Unix(), NotAfter: at.Add(time.Hour).Unix(), RootKeyID: rootKeyID,
	}.Issue(p.keys.root)
	if err != nil {
		p.t.Fatalf("backendtest: issue a certificate: %v", err)
	}
	return issued
}

func (p *Platform) keyIDs(ids []string) string {
	p.t.Helper()
	joined, err := wire.JoinKeyIDs(ids)
	if err != nil {
		p.t.Fatalf("backendtest: key ids: %v", err)
	}
	return joined
}

func uniqueID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// SignOption changes how [Platform.Sign] signs a request.
type SignOption func(*signing)

type signing struct {
	claims      map[string]any
	signedBody  []byte
	hasBody     bool
	requestID   string
	backendID   string
	routeID     string
	environment string
	epoch       int64
	secretKey   string
	at          time.Time
	unsignedID  string
}

// Member signs the request as a member of a customer organization, holding
// the given permissions.
func Member(orgID, memberID string, permissions ...string) SignOption {
	return func(s *signing) {
		s.claims = callerClaims(orgID, memberID, backend.SubjectKindMember, permissions)
	}
}

// Service signs the request as a service account of a customer organization,
// holding the given permissions.
func Service(orgID, serviceAccountID, keyID string, permissions ...string) SignOption {
	return func(s *signing) {
		s.claims = callerClaims(orgID, serviceAccountID, backend.SubjectKindService, permissions)
		s.claims[wire.ClaimClientID] = keyID
	}
}

// SignedBody signs these bytes instead of the request's body, to model a
// body changed after it was signed.
func SignedBody(body []byte) SignOption {
	return func(s *signing) { s.signedBody, s.hasBody = body, true }
}

// RequestID sets the request id. The default is unique per call.
func RequestID(id string) SignOption { return func(s *signing) { s.requestID = id } }

// Backend signs the request for a backend other than [BackendID], which a
// client refuses.
func Backend(id string) SignOption { return func(s *signing) { s.backendID = id } }

// Route signs the request for a route other than [RouteID].
func Route(id string) SignOption { return func(s *signing) { s.routeID = id } }

// Environment signs the request for a preview environment instead of
// production. Add the environment to the platform with [WithPreview].
func Environment(id string) SignOption { return func(s *signing) { s.environment = id } }

// Epoch signs the request for another version of its environment than
// [EnvironmentEpoch], as one deleted and created again has. A client bound to
// one deployment refuses it.
func Epoch(epoch int64) SignOption { return func(s *signing) { s.epoch = epoch } }

// ForSecretKey signs the request for the backend that holds another secret
// key than [SecretKey], which a client refuses.
func ForSecretKey(secretKey string) SignOption {
	return func(s *signing) { s.secretKey = secretKey }
}

// SentAs sends the request with another request id than the one that was
// signed, so its headers are well formed but its signature does not verify.
func SentAs(requestID string) SignOption { return func(s *signing) { s.unsignedID = requestID } }

// At sets when the request is signed. The default is now.
func At(t time.Time) SignOption { return func(s *signing) { s.at = t } }

func callerClaims(orgID, subject string, kind backend.SubjectKind, permissions []string) map[string]any {
	if permissions == nil {
		permissions = []string{}
	}
	return map[string]any{
		wire.ClaimVersion: wire.ClaimFormatVersion, wire.ClaimSub: subject, wire.ClaimOrg: orgID,
		wire.ClaimBusinessID: BusinessID, wire.ClaimCompiledPlanID: "plan_test",
		wire.ClaimSubscriptionID: "sub_test", wire.ClaimSubscriberID: orgID,
		wire.ClaimEnvironmentID: nil, wire.ClaimSubjectKey: string(kind) + ":" + subject,
		wire.ClaimSubjectKind: string(kind), wire.ClaimPermissions: permissions,
	}
}

// Sign adds the headers the gateway adds, so the request passes
// verification. With no [Member] or [Service] option the request carries no
// caller. Sign reads and restores the request body. The test fails when the
// request cannot be signed.
func (p *Platform) Sign(r *http.Request, options ...SignOption) {
	p.t.Helper()
	s := signing{backendID: BackendID, routeID: RouteID, epoch: EnvironmentEpoch, secretKey: SecretKey, at: time.Now()}
	for _, option := range options {
		option(&s)
	}
	if s.requestID == "" {
		s.requestID = uniqueID("req_")
	}
	body := s.signedBody
	if !s.hasBody && r.Body != nil && r.Body != http.NoBody {
		read, err := io.ReadAll(r.Body)
		if err != nil {
			p.t.Fatalf("backendtest: read the request body: %v", err)
		}
		body = read
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	bodyHash := wire.HashBody(body)
	switch {
	case wire.BodyHashExempt(r.Header.Get(wire.HeaderContentType)), len(body) > wire.MaxBodyBytes:
		bodyHash = wire.StreamingBodyHash
	case len(body) == 0:
		bodyHash = wire.EmptyBodySHA256
	}
	contextHeader := ""
	if s.claims != nil && s.environment != "" {
		s.claims[wire.ClaimEnvironmentID] = s.environment
	}
	if s.claims != nil {
		encoded, err := wire.EncodeContext(s.claims)
		if err != nil {
			p.t.Fatalf("backendtest: encode the caller: %v", err)
		}
		contextHeader = encoded
		r.Header.Set(wire.HeaderContext, contextHeader)
	}
	path, rawQuery, _ := strings.Cut(r.URL.RequestURI(), "?")
	request := wire.SignedRequest{
		Method: r.Method, Path: path, Query: rawQuery, BodyHash: bodyHash,
		RequestID: s.requestID, Timestamp: s.at.Unix(), BusinessID: BusinessID,
		BackendID: s.backendID, EnvironmentID: s.environment, EnvironmentEpoch: s.epoch,
		RouteID: s.routeID, PolicyVersion: policyVersion,
		ContextHash: wire.HashBody([]byte(contextHeader)),
		KeyIDs:      []string{wire.SecretKeyID(s.secretKey)}, ReportURL: p.URL + reportPath,
	}
	canonical, err := request.Canonical(requestKeyID)
	if err != nil {
		p.t.Fatalf("backendtest: sign the request: %v", err)
	}
	for name, value := range map[string]string{
		wire.HeaderSignature:   wire.SignText(p.keys.request, canonical),
		wire.HeaderCertificate: p.certificate(wire.PurposeRequest, s.at),
		wire.HeaderKeyIDs:      p.keyIDs(request.KeyIDs),
		wire.HeaderRequestID:   s.requestID, wire.HeaderTimestamp: strconv.FormatInt(request.Timestamp, 10),
		wire.HeaderBusinessID: BusinessID, wire.HeaderBackendID: s.backendID,
		wire.HeaderEnvironmentEpoch: strconv.FormatInt(s.epoch, 10),
		wire.HeaderRouteID:          s.routeID, wire.HeaderPolicyVersion: policyVersion,
		wire.HeaderBodyHash: bodyHash, wire.HeaderReportURL: request.ReportURL,
	} {
		r.Header.Set(name, value)
	}
	if s.unsignedID != "" {
		r.Header.Set(wire.HeaderRequestID, s.unsignedID)
	}
	// Production is signed as an empty environment id, and the header must
	// still be present.
	r.Header[http.CanonicalHeaderKey(wire.HeaderEnvironmentID)] = []string{s.environment}
}

// HeaderUsage returns the usage a response carries in its headers, keyed by
// meter then measure, as the gateway would read it. ok is false when the
// response carries none or its signature does not match.
func HeaderUsage(header http.Header) (usage map[string]map[string]int64, ok bool) {
	payload := header.Get(wire.HeaderMetering)
	if payload == "" || header.Get(wire.HeaderMeteringToken) != SecretKey ||
		header.Get(wire.HeaderMeteringSignature) != wire.HMAC([]byte(payload), SecretKey) {
		return nil, false
	}
	var decoded struct {
		Measurements []struct {
			Meter  string           `json:"meter"`
			Values map[string]int64 `json:"values"`
		} `json:"measurements"`
	}
	if json.Unmarshal([]byte(payload), &decoded) != nil {
		return nil, false
	}
	usage = map[string]map[string]int64{}
	for _, m := range decoded.Measurements {
		usage[m.Meter] = m.Values
	}
	return usage, true
}
