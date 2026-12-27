package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

// refreshHint is when the test platform's configuration is due for a refresh.
const refreshHint = 3600 * time.Second

// shortRefresh stands in for the deadline of a due refresh, so a test against
// a platform that hangs does not wait for the real one.
const shortRefresh = 50 * time.Millisecond

// outage sits between a client and its platform and answers configuration
// requests the way fail says, or as the platform does when it is nil.
type outage struct {
	platform *backendtest.Platform
	fail     func(*http.Request) (*http.Response, error)
	loads    atomic.Int32
}

func (o *outage) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != wire.BootstrapPath {
		return o.platform.HTTPClient().Transport.RoundTrip(r)
	}
	o.loads.Add(1)
	if o.fail != nil {
		return o.fail(r)
	}
	return o.platform.HTTPClient().Transport.RoundTrip(r)
}

func platformDown(*http.Request) (*http.Response, error) {
	return nil, errors.New("the platform is down")
}

func platformHangs(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func platformAnswers(status int, body io.Reader) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body), Request: r}, nil
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset by peer") }

// testClock is read by loads that outlive the request that started them.
type testClock struct{ at atomic.Pointer[time.Time] }

func (c *testClock) now() time.Time { return *c.at.Load() }

func (c *testClock) advance(by time.Duration) {
	later := c.now().Add(by)
	c.at.Store(&later)
}

// dueClient returns a client whose cached configuration has just become due
// for a refresh.
func dueClient(t *testing.T) (*outage, *backend.Client, *testClock) {
	t.Helper()
	platform, fs, clock := freshClient(t, nil)
	clock.advance(refreshHint + time.Second)
	return platform, fs, clock
}

// freshClient returns a client that has just loaded its configuration, as
// change left it.
func freshClient(t *testing.T, change func(map[string]any)) (*outage, *backend.Client, *testClock) {
	t.Helper()
	platform := &outage{platform: backendtest.NewPlatform(t)}
	if change != nil {
		platform.fail = platform.changed(change)
	}
	fs := platform.platform.Client(backend.WithLogger(discard), backend.WithHTTPClient(&http.Client{Transport: platform}))
	clock, start := &testClock{}, time.Now()
	clock.at.Store(&start)
	backend.SetClock(fs, clock.now)
	if err := fs.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	platform.fail = nil
	return platform, fs, clock
}

// changed answers with the platform's own configuration after change.
func (o *outage) changed(change func(map[string]any)) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		res, err := o.platform.HTTPClient().Transport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		var configuration map[string]any
		if err := json.NewDecoder(res.Body).Decode(&configuration); err != nil {
			return nil, err
		}
		change(configuration)
		body, err := json.Marshal(configuration)
		if err != nil {
			return nil, err
		}
		return platformAnswers(http.StatusOK, bytes.NewReader(body))(r)
	}
}

// slowly answers as the platform does, after a delay.
func (o *outage) slowly(delay time.Duration) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		select {
		case <-time.After(delay):
			return o.platform.HTTPClient().Transport.RoundTrip(r)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
}

// olderPolicy is a configuration from before the policy version that
// backendtest signs requests under.
func olderPolicy(configuration map[string]any) { configuration["policyVersion"] = "pv_0" }

func otherBusiness(configuration map[string]any) {
	configuration["business"].(map[string]any)["id"] = "biz_other"
}

func (o *outage) request(ctx context.Context, fs *backend.Client, clock *testClock, options ...backendtest.SignOption) error {
	r := httptest.NewRequest("GET", "/v1/widgets", nil)
	o.platform.Sign(r, append(options, backendtest.At(clock.now()))...)
	_, err := fs.VerifyHTTP(r.WithContext(ctx), nil)
	return err
}

