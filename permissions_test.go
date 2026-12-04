package backend

import (
	"encoding/json"
	"os"
	"testing"
)

func TestPermissionVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/permission-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		PermissionSatisfies []struct {
			Required string   `json:"required"`
			Granted  []string `json:"granted"`
			Expected bool     `json:"expected"`
		} `json:"permissionSatisfies"`
		RoutePermission []struct {
			Subject  string `json:"subject"`
			Method   string `json:"method"`
			Expected string `json:"expected"`
		} `json:"routePermission"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.PermissionSatisfies) < 1000 || len(vectors.RoutePermission) < 100 {
		t.Fatalf("vector file is truncated: %d and %d cases", len(vectors.PermissionSatisfies), len(vectors.RoutePermission))
	}
	for _, v := range vectors.PermissionSatisfies {
		if got := PermissionSatisfies(v.Required, v.Granted); got != v.Expected {
			t.Errorf("PermissionSatisfies(%q, %q) = %v, want %v", v.Required, v.Granted, got, v.Expected)
		}
	}
	for _, v := range vectors.RoutePermission {
		if got := RoutePermission(v.Subject, v.Method); got != v.Expected {
			t.Errorf("RoutePermission(%q, %q) = %q, want %q", v.Subject, v.Method, got, v.Expected)
		}
	}
}

func TestPermissionChecksFailClosed(t *testing.T) {
	if HasPermission(nil, "widgets:read") {
		t.Error("a nil context holds a permission")
	}
	if HasPermission(&Context{}, "widgets:read") {
		t.Error("a context with no permission set holds a permission")
	}
	if HasPermission(&Context{Permissions: []string{}}, "widgets:read") {
		t.Error("an empty permission set holds a permission")
	}
	byDefault := &Context{Permissions: []string{}, UnassignedProductPermissions: []string{"widgets:read"}}
	if !HasPermission(byDefault, "widgets:read") {
		t.Error("a permission the business allows by default was denied")
	}
	withoutSet := &Context{UnassignedProductPermissions: []string{"widgets:read"}}
	if HasPermission(withoutSet, "widgets:read") {
		t.Error("a default permission was granted to a request with no permission set")
	}
}

func TestMalformedPermissionsAreInert(t *testing.T) {
	for _, token := range []string{"", "reports", ":read", "reports:", "*:read", "*:*"} {
		if PermissionSatisfies(token, []string{"*", token}) {
			t.Errorf("malformed requirement %q was allowed", token)
		}
		if PermissionSatisfies("reports:*", []string{token}) {
			t.Errorf("malformed grant %q satisfied a subject wildcard", token)
		}
	}
	if !PermissionSatisfies("reports:*", []string{"reports:read:detail"}) {
		t.Error("a multi-colon verb did not satisfy its subject wildcard")
	}
	if PermissionSatisfies("reports:read:detail", []string{"reports:read"}) {
		t.Error("a partial verb matched a multi-colon verb")
	}
}
