package backendtest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// What the platform accepts of analytics events in one call.
const (
	eventsVersion      = 1
	maxEventsPerReport = 20
)

// TrackedEvent is an analytics event the backend tracked, with
// backend.Context.Track or backend.Client.Track.
type TrackedEvent struct {
	// ID identifies the event. Tracking the same name with the same dedupe
	// key for the same customer gives the same id.
	ID   string
	Name string
	// At is when the backend said the event happened, or the zero time when
	// it did not say.
	At time.Time
	// Properties are the ones the event kept. A number is a float64.
	Properties map[string]any
	// SubscriberID is the customer the event is about. RequestID names the
	// request that tracked it, and is empty for an event tracked with none.
	SubscriberID string
	RequestID    string
}

// wireEvent is one event as the SDK writes it.
type wireEvent struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	At         *int64         `json:"at"`
	Properties map[string]any `json:"properties"`
}

func (e wireEvent) tracked() TrackedEvent {
	event := TrackedEvent{ID: e.ID, Name: e.Name, Properties: e.Properties}
	if e.At != nil {
		event.At = time.UnixMilli(*e.At)
	}
	return event
}

// Tracked returns the events the platform received, as they arrived, each with
// its customer. An event is listed once however often it was sent, as the
// platform counts it. An event tracked in a request is sent in the
// background, so call the client's Flush first. Two events of one request go
// on two calls and may arrive in either order.
func (p *Platform) Tracked() []TrackedEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]TrackedEvent(nil), p.tracked...)
}

// isEventsReport reports whether a report body is an events report: it names
// events.
func isEventsReport(body []byte) bool {
	var report struct {
		Events json.RawMessage `json:"events"`
	}
	return json.Unmarshal(body, &report) == nil && report.Events != nil
}

// receiveEvents takes analytics events sent on their own call. The caller
// holds p.mu.
func (p *Platform) receiveEvents(w http.ResponseWriter, body []byte) {
	// The platform's schema is strict: an unknown field is refused.
	var report struct {
		EventsVersion int         `json:"eventsVersion"`
		SubscriberID  string      `json:"subscriberId"`
		RequestID     string      `json:"requestId"`
		Events        []wireEvent `json:"events"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	valid := decoder.Decode(&report) == nil && report.EventsVersion == eventsVersion &&
		strings.TrimSpace(report.SubscriberID) != "" && len(report.Events) > 0 && len(report.Events) <= maxEventsPerReport
	for _, event := range report.Events {
		valid = valid && event.ID != "" && event.Name != ""
	}
	if !valid {
		writeJSON(w, http.StatusUnprocessableEntity, platformError(platformCodeReportInvalid, "the events are malformed"))
		return
	}
	if p.trackedIDs == nil {
		p.trackedIDs = map[string]bool{}
	}
	for _, event := range report.Events {
		// The same event sent again, as a retry does, is recorded once.
		if p.trackedIDs[event.ID] {
			continue
		}
		p.trackedIDs[event.ID] = true
		tracked := event.tracked()
		tracked.SubscriberID, tracked.RequestID = report.SubscriberID, report.RequestID
		p.tracked = append(p.tracked, tracked)
	}
	writeJSON(w, http.StatusAccepted, struct {
		Accepted bool `json:"accepted"`
	}{true})
}
