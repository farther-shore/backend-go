package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// productCostInput supplies a cost and its customer for a signed analytics batch.
type productCostInput struct {
	Category  string
	Customer  string
	RequestID *string
	costOptions
}

// productCostsBatchResponse describes accepted and rejected costs independently of events.
type productCostsBatchResponse struct {
	Accepted int64                  `json:"accepted"`
	Rejected []productCostRejection `json:"rejected"`
}

// productCostRejection identifies a refused cost by its position in the costs array.
type productCostRejection struct {
	Index   int64                `json:"index"`
	Code    productCostErrorCode `json:"code"`
	Message string               `json:"message"`
}

func validateCostsInEnvelope(envelope map[string]json.RawMessage, batch bool) error {
	costs, hasCosts := envelope[productCostFieldCosts]
	version, hasVersion := envelope[productCostFieldVersion]
	if batch && !hasCosts && !hasVersion {
		return nil
	}
	bad := costError(productCostErrorCodeInvalidBatch, "Supply costsVersion 1 and a costs array together.")
	v, err := decodeAnalyticsInteger(version, bad, bad)
	if !hasCosts || !hasVersion || err != nil || v != productCostsVersion {
		return bad
	}
	var items []json.RawMessage
	if json.Unmarshal(costs, &items) != nil || items == nil {
		return bad
	}
	count := productCostInBandCount
	if batch {
		count = productCostBatchCount
	}
	if len(items) > count {
		return costError(productCostErrorCodeTooManyCosts, "Split costs into smaller signed batches.")
	}
	for _, raw := range items {
		if err := checkCostJSON(raw, batch); err != nil {
			return err
		}
	}
	if !batch {
		var value any
		if err := json.Unmarshal(costs, &value); err != nil {
			return bad
		}
		compact, err := eventJSON(value)
		if err != nil {
			return err
		}
		if len(compact) > productCostInBandBytes {
			return costError(productCostErrorCodeCostsTooLarge, "Response costs exceed 4096 serialized UTF-8 bytes; send a separate signed batch instead.")
		}
	}
	return nil
}

func validateCostsEnvelope(raw []byte) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || envelope == nil {
		return costError(productCostErrorCodeInvalidBatch, "Supply a versioned costs object.")
	}
	for key := range envelope {
		if key != productCostFieldCosts && key != productCostFieldVersion {
			return costError(productCostErrorCodeInvalidBatch, "Use only costs and costsVersion.")
		}
	}
	return validateCostsInEnvelope(envelope, false)
}

func validateCostsResponse(raw []byte) error {
	var result struct {
		Accepted *int64 `json:"accepted"`
		Rejected *[]struct {
			Index   *int64               `json:"index"`
			Code    productCostErrorCode `json:"code"`
			Message *string              `json:"message"`
		} `json:"rejected"`
	}
	bad := eventError(productEventErrorCodeInvalidBatch, "Expected costs accepted count and rejected indexes with documented cost codes.")
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&result) != nil || !errors.Is(d.Decode(new(any)), io.EOF) ||
		result.Accepted == nil || *result.Accepted < 0 || *result.Accepted > maxSafeInteger || result.Rejected == nil {
		return bad
	}
	for _, r := range *result.Rejected {
		if r.Index == nil || *r.Index < 0 || *r.Index > maxSafeInteger || r.Message == nil {
			return bad
		}
		if _, ok := productCostErrorCodes[r.Code]; !ok {
			return bad
		}
	}
	return nil
}
