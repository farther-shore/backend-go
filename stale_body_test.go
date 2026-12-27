package backend_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

// slowBody hands its bytes over only after a pause, like a sender that holds
// back the end of a body.
type slowBody struct {
	io.Reader
	pause time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	time.Sleep(b.pause)
	b.pause = 0
	return b.Reader.Read(p)
}

// The signature is proven before the body is read, and a request id is
// remembered only as long as the signature's window. A body that arrives
// after the window has closed must be refused, or a captured request could be
// replayed by sending its headers in time and its body late.
func TestABodyThatArrivesAfterTheWindowIsRefused(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	body := `{"n":1}`
	req := httptest.NewRequest("POST", "/v1/widgets", &slowBody{Reader: strings.NewReader(body), pause: 3 * time.Second})
	req.ContentLength = int64(len(body))
	// One second of the window is left when the headers arrive.
	platform.Sign(req, backendtest.SignedBody([]byte(body)), backendtest.At(time.Now().Add(-64*time.Second)))

	recorder := httptest.NewRecorder()
	platform.Client().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the handler ran for a request that went stale while its body arrived")
	})).ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"`+string(backend.ErrorCodeExpiredSignature)+`"`) {
		t.Errorf("got %d %s, want 401 expired_signature", recorder.Code, recorder.Body)
	}
}

// A middleware that reads the body and leaves http.NoBody in its place has
// still left the declared length behind. Verifying nothing in its place
// would accept a body added to a request that was signed as having none.
func TestABodyReplacedWithNoBodyIsRefusedByItsDeclaredLength(t *testing.T) {
	for _, body := range []io.Reader{http.NoBody, nil} {
		_, err := backend.ReadBody(body, 14)
		var refused *backend.Error
		if !errors.As(err, &refused) || refused.Code != backend.ErrorCodeRawBodyUnavailable {
			t.Errorf("ReadBody(%v, 14) = %v, want raw_body_unavailable", body, err)
		}
	}
	// No declared length, or none known, is a request with no body.
	for _, length := range []int64{0, -1} {
		if data, err := backend.ReadBody(http.NoBody, length); err != nil || data != nil {
			t.Errorf("ReadBody(NoBody, %d) = %q, %v, want no body and no error", length, data, err)
		}
	}
}
