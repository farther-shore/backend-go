package wire

import (
	"encoding/json"
	"os"
	"testing"
)

type vectorFile struct {
	Key struct {
		PrivateJWK JWK `json:"privateJwk"`
		PublicJWK  JWK `json:"publicJwk"`
	} `json:"key"`
	Vectors []struct {
		Name            string  `json:"name"`
		BodyUTF8        *string `json:"bodyUtf8"`
		StreamingExempt bool    `json:"streamingExempt"`
		Input           struct {
			Method        string `json:"method"`
			Path          string `json:"path"`
			Query         string `json:"query"`
			RequestID     string `json:"requestId"`
			Timestamp     int64  `json:"timestamp"`
			BusinessID    string `json:"businessId"`
			BackendID     string `json:"backendId"`
			RouteID       string `json:"routeId"`
			PolicyVersion string `json:"policyVersion"`
			BodyHash      string `json:"bodyHash"`
			ContextHash   string `json:"contextHash"`
			EnvironmentID string `json:"environmentId"`
		} `json:"input"`
		ExpectedCanonicalString string  `json:"expectedCanonicalString"`
		ExpectedSignatureB64URL string  `json:"expectedSignatureB64Url"`
		ContextTokenUTF8        *string `json:"contextTokenUtf8"`
	} `json:"vectors"`
}

func loadVectors(t *testing.T) vectorFile {
	t.Helper()
	data, err := os.ReadFile("testdata/signing-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file vectorFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("no signing vectors")
	}
	return file
}

func TestSigningVectors(t *testing.T) {
	file := loadVectors(t)
	for _, vector := range file.Vectors {
		t.Run(vector.Name, func(t *testing.T) {
			in := vector.Input
			bodyHash := EmptyBodySHA256
			switch {
			case vector.StreamingExempt:
				bodyHash = StreamingBodyHash
			case vector.BodyUTF8 != nil && *vector.BodyUTF8 != "":
				bodyHash = HashBody([]byte(*vector.BodyUTF8))
			}
			if bodyHash != in.BodyHash {
				t.Errorf("body hash = %s, want %s", bodyHash, in.BodyHash)
			}
			contextToken := ""
			if vector.ContextTokenUTF8 != nil {
				contextToken = *vector.ContextTokenUTF8
			}
			if got := HashBody([]byte(contextToken)); got != in.ContextHash {
				t.Errorf("context hash = %s, want %s", got, in.ContextHash)
			}

			canonical := CanonicalString(SigningInput{
				Method: in.Method, Path: in.Path, Query: in.Query, BodyHash: bodyHash,
				RequestID: in.RequestID, Timestamp: in.Timestamp, BusinessID: in.BusinessID,
				BackendID: in.BackendID, RouteID: in.RouteID, PolicyVersion: in.PolicyVersion,
				ContextHash: in.ContextHash, EnvironmentID: in.EnvironmentID,
			})
			if canonical != vector.ExpectedCanonicalString {
				t.Fatalf("canonical string:\n got %q\nwant %q", canonical, vector.ExpectedCanonicalString)
			}
			ok, err := Verify(canonical, vector.ExpectedSignatureB64URL, file.Key.PublicJWK)
			if err != nil || !ok {
				t.Errorf("committed signature did not verify: ok=%v err=%v", ok, err)
			}
			signed, err := Sign(canonical, file.Key.PrivateJWK)
			if err != nil || signed != vector.ExpectedSignatureB64URL {
				t.Errorf("Sign = %q, %v; want %q", signed, err, vector.ExpectedSignatureB64URL)
			}
			if ok, _ := Verify(canonical+" ", vector.ExpectedSignatureB64URL, file.Key.PublicJWK); ok {
				t.Error("signature verified over a different string")
			}
		})
	}
}

func TestVerifyRefusesMalformedInput(t *testing.T) {
	file := loadVectors(t)
	vector := file.Vectors[0]
	key := file.Key.PublicJWK

	if _, err := Verify(vector.ExpectedCanonicalString, "not base64!", key); err == nil {
		t.Error("undecodable signature: want an error")
	}
	if ok, err := Verify(vector.ExpectedCanonicalString, "AAAA", key); ok || err != nil {
		t.Errorf("short signature: ok=%v err=%v, want false, nil", ok, err)
	}
	for name, bad := range map[string]JWK{
		"wrong type":  {Kty: "RSA", Crv: "Ed25519", X: key.X},
		"wrong curve": {Kty: "OKP", Crv: "P-256", X: key.X},
		"short key":   {Kty: "OKP", Crv: "Ed25519", X: "AAAA"},
	} {
		if _, err := Verify(vector.ExpectedCanonicalString, vector.ExpectedSignatureB64URL, bad); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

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
