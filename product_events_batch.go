package backend

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// productEventInput is an out-of-band event with an explicit customer.
type productEventInput struct {
	Name       string
	Customer   string
	Properties eventProps
	trackOptions
}

// signProductEventsOptions supplies the signing secret and optionally a fixed issuedAt for deterministic signing.
type signProductEventsOptions struct {
	SecretKey string
	Costs     []productCostInput
	Now       *int64
}

// signedProductEventsBatch contains exact bytes to reuse on retries. It contains no secret.
type signedProductEventsBatch struct {
	Body    string
	Headers map[string]string
	Path    string
	Method  string
}

// productEventsBatchResponse describes the gateway's 202 acceptance response.
type productEventsBatchResponse struct {
	Costs       *productCostsBatchResponse `json:"costs,omitempty"`
	Accepted    int64                      `json:"accepted"`
	Rejected    []productEventRejection    `json:"rejected"`
	Quarantined int64                      `json:"quarantined"`
}

// productEventRejection identifies one refused event.
type productEventRejection struct {
	Index   int64                 `json:"index"`
	Code    productEventErrorCode `json:"code"`
	Message string                `json:"message"`
}

type productEventsBatch struct {
	EventsVersion int            `json:"eventsVersion"`
	Events        []productEvent `json:"events"`
	IssuedAt      int64          `json:"issuedAt"`
	CostsVersion  int            `json:"costsVersion,omitempty"`
	Costs         *[]productCost `json:"costs,omitempty"`
}

func usageSigningKey(secret string) (string, ed25519.PrivateKey) {
	extract := hmac.New(sha256.New, make([]byte, sha256.Size))
	extract.Write([]byte(secret))
	expand := hmac.New(sha256.New, extract.Sum(nil))
	expand.Write([]byte(wire.UsageSigningInfo))
	expand.Write([]byte{1})
	seed := expand.Sum(nil)
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:]), ed25519.NewKeyFromSeed(seed)
}

// signProductEvents constructs and signs a batch without network or environment access.
// Only Now defaults to the clock; IDs without retry keys use native monotonic ULIDs.
func signProductEvents(inputs []productEventInput, opts signProductEventsOptions) (signedProductEventsBatch, error) {
	if len(inputs) > productEventBatchCount {
		return signedProductEventsBatch{}, eventError(productEventErrorCodeTooManyEvents, "Split batches into at most 500 events.")
	}
	now := time.Now().UnixMilli()
	if opts.Now != nil {
		now = *opts.Now
	}
	if err := validEventTime(now); err != nil {
		return signedProductEventsBatch{}, err
	}
	batch := productEventsBatch{EventsVersion: productEventsVersion, Events: make([]productEvent, 0, len(inputs)), IssuedAt: now}
	var factory eventFactory
	for _, input := range inputs {
		e, err := factory.create(input.Name, input.Properties, input.trackOptions)
		if err != nil {
			return signedProductEventsBatch{}, err
		}
		e.Customer = input.Customer
		if err := validateEvent(e, true); err != nil {
			return signedProductEventsBatch{}, err
		}
		batch.Events = append(batch.Events, e)
	}
	if opts.Costs != nil {
		costs := make([]productCost, 0, len(opts.Costs))
		var costFactory eventFactory
		for _, input := range opts.Costs {
			c, err := costFactory.createCost(input.Category, input.costOptions)
			if err != nil {
				return signedProductEventsBatch{}, err
			}
			c.Customer, c.RequestID = input.Customer, snapshot(input.RequestID)
			costs = append(costs, c)
		}
		if err := validateCostArray(costs, productCostBatchCount, true); err != nil {
			return signedProductEventsBatch{}, err
		}
		batch.CostsVersion, batch.Costs = productCostsVersion, &costs
	}
	b, err := eventJSON(batch)
	if err != nil {
		return signedProductEventsBatch{}, err
	}
	return signProductEventsBody(string(b), opts.SecretKey)
}

// signProductEventsBody validates and signs exact batch JSON bytes, preserving event IDs on retries.
func signProductEventsBody(body, secret string) (signedProductEventsBatch, error) {
	if secret == "" {
		return signedProductEventsBatch{}, eventError(productEventErrorCodeInvalidBatch, "Supply a nonempty signing secret in code.")
	}
	if err := validateEventsBatch([]byte(body)); err != nil {
		return signedProductEventsBatch{}, err
	}
	keyID, key := usageSigningKey(secret)
	sig := ed25519.Sign(key, []byte(productEventsSigningDomain+body))
	headers := map[string]string{
		wire.HeaderEventsKeyID:       keyID,
		wire.HeaderEventsSignature:   base64.RawURLEncoding.EncodeToString(sig),
		wire.EventsContentTypeHeader: wire.ContentTypeJSON,
	}
	return signedProductEventsBatch{Body: body, Headers: headers, Path: wire.ProductEventsPath, Method: wire.ProductEventsMethod}, nil
}

