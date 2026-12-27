package backend_test

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	backend "github.com/farther-shore/backend-go"
)

// The shared vocabulary every backend SDK implements. The file is a copy of
// packages/backend/conformance/vocabulary.json, written by
// scripts/sync-go-sdk-testdata.mjs.
type vocabulary struct {
	AnalyticsLimits     map[string]map[string]int `json:"analyticsLimits"`
	AnalyticsErrorCodes map[string]struct {
		Values map[string]string `json:"values"`
	} `json:"analyticsErrorCodes"`
	ErrorCodes map[string]struct {
		Codes map[string]*int `json:"codes"`
	} `json:"errorCodes"`
	ValueSets map[string]struct {
		Values map[string]string `json:"values"`
	} `json:"valueSets"`
	EnvironmentVariables struct {
		SecretKey string `json:"SECRET_KEY"`
	} `json:"environmentVariables"`
	Paths struct {
		Webhook string `json:"WEBHOOK"`
	} `json:"paths"`
}

func loadVocabulary(t *testing.T) vocabulary {
	t.Helper()
	raw, err := os.ReadFile("internal/conformance/vocabulary.json")
	if err != nil {
		t.Fatalf("read the vocabulary copy: %v", err)
	}
	var v vocabulary
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("parse the vocabulary copy: %v", err)
	}
	if len(v.ErrorCodes) == 0 || len(v.ValueSets) == 0 {
		t.Fatal("the vocabulary copy has no error codes or value sets")
	}
	return v
}

// declaredConstants reads vocabulary.go and returns, for each named type, its
// constants by Go name with their string values.
func declaredConstants(t *testing.T) map[string]map[string]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "vocabulary.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]map[string]string{}
	values := map[string]string{}
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			value := spec.(*ast.ValueSpec)
			typeName, ok := value.Type.(*ast.Ident)
			if !ok {
				continue
			}
			for i, name := range value.Names {
				var text string
				switch expr := value.Values[i].(type) {
				case *ast.BasicLit:
					if expr.Kind != token.STRING {
						t.Fatalf("%s is not a string literal", name.Name)
					}
					text, err = strconv.Unquote(expr.Value)
					if err != nil {
						t.Fatal(err)
					}
				case *ast.CallExpr:
					// cost errors reuse the existing event wire codes through typed conversions.
					conversion, ok := expr.Fun.(*ast.Ident)
					if !ok || conversion.Name != typeName.Name || len(expr.Args) != 1 {
						t.Fatalf("%s is not a typed wire constant", name.Name)
					}
					ref, ok := expr.Args[0].(*ast.Ident)
					if !ok {
						t.Fatalf("%s must reference a wire constant", name.Name)
					}
					var found bool
					text, found = values[ref.Name]
					if !found {
						t.Fatalf("%s references unknown wire constant %s", name.Name, ref.Name)
					}
				default:
					t.Fatalf("%s is not a wire constant", name.Name)
				}
				values[name.Name] = text
				if declared[typeName.Name] == nil {
					declared[typeName.Name] = map[string]string{}
				}
				declared[typeName.Name][name.Name] = text
			}
		}
	}
	return declared
}

// sameName reports whether a Go constant name, without its type prefix,
// spells a vocabulary member such as API_KEY or unknown_key_id.
func sameName(goName, member string) bool {
	return strings.EqualFold(goName, strings.ReplaceAll(member, "_", ""))
}

func checkSet(t *testing.T, set string, declared, want map[string]string) {
	t.Helper()
	if len(declared) != len(want) {
		t.Errorf("%s declares %d values, the vocabulary has %d: %v", set, len(declared), len(want), declared)
	}
	for member, value := range want {
		found := false
		for goName, goValue := range declared {
			if sameName(strings.TrimPrefix(goName, set), member) {
				found = true
				if goValue != value {
					t.Errorf("%s: %s is %q, the vocabulary says %q", set, goName, goValue, value)
				}
			}
		}
		if !found {
			t.Errorf("%s has no constant for %s (%q)", set, member, value)
		}
	}
}

func TestVocabularyMatchesTheSharedFile(t *testing.T) {
	v := loadVocabulary(t)
	declared := declaredConstants(t)

	codes := map[string]string{}
	for group, section := range v.ErrorCodes {
		for code, status := range section.Codes {
			codes[code] = code
			wantStatus, wantOK := 0, status != nil
			if wantOK {
				wantStatus = *status
			}
			gotStatus, gotOK := backend.StatusForCode(backend.ErrorCode(code))
			if gotStatus != wantStatus || gotOK != wantOK {
				t.Errorf("StatusForCode(%s) = %d, %v; the vocabulary (%s) says %d, %v",
					code, gotStatus, gotOK, group, wantStatus, wantOK)
			}
		}
	}
	checkSet(t, "ErrorCode", declared["ErrorCode"], codes)

	for set, section := range v.ValueSets {
		if declared[set] == nil {
			t.Errorf("vocabulary.go has no type %s", set)
			continue
		}
		checkSet(t, set, declared[set], section.Values)
	}
	for name, section := range v.AnalyticsErrorCodes {
		privateName := strings.ToLower(name[:1]) + name[1:]
		checkSet(t, privateName, declared[privateName], section.Values)
		delete(declared, privateName)
	}
	for typeName := range declared {
		if _, isSet := v.ValueSets[typeName]; !isSet && typeName != "ErrorCode" {
			t.Errorf("vocabulary.go declares %s, which is not in the vocabulary", typeName)
		}
	}

	if backend.SecretKeyEnv != v.EnvironmentVariables.SecretKey {
		t.Errorf("SecretKeyEnv = %q, the vocabulary says %q", backend.SecretKeyEnv, v.EnvironmentVariables.SecretKey)
	}
	if backend.WebhookPath != v.Paths.Webhook {
		t.Errorf("WebhookPath = %q, the vocabulary says %q", backend.WebhookPath, v.Paths.Webhook)
	}
}

