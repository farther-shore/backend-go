package backend

import (
	"encoding/json"
	"os"
	"testing"
)

func TestAnalyticsLimitsMatchVocabulary(t *testing.T) {
	got := map[string]map[string]int{
		"productEvents": {
			"inBandCount":         productEventInBandCount,
			"inBandBytes":         productEventInBandBytes,
			"batchCount":          productEventBatchCount,
			"batchBytes":          productEventBatchBytes,
			"nameChars":           productEventNameChars,
			"propertyKeyChars":    productEventPropertyKeyChars,
			"propertyStringChars": productEventPropertyStringChars,
			"propertiesBytes":     productEventPropertiesBytes,
		},
		"productCosts": {
			"inBandCount":      productCostInBandCount,
			"inBandBytes":      productCostInBandBytes,
			"batchCount":       productCostBatchCount,
			"batchBytes":       productCostBatchBytes,
			"categoryChars":    productCostCategoryChars,
			"providerChars":    productCostProviderChars,
			"modelChars":       productCostModelChars,
			"quantityKeyChars": productCostQuantityKeyChars,
			"quantityCount":    productCostQuantityCount,
			"requestIdChars":   productCostRequestIDChars,
		},
	}
	raw, err := os.ReadFile("internal/conformance/vocabulary.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		AnalyticsLimits map[string]map[string]int `json:"analyticsLimits"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	want := v.AnalyticsLimits
	if len(want) != len(got) {
		t.Fatalf("analytics limit groups: got %v, want %v", got, want)
	}
	for group, limits := range got {
		if len(want[group]) != len(limits) {
			t.Fatalf("%s limit count differs", group)
		}
		for name, value := range limits {
			if expected, ok := want[group][name]; !ok || value != expected {
				t.Errorf("%s.%s = %d, want %d (present %v)", group, name, value, expected, ok)
			}
		}
	}
}
