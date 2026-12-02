package backend

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

func TestTimestampWindowCannotWrapAround(t *testing.T) {
	const now, window, skew = int64(1_750_000_000), int64(300), int64(5)
	for name, tc := range map[string]struct {
		timestamp int64
		code      ErrorCode
	}{
		"now":                       {now, ""},
		"edge of the window":        {now - 300, ""},
		"future edge":               {now + 300, ""},
		"inside the skew":           {now - 303, ErrorCodeClockSkew},
		"future, inside the skew":   {now + 305, ErrorCodeClockSkew},
		"past the skew":             {now - 306, ErrorCodeExpiredSignature},
		"far future":                {now + 306, ErrorCodeExpiredSignature},
		"smallest integer":          {math.MinInt64, ErrorCodeExpiredSignature},
		"largest integer":           {math.MaxInt64, ErrorCodeExpiredSignature},
		"now plus smallest integer": {now + math.MinInt64, ErrorCodeExpiredSignature},
	} {
		err := checkTimestamp(now, tc.timestamp, window, skew)
		var got ErrorCode
		var refused *Error
		if errors.As(err, &refused) {
			got = refused.Code
		}
		if got != tc.code {
			t.Errorf("%s: got %q, want %q", name, got, tc.code)
		}
	}
}

// A request id must be remembered for as long as its signature could still
// be accepted: it may first arrive at one edge of the window and be replayed
// at the other.
func TestRequestIDsOutliveTheirSignature(t *testing.T) {
	store := NewMemoryNonceStore()
	now := time.Unix(1_750_000_000, 0)
	store.now = func() time.Time { return now }
	ctx := context.Background()
	if seen, _ := store.CheckAndRemember(ctx, "req_1"); seen {
		t.Fatal("first use reported as a replay")
	}
	for _, later := range []time.Duration{306 * time.Second, 600 * time.Second} {
		now = time.Unix(1_750_000_000, 0).Add(later)
		if seen, _ := store.CheckAndRemember(ctx, "req_1"); !seen {
			t.Errorf("the id was forgotten after %v, while its signature can still verify", later)
		}
	}
	now = time.Unix(1_750_000_000, 0).Add(606 * time.Second)
	if seen, _ := store.CheckAndRemember(ctx, "req_1"); seen {
		t.Error("the id was never forgotten")
	}
}

func TestMemoryNonceStoreRefusesNewIDsWhenFull(t *testing.T) {
	store := NewMemoryNonceStore()
	for i := range store.shards {
		store.shards[i].maxEntries = 1
	}
	ctx := context.Background()
	accepted := 0
	for i := range 1000 {
		if seen, _ := store.CheckAndRemember(ctx, "req_"+string(rune('a'+i%26))+string(rune('a'+i/26%26))+string(rune('a'+i/676))); !seen {
			accepted++
		}
	}
	if accepted != len(store.shards) {
		t.Errorf("accepted %d ids with room for %d", accepted, len(store.shards))
	}
}

func TestCallerDerivationMatchesThePlatform(t *testing.T) {
	base := func(overrides map[string]any) *SignedContext {
		claims := map[string]any{
			"cv": float64(2), "sub": "svc_1", "org": "org_1", "businessId": "biz_1",
			"subjectKind": string(SubjectKindService), "environmentId": nil,
		}
		for key, value := range overrides {
			if value == nil {
				delete(claims, key)
			} else {
				claims[key] = value
			}
		}
		return contextFromClaims(claims)
	}
	for name, tc := range map[string]struct {
		claims map[string]any
		ok     bool
		check  func(*Principal) bool
	}{
		"service, key from sub": {nil, true, func(p *Principal) bool { return p.Subject.KeyID == "svc_1" }},
		"service, key from client_id": {map[string]any{"client_id": "key_1"}, true,
			func(p *Principal) bool { return p.Subject.KeyID == "key_1" && p.Subject.ServiceAccountID == "svc_1" }},
		"service, key from act": {map[string]any{"act": map[string]any{"sub": "key_2"}}, true,
			func(p *Principal) bool { return p.Subject.KeyID == "key_2" }},
		"service, act is a string":            {map[string]any{"act": "x"}, false, nil},
		"service, client_id and act disagree": {map[string]any{"client_id": "a", "act": map[string]any{"sub": "b"}}, false, nil},
		"service, account disagrees with sub": {map[string]any{"serviceAccountId": "svc_2"}, false, nil},
		"service, empty client_id":            {map[string]any{"client_id": ""}, false, nil},
		"member, session": {map[string]any{"subjectKind": string(SubjectKindMember), "sub": "mem_1"}, true,
			func(p *Principal) bool { return p.Subject.Via == MemberViaSession && p.Subject.MemberID == "mem_1" }},
		"member, personal key": {map[string]any{"subjectKind": string(SubjectKindMember), "act": map[string]any{"sub": "key_3"}}, true,
			func(p *Principal) bool { return p.Subject.Via == MemberViaAPIKey && p.Subject.KeyID == "key_3" }},
		"member, act without a sub":  {map[string]any{"subjectKind": string(SubjectKindMember), "act": map[string]any{}}, false, nil},
		"member, act is a string":    {map[string]any{"subjectKind": string(SubjectKindMember), "act": "x"}, false, nil},
		"member, act is a list":      {map[string]any{"subjectKind": string(SubjectKindMember), "act": []any{}}, false, nil},
		"unknown subject kind":       {map[string]any{"subjectKind": "robot"}, false, nil},
		"no subject kind":            {map[string]any{"subjectKind": nil}, false, nil},
		"blank org":                  {map[string]any{"org": "   "}, false, nil},
		"permissions is a string":    {map[string]any{"permissions": "*"}, false, nil},
		"a blank permission":         {map[string]any{"permissions": []any{"a", " "}}, false, nil},
		"roles holds a number":       {map[string]any{"roles": []any{float64(1)}}, false, nil},
		"empty permissions are fine": {map[string]any{"permissions": []any{}}, true, func(*Principal) bool { return true }},
		"unknown decision":           {map[string]any{"unassignedPermissionDecision": "maybe"}, false, nil},
		// The platform trims a byte-order mark but not a next-line character.
		"a byte-order mark is trimmed": {map[string]any{"subjectKind": string(SubjectKindMember), "sub": "mem_1\uFEFF"}, true,
			func(p *Principal) bool { return p.Subject.MemberID == "mem_1" }},
		"only a byte-order mark": {map[string]any{"sub": "\uFEFF"}, false, nil},
		"a next-line character is kept": {map[string]any{"subjectKind": string(SubjectKindMember), "sub": "\u0085"}, true,
			func(p *Principal) bool { return p.Subject.MemberID == "\u0085" }},
	} {
		principal, ok := PrincipalFromContext(base(tc.claims))
		if ok != tc.ok {
			t.Errorf("%s: derived=%v, want %v", name, ok, tc.ok)
			continue
		}
		if ok && !tc.check(principal) {
			t.Errorf("%s: principal = %+v", name, principal)
		}
	}
}