func TestAHangingPlatformHoldsOneRequestBrieflyThenNone(t *testing.T) {
	platform, fs, clock := dueClient(t)
	backend.SetRefreshDeadline(fs, shortRefresh)
	platform.fail = platformHangs
	ctx := context.Background()

	for _, step := range []struct {
		name  string
		after time.Duration
		loads int32
	}{
		{"the refresh is due", 0, 2},
		{"the next request", 0, 2},
		{"just inside the pause", 29 * time.Second, 2},
		{"after the pause", 2 * time.Second, 3},
	} {
		clock.advance(step.after)
		start := time.Now()
		if err := platform.request(ctx, fs, clock); err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s: held for %v", step.name, took)
		}
		backend.WaitForLoad(fs)
		if got := platform.loads.Load(); got != step.loads {
			t.Errorf("%s: %d loads, want %d", step.name, got, step.loads)
		}
	}

	platform.fail = platformDown
	clock.advance(300 * time.Second)
	if err := platform.request(ctx, fs, clock); !isCode(err, backend.ErrorCodeJWKSUnavailable) {
		t.Errorf("past the grace: %v, want %s", err, backend.ErrorCodeJWKSUnavailable)
	}
}

func TestRequestsShareOneDueRefresh(t *testing.T) {
	platform, fs, clock := dueClient(t)
	backend.SetRefreshDeadline(fs, shortRefresh)
	platform.fail = platformHangs
	var requests sync.WaitGroup
	for range 20 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			if err := platform.request(context.Background(), fs, clock); err != nil {
				t.Error(err)
			}
		}()
	}
	requests.Wait()
	if got := platform.loads.Load(); got != 2 {
		t.Errorf("%d loads, want one shared refresh", got)
	}
}

func TestACallerThatGivesUpGetsTheCachedConfiguration(t *testing.T) {
	platform, fs, clock := dueClient(t)
	platform.fail = platformHangs
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := platform.request(ctx, fs, clock); err != nil {
		t.Errorf("with a cached configuration: %v", err)
	}

	cold := platform.platform.Client(backend.WithHTTPClient(&http.Client{Transport: platform}))
	if err := platform.request(ctx, cold, clock); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("with nothing cached: %v, want the context's error", err)
	}
}

func TestAnAnswerThatIsNotAConfigurationIsAFailedRefresh(t *testing.T) {
	for name, fail := range map[string]func(*http.Request) (*http.Response, error){
		"unreachable":    platformDown,
		"HTTP 503":       platformAnswers(503, strings.NewReader("")),
		"an HTML page":   platformAnswers(200, strings.NewReader("<html>maintenance</html>")),
		"a broken body":  platformAnswers(200, brokenReader{}),
		"no fields":      platformAnswers(200, strings.NewReader("{}")),
		"a client's bug": func(*http.Request) (*http.Response, error) { panic("bug in the transport") },
	} {
		t.Run(name, func(t *testing.T) {
			platform, fs, clock := dueClient(t)
			platform.fail = fail
			for range 2 {
				if err := platform.request(context.Background(), fs, clock); err != nil {
					t.Errorf("the cached configuration was not used: %v", err)
				}
			}
			if got := platform.loads.Load(); got != 2 {
				t.Errorf("%d loads, want 2: the second request is inside the pause", got)
			}
			cold := platform.platform.Client(backend.WithHTTPClient(&http.Client{Transport: platform}))
			if err := platform.request(context.Background(), cold, clock); !isCode(err, backend.ErrorCodeJWKSUnavailable) {
				t.Errorf("with nothing cached: %v, want %s", err, backend.ErrorCodeJWKSUnavailable)
			}
		})
	}
}

