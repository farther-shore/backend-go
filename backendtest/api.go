package backendtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/internal/wire"
)

// The fake API: what the SDK calls at the platform.

func (p *Platform) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(wire.HeaderAuthorization) != wire.BearerPrefix+SecretKey {
		writeJSON(w, http.StatusUnauthorized, platformError(string(backend.ErrorCodeInvalidToken), "unknown secret key"))
		return
	}
	switch r.URL.Path {
	case wire.BootstrapPath:
		p.mu.Lock()
		p.bootstraps++
		p.mu.Unlock()
		p.serveBootstrap(w, r)
	case reportPath:
		p.receiveReport(w, r)
	case wire.HealthPath, wire.DriftPath:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		http.NotFound(w, r)
	}
}

func platformError(code, message string) map[string]any {
	return map[string]any{wire.FieldError: map[string]string{"code": code, wire.FieldMessage: message}}
}

func (p *Platform) environmentLabel(id string) map[string]any {
	if id == "" {
		production := string(backend.EnvironmentKindProduction)
		return map[string]any{
			wire.LabelID: nil, wire.LabelSlug: production, wire.LabelName: production,
			wire.LabelKind: production, wire.LabelBranch: nil,
		}
	}
	slug, branch := id, id
	if label, known := p.previewLabels[id]; known {
		slug, branch = label[0], label[1]
	}
	return map[string]any{
		wire.LabelID: id, wire.LabelSlug: slug, wire.LabelName: branch,
		wire.LabelKind: string(backend.EnvironmentKindPreview), wire.LabelBranch: branch,
	}
}

// servedEnvironments is the part of a configuration that says which
// environments a client serves.
type servedEnvironments struct {
	environment map[string]any
	labels      []map[string]any
}

