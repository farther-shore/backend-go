package backend

import (
	"encoding/json"
	"os"
	"testing"
)

// The release workflow tags the module with the version in release.json, so
// the constant a program reads at run time has to say the same thing.
func TestVersionMatchesReleaseFile(t *testing.T) {
	raw, err := os.ReadFile("release.json")
	if err != nil {
		t.Fatalf("read release.json: %v", err)
	}
	var release struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		t.Fatalf("parse release.json: %v", err)
	}
	if release.Name != "backend-go" {
		t.Errorf("release.json name = %q, want %q", release.Name, "backend-go")
	}
	if release.Version != Version {
		t.Errorf("release.json version = %q, Version = %q", release.Version, Version)
	}
}