func TestARejectedKeyNeverFallsBack(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		platform, fs, clock := dueClient(t)
		platform.fail = platformAnswers(status, strings.NewReader(""))
		for range 2 {
			if err := platform.request(context.Background(), fs, clock); !isCode(err, backend.ErrorCodeInvalidToken) {
				t.Errorf("HTTP %d: %v, want %s", status, err, backend.ErrorCodeInvalidToken)
			}
		}
		if got := platform.loads.Load(); got != 3 {
			t.Errorf("HTTP %d: %d loads, want 3: a rejection starts no pause", status, got)
		}
		platform.fail = platformDown
		if err := platform.request(context.Background(), fs, clock); !isCode(err, backend.ErrorCodeJWKSUnavailable) {
			t.Errorf("an outage after HTTP %d: %v, want %s", status, err, backend.ErrorCodeJWKSUnavailable)
		}
		platform.fail = nil
		if err := platform.request(context.Background(), fs, clock); err != nil {
			t.Errorf("the platform accepts the key again after HTTP %d: %v", status, err)
		}
	}
}

// A route released during an outage must still be learned, however slowly the
// platform answers.
func TestAnUnknownRouteLoadsDuringThePauseWithTheLongDeadline(t *testing.T) {
	platform, fs, clock := dueClient(t)
	backend.SetRefreshDeadline(fs, shortRefresh)
	platform.fail = platformDown
	if err := platform.request(context.Background(), fs, clock); err != nil {
		t.Fatal(err)
	}
	platform.platform.AddRoute("route_new")
	platform.fail = platform.slowly(4 * shortRefresh)
	if err := platform.request(context.Background(), fs, clock, backendtest.Route("route_new")); err != nil {
		t.Errorf("the new route was refused: %v", err)
	}
}

// A load forced by one request may take 10 seconds. Another request whose
// refresh is due shares it, but does not wait for all of it.
func TestADueRefreshDoesNotWaitOutAForcedLoad(t *testing.T) {
	platform, fs, clock := dueClient(t)
	backend.SetRefreshDeadline(fs, shortRefresh)
	clock.advance(-10 * time.Second)
	started, release := make(chan struct{}), make(chan struct{})
	platform.fail = func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return nil, errors.New("the platform is down")
	}
	forced := make(chan error, 1)
	go func() { forced <- platform.request(context.Background(), fs, clock, backendtest.Route("route_new")) }()
	<-started
	clock.advance(10 * time.Second)
	answered := make(chan error, 1)
	go func() { answered <- platform.request(context.Background(), fs, clock) }()
	select {
	case err := <-answered:
		if err != nil {
			t.Errorf("the due request: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the due request waited for the forced load")
	}
	close(release)
	if err := <-forced; !isCode(err, backend.ErrorCodeRouteUnknown) {
		t.Errorf("the forced load: %v", err)
	}
	if got := platform.loads.Load(); got != 2 {
		t.Errorf("%d loads, want 2", got)
	}
}

// The platform's decision holds whichever load it answered, however fresh the
// cached configuration is, until a load succeeds.
func TestADecisionStopsAClientWhoseConfigurationIsFresh(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		answer func(*outage) func(*http.Request) (*http.Response, error)
		code   backend.ErrorCode
	}{
		"rejected key": {func(*outage) func(*http.Request) (*http.Response, error) {
			return platformAnswers(http.StatusUnauthorized, strings.NewReader(""))
		}, backend.ErrorCodeInvalidToken},
		"another deployment": {func(o *outage) func(*http.Request) (*http.Response, error) {
			return o.changed(otherBusiness)
		}, backend.ErrorCodeEnvironmentMismatch},
	} {
		for trigger, sign := range map[string]backendtest.SignOption{
			"unknown route":       backendtest.Route("route_new"),
			"unknown environment": backendtest.Environment("env_new"),
		} {
			platform, fs, clock := freshClient(t, nil)
			platform.fail = tc.answer(platform)
			if err := platform.request(ctx, fs, clock, sign); !isCode(err, tc.code) {
				t.Errorf("%s, %s: %v, want %s", name, trigger, err, tc.code)
			}
			if err := platform.request(ctx, fs, clock); !isCode(err, tc.code) {
				t.Errorf("%s, a known route after an %s: %v, want %s", name, trigger, err, tc.code)
			}
			platform.fail = platformDown
			if err := platform.request(ctx, fs, clock); !isCode(err, backend.ErrorCodeJWKSUnavailable) {
				t.Errorf("%s, then an outage: %v, want %s", name, err, backend.ErrorCodeJWKSUnavailable)
			}
			platform.fail = nil
			if err := platform.request(ctx, fs, clock); err != nil {
				t.Errorf("%s, then a load that succeeds: %v", name, err)
			}
		}

		platform, fs, clock := freshClient(t, olderPolicy)
		platform.fail = tc.answer(platform)
		if err := platform.request(ctx, fs, clock); !isCode(err, tc.code) {
			t.Errorf("%s, a known route under a newer policy version: %v, want %s", name, err, tc.code)
		}
	}
}

