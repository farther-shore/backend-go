package backend

import (
	"strings"

	"github.com/farther-shore/backend-go/internal/wire"
)

// SubjectKind says which kind of caller made a request.
type SubjectKind string

const (
	// SubjectMember is a person in the customer's organization, signed in or
	// using a personal API key.
	SubjectMember SubjectKind = "member"
	// SubjectService is an organization-owned service account.
	SubjectService SubjectKind = "service"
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
	// MemberID is the member's stable id. Set when Kind is SubjectMember.
	MemberID string
	// Via is "session" or "api_key" for a member.
	Via string
	// ServiceAccountID is the service account's stable id. Set when Kind is
	// SubjectService.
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
	if version, ok := raw["cv"].(float64); !ok || version != 2 {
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
		Sub:              str("sub"),
		ClientID:         str("client_id"),
		Org:              str("org"),
		BusinessID:       str("businessId"),
		CompiledPlanID:   str("compiledPlanId"),
		SubscriptionID:   str("subscriptionId"),
		SubscriberID:     str("subscriberId"),
		SubjectKey:       str("subjectKey"),
		SubjectKind:      SubjectKind(str("subjectKind")),
		ServiceAccountID: str("serviceAccountId"),
		raw:              raw,
	}
	if act, ok := raw["act"].(map[string]any); ok {
		ctx.ActorSub, _ = act["sub"].(string)
	}
	if value, present := raw["environmentId"]; present {
		switch id := value.(type) {
		case nil:
			ctx.hasEnvironmentID = true
		case string:
			ctx.hasEnvironmentID = true
			ctx.EnvironmentID = &id
		}
	}
	ctx.Roles, _ = stringArrayClaim(raw, "roles")
	ctx.Permissions, _ = stringArrayClaim(raw, "permissions")
	ctx.UnassignedProductPermissions, _ = stringArrayClaim(raw, "unassignedProductPermissions")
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
	sub, okSub := nonEmptyTrimmed(raw["sub"])
	org, okOrg := nonEmptyTrimmed(raw["org"])
	_, okBusiness := nonEmptyTrimmed(raw["businessId"])
	if !okSub || !okOrg || !okBusiness {
		return nil, false
	}
	kind, _ := raw["subjectKind"].(string)
	if kind != string(SubjectMember) && kind != string(SubjectService) {
		return nil, false
	}
	if !validAuthorizationClaims(raw) {
		return nil, false
	}

	clientID, hasClientID := raw["client_id"]
	hasClientID = hasClientID && clientID != nil
	act, hasAct := raw["act"]
	hasAct = hasAct && act != nil
	var actSub any
	hasActSub := false
	switch actor := act.(type) {
	case map[string]any:
		actSub, hasActSub = actor["sub"]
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

	if kind == string(SubjectService) {
		keySource := raw["sub"]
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
			Kind: SubjectMember, MemberID: sub, Via: "api_key", KeyID: keyID,
		}}, true
	}
	return &Principal{OrgID: org, Subject: Subject{
		Kind: SubjectMember, MemberID: sub, Via: "session",
	}}, true
}

// validAuthorizationClaims reports whether every permission and role claim
// that is present is well formed.
func validAuthorizationClaims(raw map[string]any) bool {
	for _, key := range []string{"permissions", "roles", "deniedPermissions", "unassignedProductPermissions"} {
		if _, ok := stringArrayClaim(raw, key); !ok {
			return false
		}
	}
	decision, present := raw["unassignedPermissionDecision"]
	return !present || decision == "allow" || decision == "deny"
}

// servicePrincipal builds a service account caller. keySource is the claim
// its key id comes from: the client id, then the actor, then the subject.
func servicePrincipal(raw map[string]any, org, sub string, keySource any) (*Principal, bool) {
	serviceAccountID := sub
	if explicit, present := raw["serviceAccountId"]; present && explicit != nil {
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
		Kind: SubjectService, ServiceAccountID: serviceAccountID, KeyID: keyID,
	}}, true
}
