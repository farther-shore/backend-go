package backend_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

type acceptEveryID struct{}

func (acceptEveryID) CheckAndRemember(context.Context, string) (bool, error) { return false, nil }

// BenchmarkVerifyParallel measures request verification on every core at
// once. Run it with -cpu 1,2,4,8 to see how it scales. Replay protection is
// measured separately, so one signed request can be reused.
func BenchmarkVerifyParallel(b *testing.B) {
	platform := backendtest.NewPlatform(b)
	fs := platform.Client(backend.WithNonceStore(acceptEveryID{}))
	signed := httptest.NewRequest(http.MethodPost, "/v1/widgets?a=1", nil)
	platform.Sign(signed, backendtest.Member("org_1", "mem_1", "widgets:write"))
	headers := signed.Header.Clone()
	request := backend.Request{
		Method: http.MethodPost, Path: "/v1/widgets", RawQuery: "a=1",
		Header: func(name string) (string, bool) {
			values := headers.Values(name)
			if len(values) == 0 {
				return "", false
			}
			return values[0], true
		},
	}
	if _, err := fs.VerifyRequest(context.Background(), request); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := fs.VerifyRequest(context.Background(), request); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkNonceStoreParallel measures the in-memory replay store with every
// core recording distinct request ids.
func BenchmarkNonceStoreParallel(b *testing.B) {
	store := backend.NewMemoryNonceStore()
	var next atomic.Int64
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		ctx := context.Background()
		for pb.Next() {
			id := "req_" + strconv.FormatInt(next.Add(1), 36)
			// Once the store holds its maximum it reports new ids as seen, which
			// is still the path being measured.
			_, _ = store.CheckAndRemember(ctx, id)
		}
	})
}
