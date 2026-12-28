package backend_test

import (
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Inspect the installed packages, excluding test-only aliases and fixtures.
// go/doc retains exported methods and promoted methods on exported types.
//
// Tracking an event is delivered: Track and the names in tracking are public,
// and nothing else that says "Track" is. Costs and signed event batches are
// not delivered, so none of their names is exported.
func TestPublicAPIOffersTrackAndOmitsOtherProductAnalytics(t *testing.T) {
	product := regexp.MustCompile(`ProductEvent|ProductCost|ProductAnalytics|^Cost|^Props$|^RecordProduct|^CheckProduct`)
	tracking := map[string][]string{
		".":           {"AnalyticsEvent", "Track", "TrackOption", "WithDedupeKey", "WithEventTime"},
		"backendtest": {"Tracked", "TrackedEvent"},
	}
	for _, directory := range []string{".", "backendtest"} {
		t.Run(directory, func(t *testing.T) {
			packages, err := parser.ParseDir(token.NewFileSet(), directory, func(info fs.FileInfo) bool {
				return !strings.HasSuffix(info.Name(), "_test.go")
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(packages) != 1 {
				t.Fatalf("expected one installed package, got %d", len(packages))
			}
			for name, syntax := range packages {
				api := doc.New(syntax, name, 0)
				var identifiers []string
				addValues := func(values []*doc.Value) {
					for _, value := range values {
						identifiers = append(identifiers, value.Names...)
					}
				}
				addFuncs := func(funcs []*doc.Func) {
					for _, fn := range funcs {
						identifiers = append(identifiers, fn.Name)
					}
				}
				addValues(api.Consts)
				addValues(api.Vars)
				addFuncs(api.Funcs)
				for _, typ := range api.Types {
					identifiers = append(identifiers, typ.Name)
					addValues(typ.Consts)
					addValues(typ.Vars)
					addFuncs(typ.Funcs)
					addFuncs(typ.Methods)
					// Exported fields can also accidentally expose retained APIs.
					ast.Inspect(typ.Decl, func(node ast.Node) bool {
						field, ok := node.(*ast.Field)
						if ok {
							for _, name := range field.Names {
								if ast.IsExported(name.Name) {
									identifiers = append(identifiers, name.Name)
								}
							}
						}
						return true
					})
				}
				sort.Strings(identifiers)
				t.Logf("%s exported identifiers: %s", name, strings.Join(identifiers, ", "))
				for _, identifier := range identifiers {
					if product.MatchString(identifier) {
						t.Errorf("undelivered product API is exported: %s", identifier)
					}
					if strings.Contains(identifier, "Track") && !slices.Contains(tracking[directory], identifier) {
						t.Errorf("%s is exported and is not a name of the tracking API: add it to this test deliberately", identifier)
					}
				}
				for _, name := range tracking[directory] {
					if !slices.Contains(identifiers, name) {
						t.Errorf("the tracking API does not export %s", name)
					}
				}
			}
		})
	}
}
