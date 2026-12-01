package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Usage is one report of what a request used. Report measurements, never
// money: Values are observed facts such as tokens or rows, and the platform
// owns what they cost.
//
// Set Meter and Values to report a measurement. Set UnitsConsumed, alone or
// alongside a measurement, when the route's cost is reported by the backend.
type Usage struct {
	// Meter is the meter's key as declared in the business, such as
	// "model_usage".
	Meter string
	// Values are the measures observed, such as {"input_tokens": 1200}. Each
	// must be a non-negative integer.
	Values map[string]int64
	// Dims select the catalog entry the values were produced under, such as
	// {"model": "fast"}. Every measurement on one request shares one set.
	Dims map[string]string
	// UnitsConsumed is what the request consumed of the business's usage
	// unit, keyed by unit, as exact decimal strings such as {"credits": "7.5"}.
	UnitsConsumed map[string]string
}

// Transport says how a report reached the platform.
type Transport string

const (
	// TransportResponseHeaders means the usage rode the response as signed
	// headers, with no extra network call.
	TransportResponseHeaders Transport = "in_band"
	// TransportPostStream means the usage was delivered with a separate call
	// after the response had started.
	TransportPostStream Transport = "post_stream"
)

// ReportResult describes a report that was recorded.
type ReportResult struct {
	Transport Transport
}

// ReportError is returned when usage was well formed but could not be
// recorded. Usage that is malformed returns a [*UsageError] instead.
type ReportError struct {
	Transport Transport
	Reason    string
	// Code, Message and Status carry the platform's own diagnosis when it
	// refused the delivery.
	Code    string
	Message string
	Status  int
}

// Error implements the error interface.
func (e *ReportError) Error() string { return "farthershore: usage not recorded: " + e.Reason }

const (
	measurementsVersion = 1
	maxUnitsEntries     = 16
	unitsScale          = 9
	maxSafeInteger      = 1<<53 - 1
)