func (p *Platform) serveBootstrap(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Target *struct {
			Backend     string `json:"backend"`
			Environment string `json:"environment"`
		} `json:"target"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	if request.Target == nil {
		writeJSON(w, http.StatusOK, p.bootstrap(p.everyEnvironment()))
		return
	}
	served, ok := p.oneEnvironment(request.Target.Environment)
	if !ok || (request.Target.Backend != BackendID && request.Target.Backend != backendSlug) {
		writeJSON(w, http.StatusConflict, platformError(platformCodeInvalidTarget, "no such backend or environment"))
		return
	}
	writeJSON(w, http.StatusOK, p.bootstrap(served))
}

func (p *Platform) previewIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.previews...)
}

// everyEnvironment describes a key with no exact deployment. The environments
// it accepts are keyed by kind: production, and every other one.
func (p *Platform) everyEnvironment() servedEnvironments {
	labels := []map[string]any{p.environmentLabel("")}
	for _, id := range p.previewIDs() {
		labels = append(labels, p.environmentLabel(id))
	}
	scope, previews := wire.ScopeAll, any(wire.ScopeAll)
	if p.productionOnly {
		scope, previews = string(backend.EnvironmentKindProduction), []string{}
	}
	return servedEnvironments{labels: labels, environment: map[string]any{
		"id": nil, "kind": keyKindTest, "scope": scope, "accepts": acceptedEnvironments(true, previews),
	}}
}

// oneEnvironment describes the one environment a client asked for by name.
func (p *Platform) oneEnvironment(name string) (servedEnvironments, bool) {
	if name == string(backend.EnvironmentKindProduction) {
		return servedEnvironments{labels: []map[string]any{p.environmentLabel("")}, environment: map[string]any{
			"id": nil, "kind": keyKindTest, "epoch": EnvironmentEpoch, "scope": name,
			"accepts": acceptedEnvironments(true, []string{}),
		}}, true
	}
	for _, id := range p.previewIDs() {
		label := p.environmentLabel(id)
		if p.productionOnly || (name != id && name != label[wire.LabelSlug] && name != label[wire.LabelName]) {
			continue
		}
		return servedEnvironments{labels: []map[string]any{label}, environment: map[string]any{
			"id": id, "kind": keyKindTest, "epoch": EnvironmentEpoch,
			"scope":   fmt.Sprint(wire.ScopeEnvironmentPrefix, label[wire.LabelSlug]),
			"accepts": acceptedEnvironments(false, []string{id}),
		}}, true
	}
	return servedEnvironments{}, false
}

func acceptedEnvironments(production bool, previews any) map[string]any {
	return map[string]any{string(backend.EnvironmentKindProduction): production, "nonProduction": previews}
}

func (p *Platform) bootstrap(served servedEnvironments) map[string]any {
	p.mu.Lock()
	routes := []map[string]string{{"id": RouteID, "method": http.MethodPost, "path": "/", "backendId": BackendID}}
	for _, id := range p.routeIDs {
		routes = append(routes, map[string]string{"id": id, "method": http.MethodPost, "path": "/", "backendId": BackendID})
	}
	p.mu.Unlock()
	return map[string]any{
		"business":     map[string]string{"id": BusinessID, "slug": "test"},
		"backend":      map[string]string{"id": BackendID, "slug": backendSlug, "name": "Backend"},
		"backendIds":   []string{BackendID},
		"environments": served.labels,
		"environment":  served.environment,
		"metering": map[string]any{
			"enabled": true, "endpoint": wire.MeteringEventsPath, "credential": SecretKey,
			"allowedMeters": []string{}, "allowedRoutes": []string{}, "perEventMax": 0,
		},
		"transport":           map[string]any{"mode": transportDirect, "runner": nil},
		"routes":              routes,
		"policyVersion":       policyVersion,
		"lock":                map[string]any{"surfaceHash": "sha256:test", "lockVersion": 1},
		"refreshAfterSeconds": 3600,
	}
}

func (p *Platform) receiveReport(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	refuse := func(status int, code string) {
		writeJSON(w, status, map[string]any{wire.FieldError: map[string]string{"code": code}})
	}
	p.mu.Lock()
	delay := p.delay
	p.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if r.Header.Get(wire.HeaderMeteringSignature) != wire.HMAC(body, SecretKey) {
		refuse(http.StatusUnauthorized, platformCodeSignatureMismatch)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail > 0 {
		p.fail--
		refuse(http.StatusServiceUnavailable, platformCodeUnavailable)
		return
	}
	if isEventsReport(body) {
		p.receiveEvents(w, body)
		return
	}
	// The platform's schema is strict: an unknown field is refused.
	var event struct {
		RequestID           string            `json:"requestId"`
		SubscriptionID      string            `json:"subscriptionId"`
		Nonce               string            `json:"nonce"`
		Meters              map[string]int64  `json:"meters"`
		SubscriberID        string            `json:"subscriberId"`
		RouteID             string            `json:"routeId"`
		CompiledPlanID      string            `json:"compiledPlanId"`
		OccurredAt          string            `json:"occurredAt"`
		UnitsConsumed       map[string]string `json:"unitsConsumed"`
		MeasurementsVersion int               `json:"measurementsVersion"`
		Measurements        []struct {
			Meter  string            `json:"meter"`
			Values map[string]int64  `json:"values"`
			Dims   map[string]string `json:"dims"`
		} `json:"measurements"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&event); err != nil || event.RequestID == "" || event.SubscriptionID == "" ||
		event.Nonce == "" || event.Meters == nil || len(event.Measurements) > 50 {
		refuse(http.StatusBadRequest, platformCodeInvalidMeteringEvent)
		return
	}
	// One delivery per served request. The same delivery sent again, as a
	// retry does, is accepted without being recorded twice.
	if previous, seen := p.reported[event.RequestID]; seen {
		if previous != string(body) {
			refuse(http.StatusConflict, platformCodeInvalidMeteringEvent)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]bool{wire.FieldOK: true})
		return
	}
	if p.reported == nil {
		p.reported = map[string]string{}
	}
	p.reported[event.RequestID] = string(body)
	report := Report{RequestID: event.RequestID, SubscriptionID: event.SubscriptionID,
		Usage: map[string]map[string]int64{}, UnitsConsumed: event.UnitsConsumed}
	for _, m := range event.Measurements {
		report.Usage[m.Meter] = m.Values
	}
	p.reports = append(p.reports, report)
	writeJSON(w, http.StatusAccepted, map[string]bool{wire.FieldOK: true})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set(wire.HeaderContentType, wire.ContentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
