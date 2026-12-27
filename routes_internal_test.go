package backend

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// The platform hashes the declared routes; a different order or spelling here
// would report drift on every start of every backend.
func TestSurfaceHashMatchesThePlatform(t *testing.T) {
	raw, err := os.ReadFile("testdata/route-surface.json")
	if err != nil {
		t.Fatal(err)
	}
	var surface struct {
		Cases []struct {
			Routes [][2]string `json:"routes"`
			Hash   string      `json:"hash"`
		} `json:"cases"`
		Sorted []string `json:"sorted"`
	}
	if err := json.Unmarshal(raw, &surface); err != nil {
		t.Fatal(err)
	}
	if len(surface.Cases) == 0 || len(surface.Sorted) == 0 {
		t.Fatal("testdata/route-surface.json has no cases")
	}
	for i, tc := range surface.Cases {
		routes := make([]Route, len(tc.Routes))
		for j, route := range tc.Routes {
			routes[j] = Route{Method: route[0], Path: route[1]}
		}
		if got := surfaceHash(routes); got != tc.Hash {
			t.Errorf("case %d: surfaceHash(%v) = %s, want %s", i, tc.Routes, got, tc.Hash)
		}
	}
	shuffled := slices.Clone(surface.Sorted)
	slices.Reverse(shuffled)
	slices.SortStableFunc(shuffled, compareText)
	if !slices.Equal(shuffled, surface.Sorted) {
		t.Error("compareText does not sort as the platform does")
	}
}

func TestCanonicalRoutes(t *testing.T) {
	for path, want := range map[string]string{
		"":                       "/",
		"/":                      "/",
		"/v1//items/":            "/v1/items",
		"v1/items":               "v1/items",
		"/items/:id":             "/items/{id}",
		"/items/[id]":            "/items/{id}",
		"/items/{id}":            "/items/{id}",
		"/files/*":               "/files/{splat}",
		"/files/**":              "/files/{__fs_rest}",
		"/files/{path...}":       "/files/{__fs_rest}",
		"/items/{$}":             "/items",
		"/{$}":                   "/",
		"/reports:export":        "/reports:export",
		"/items/{id}/:child/[x]": "/items/{id}/{child}/{x}",
	} {
		got := canonicalRoutes([]Route{{Method: "get", Path: path}})
		if len(got) != 1 || got[0] != (Route{Method: "GET", Path: want}) {
			t.Errorf("canonicalRoutes(%q) = %v, want GET %s", path, got, want)
		}
	}
	got := canonicalRoutes([]Route{
		{Method: "POST", Path: "/a/:x"}, {Method: "CONNECT", Path: "/a"}, {Method: "post", Path: "/a/{x}"}, {Method: "GET", Path: "/a"},
	})
	want := []Route{{Method: "POST", Path: "/a/{x}"}, {Method: "GET", Path: "/a"}}
	if !slices.Equal(got, want) {
		t.Errorf("canonicalRoutes = %v, want %v", got, want)
	}
}

func TestUnescapeSeparators(t *testing.T) {
	encoded, err := marshalJSON([]string{"a\u2028b\u2029c", `a\u2028`, "é<>&"})
	if err != nil {
		t.Fatal(err)
	}
	want := "[\"a\u2028b\u2029c\",\"a\\\\u2028\",\"é<>&\"]"
	if got := string(unescapeSeparators(encoded)); got != want {
		t.Errorf("unescapeSeparators = %s, want %s", got, want)
	}
}
