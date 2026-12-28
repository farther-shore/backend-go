package backend

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

func lateReporter(t *testing.T, warnings *[]string) (*reporter, *[]measurement) {
	t.Helper()
	var sent []measurement
	r := &reporter{onWarn: func(message string) { *warnings = append(*warnings, message) }}
	r.deliver = func(_ context.Context, ms []measurement, _ map[string]string) error {
		sent = ms
		return nil
	}
	return r, &sent
}

func TestPropertiesNeverFailAReport(t *testing.T) {
	var warnings []string
	r, sent := lateReporter(t, &warnings)
	_, err := r.report(context.Background(), []Usage{{
		Meter: "tokens", Values: map[string]int64{"input": 5},
		Properties: map[string]any{"region": "eu", "cached": true, "count": 3, "Bad Name": "x", "broken": "\xff", "lines": "a\nb"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := (*sent)[0].Properties; !maps.Equal(got, map[string]any{"region": "eu", "cached": true}) {
		t.Fatalf("properties = %v", got)
	}
	want := `a usage report left out what analytics cannot store: properties "Bad Name", "broken", "count", "lines". A measurement carries up to 3; ` +
		`a name is lowercase letters, digits and "_", a value is a boolean or up to 64 bytes of text on one line. The usage was reported.`
	if len(warnings) != 1 || warnings[0] != want {
		t.Fatalf("warnings = %q\nwant %q", warnings, want)
	}
}

func TestStreamPropertiesDescribeTheWholeStream(t *testing.T) {
	var warnings []string
	r, sent := lateReporter(t, &warnings)
	m := &StreamMeter{report: r.report, totals: map[string]map[string]int64{}}
	for _, usage := range []Usage{
		{Meter: "tokens", Values: map[string]int64{"input": 5}, Properties: map[string]any{"region": "eu"}},
		{Meter: "tokens", Values: map[string]int64{"input": 2}, Properties: map[string]any{"region": "us", "done": true}},
	} {
		if err := m.Add(usage); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.End(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := (*sent)[0]
	if got.Values["input"] != 7 || !maps.Equal(got.Properties, map[string]any{"region": "us", "done": true}) {
		t.Fatalf("measurement = %+v", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %q", warnings)
	}
}

// Properties describe a measurement. Usage with none is reported exactly as it
// is without properties, and one warning says they were left out.
func TestPropertiesWithoutAMeasurementAreLeftOutWithOneWarning(t *testing.T) {
	const warning = "a usage report left out its properties: they describe a measurement, so they need a meter and values. The usage was reported."
	cases := loadEventsReportCases(t)
	units := Usage{UnitsConsumed: map[string]string{"credits": "7.5"}}
	// inRequest gives the usage header after a request reported.
	inRequest := func(report func(*Context, Usage) error) func(*Client, *reportsSent, Usage) (string, error) {
		return func(client *Client, _ *reportsSent, usage Usage) (string, error) {
			response := &eventHeaders{open: true}
			verified, _ := requestTracking(client, response, cases.SubscriberID)
			err := report(verified, usage)
			return response.headers[wire.HeaderMetering], err
		}
	}
	for name, report := range map[string]func(*Client, *reportsSent, Usage) (body string, err error){
		"Context.Report": inRequest(func(verified *Context, usage Usage) error {
			_, err := verified.Report(t.Context(), usage)
			return err
		}),
		"StreamMeter": inRequest(func(verified *Context, usage Usage) error {
			meter := verified.MeterStream()
			if err := meter.Add(usage); err != nil {
				return err
			}
			_, err := meter.End(t.Context())
			return err
		}),
		"ReportBackgroundUsage": func(client *Client, sent *reportsSent, usage Usage) (string, error) {
			if _, err := client.ReportBackgroundUsage(t.Context(), BackgroundUsage{
				Usage: usage, Source: "sandbox", SubscriberID: cases.SubscriberID,
				ReportURL: cases.ReportURL, EventID: "job-1", OccurredAt: time.UnixMilli(0),
			}); err != nil {
				return "", err
			}
			return sent.all()[0].body, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(properties map[string]any) (string, []string) {
				client, sent, warned := trackingClient(t, cases.Secret, countedAnswer)
				usage := units
				usage.Properties = properties
				body, err := report(client, sent, usage)
				if err != nil {
					t.Fatal(err)
				}
				return body, warned.all()
			}
			plain, warnings := run(map[string]any{})
			if !strings.Contains(plain, `"unitsConsumed":{"credits":"7.5"}`) || len(warnings) != 0 {
				t.Fatalf("without properties: body %s, warnings %q", plain, warnings)
			}
			body, warnings := run(map[string]any{"region": "eu", "Bad Name": "x"})
			if body != plain {
				t.Errorf("body %s, want it unchanged: %s", body, plain)
			}
			if !slices.Equal(warnings, []string{warning}) {
				t.Errorf("warnings %q, want %q", warnings, warning)
			}
		})
	}
}

func TestStreamPropertiesAddedWithUnitsDescribeTheMeasurement(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, _, warned := trackingClient(t, cases.Secret, nil)
	response := &eventHeaders{open: true}
	verified, _ := requestTracking(client, response, cases.SubscriberID)
	meter := verified.MeterStream()
	for _, usage := range []Usage{
		{UnitsConsumed: map[string]string{"credits": "1"}, Properties: map[string]any{"region": "eu"}},
		{Meter: "tokens", Values: map[string]int64{"input": 5}},
	} {
		if err := meter.Add(usage); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := meter.End(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := `"measurements":[{"meter":"tokens","values":{"input":5},"properties":{"region":"eu"}}],"unitsConsumed":{"credits":"1"}`
	if body := response.headers[wire.HeaderMetering]; !strings.Contains(body, want) {
		t.Errorf("body %s, want %s", body, want)
	}
	if warnings := warned.all(); len(warnings) != 0 {
		t.Errorf("warnings %q", warnings)
	}
}
