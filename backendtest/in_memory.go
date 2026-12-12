package backendtest

import (
	"net/http"
	"net/http/httptest"
)

// InMemory serves the fake platform through an HTTP transport without listening on a socket.
func InMemory() PlatformOption { return func(p *Platform) { p.inMemory = true } }

type platformTransport struct{ p *Platform }

func (tr platformTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	tr.p.serve(w, r)
	return w.Result(), nil
}
