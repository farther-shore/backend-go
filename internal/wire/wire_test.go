package wire

import "testing"

func TestBodyHashExempt(t *testing.T) {
	for contentType, want := range map[string]bool{
		"text/event-stream":                       true,
		"Application/Octet-Stream":                true,
		"multipart/form-data; boundary=abc":       true,
		" multipart/form-data ;boundary=abc":      true,
		"application/json":                        false,
		"application/x-www-form-urlencoded":       false,
		"text/event-stream-ish":                   false,
		"":                                        false,
		"application/json; x=multipart/form-data": false,
	} {
		if got := BodyHashExempt(contentType); got != want {
			t.Errorf("BodyHashExempt(%q) = %v, want %v", contentType, got, want)
		}
	}
}

func TestContextRoundTripAndRefusals(t *testing.T) {
	header, err := EncodeContext(map[string]any{"cv": 2, "sub": "mem_1"})
	if err != nil {
		t.Fatal(err)
	}
	claims, ok := DecodeContext(header)
	if !ok || claims["sub"] != "mem_1" {
		t.Fatalf("DecodeContext(%q) = %v, %v", header, claims, ok)
	}
	array, _ := EncodeContext(nil)
	for name, bad := range map[string]string{
		"empty":       "",
		"jwt":         "eyJhbGciOiJIUzI1NiJ9.eyJjdiI6Mn0.c2ln",
		"no prefix":   header[len("fsctx."):],
		"no suffix":   header[:len(header)-len(".v1")],
		"padding":     "fsctx.e30=.v1",
		"not json":    "fsctx.bm9wZQ.v1",
		"json null":   array,
		"json array":  "fsctx.W10.v1",
		"empty claim": "fsctx..v1",
	} {
		if _, ok := DecodeContext(bad); ok {
			t.Errorf("%s: DecodeContext(%q) accepted", name, bad)
		}
	}
}
