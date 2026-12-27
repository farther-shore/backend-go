package backend

import (
	"strings"

	"github.com/farther-shore/backend-go/internal/wire"
)

// PlatformRoot is a key this SDK trusts to vouch for the keys that sign
// requests and webhooks.
type PlatformRoot struct {
	// KeyID names the root.
	KeyID string
	// PublicKey is its raw Ed25519 public key, in unpadded base64url.
	PublicKey string
}

// PinnedPlatformRoots returns the Farther Shore roots this release trusts: the
// current and the next one of each platform environment. A client uses them
// unless [WithTrustedRoots] says otherwise, so verifying a request or a
// webhook needs no key download.
func PinnedPlatformRoots() []PlatformRoot {
	return []PlatformRoot{
		{KeyID: "fs-root-stage-2026-12", PublicKey: "qygQSHAWRw1lxvX8oRPrCieBG4keLYDli3yX2kHaJwY"},
		{KeyID: "fs-root-stage-2027-06b", PublicKey: "kUuGifxUkUHkIFQsAP1vAnw8MtAcgy6yCgFjLL4lOB4"},
		{KeyID: "fs-root-prod-2026-12", PublicKey: "T6ndL57lFfeElh6oKqyO2fRatuE5nCfmykE5or7S5So"},
		{KeyID: "fs-root-prod-2027-06b", PublicKey: "mh5YApC2qdNFx1HVXSvJ4FeJdbYxWimBVU_jiNlE9H8"},
	}
}

// WithTrustedRoots trusts these roots instead of [PinnedPlatformRoots]. It is
// for tests: backendtest passes the root of its own stand-in platform. A
// client that serves real requests never needs it.
//
// [New] returns an error when no root is given or one is malformed.
func WithTrustedRoots(roots ...PlatformRoot) Option {
	return func(c *Client) {
		if len(roots) == 0 {
			c.configErr = newError(ErrorCodeInvalidConfiguration, "WithTrustedRoots needs at least one root")
			return
		}
		trusted := wireRoots(roots)
		for _, root := range trusted {
			if !root.Valid() {
				c.configErr = newError(ErrorCodeInvalidConfiguration,
					"WithTrustedRoots was given a root whose KeyID or PublicKey is malformed")
				return
			}
		}
		c.roots = trusted
	}
}

func wireRoots(roots []PlatformRoot) []wire.Root {
	converted := make([]wire.Root, len(roots))
	for i, root := range roots {
		converted[i] = wire.Root(root)
	}
	return converted
}

// signatureRefusal says how a signature that was not accepted is answered.
// reason is empty when code already says everything.
type signatureRefusal struct {
	code    ErrorCode
	reason  SignatureRefusalReason
	message string
}

var signatureRefusals = map[wire.Refusal]signatureRefusal{
	wire.CertificateInvalid: {ErrorCodeBadSignature, SignatureRefusalReasonCertificateInvalid,
		wire.HeaderCertificate + " is malformed, forged or for another purpose"},
	wire.UnknownPlatformRoot: {ErrorCodeBadSignature, SignatureRefusalReasonUnknownPlatformRoot,
		wire.HeaderCertificate + " names a platform root this SDK release does not trust; upgrade the SDK"},
	wire.CertificateExpired: {ErrorCodeExpiredSignature, SignatureRefusalReasonCertificateExpired,
		wire.HeaderCertificate + " is outside its validity period"},
	wire.BadSignature: {ErrorCodeBadSignature, "",
		"Ed25519 signature verification failed"},
	wire.ExpiredSignature: {ErrorCodeExpiredSignature, "",
		wire.HeaderTimestamp + " is outside the 60-second signature window"},
	wire.BodyHashMismatch: {ErrorCodeBodyHashMismatch, "",
		"recomputed body hash does not match the signed " + wire.HeaderBodyHash},
	wire.KeyNotAuthorized: {ErrorCodeUnknownKeyID, SignatureRefusalReasonKeyNotAuthorized,
		"this backend's secret key is not among the request's signed key ids (is " + SecretKeyEnv + " current?)"},
}

// refuseSignature builds the error for a request whose signature was refused.
func refuseSignature(refusal wire.Refusal, rawQuery string) *Error {
	refused := signatureRefusals[refusal]
	message := refused.message
	if refusal == wire.BadSignature && strings.HasPrefix(rawQuery, "?") {
		// The leading "?" may be real query data, so the advice is conditional.
		message += "; RawQuery starts with \"?\": leave the delimiter out unless it was sent twice"
	}
	err := newError(refused.code, "%s", message)
	if refused.reason != "" {
		err.Details = map[string]string{wire.FieldReason: string(refused.reason)}
	}
	return err
}
