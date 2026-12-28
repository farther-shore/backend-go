package backend

import (
	"strings"
	"testing"
	"unsafe"
)

// lent returns text the way a framework that reuses its buffers lends it,
// good only inside the handler, and the reuse: the next request's text
// written over the same bytes. Fiber's c.Query and c.Params lend like this.
func lent(text, next string) (string, func()) {
	buffer := []byte(text)
	return unsafe.String(unsafe.SliceData(buffer), len(buffer)), func() { copy(buffer, next) }
}

// An event is sent after Track has returned, so it keeps copies of its name
// and its properties: text the framework reuses for the next request must not
// reach the event of this one.
func TestAnEventKeepsItsOwnTextOnceTrackHasReturned(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, sent, warned := trackingClient(t, cases.Secret, eventsAccepted)
	verified, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
	verified.ReportURL = cases.ReportURL
	// The send starts once the next request has reused the buffers.
	var sends []func() func()
	verified.reporter.spawn = func(run func() func()) { sends = append(sends, run) }

	name, reuseName := lent("export.finished", "search.happened")
	property, reuseProperty := lent("format", "colour")
	value, reuseValue := lent("pdf", "red")
	key, reuseKey := lent("job-1", "job-2")
	verified.Track(name, map[string]any{property: value}, WithDedupeKey(key))
	for _, reuse := range []func(){reuseName, reuseProperty, reuseValue, reuseKey} {
		reuse()
	}
	for _, send := range sends {
		if warn := send(); warn != nil {
			warn()
		}
	}

	id, err := deriveProductEventID("export.finished", cases.SubscriberID+"\n"+"job-1")
	if err != nil {
		t.Fatal(err)
	}
	reports := sent.all()
	want := `"events":[{"id":"` + id + `","name":"export.finished","properties":{"format":"pdf"}}]`
	if len(reports) != 1 || !strings.Contains(reports[0].body, want) || len(warned.all()) != 0 {
		t.Errorf("sent %+v with the warnings %q, want %s", reports, warned.all(), want)
	}
}

// A stream meter is reported when it ends, which can be after the handler
// has returned. What was added keeps copies of its text, so usage is never
// rated or described by the next request's.
func TestAStreamMeterKeepsItsOwnTextUntilItEnds(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, sent, warned := trackingClient(t, cases.Secret, eventsAccepted)
	meteringOn(client)
	verified, _ := requestTracking(client, &eventHeaders{open: false}, cases.SubscriberID)
	verified.SignedContext.SubscriptionID = "sub_1"
	verified.RequestID, verified.ReportURL = "req_1", cases.ReportURL

	meterKey, reuseMeter := lent("tokens", "images")
	measure, reuseMeasure := lent("input", "pixel")
	dimension, reuseDimension := lent("model", "codec")
	selector, reuseSelector := lent("fast", "slow")
	property, reuseProperty := lent("region", "format")
	value, reuseValue := lent("eu", "us")
	unit, reuseUnit := lent("credits", "dollars")
	meter := verified.MeterStream()
	if err := meter.Add(Usage{
		Meter: meterKey, Values: map[string]int64{measure: 7}, Dims: map[string]string{dimension: selector},
		Properties: map[string]any{property: value}, UnitsConsumed: map[string]string{unit: "1.5"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, reuse := range []func(){reuseMeter, reuseMeasure, reuseDimension, reuseSelector, reuseProperty, reuseValue, reuseUnit} {
		reuse()
	}
	if _, err := meter.End(t.Context()); err != nil {
		t.Fatal(err)
	}

	reports := sent.all()
	if len(reports) != 1 || len(warned.all()) != 0 {
		t.Fatalf("sent %+v with the warnings %q", reports, warned.all())
	}
	for _, want := range []string{
		`"meters":{"tokens":7}`, `"unitsConsumed":{"credits":"1.5"}`,
		`"measurements":[{"meter":"tokens","values":{"input":7},"dims":{"model":"fast"},"properties":{"region":"eu"}}]`,
	} {
		if !strings.Contains(reports[0].body, want) {
			t.Errorf("body %s\nwant %s", reports[0].body, want)
		}
	}
}
