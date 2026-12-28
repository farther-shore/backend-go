package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// backgroundCases is a copy of packages/backend/conformance/background-usage.json,
// the cases every backend SDK passes.
type backgroundCases struct {
	ReportURL string `json:"reportUrl"`
	Reports   []struct {
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
		Body  map[string]any `json:"body"`
	} `json:"reports"`
	Refused []struct {
		Name   string         `json:"name"`
		Change map[string]any `json:"change"`
		Code   ErrorCode      `json:"code"`
	} `json:"refused"`
	Answers []struct {
		Name      string             `json:"name"`
		Responses []backgroundAnswer `json:"responses"`
		Result    struct {
			BackgroundUsageResult
			OK     bool   `json:"ok"`
			Code   string `json:"code"`
			Status int    `json:"status"`
		} `json:"result"`
	} `json:"answers"`
}

type backgroundAnswer struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

var countedAnswer = []backgroundAnswer{{Status: 200, Body: []byte(`{"accepted":true,"stop":false}`)}}

func loadBackgroundCases(t *testing.T) backgroundCases {
	t.Helper()
	raw, err := os.ReadFile("testdata/background-usage.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases backgroundCases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Reports) == 0 || len(cases.Refused) == 0 || len(cases.Answers) == 0 {
		t.Fatal("the shared cases are empty")
	}
	return cases
}

