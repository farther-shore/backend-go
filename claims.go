package backend

import (
	"strings"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Principal is the verified caller behind a request: the customer
// organization and exactly one subject.
type Principal struct {
	// OrgID is the customer organization's stable id. It is the same for all
	// of that customer's traffic and differs between customers, so it is safe
	// to key shared data on.
	OrgID   string
	Subject Subject
}

// Subject is the member or service account that made the request. Read Kind
// first: MemberID and Via are set for a member, ServiceAccountID for a
// service account.
type Subject struct {
	Kind SubjectKind
	// MemberID is the member's stable id. Set when Kind is SubjectKindMember.
	MemberID string
	// Via is how a member authenticated. Set when Kind is SubjectKindMember.
	Via MemberVia
	// ServiceAccountID is the service account's stable id. Set when Kind is
	// SubjectKindService.
	ServiceAccountID string
	// KeyID is the API key used, when the request was made with one. Always
	// set for a service account.
	KeyID string
}

// SignedContext is the caller context the gateway attached to the request.
// It is authentic because its hash is part of the request signature.
type SignedContext struct {
	Sub            string
	ClientID       string
	ActorSub       string
	Org            string
	BusinessID     string
	CompiledPlanID string
	SubscriptionID string
	SubscriberID   string
	// EnvironmentID is nil for production.
	EnvironmentID    *string
	SubjectKey       string
	SubjectKind      SubjectKind
	ServiceAccountID string

	// Roles and Permissions are nil when the claim was absent, and non-nil
	// (possibly empty) when it was present.
	Roles                        []string
	Permissions                  []string
	UnassignedProductPermissions []string

	// hasEnvironmentID records that the claim was present at all: a missing
	// claim matches no environment, not production.
	hasEnvironmentID bool
	raw              map[string]any
}

// DecodeContext decodes the caller claims carried by an x-fs-context header
// value. The header is base64url JSON, not a signed token: only trust the
// result for a request that passed verification, which is how
// [Context.Principal] is produced. It reports false when the value is
// malformed or is not claim format version 2.
func DecodeContext(header string) (*SignedContext, bool) {
	raw, ok := wire.DecodeContext(header)
	if !ok {
		return nil, false
	}
	if version, ok := raw[wire.ClaimVersion].(float64); !ok || version != wire.ClaimFormatVersion {
		return nil, false
	}
	return contextFromClaims(raw), true
}

func contextFromClaims(raw map[string]any) *SignedContext {
	str := func(key string) string {
		value, _ := raw[key].(string)
		return value
	}
	ctx := &SignedContext{
		Sub:              str(wire.ClaimSub),
		ClientID:         str(wire.ClaimClientID),
		Org:              str(wire.ClaimOrg),
		BusinessID:       str(wire.ClaimBusinessID),
		CompiledPlanID:   str(wire.ClaimCompiledPlanID),
		SubscriptionID:   str(wire.ClaimSubscriptionID),
		SubscriberID:     str(wire.ClaimSubscriberID),
		SubjectKey:       str(wire.ClaimSubjectKey),
		SubjectKind:      SubjectKind(str(wire.ClaimSubjectKind)),
		ServiceAccountID: str(wire.ClaimServiceAccountID),
		raw:              raw,
	}
	if act, ok := raw[wire.ClaimAct].(map[string]any); ok {
		ctx.ActorSub, _ = act[wire.ClaimSub].(string)
	}
	if value, present := raw[wire.ClaimEnvironmentID]; present {
		switch id := value.(type) {
		case nil:
			ctx.hasEnvironmentID = true
		case string:
			ctx.hasEnvironmentID = true
			ctx.EnvironmentID = &id
		}
	}
	ctx.Roles, _ = stringArrayClaim(raw, wire.ClaimRoles)
	ctx.Permissions, _ = stringArrayClaim(raw, wire.ClaimPermissions)
	ctx.UnassignedProductPermissions, _ = stringArrayClaim(raw, wire.ClaimUnassignedProductPermissions)
	return ctx
}

// environmentMatches reports whether the claim names the signed environment
// (nil is production). A context with no environment claim matches nothing.
func (c *SignedContext) environmentMatches(environmentID *string) bool {
	if !c.hasEnvironmentID {
		return false
	}
	if c.EnvironmentID == nil || environmentID == nil {
		return c.EnvironmentID == nil && environmentID == nil
	}
	return *c.EnvironmentID == *environmentID
}

func nonEmptyTrimmed(value any) (string, bool) {
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	text = strings.TrimFunc(text, isClaimSpace)
	return text, text != ""
}

// isClaimSpace is the whitespace the platform trims from identity claims. It
// differs from unicode.IsSpace at two characters (U+0085 and U+FEFF), and an
// id must come out the same here as it does everywhere else on the platform.
func isClaimSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00A0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// stringArrayClaim reads an optional claim that must be an array of non-empty
// strings. ok is false when the claim is present but malformed. A present,
// valid claim is returned non-nil even when empty.
func stringArrayClaim(raw map[string]any, key string) (values []string, ok bool) {
	value, present := raw[key]
	if !present {
		return nil, true
	}
	items, isArray := value.([]any)
	if !isArray {
		return nil, false
	}
	values = make([]string, 0, len(items))
	for _, item := range items {
		text, isString := item.(string)
		if !isString || strings.TrimFunc(text, isClaimSpace) == "" {
			return nil, false
		}
		values = append(values, text)
	}
	return values, true
}

// PrincipalFromContext builds the caller identity from verified context
// claims. It returns false, never a partial identity, when any identity field
// is missing, malformed or contradictory. Verification treats that as
// tampering and refuses the request.
func PrincipalFromContext(ctx *SignedContext) (*Principal, bool) {
	if ctx == nil || ctx.raw == nil {
		return nil, false
	}
	raw := ctx.raw
	sub, okSub := nonEmptyTrimmed(raw[wire.ClaimSub])
	org, okOrg := nonEmptyTrimmed(raw[wire.ClaimOrg])
	_, okBusiness := nonEmptyTrimmed(raw[wire.ClaimBusinessID])
	if !okSub || !okOrg || !okBusiness {
		return nil, false
	}
	claimedKind, _ := raw[wire.ClaimSubjectKind].(string)
	kind := SubjectKind(claimedKind)
	if kind != SubjectKindMember && kind != SubjectKindService {
		return nil, false
	}
	if !validAuthorizationClaims(raw) {
		return nil, false
	}

	clientID, hasClientID := raw[wire.ClaimClientID]
	hasClientID = hasClientID && clientID != nil
	act, hasAct := raw[wire.ClaimAct]
	hasAct = hasAct && act != nil
	var actSub any
	hasActSub := false
	switch actor := act.(type) {
	case map[string]any:
		actSub, hasActSub = actor[wire.ClaimSub]
		hasActSub = hasActSub && actSub != nil
	case string:
		// A string where the actor object belongs is malformed. It counts as a
		// credential id that is present and invalid, so no caller is derived.
		hasActSub = true
	}
	// client_id and act.sub both name the credential: they must agree.
	if a, ok := nonEmptyTrimmed(clientID); ok {
		if b, ok := nonEmptyTrimmed(actSub); ok && a != b {
			return nil, false
		}
	}

	if kind == SubjectKindService {
		keySource := raw[wire.ClaimSub]
		if hasClientID {
			keySource = clientID
		} else if hasActSub {
			keySource = actSub
		}
		return servicePrincipal(raw, org, sub, keySource)
	}

	if hasAct {
		// An array is an object without a "sub", so it is refused like one.
		keyID, ok := nonEmptyTrimmed(actSub)
		if !ok {
			return nil, false
		}
		return &Principal{OrgID: org, Subject: Subject{
			Kind: SubjectKindMember, MemberID: sub, Via: MemberViaAPIKey, KeyID: keyID,
		}}, true
	}
	return &Principal{OrgID: org, Subject: Subject{
		Kind: SubjectKindMember, MemberID: sub, Via: MemberViaSession,
	}}, true
}

// validAuthorizationClaims reports whether every permission and role claim
// that is present is well formed.
func validAuthorizationClaims(raw map[string]any) bool {
	for _, key := range []string{
		wire.ClaimPermissions, wire.ClaimRoles, wire.ClaimDeniedPermissions, wire.ClaimUnassignedProductPermissions,
	} {
		if _, ok := stringArrayClaim(raw, key); !ok {
			return false
		}
	}
	decision, present := raw[wire.ClaimUnassignedPermissionDecision]
	return !present || decision == wire.DecisionAllow || decision == wire.DecisionDeny
}

// servicePrincipal builds a service account caller. keySource is the claim
// its key id comes from: the client id, then the actor, then the subject.
func servicePrincipal(raw map[string]any, org, sub string, keySource any) (*Principal, bool) {
	serviceAccountID := sub
	if explicit, present := raw[wire.ClaimServiceAccountID]; present && explicit != nil {
		trimmed, ok := nonEmptyTrimmed(explicit)
		if !ok || trimmed != sub {
			return nil, false
		}
		serviceAccountID = trimmed
	}
	keyID, ok := nonEmptyTrimmed(keySource)
	if !ok {
		return nil, false
	}
	return &Principal{OrgID: org, Subject: Subject{
		Kind: SubjectKindService, ServiceAccountID: serviceAccountID, KeyID: keyID,
	}}, true
}
