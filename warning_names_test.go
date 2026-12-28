package backend_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

// loggedWarnings keeps the messages a client logs.
type loggedWarnings struct {
	mu       sync.Mutex
	messages []string
}

func (l *loggedWarnings) Enabled(context.Context, slog.Level) bool { return true }

func (l *loggedWarnings) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, record.Message)
	return nil
}

func (l *loggedWarnings) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *loggedWarnings) WithGroup(string) slog.Handler      { return l }

// A name a builder supplies is printed in quotes, on one line and cut short,
// so no property or event name can break a log line or flood the log.
func TestANameInAWarningIsQuotedOnOneLineAndCutShort(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	logged := &loggedWarnings{}
	fs := platform.Client(backend.WithLogger(slog.New(logged)))

	broken, long := "line\nbreak", strings.Repeat("n", 5000)
	properties := map[string]any{broken: "x", long: "x"}
	req := newRequest("POST", "/v1/reports", "")
	platform.Sign(req, caller)
	fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		fsc.Track("report.exported", properties)
		fsc.Track(broken+long, nil)
		usage := jobUsage
		usage.Properties = properties
		if _, err := fsc.Report(r.Context(), usage); err != nil {
			t.Error(err)
		}
		fs.Track(r.Context(), backend.AnalyticsEvent{
			SubscriberID: fsc.SignedContext.SubscriberID, ReportURL: fsc.ReportURL, Name: "export.finished", Properties: properties,
		})
		w.WriteHeader(http.StatusOK)
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	names := `"line\nbreak", "` + strings.Repeat("n", 64) + `…"`
	eventRule := `. An event carries up to 8; a name is lowercase letters, digits and "_", ` +
		`a value is a number, a boolean or up to 64 bytes of text on one line. The event keeps the rest.`
	want := []string{
		`track("report.exported") left out what analytics cannot store: properties ` + names + eventRule,
		`track("line\nbreak` + strings.Repeat("n", 54) + `…") was not recorded: ` +
			`Use lowercase dot-separated names, at most 64 characters, such as report.exported.`,
		`a usage report left out what analytics cannot store: properties ` + names + `. A measurement carries up to 3; ` +
			`a name is lowercase letters, digits and "_", a value is a boolean or up to 64 bytes of text on one line. The usage was reported.`,
		`track("export.finished") left out what analytics cannot store: properties ` + names + eventRule,
	}
	logged.mu.Lock()
	defer logged.mu.Unlock()
	if !slices.Equal(logged.messages, want) {
		t.Errorf("warnings:\n%s\nwant:\n%s", strings.Join(logged.messages, "\n"), strings.Join(want, "\n"))
	}
	for _, message := range logged.messages {
		if strings.ContainsAny(message, "\n\r") || utf8.RuneCountInString(message) > 600 {
			t.Errorf("a warning of %d characters, or of more than one line: %q", utf8.RuneCountInString(message), message)
		}
	}
	if sent := platform.Tracked(); len(sent) != 2 {
		t.Errorf("recorded %+v, want the two events that are valid without the properties", sent)
	}
}
