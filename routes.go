package backend

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Comparing the routes a process serves with the routes its business
// declares. The platform hashes the declared routes in one order and
// spelling, so this file reproduces both; testdata/route-surface.json pins
// them.

// Route is one route a process serves, for [Client.ReadyWithRoutes].
type Route struct {
	// Method is the HTTP method, such as [http.MethodPost].
	Method string
	// Path is the route's pattern. A parameter is written {id}, :id or [id],
	// and one that matches the rest of the path {path...} or **.
	Path string
}

// RouteReport is what [Client.ReadyWithRoutes] found.
type RouteReport struct {
	// InSync is true when the process serves exactly the declared routes.
	InSync bool
	// ReportedDrift is true when a difference was reported to the platform.
	ReportedDrift bool
	// ConfirmedRouteIDs are the declared routes that were waiting for
	// confirmation, and that this process serves.
	ConfirmedRouteIDs []string
	// ReportError says why the platform could not be told, nil when it was.
	ReportError error
}

// ReadyWithRoutes is [Client.Ready], and also compares the routes this process
// serves with the ones the business declares for this backend. It confirms
// declared routes that are waiting for a backend to serve them, and reports a
// difference to the platform.
//
//	report, err := fs.ReadyWithRoutes(ctx,
//		backend.Route{Method: http.MethodPost, Path: "/v1/widgets"},
//		backend.Route{Method: http.MethodGet, Path: "/v1/widgets/{id}"},
//	)
//
// Pass every route the gateway may call. [http.ServeMux] cannot list its
// routes; the Gin and Fiber adapters can, with their Routes function.
//
// An error means the configuration did not load, as with Ready. A comparison
// that cannot be reported is not an error: it is in the report's ReportError,
// and the process can serve requests.
func (c *Client) ReadyWithRoutes(ctx context.Context, routes ...Route) (*RouteReport, error) {
	snapshot, err := c.bootstrap.get(ctx)
	if err != nil {
		return nil, err
	}
	served := make([]Route, len(routes))
	for i, route := range routes {
		served[i] = Route{Method: route.Method, Path: c.PublicPath(route.Path)}
	}
	report := c.compareRoutes(ctx, snapshot.config, canonicalRoutes(served))
	c.reportHealth(ctx, wire.HealthReady)
	return report, nil
}

// servedRoutes confirms declared routes that waited for a backend to serve
// them.
type servedRoutes struct {
	BackendID      string   `json:"backendId"`
	LockVersion    int64    `json:"lockVersion"`
	ServedRouteIDs []string `json:"servedRouteIds"`
}

// routeDrift says which routes a process serves when they are not the
// declared ones.
type routeDrift struct {
	BackendID            string           `json:"backendId"`
	LockVersion          int64            `json:"lockVersion"`
	ReflectedSurfaceHash string           `json:"reflectedSurfaceHash"`
	Routes               []reflectedRoute `json:"routes"`
}

type reflectedRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

func (c *Client) compareRoutes(ctx context.Context, config *bootstrapResponse, served []Route) *RouteReport {
	hash := surfaceHash(served)
	report := &RouteReport{InSync: hash == config.Lock.SurfaceHash}
	var confirmed []string
	for _, declared := range config.Routes {
		route := Route{Method: strings.ToUpper(declared.Method), Path: declared.Path}
		if declared.Pending && slices.Contains(served, route) {
			confirmed = append(confirmed, declared.ID)
		}
	}
	if len(confirmed) > 0 {
		report.ReportError = c.postRuntime(ctx, wire.HealthPath, servedRoutes{
			BackendID: config.Backend.ID, LockVersion: *config.Lock.LockVersion, ServedRouteIDs: confirmed,
		})
		if report.ReportError != nil {
			return report
		}
		report.ConfirmedRouteIDs = confirmed
	}
	if report.InSync {
		return report
	}
	drift := routeDrift{
		BackendID: config.Backend.ID, LockVersion: *config.Lock.LockVersion,
		ReflectedSurfaceHash: hash, Routes: make([]reflectedRoute, len(served)),
	}
	for i, route := range served {
		drift.Routes[i] = reflectedRoute(route)
	}
	report.ReportError = c.postRuntime(ctx, wire.DriftPath, drift)
	report.ReportedDrift = report.ReportError == nil
	return report
}

// restSegment is a parameter that matches the rest of the path, as the
// platform writes it.
const restSegment = "{__fs_rest}"

var routeMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// canonicalRoutes returns the routes once each, in the platform's spelling.
// A method the gateway never forwards is left out.
func canonicalRoutes(routes []Route) []Route {
	canonical := make([]Route, 0, len(routes))
	for _, route := range routes {
		route = Route{Method: strings.ToUpper(route.Method), Path: normalizeRoutePath(route.Path)}
		if slices.Contains(routeMethods, route.Method) && !slices.Contains(canonical, route) {
			canonical = append(canonical, route)
		}
	}
	return canonical
}

