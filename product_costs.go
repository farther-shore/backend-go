package backend

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
)

// costOptions describes a unit economics statement, never billable usage.
// Pointers distinguish omitted fields from explicitly empty or zero values.
type costOptions struct {
	Provider   *string
	Model      *string
	Quantities *map[string]float64
	Amount     *string
	Currency   *string
	At         *int64
	DedupeKey  *string
}

// productCost is a cost statement. Customer and RequestID are batch-only fields.
type productCost struct {
	ID         string              `json:"id"`
	Category   string              `json:"category"`
	Provider   *string             `json:"provider,omitempty"`
	Model      *string             `json:"model,omitempty"`
	Quantities *map[string]float64 `json:"quantities,omitempty"`
	Amount     *string             `json:"amount,omitempty"`
	Currency   *string             `json:"currency,omitempty"`
	At         *int64              `json:"at,omitempty"`
	Customer   string              `json:"customer,omitempty"`
	RequestID  *string             `json:"requestId,omitempty"`
}

// productCostError carries a stable code and a teaching message.
type productCostError struct {
	Code    productCostErrorCode
	Message string
}

// Error implements error.
func (e *productCostError) Error() string {
	return "farthershore: " + string(e.Code) + ": " + e.Message
}

// Is reports whether target has the same analytics error code.
func (e *productCostError) Is(target error) bool {
	other, ok := target.(*productCostError)
	return ok && other != nil && other.Code == e.Code
}
func costError(code productCostErrorCode, message string) error {
	return &productCostError{code, message}
}

var costAmountPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]{1,6})?$`)
var costQuantityPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
var costCurrencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

func validCostCategory(category string) error {
	if len(category) > productCostCategoryChars || !eventNamePattern.MatchString(category) {
		return costError(productCostErrorCodeInvalidCostCategory,
			"Cost category must use lowercase dotted segments, at most 64 UTF-16 characters; for example inference.tokens.")
	}
	return nil
}

// costAmountMicros converts an exact decimal amount to safe integer micros.
func costAmountMicros(amount string) (int64, error) {
	if !costAmountPattern.MatchString(amount) {
		return 0, costError(productCostErrorCodeInvalidCostAmount, "Cost amount must be a nonnegative decimal string with at most six fractional digits.")
	}
	whole, fraction, _ := strings.Cut(amount, ".")
	n, _ := new(big.Int).SetString(whole+fraction+strings.Repeat("0", 6-len(fraction)), 10)
	if n.Cmp(big.NewInt(maxSafeInteger)) > 0 {
		return 0, costError(productCostErrorCodeInvalidCostAmount, "Cost amount in micros must fit in a safe integer; split larger costs.")
	}
	return n.Int64(), nil
}

// costPricingBasis names the amount and the sorted quantity slots.
func costPricingBasis(cost productCost) string {
	var parts []string
	if cost.Amount != nil {
		parts = append(parts, productCostReportedBasis)
	}
	if cost.Quantities != nil {
		parts = append(parts, productCostQuantitiesBasis+strings.Join(slices.Sorted(maps.Keys(*cost.Quantities)), ","))
	}
	return strings.Join(parts, ";")
}

// costQuantitySlots returns quantities in sorted-name order, padded with nil.
func costQuantitySlots(cost productCost) [productCostQuantityCount]*float64 {
	var out [productCostQuantityCount]*float64
	if cost.Quantities == nil {
		return out
	}
	names := slices.Sorted(maps.Keys(*cost.Quantities))
	for i := range min(len(names), len(out)) {
		value := (*cost.Quantities)[names[i]]
		out[i] = &value
	}
	return out
}

// deriveProductCostID returns a stable, domain-separated retry identifier.
func deriveProductCostID(category, dedupeKey string) (string, error) {
	if err := validCostCategory(category); err != nil {
		return "", err
	}
	return deriveProductAnalyticsID(productCostIDDomain, category, dedupeKey)
}

func validateCost(c productCost, batch bool) error {
	if !eventIDPattern.MatchString(c.ID) {
		return costError(productCostErrorCodeInvalidCostID, "Cost id must have ULID shape; use Cost or SignProductEvents to generate it.")
	}
	if err := validCostCategory(c.Category); err != nil {
		return err
	}
	for _, check := range []func(productCost) error{validateCostLabels, validateCostTime, validateCostQuantities, validateCostAmount} {
		if err := check(c); err != nil {
			return err
		}
	}
	if batch {
		return validateCostBatchFields(c)
	}
	return nil
}

func validateCostLabels(c productCost) error {
	for _, value := range []*string{c.Provider, c.Model} {
		if value != nil && (*value == "" || trimJSWhitespace(*value) != *value || utf16Length(*value) > productCostProviderChars) {
			return costError(productCostErrorCodeInvalidBatch, "Cost provider and model must be nonempty trimmed strings, at most 128 UTF-16 characters.")
		}
	}
	return nil
}

func validateCostTime(c productCost) error {
	if c.At != nil && (*c.At < 0 || *c.At > maxSafeInteger) {
		return costError(productCostErrorCodeInvalidCostTime, "Cost time must be a nonnegative safe integer in epoch milliseconds.")
	}
	return nil
}

func validateCostQuantities(c productCost) error {
	if c.Quantities == nil {
		return nil
	}
	q := *c.Quantities
	if len(q) < 1 || len(q) > productCostQuantityCount {
		return costError(productCostErrorCodeInvalidCostQuantity, "Supply one to four named cost quantities.")
	}
	for k, v := range q {
		if len(k) > productCostQuantityKeyChars || !costQuantityPattern.MatchString(k) || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return costError(productCostErrorCodeInvalidCostQuantity, "Cost quantities require lowercase snake_case keys and finite nonnegative values.")
		}
	}
	return nil
}

func validateCostAmount(c productCost) error {
	if c.Amount != nil {
		if _, err := costAmountMicros(*c.Amount); err != nil {
			return err
		}
	}
	if (c.Amount == nil) != (c.Currency == nil) || (c.Currency != nil && !costCurrencyPattern.MatchString(*c.Currency)) {
		return costError(productCostErrorCodeInvalidCostCurrency, "Supply a three-letter uppercase currency exactly when supplying an amount.")
	}
	if c.Amount == nil && c.Quantities == nil {
		return costError(productCostErrorCodeInvalidCostQuantity, "Supply quantities, an amount with currency, or both.")
	}
	return nil
}

func validateCostBatchFields(c productCost) error {
	if c.Customer == "" || trimJSWhitespace(c.Customer) != c.Customer {
		return costError(productCostErrorCodeMissingCustomer, "Batch costs require a nonempty trimmed customer subscriber ID.")
	}
	if c.RequestID != nil && utf16Length(*c.RequestID) > productCostRequestIDChars {
		return costError(productCostErrorCodeInvalidBatch, "Cost requestId must be a string of at most 128 UTF-16 characters.")
	}
	return nil
}

func snapshot[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
func (f *eventFactory) createCost(category string, opts costOptions) (productCost, error) {
	c := productCost{
		ID: "00000000000000000000000000", Category: category,
		Provider: snapshot(opts.Provider), Model: snapshot(opts.Model),
		Amount: snapshot(opts.Amount), Currency: snapshot(opts.Currency), At: snapshot(opts.At),
	}
	if opts.Quantities != nil {
		q := maps.Clone(*opts.Quantities)
		c.Quantities = &q
	}
	if err := validateCost(c, false); err != nil {
		return c, err
	}
	if opts.DedupeKey != nil {
		id, err := deriveProductCostID(category, *opts.DedupeKey)
		c.ID = id
		return c, err
	}
	e, err := f.create(category, nil, trackOptions{})
	if err != nil {
		var typed *productEventError
		if errors.As(err, &typed) {
			return c, costError(productCostErrorCode(typed.Code), typed.Message)
		}
		return c, err
	}
	c.ID = e.ID
	return c, nil
}

// cost records a cost statement on the verified request, before response headers start.
// Costs never count as usage. They ride only with in-band usage on the same
// response; otherwise they are dropped at finish with one warning per request.
func (c *Context) cost(category string, opts costOptions) error {
	if c == nil || c.reporter == nil {
		return costError(productCostErrorCodeInvalidBatch, "Cost requires a verified request context.")
	}
	r := c.reporter
	r.mu.Lock()
	defer r.mu.Unlock()
	cost, err := r.costFactory.createCost(category, opts)
	if err != nil {
		return err
	}
	next := append(slices.Clone(r.costs), cost)
	if err := validateCostArray(next, productCostInBandCount, false); err != nil {
		return err
	}
	b, err := eventJSON(next)
	if err != nil {
		return err
	}
	if len(b) > productCostInBandBytes {
		return costError(productCostErrorCodeCostsTooLarge, "Response costs exceed 4096 serialized UTF-8 bytes; send a separate signed batch instead.")
	}
	if r.response == nil || !r.response.Open() || r.phase == phasePostStreamPending || r.phase == phaseFinalized {
		return costError(productCostErrorCodeInvalidBatch, "Use SignProductEvents and SendProductEvents for responses without in-band usage.")
	}
	if r.phase == phaseOpen {
		r.costs = next
		return nil
	}
	previous := r.costs
	r.costs = next
	ok, err := r.stamp(nil, nil)
	if !ok || err != nil {
		r.costs = previous
		return costError(productCostErrorCodeInvalidBatch,
			"Cost requires an open response on a verified context; call before sending headers, "+
				"or use SignProductEvents and SendProductEvents for background costs.")
	}
	return nil
}

func validateCostArray(costs []productCost, count int, batch bool) error {
	if len(costs) > count {
		return costError(productCostErrorCodeTooManyCosts, "Split costs into smaller signed batches.")
	}
	for _, c := range costs {
		if err := validateCost(c, batch); err != nil {
			return err
		}
	}
	return nil
}

// checkCostJSON decodes one cost strictly and validates it.
func checkCostJSON(raw json.RawMessage, batch bool) error {
	var fields map[string]json.RawMessage
	bad := costError(productCostErrorCodeInvalidBatch, "Use only documented cost fields and types.")
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return bad
	}
	for k, v := range fields {
		switch k {
		case productCostFieldID, productCostFieldCategory, productCostFieldProvider, productCostFieldModel,
			productCostFieldQuantities, productCostFieldAmount, productCostFieldCurrency, productCostFieldAt:
		case productCostFieldCustomer, productCostFieldRequestID:
			if !batch {
				return bad
			}
		default:
			return bad
		}
		if string(v) == "null" {
			return bad
		}
	}
	if quantities, ok := fields[productCostFieldQuantities]; ok {
		var values map[string]json.RawMessage
		if json.Unmarshal(quantities, &values) != nil || values == nil {
			return costError(productCostErrorCodeInvalidCostQuantity, "Supply one to four named cost quantities.")
		}
		for _, value := range values {
			var number float64
			if string(value) == "null" || json.Unmarshal(value, &number) != nil {
				return costError(productCostErrorCodeInvalidCostQuantity, "Cost quantities require finite nonnegative numbers.")
			}
		}
	}
	var c productCost
	var decoded struct {
		*productCost
		At json.RawMessage `json:"at"`
	}
	decoded.productCost = &c
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return bad
	}
	if at, ok := fields[productCostFieldAt]; ok {
		invalidTime := costError(productCostErrorCodeInvalidCostTime, "Cost time must be a nonnegative safe integer in epoch milliseconds.")
		value, err := decodeAnalyticsInteger(at, bad, invalidTime)
		if err != nil {
			return err
		}
		c.At = &value
	}
	return validateCost(c, batch)
}