// backgroundInput builds the Go input from the shared wire names.
func backgroundInput(t *testing.T, reportURL string, fields ...map[string]any) BackgroundUsage {
	t.Helper()
	merged := map[string]any{"reportUrl": reportURL}
	for _, set := range fields {
		for name, value := range set {
			merged[name] = value
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	var in struct {
		Source, SubscriberID, ReportURL, EventID, Meter string
		OccurredAt                                      time.Time
		UnitsConsumed, Dims                             map[string]string
		Values                                          map[string]int64
		Properties                                      map[string]any
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	return BackgroundUsage{
		Usage:  Usage{Meter: in.Meter, Values: in.Values, Dims: in.Dims, Properties: in.Properties, UnitsConsumed: in.UnitsConsumed},
		Source: in.Source, SubscriberID: in.SubscriberID, ReportURL: in.ReportURL, EventID: in.EventID, OccurredAt: in.OccurredAt,
	}
}

type sentReport struct {
	url, authorization, signature, body string
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// backgroundClient answers each call with the next response, and fails on a
// call nobody expects, such as one to the platform's own API.
func backgroundClient(t *testing.T, answers []backgroundAnswer) (*Client, *[]sentReport) {
	t.Helper()
	sent := &[]sentReport{}
	client, err := New(WithSecretKey("fsrt_test_background"), WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if len(*sent) >= len(answers) {
			return nil, errors.New("unexpected call to " + r.URL.String())
		}
		answer := answers[len(*sent)]
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		*sent = append(*sent, sentReport{r.URL.String(), r.Header.Get("Authorization"), r.Header.Get("X-Fs-Metering-Sig"), string(body)})
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Retry-After", "0")
		recorder.WriteHeader(answer.Status)
		_, _ = recorder.Write(answer.Body)
		return recorder.Result(), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	return client, sent
}

func TestReportBackgroundUsageSendsTheSharedBodies(t *testing.T) {
	cases := loadBackgroundCases(t)
	for _, c := range cases.Reports {
		t.Run(c.Name, func(t *testing.T) {
			client, sent := backgroundClient(t, countedAnswer)
			result, err := client.ReportBackgroundUsage(t.Context(), backgroundInput(t, cases.ReportURL, c.Input))
			if err != nil || result != (BackgroundUsageResult{}) {
				t.Fatalf("got %+v, %v", result, err)
			}
			if len(*sent) != 1 || (*sent)[0].url != cases.ReportURL {
				t.Fatalf("sent %+v, want one call to the gateway", *sent)
			}
			call := (*sent)[0]
			var body map[string]any
			if err := json.Unmarshal([]byte(call.body), &body); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body, c.Body) {
				t.Errorf("body %s, want %v", call.body, c.Body)
			}
			if call.authorization != "Bearer fsrt_test_background" || call.signature != wire.HMAC([]byte(call.body), "fsrt_test_background") {
				t.Errorf("not signed with the secret key: %+v", call)
			}
		})
	}
}

func TestReportBackgroundUsageRefusesMalformedInput(t *testing.T) {
	cases := loadBackgroundCases(t)
	refuse := func(t *testing.T, usage BackgroundUsage, code ErrorCode) {
		t.Helper()
		client, sent := backgroundClient(t, countedAnswer)
		_, err := client.ReportBackgroundUsage(t.Context(), usage)
		var malformed *UsageError
		if !errors.As(err, &malformed) || malformed.Code != code {
			t.Errorf("got %v, want %s", err, code)
		}
		if len(*sent) != 0 {
			t.Errorf("sent %+v", *sent)
		}
	}
	for _, c := range cases.Refused {
		t.Run(c.Name, func(t *testing.T) {
			refuse(t, backgroundInput(t, cases.ReportURL, cases.Reports[0].Input, c.Change), c.Code)
		})
	}
	// Encoding replaces invalid bytes, so "job:\xff" and "job:\xfe" would be one event.
	t.Run("an id that is not UTF-8", func(t *testing.T) {
		usage := backgroundInput(t, cases.ReportURL, cases.Reports[0].Input)
		usage.EventID = "job:\xff"
		refuse(t, usage, ErrorCodeInvalidBackgroundUsage)
	})
	t.Run("no time", func(t *testing.T) {
		usage := backgroundInput(t, cases.ReportURL, cases.Reports[0].Input)
		usage.OccurredAt = time.Time{}
		refuse(t, usage, ErrorCodeInvalidBackgroundUsage)
	})
}

func TestReportBackgroundUsageReadsTheSharedAnswers(t *testing.T) {
	cases := loadBackgroundCases(t)
	for _, c := range cases.Answers {
		t.Run(c.Name, func(t *testing.T) {
			client, sent := backgroundClient(t, c.Responses)
			result, err := client.ReportBackgroundUsage(t.Context(), backgroundInput(t, cases.ReportURL, cases.Reports[0].Input))
			if c.Result.OK {
				if err != nil || !reflect.DeepEqual(result, c.Result.BackgroundUsageResult) {
					t.Errorf("got %+v, %v", result, err)
				}
			} else {
				var failed *ReportError
				if !errors.As(err, &failed) || failed.Code != c.Result.Code || failed.Status != c.Result.Status {
					t.Errorf("got %+v, %v", result, err)
				}
			}
			if len(*sent) != len(c.Responses) {
				t.Errorf("%d calls, want %d", len(*sent), len(c.Responses))
			}
			for _, call := range *sent {
				if call != (*sent)[0] {
					t.Error("a retry sent something else")
				}
			}
		})
	}
}

func TestReportBackgroundUsageSendsAgainWhenTheAnswerBreaksOff(t *testing.T) {
	cases := loadBackgroundCases(t)
	client, sent := backgroundClient(t, []backgroundAnswer{
		{Status: 200, Body: []byte(`{"accepted":true,`)},
		{Status: 200, Body: []byte(`{"accepted":true,"stop":true,"stopReason":"limit_reached"}`)},
	})
	client.retryDelays = []time.Duration{0}
	result, err := client.ReportBackgroundUsage(t.Context(), backgroundInput(t, cases.ReportURL, cases.Reports[0].Input))
	if err != nil || !result.Stop || result.StopReason != BackgroundUsageStopReasonLimitReached {
		t.Fatalf("got %+v, %v", result, err)
	}
	if len(*sent) != 2 || (*sent)[0] != (*sent)[1] {
		t.Fatalf("sent %+v, want the same report twice", *sent)
	}
}

func TestReportBackgroundUsageStopsWhenTheCallerCancels(t *testing.T) {
	cases := loadBackgroundCases(t)
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	client, err := New(WithSecretKey("fsrt_test_background"), WithHTTPClient(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		cancel()
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelays = []time.Duration{5 * time.Second}
	_, err = client.ReportBackgroundUsage(ctx, backgroundInput(t, cases.ReportURL, cases.Reports[0].Input))
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("got %v after %d calls, want the caller's cancellation after 1", err, calls)
	}
}

func TestReportBackgroundUsageWritesTheTimeInUTC(t *testing.T) {
	cases := loadBackgroundCases(t)
	client, sent := backgroundClient(t, countedAnswer)
	usage := backgroundInput(t, "http://localhost:8787/_fs/usage/reports", cases.Reports[0].Input)
	usage.OccurredAt = usage.OccurredAt.In(time.FixedZone("east", 3*60*60))
	if _, err := client.ReportBackgroundUsage(t.Context(), usage); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte((*sent)[0].body), &body); err != nil {
		t.Fatal(err)
	}
	if body["occurredAt"] != cases.Reports[0].Body["occurredAt"] {
		t.Errorf("occurredAt %v", body["occurredAt"])
	}
}