func normalizeRoutePath(path string) string {
	segments := pathSegments(path)
	for i, segment := range segments {
		segments[i] = normalizeSegment(segment)
	}
	// {$} only says that a net/http pattern ends here.
	if last := len(segments) - 1; last >= 0 && segments[last] == "{$}" {
		segments = segments[:last]
	}
	joined := strings.Join(segments, "/")
	if joined == "" || strings.HasPrefix(path, "/") {
		return "/" + joined
	}
	return joined
}

func pathSegments(path string) []string {
	return slices.DeleteFunc(strings.Split(path, "/"), func(segment string) bool { return segment == "" })
}

func normalizeSegment(segment string) string {
	switch {
	case segment == "**", strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "...}"):
		return restSegment
	case segment == "*":
		return "{splat}"
	case strings.HasPrefix(segment, ":"):
		return "{" + segment[1:] + "}"
	case strings.HasPrefix(segment, "[") && strings.HasSuffix(segment, "]"):
		return "{" + segment[1:len(segment)-1] + "}"
	}
	return segment
}

// surfaceHash hashes a set of routes the way the platform does.
func surfaceHash(routes []Route) string {
	ordered := make([]rankedRoute, len(routes))
	for i, route := range routes {
		ordered[i] = rankRoute(route)
	}
	slices.SortStableFunc(ordered, compareRanked)
	lines := make([]string, len(ordered))
	for i, ranked := range ordered {
		lines[i] = ranked.route.Method + " " + ranked.route.Path
	}
	encoded, _ := marshalJSON(lines)
	sum := sha256.Sum256(unescapeSeparators(encoded))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// unescapeSeparators writes U+2028 and U+2029 as themselves. Go always
// escapes them in JSON and the platform does not. An escaped backslash is
// skipped whole, so text that only looks like an escape is left alone.
func unescapeSeparators(encoded []byte) []byte {
	out := make([]byte, 0, len(encoded))
	for i := 0; i < len(encoded); i++ {
		if encoded[i] != '\\' || i+1 >= len(encoded) {
			out = append(out, encoded[i])
			continue
		}
		switch rest := string(encoded[i:min(i+6, len(encoded))]); rest {
		case `\u2028`:
			out = append(out, "\u2028"...)
			i += 5
		case `\u2029`:
			out = append(out, "\u2029"...)
			i += 5
		default:
			out = append(out, encoded[i], encoded[i+1])
			i++
		}
	}
	return out
}

// rankedRoute is a route with its place in the platform's order: more literal
// segments first, then fewer that match the rest of the path, then more
// segments, then method and path as text.
type rankedRoute struct {
	route                      Route
	literals, greedy, segments int
}

func rankRoute(route Route) rankedRoute {
	ranked := rankedRoute{route: route}
	for _, segment := range pathSegments(route.Path) {
		ranked.segments++
		switch {
		case segment == restSegment:
			ranked.greedy++
		case isParameter(segment):
		default:
			ranked.literals++
		}
	}
	return ranked
}

// isParameter reports whether a normalized segment is a named parameter.
func isParameter(segment string) bool {
	return len(segment) >= 3 && segment[0] == '{' && segment[len(segment)-1] == '}'
}

// anyMethod is how the platform writes a declared route for every method.
const anyMethod = "*"

func compareTrue(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	default:
		return 1
	}
}

func compareRanked(a, b rankedRoute) int {
	return cmp.Or(
		cmp.Compare(b.literals, a.literals),
		cmp.Compare(a.greedy, b.greedy),
		cmp.Compare(b.segments, a.segments),
		// A route for every method comes after the ones that name theirs.
		compareTrue(a.route.Method == anyMethod, b.route.Method == anyMethod),
		compareText(a.route.Method, b.route.Method),
		compareText(a.route.Path, b.route.Path),
	)
}

// textOrder is printable ASCII in the order the platform sorts text:
// punctuation, digits, then letters, whose case only breaks ties.
const textOrder = " _-,;:!?.'\"()[]{}@*/\\&#%`^+<=>|~$0123456789abcdefghijklmnopqrstuvwxyz"

// beyondASCII places every other character after textOrder.
const beyondASCII = 1000

func compareText(a, b string) int {
	left, right := []rune(a), []rune(b)
	return cmp.Or(
		slices.CompareFunc(left, right, func(x, y rune) int { return cmp.Compare(characterRank(x), characterRank(y)) }),
		slices.CompareFunc(left, right, func(x, y rune) int { return cmp.Compare(upperRank(x), upperRank(y)) }),
	)
}

func characterRank(character rune) int {
	if index := strings.IndexRune(textOrder, unicode.ToLower(character)); index >= 0 {
		return index
	}
	return beyondASCII + int(character)
}

func upperRank(character rune) int {
	if unicode.IsUpper(character) {
		return 1
	}
	return 0
}