// validateEventsBatch checks the body of a signed batch.
func validateEventsBatch(body []byte) error {
	envelope, err := eventsEnvelope(body)
	if err != nil {
		return err
	}
	for k := range envelope {
		switch k {
		case "eventsVersion", "events", "issuedAt", productCostFieldVersion, productCostFieldCosts:
		default:
			return eventError(productEventErrorCodeInvalidBatch, "Use only documented envelope fields.")
		}
	}
	if err := validateCostsInEnvelope(envelope, true); err != nil {
		return err
	}
	events, err := versionedEvents(envelope)
	if err != nil {
		return err
	}
	badTime := eventError(productEventErrorCodeInvalidEventTime, "Supply issuedAt in epoch milliseconds.")
	issued, err := decodeAnalyticsInteger(envelope["issuedAt"], badTime, badTime)
	if err != nil {
		return badTime
	}
	if err := validEventTime(issued); err != nil {
		return err
	}
	if err := validateEvents(events, productEventBatchCount, true); err != nil {
		return err
	}
	// Measure the parsed JSON value, using the contract serialization.
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return err
	}
	compact, err := eventJSON(value)
	if err != nil {
		return err
	}
	if len(compact) > productEventBatchBytes {
		return eventError(productEventErrorCodeEventsTooLarge, "Remove or shorten events, or split the batch to fit its byte budget.")
	}
	return nil
}

// eventsEnvelope reads the object that holds events.
func eventsEnvelope(body []byte) (map[string]json.RawMessage, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return nil, eventError(productEventErrorCodeInvalidBatch, "Use a versioned events object.")
	}
	return envelope, nil
}

// versionedEvents returns an envelope's events once its version is the one
// this SDK writes.
func versionedEvents(envelope map[string]json.RawMessage) ([]json.RawMessage, error) {
	badVersion := eventError(productEventErrorCodeInvalidBatch, "Use eventsVersion 1.")
	version, err := decodeAnalyticsInteger(envelope["eventsVersion"], badVersion, badVersion)
	if err != nil || version != productEventsVersion {
		return nil, badVersion
	}
	var events []json.RawMessage
	if err := json.Unmarshal(envelope["events"], &events); err != nil || events == nil {
		return nil, eventError(productEventErrorCodeInvalidBatch, "Supply an events array.")
	}
	return events, nil
}

// validateEvents checks up to count events, each under the per-event rules.
func validateEvents(events []json.RawMessage, count int, batch bool) error {
	if len(events) > count {
		return eventError(productEventErrorCodeTooManyEvents, "Split events into smaller batches.")
	}
	for _, raw := range events {
		if _, err := decodeEvent(raw, batch); err != nil {
			return err
		}
	}
	return nil
}

// sendProductEvents POSTs an unchanged signed batch to a gateway URL supplied in code.
// Pass nil for client to use http.DefaultClient; ctx controls delivery cancellation.
func sendProductEvents(ctx context.Context, batch signedProductEventsBatch, gatewayURL string, client *http.Client) (productEventsBatchResponse, error) {
	var result productEventsBatchResponse
	if batch.Path != wire.ProductEventsPath || batch.Method != wire.ProductEventsMethod {
		return result, eventError(productEventErrorCodeInvalidBatch, "Send the unchanged result of SignProductEvents.")
	}
	request, err := http.NewRequestWithContext(ctx, batch.Method, strings.TrimRight(gatewayURL, "/")+batch.Path, strings.NewReader(batch.Body))
	if err != nil {
		return result, err
	}
	for k, v := range batch.Headers {
		request.Header.Set(k, v)
	}
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		return result, eventError(productEventErrorCodeInvalidBatch,
			"Batch was not accepted; inspect the gateway response and retry the same signed bytes when appropriate.")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, productEventBatchBytes+1))
	if err != nil {
		return result, err
	}
	if len(raw) > productEventBatchBytes {
		return result, eventError(productEventErrorCodeInvalidBatch, "Acceptance response is too large.")
	}
	if err := validateEventsResponse(raw); err != nil {
		return result, err
	}
	err = json.Unmarshal(raw, &result)
	return result, err
}
func validateEventsResponse(raw []byte) error {
	var response struct {
		Costs    json.RawMessage `json:"costs"`
		Accepted *int64          `json:"accepted"`
		Rejected *[]struct {
			Index   *int64                `json:"index"`
			Code    productEventErrorCode `json:"code"`
			Message *string               `json:"message"`
		} `json:"rejected"`
		Quarantined *int64 `json:"quarantined"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	bad := eventError(productEventErrorCodeInvalidBatch,
		"Expected accepted, quarantined and rejected with documented rejection codes and nonnegative integer counts.")
	if err := decoder.Decode(&response); err != nil {
		return bad
	}
	if decoder.Decode(new(any)) != io.EOF {
		return bad
	}
	if response.Accepted == nil || response.Quarantined == nil || response.Rejected == nil ||
		*response.Accepted < 0 || *response.Quarantined < 0 ||
		*response.Accepted > maxSafeInteger || *response.Quarantined > maxSafeInteger {
		return bad
	}
	if response.Costs != nil {
		if err := validateCostsResponse(response.Costs); err != nil {
			return bad
		}
	}
	for _, r := range *response.Rejected {
		if r.Index == nil || *r.Index < 0 || *r.Index > maxSafeInteger || r.Message == nil {
			return bad
		}
		if _, ok := productEventErrorCodes[r.Code]; !ok {
			return bad
		}
	}
	return nil
}
