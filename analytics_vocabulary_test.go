package backend

import (
	"encoding/json"
	"os"
	"testing"
)

func TestBatchResponsesAcceptEveryVocabularyRejection(t *testing.T) {
	raw, err := os.ReadFile("internal/conformance/vocabulary.json")
	if err != nil {
		t.Fatal(err)
	}
	var vocabulary struct {
		AnalyticsErrorCodes map[string]struct{ Values map[string]string }
	}
	if err := json.Unmarshal(raw, &vocabulary); err != nil {
		t.Fatal(err)
	}
	if len(vocabulary.AnalyticsErrorCodes) != 2 {
		t.Fatal("expected event and cost vocabularies")
	}
	for kind, section := range vocabulary.AnalyticsErrorCodes {
		if len(section.Values) == 0 {
			t.Fatal("empty rejection vocabulary")
		}
		for _, code := range section.Values {
			t.Run(kind+"/"+code, func(t *testing.T) {
				rejection := struct {
					Index   int    `json:"index"`
					Code    string `json:"code"`
					Message string `json:"message"`
				}{Code: code, Message: "Rejected item"}
				response := struct {
					Accepted    int   `json:"accepted"`
					Quarantined int   `json:"quarantined"`
					Rejected    []any `json:"rejected"`
					Costs       any   `json:"costs,omitempty"`
				}{Rejected: []any{}}
				switch kind {
				case "ProductEventErrorCode":
					response.Rejected = []any{rejection}
				case "ProductCostErrorCode":
					response.Costs = struct {
						Accepted int   `json:"accepted"`
						Rejected []any `json:"rejected"`
					}{Rejected: []any{rejection}}
				default:
					t.Fatalf("unhandled vocabulary type %s", kind)
				}
				body, err := json.Marshal(response)
				if err != nil {
					t.Fatal(err)
				}
				if err := validateEventsResponse(body); err != nil {
					t.Fatalf("vocabulary rejection refused: %v", err)
				}
			})
		}
	}
}
