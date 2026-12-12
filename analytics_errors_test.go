package backend

import (
	"errors"
	"fmt"
	"testing"
)

func TestAnalyticsErrorsMatchByCode(t *testing.T) {
	event := fmt.Errorf("wrapped: %w", &productEventError{Code: productEventErrorCodeInvalidEventName, Message: "detail"})
	var eventError *productEventError
	if !errors.As(event, &eventError) || !errors.Is(event, &productEventError{Code: productEventErrorCodeInvalidEventName}) || errors.Is(event, &productEventError{Code: productEventErrorCodeInvalidBatch}) {
		t.Fatal("event error must support As and match only the same code")
	}
	cost := fmt.Errorf("wrapped: %w", &productCostError{Code: productCostErrorCodeInvalidCostAmount, Message: "detail"})
	var costError *productCostError
	if !errors.As(cost, &costError) || !errors.Is(cost, &productCostError{Code: productCostErrorCodeInvalidCostAmount}) || errors.Is(cost, &productCostError{Code: productCostErrorCodeInvalidBatch}) {
		t.Fatal("cost error must support As and match only the same code")
	}
}