var (
	keyPattern       = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	dimValuePattern  = regexp.MustCompile(`^[\w.:-]{1,128}$`)
	unitKeyPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	unitValuePattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})(?:\.([0-9]{1,9}))?$`)
	// reservedUnitKeys are names every JSON object carries in JavaScript; the
	// platform refuses them as unit keys.
	reservedUnitKeys = map[string]bool{
		"constructor": true, "__defineGetter__": true, "__defineSetter__": true,
		"hasOwnProperty": true, "__lookupGetter__": true, "__lookupSetter__": true,
		"isPrototypeOf": true, "propertyIsEnumerable": true, "toString": true,
		"valueOf": true, "__proto__": true, "toLocaleString": true, "prototype": true,
	}
)

type measurement struct {
	Meter  string            `json:"meter"`
	Values map[string]int64  `json:"values"`
	Dims   map[string]string `json:"dims,omitempty"`
}

func (u Usage) unitsOnly() bool {
	return u.UnitsConsumed != nil && u.Meter == "" && u.Values == nil && u.Dims == nil
}

func validateMeasurement(u Usage) (measurement, error) {
	if !keyPattern.MatchString(u.Meter) {
		return measurement{}, usageError(CodeInvalidMeterKey,
			"meter key %q must be 1-64 lowercase alphanumeric characters or underscores", u.Meter)
	}
	if len(u.Values) == 0 {
		return measurement{}, usageError(CodeInvalidMeterKey, "a report requires at least one measure in Values")
	}
	for measure, value := range u.Values {
		if !keyPattern.MatchString(measure) {
			return measurement{}, usageError(CodeInvalidMeterKey,
				"measure key %q must be 1-64 lowercase alphanumeric characters or underscores", measure)
		}
		if value < 0 || value > maxSafeInteger {
			return measurement{}, usageError(CodeInvalidMeterValue,
				"Values[%q] must be a non-negative integer no larger than 2^53-1", measure)
		}
	}
	for dimension, value := range u.Dims {
		if !keyPattern.MatchString(dimension) {
			return measurement{}, usageError(CodeInvalidMeterKey,
				"dimension key %q must be 1-64 lowercase alphanumeric characters or underscores", dimension)
		}
		if !dimValuePattern.MatchString(value) {
			return measurement{}, usageError(CodeInvalidMeterKey,
				"Dims[%q] must be a 1-128 character selector value", dimension)
		}
	}
	m := measurement{Meter: u.Meter, Values: maps.Clone(u.Values)}
	if len(u.Dims) > 0 {
		m.Dims = maps.Clone(u.Dims)
	}
	return m, nil
}

func validateUnits(units map[string]string) error {
	if len(units) == 0 {
		return usageError(CodeInvalidUnitsConsumed, "UnitsConsumed must name at least one usage unit")
	}
	if len(units) > maxUnitsEntries {
		return usageError(CodeInvalidUnitsConsumed, "UnitsConsumed may name at most %d usage units", maxUnitsEntries)
	}
	for key, value := range units {
		if !unitKeyPattern.MatchString(key) || reservedUnitKeys[key] {
			return usageError(CodeInvalidUnitsConsumed,
				"UnitsConsumed key %q must be a usage unit key (1-128 letters, digits, underscores or hyphens)", key)
		}
		if !unitValuePattern.MatchString(value) {
			return usageError(CodeInvalidUnitsConsumed,
				"UnitsConsumed[%q] must be a non-negative decimal string with at most 9 whole and 9 fractional digits, such as \"12.5\"", key)
		}
	}
	return nil
}

// sumUnits adds validated unit maps exactly, in fixed-point arithmetic.
func sumUnits(all ...map[string]string) (map[string]string, error) {
	totals := map[string]*big.Int{}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(unitsScale), nil)
	for _, units := range all {
		for key, value := range units {
			whole, fraction, _ := strings.Cut(value, ".")
			fraction += strings.Repeat("0", unitsScale-len(fraction))
			amount, _ := new(big.Int).SetString(whole+fraction, 10)
			if totals[key] == nil {
				totals[key] = new(big.Int)
			}
			totals[key].Add(totals[key], amount)
		}
	}
	if len(totals) == 0 {
		return nil, nil
	}
	if len(totals) > maxUnitsEntries {
		return nil, usageError(CodeInvalidUnitsConsumed, "one request may report at most %d usage units", maxUnitsEntries)
	}
	out := make(map[string]string, len(totals))
	for key, total := range totals {
		whole, fraction := new(big.Int).QuoRem(total, scale, new(big.Int))
		text := whole.String()
		if digits := strings.TrimRight(fmt.Sprintf("%09d", fraction), "0"); digits != "" {
			text += "." + digits
		}
		if !unitValuePattern.MatchString(text) {
			return nil, usageError(CodeInvalidUnitsConsumed, "UnitsConsumed[%q] total exceeds 9 whole digits", key)
		}
		out[key] = text
	}
	return out, nil
}

func sameDims(a, b map[string]string) bool { return maps.Equal(a, b) }

func meterTotals(measurements []measurement) map[string]int64 {
	totals := make(map[string]int64, len(measurements))
	for _, m := range measurements {
		for _, value := range m.Values {
			totals[m.Meter] += value
		}
	}
	return totals
}

// headerPayload is the x-fs-metering value. Field order is part of the
// documented format.
type headerPayload struct {
	Method              string            `json:"method"`
	Path                string            `json:"path"`
	RawDimsUnits        map[string]int64  `json:"rawDimsUnits,omitempty"`
	MeasurementsVersion int               `json:"measurementsVersion,omitempty"`
	Measurements        []measurement     `json:"measurements,omitempty"`
	UnitsConsumed       map[string]string `json:"unitsConsumed,omitempty"`
}

func marshalJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// reporter carries one request's usage to the platform. A request uses
// exactly one transport: response headers while they are still open,
// otherwise a single post-stream delivery.
type reporter struct {
	secretKey string
	method    string
	path      string
	response  ResponseHeaders
	// deliver sends usage after the response has started.
	deliver func(ctx context.Context, measurements []measurement, units map[string]string) error

	mu           sync.Mutex
	stamped      []measurement
	stampedUnits map[string]string
	delivered    bool
	// closed means the response can no longer carry usage. The response is
	// dropped at that point: frameworks reuse response objects for later
	// requests, so touching one after its request ended would write this
	// request's usage, and the secret key, onto someone else's response.
	closed bool
}

// closeResponse ends the response-header lane.
func (r *reporter) closeResponse() {
	r.mu.Lock()
	r.closed = true
	r.response = nil
	r.mu.Unlock()
}

func (r *reporter) responseOpen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && r.response != nil && r.response.Open()
}

func (r *reporter) report(ctx context.Context, usage []Usage) (ReportResult, error) {
	if r == nil {
		return ReportResult{}, errors.New("farthershore: this context was not produced by request verification and cannot report usage")
	}
	if len(usage) == 0 {
		return ReportResult{}, usageError(CodeInvalidMeterKey, "Report needs at least one Usage")
	}
	var measurements []measurement
	var unitMaps []map[string]string
	for _, entry := range usage {
		if entry.UnitsConsumed != nil {
			if err := validateUnits(entry.UnitsConsumed); err != nil {
				return ReportResult{}, err
			}
			unitMaps = append(unitMaps, entry.UnitsConsumed)
		}
		if entry.unitsOnly() {
			continue
		}
		m, err := validateMeasurement(entry)
		if err != nil {
			return ReportResult{}, err
		}
		if len(measurements) > 0 && !sameDims(measurements[0].Dims, m.Dims) {
			return ReportResult{}, usageError(CodeInvalidMeterValue,
				"one report carries one set of Dims: report each set on its own request")
		}
		measurements = append(measurements, m)
	}
	units, err := sumUnits(unitMaps...)
	if err != nil {
		return ReportResult{}, err
	}

	r.mu.Lock()
	stamped, err := r.stamp(measurements, units)
	if err != nil {
		r.mu.Unlock()
		return ReportResult{}, err
	}
	if stamped {
		r.mu.Unlock()
		return ReportResult{Transport: TransportResponseHeaders}, nil
	}
	switch {
	case r.delivered:
		r.mu.Unlock()
		return ReportResult{}, &ReportError{Transport: TransportPostStream,
			Reason: "this request already delivered its usage after the response started; pass every Usage to one Report call, or use the stream meter"}
	case len(r.stamped) > 0 || r.stampedUnits != nil:
		r.mu.Unlock()
		return ReportResult{}, &ReportError{Transport: TransportPostStream,
			Reason: "this request already reported on the response headers; report all of a request's usage before the response starts"}
	}
	r.delivered = true
	r.mu.Unlock()

	if err := r.deliver(ctx, measurements, units); err != nil {
		var reportErr *ReportError
		if errors.As(err, &reportErr) {
			return ReportResult{}, reportErr
		}
		return ReportResult{}, &ReportError{Transport: TransportPostStream, Reason: err.Error()}
	}
	return ReportResult{Transport: TransportPostStream}, nil
}

// stamp writes the request's whole usage so far onto the response headers.
// It reports false when the headers can no longer carry it.
func (r *reporter) stamp(measurements []measurement, units map[string]string) (bool, error) {
	if r.closed || r.response == nil || r.delivered || !r.response.Open() {
		return false, nil
	}
	if len(r.stamped) > 0 && slices.ContainsFunc(measurements, func(m measurement) bool {
		return !sameDims(r.stamped[0].Dims, m.Dims)
	}) {
		return false, nil
	}
	all := append(slices.Clone(r.stamped), measurements...)
	allUnits, err := sumUnits(r.stampedUnits, units)
	if err != nil {
		return false, err
	}
	payload := headerPayload{Method: strings.ToUpper(r.method), Path: r.path, UnitsConsumed: allUnits}
	if len(all) > 0 {
		payload.RawDimsUnits = meterTotals(all)
		payload.MeasurementsVersion = measurementsVersion
		payload.Measurements = all
	}
	if r.secretKey == "" {
		return false, nil
	}
	body, err := marshalJSON(payload)
	if err != nil {
		return false, err
	}
	if !r.response.Set(map[string]string{
		wire.HeaderMetering:          string(body),
		wire.HeaderMeteringSignature: wire.HMAC(body, r.secretKey),
		wire.HeaderMeteringToken:     r.secretKey,
	}) {
		return false, nil
	}
	r.stamped, r.stampedUnits = all, allUnits
	return true, nil
}