func TestANewerPolicyVersionHoldsAKnownRouteBriefly(t *testing.T) {
	platform, fs, clock := freshClient(t, olderPolicy)
	backend.SetRefreshDeadline(fs, shortRefresh)
	platform.fail = platformHangs
	start := time.Now()
	for range 2 {
		if err := platform.request(context.Background(), fs, clock); err != nil {
			t.Errorf("the known route was refused: %v", err)
		}
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("held for %v", took)
	}
	if got := platform.loads.Load(); got != 2 {
		t.Errorf("%d loads, want 2: one refresh for the new version", got)
	}
}

// A forced load is owed ten seconds. One that joined a refresh with two, which
// failed, loads again; one that was told no does not.
func TestAForcedLoadOutlivesTheShortOneItJoined(t *testing.T) {
	// Long enough that the forced load joins the short one on a busy machine.
	const short = 400 * time.Millisecond
	for name, tc := range map[string]struct {
		answer func(*outage) func(*http.Request) (*http.Response, error)
		code   backend.ErrorCode
		loads  int32
	}{
		"slower than the short deadline": {func(o *outage) func(*http.Request) (*http.Response, error) {
			return o.slowly(short + short/2)
		}, "", 3},
		"rejected key": {func(*outage) func(*http.Request) (*http.Response, error) {
			return func(r *http.Request) (*http.Response, error) {
				time.Sleep(short / 2)
				return platformAnswers(http.StatusUnauthorized, strings.NewReader(""))(r)
			}
		}, backend.ErrorCodeInvalidToken, 2},
	} {
		platform, fs, clock := dueClient(t)
		backend.SetRefreshDeadline(fs, short)
		answer, started := tc.answer(platform), make(chan struct{}, 8)
		platform.fail = func(r *http.Request) (*http.Response, error) {
			started <- struct{}{}
			return answer(r)
		}
		due := make(chan error, 1)
		go func() { due <- platform.request(context.Background(), fs, clock) }()
		<-started
		err := backend.ForceRefresh(fs)
		if (tc.code == "" && err != nil) || (tc.code != "" && !isCode(err, tc.code)) {
			t.Errorf("%s: the forced load returned %v, want %q", name, err, tc.code)
		}
		<-due
		if got := platform.loads.Load(); got != tc.loads {
			t.Errorf("%s: %d loads, want %d", name, got, tc.loads)
		}
	}
}

// A body that lacks what identifies a deployment is a broken answer, not an
// answer for another deployment.
func TestAConfigurationWithPartsMissingIsAFailedRefresh(t *testing.T) {
	for _, part := range []string{"business", "environment", "routes", "metering"} {
		platform, fs, clock := dueClient(t)
		platform.fail = platform.changed(func(configuration map[string]any) { delete(configuration, part) })
		if err := platform.request(context.Background(), fs, clock); err != nil {
			t.Errorf("without %s the cached configuration was not used: %v", part, err)
		}
		cold := platform.platform.Client(backend.WithHTTPClient(&http.Client{Transport: platform}))
		if err := platform.request(context.Background(), cold, clock); !isCode(err, backend.ErrorCodeJWKSUnavailable) {
			t.Errorf("without %s and nothing cached: %v, want %s", part, err, backend.ErrorCodeJWKSUnavailable)
		}
	}
}