// An *Error carries the status its code has in the table, and unwraps to
// what caused it.
func TestErrorsCarryTheirCodesStatusAndCause(t *testing.T) {
	fs, err := backend.New(backend.WithSecretKey("fsrt_test_x"), backend.WithAPIURL("http://127.0.0.1:1"),
		backend.WithLogger(discard))
	if err != nil {
		t.Fatal(err)
	}
	err = fs.Ready(t.Context())
	var refused *backend.Error
	if !errors.As(err, &refused) || refused.Code != backend.ErrorCodeJWKSUnavailable {
		t.Fatalf("Ready against an unreachable platform = %v", err)
	}
	if status, _ := backend.StatusForCode(refused.Code); refused.Status != status {
		t.Errorf("status = %d, the table says %d", refused.Status, status)
	}
	var network *url.Error
	if !errors.As(err, &network) {
		t.Errorf("the error does not unwrap to the network error: %v", err)
	}
	if !errors.Is(err, &backend.Error{Code: backend.ErrorCodeJWKSUnavailable}) {
		t.Errorf("errors.Is does not match the error by its code: %v", err)
	}
	if _, ok := backend.StatusForCode("no_such_code"); ok {
		t.Error("an unknown code has a status")
	}
	if _, ok := backend.StatusForCode(backend.ErrorCodeInvalidConfiguration); ok {
		t.Error("invalid_configuration is never an HTTP answer, but has a status")
	}
}

func TestReplayProtectionSaysHowFarItReaches(t *testing.T) {
	single, err := backend.New(backend.WithSecretKey("fsrt_test_x"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := single.ReplayProtection(); mode != backend.ReplayModeSingleInstance {
		t.Errorf("default store: %q", mode)
	}
	shared, err := backend.New(backend.WithSecretKey("fsrt_test_x"), backend.WithNonceStore(backend.NewMemoryNonceStore()))
	if err != nil {
		t.Fatal(err)
	}
	if mode := shared.ReplayProtection(); mode != backend.ReplayModeShared {
		t.Errorf("a store passed in: %q", mode)
	}
}

func TestANilLoggerIsAConfigurationError(t *testing.T) {
	_, err := backend.New(backend.WithSecretKey("fsrt_test_x"), backend.WithLogger(nil))
	if !errors.Is(err, &backend.Error{Code: backend.ErrorCodeInvalidConfiguration}) {
		t.Errorf("WithLogger(nil) = %v", err)
	}
}

// The README's Errors table lists every code with its status, and its
// sections follow the outline every backend SDK README shares.
func TestReadmeListsEveryErrorCodeAndFollowsTheOutline(t *testing.T) {
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(raw)
	errorsSection, _, _ := strings.Cut(readme[strings.Index(readme, "\n## Errors\n"):], "\n## Testing\n")
	listed := map[string]string{}
	for _, line := range strings.Split(errorsSection, "\n") {
		cells := strings.Split(line, "|")
		if len(cells) < 4 || !strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
			continue
		}
		listed[strings.Trim(strings.TrimSpace(cells[1]), "`")] = strings.TrimSpace(cells[2])
	}
	vocabulary := loadVocabulary(t)
	for _, reason := range vocabulary.ValueSets["SignatureRefusalReason"].Values {
		if _, ok := listed[reason]; !ok {
			t.Errorf("README Errors section does not explain the reason %s", reason)
		}
		delete(listed, reason)
	}
	for _, section := range vocabulary.ErrorCodes {
		for code, status := range section.Codes {
			want := "none"
			if status != nil {
				want = strconv.Itoa(*status)
			}
			if got, ok := listed[code]; !ok || got != want {
				t.Errorf("README Errors table: %s has status %q, want %q", code, got, want)
			}
			delete(listed, code)
		}
	}
	for code := range listed {
		t.Errorf("README Errors table lists %s, which is not in the vocabulary", code)
	}

	outline := []string{
		"Requirements", "Installation", "Quick start", "The verified request", "Reporting usage", "Webhooks",
		"Frameworks", "Configuration", "Errors", "Testing", "Concurrency and deployment",
		"Versioning and support", "Contributing, security and license",
	}
	next := 0
	for _, line := range strings.Split(readme, "\n") {
		heading, ok := strings.CutPrefix(line, "## ")
		if ok && next < len(outline) && heading == outline[next] {
			next++
		}
	}
	if next != len(outline) {
		t.Errorf("README is missing the section %q, or has it out of order", outline[next])
	}
}
