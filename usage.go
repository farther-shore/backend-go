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
	// Properties describe the measurement for analytics only, such as
	// {"region": "eu", "cached": true}. They need no declaration and never
	// change what a call costs. A value is a bool or up to 64 bytes of text
	// on one line, a name is lowercase letters, digits and "_", and a
	// measurement carries up to 3. One that does not fit is left out with a
	// logged warning, and the usage is still reported. They need a Meter and
	// Values: without a measurement they are left out in the same way.
	Properties map[string]any
	// UnitsConsumed is what the request consumed of the business's usage
	// unit, keyed by unit, as exact decimal strings such as {"credits": "7.5"}.
	UnitsConsumed map[string]string
}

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

	cause error
}

// Error implements the error interface.
func (e *ReportError) Error() string { return "farthershore: usage not recorded: " + e.Reason }

// Unwrap returns the error that caused the report to fail, such as a network
// error or ctx's deadline, or nil when the platform refused it.
func (e *ReportError) Unwrap() error { return e.cause }

const (
	measurementsVersion = 1
	maxUnitsEntries     = 16
	unitsScale          = 9
	maxSafeInteger      = 1<<53 - 1
	maxProperties       = 3
	maxEventProperties  = 8
	maxPropertyBytes    = 64
)

var (
	keyPattern       = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	dimValuePattern  = regexp.MustCompile(`^[\w.:-]{1,128}$`)
	propertyPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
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
	// Analytics only, and never a reason to refuse a report.
	Properties map[string]any `json:"properties,omitempty"`
}

// withProperties adds the properties analytics can store, taken in name order,
// and warns about the others.
func (m measurement) withProperties(given map[string]any, onWarn func(string)) measurement {
	kept, dropped := keepStorable(given, maxProperties, storedText)
	for name, value := range kept {
		if m.Properties == nil {
			m.Properties = map[string]any{}
		}
		m.Properties[name] = value
	}
	if len(dropped) > 0 {
		safeWarn(onWarn, fmt.Sprintf("a usage report left out what analytics cannot store: properties %s. "+
			"A measurement carries up to %d; a name is lowercase letters, digits and \"_\", "+
			"a value is a boolean or up to %d bytes of text on one line. The usage was reported.",
			quotedNames(dropped), maxProperties, maxPropertyBytes))
	}
	return m
}

// warnUnsentProperties warns when usage with no measurement carries
// properties: they have nowhere to go.
func (u Usage) warnUnsentProperties(onWarn func(string)) {
	if len(u.Properties) > 0 {
		safeWarn(onWarn, warningPropertiesUnsent)
	}
}

func (u Usage) unitsOnly() bool {
	return u.UnitsConsumed != nil && u.Meter == "" && u.Values == nil && u.Dims == nil
}

func validateMeasurement(u Usage) (measurement, error) {
	if !keyPattern.MatchString(u.Meter) {
		return measurement{}, usageError(ErrorCodeInvalidMeterKey,
			"meter key %q must be 1-64 lowercase alphanumeric characters or underscores", u.Meter)
	}
	if len(u.Values) == 0 {
		return measurement{}, usageError(ErrorCodeInvalidMeterKey, "a report requires at least one measure in Values")
	}
	for measure, value := range u.Values {
		if !keyPattern.MatchString(measure) {
			return measurement{}, usageError(ErrorCodeInvalidMeterKey,
				"measure key %q must be 1-64 lowercase alphanumeric characters or underscores", measure)
		}
		if value < 0 || value > maxSafeInteger {
			return measurement{}, usageError(ErrorCodeInvalidMeterValue,
				"Values[%q] must be a non-negative integer no larger than 2^53-1", measure)
		}
	}
	for dimension, value := range u.Dims {
		if !keyPattern.MatchString(dimension) {
			return measurement{}, usageError(ErrorCodeInvalidMeterKey,
				"dimension key %q must be 1-64 lowercase alphanumeric characters or underscores", dimension)
		}
		if !dimValuePattern.MatchString(value) {
			return measurement{}, usageError(ErrorCodeInvalidMeterKey,
				"Dims[%q] must be a 1-128 character selector value", dimension)
		}
	}
	// A measurement can be sent after the handler has returned, and some
	// frameworks lend strings that are only good until then: it keeps copies.
	m := measurement{Meter: strings.Clone(u.Meter), Values: make(map[string]int64, len(u.Values))}
	for measure, value := range u.Values {
		m.Values[strings.Clone(measure)] = value
	}
	if len(u.Dims) > 0 {
		m.Dims = make(map[string]string, len(u.Dims))
		for dimension, value := range u.Dims {
			m.Dims[strings.Clone(dimension)] = strings.Clone(value)
		}
	}
	return m, nil
}

func validateUnits(units map[string]string) error {
	if len(units) == 0 {
		return usageError(ErrorCodeInvalidUnitsConsumed, "UnitsConsumed must name at least one usage unit")
	}
	if len(units) > maxUnitsEntries {
		return usageError(ErrorCodeInvalidUnitsConsumed, "UnitsConsumed may name at most %d usage units", maxUnitsEntries)
	}
	for key, value := range units {
		if !unitKeyPattern.MatchString(key) || reservedUnitKeys[key] {
			return usageError(ErrorCodeInvalidUnitsConsumed,
				"UnitsConsumed key %q must be a usage unit key (1-128 letters, digits, underscores or hyphens)", key)
		}
		if !unitValuePattern.MatchString(value) {
			return usageError(ErrorCodeInvalidUnitsConsumed,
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
		return nil, usageError(ErrorCodeInvalidUnitsConsumed, "one request may report at most %d usage units", maxUnitsEntries)
	}
	out := make(map[string]string, len(totals))
	for key, total := range totals {
		whole, fraction := new(big.Int).QuoRem(total, scale, new(big.Int))
		text := whole.String()
		if digits := strings.TrimRight(fmt.Sprintf("%09d", fraction), "0"); digits != "" {
			text += "." + digits
		}
		if !unitValuePattern.MatchString(text) {
			return nil, usageError(ErrorCodeInvalidUnitsConsumed, "UnitsConsumed[%q] total exceeds 9 whole digits", key)
		}
		// A copy of the key, as a measurement keeps of its names.
		out[strings.Clone(key)] = text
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
	CostsVersion        int               `json:"costsVersion,omitempty"`
	Costs               []productCost     `json:"costs,omitempty"`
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
	costs        []productCost
	costFactory  eventFactory
	onWarn       func(string)
	eventFactory eventFactory
	secretKey    string
	method       string
	path         string
	response     ResponseHeaders
	// deliver sends usage after the response has started.
	deliver func(ctx context.Context, measurements []measurement, units map[string]string) error
	// postEvents sends a tracked event on its own call.
	postEvents func(ctx context.Context, events []productEvent) error
	spawn      func(func() func())

	mu           sync.Mutex
	stamped      []measurement
	stampedUnits map[string]string
	phase        reporterPhase
	// beforeFlush is an internal scheduling hook for deterministic custody tests.
	beforeFlush  func()
	pending      []measurement
	pendingUnits map[string]string
	pendingDone  chan struct{}
	pendingErr   error
	// The response is
	// dropped at that point: frameworks reuse response objects for later
	// requests, so touching one after its request ended would write this
	// request's usage, and the secret key, onto someone else's response.
}

// closeResponse ends the response-header lane.
func (r *reporter) closeResponse() {
	r.mu.Lock()
	costsUnsent := false
	if !r.hasStampedUsage() {
		costsUnsent = len(r.costs) > 0
		r.costs = nil
	}
	r.transition("finish")
	r.response = nil
	r.mu.Unlock()
	if costsUnsent {
		safeWarn(r.onWarn, productCostsUnsentWarning)
	}
}

// discardStamped takes back the usage attached to a response that will not
// be the handler's answer, with the product costs that rode it.
func (r *reporter) discardStamped() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if remover, ok := r.response.(ResponseHeaderRemover); ok && r.hasStampedUsage() {
		remover.Unset(wire.HeaderMetering, wire.HeaderMeteringSignature, wire.HeaderMeteringToken)
	}
	r.stamped, r.stampedUnits = nil, nil
	r.costs = nil
	if r.phase == phaseStamped {
		r.phase = phaseOpen
	}
}

func (r *reporter) responseOpen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.response != nil && r.response.Open()
}

func (r *reporter) report(ctx context.Context, usage []Usage) (ReportResult, error) {
	if r == nil {
		return ReportResult{}, newError(ErrorCodeContextUnverified,
			"this context was not produced by request verification and cannot report usage")
	}
	if len(usage) == 0 {
		return ReportResult{}, usageError(ErrorCodeInvalidMeterKey, "Report needs at least one Usage")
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
			entry.warnUnsentProperties(r.onWarn)
			continue
		}
		m, err := validateMeasurement(entry)
		if err != nil {
			return ReportResult{}, err
		}
		if len(measurements) > 0 && !sameDims(measurements[0].Dims, m.Dims) {
			return ReportResult{}, usageError(ErrorCodeInvalidMeterValue,
				"one report carries one set of Dims: report each set on its own request")
		}
		measurements = append(measurements, m.withProperties(entry.Properties, r.onWarn))
	}
	if err := checkMeasurementCount(len(measurements)); err != nil {
		return ReportResult{}, err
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
	switch r.phase {
	case phaseFinalized:
		r.mu.Unlock()
		return ReportResult{}, &ReportError{Transport: TransportPostStream,
			Reason: "this request already delivered its usage after the response started; pass every Usage to one Report call, or use the stream meter"}
	case phaseStamped:
		r.mu.Unlock()
		return ReportResult{}, &ReportError{Transport: TransportPostStream,
			Reason: "this request already reported on the response headers; report all of a request's usage before the response starts"}
	}
	if r.phase == phasePostStreamPending {
		if err := checkMeasurementCount(len(r.pending) + len(measurements)); err != nil {
			r.mu.Unlock()
			return ReportResult{}, err
		}
		if len(r.pending) > 0 && slices.ContainsFunc(measurements, func(m measurement) bool { return !sameDims(r.pending[0].Dims, m.Dims) }) {
			r.mu.Unlock()
			return ReportResult{}, usageError(ErrorCodeInvalidMeterValue, "one report carries one set of Dims")
		}
		nextUnits, sumErr := sumUnits(r.pendingUnits, units)
		if sumErr != nil {
			r.mu.Unlock()
			return ReportResult{}, sumErr
		}
		r.pending = append(r.pending, measurements...)
		r.pendingUnits = nextUnits
		done := r.pendingDone
		r.mu.Unlock()
		return r.wait(ctx, done)

	}
	r.pending, r.pendingUnits = measurements, units
	r.pendingDone = make(chan struct{})
	r.transition("enqueue")

	// Register ownership before exposing the accepted batch to shutdown.
	run := func() func() { return r.flush(context.WithoutCancel(ctx)) }
	if r.spawn != nil {
		r.spawn(run)
	} else {
		go func() {
			if warn := run(); warn != nil {
				warn()
			}
		}()
	}
	done := r.pendingDone
	r.mu.Unlock()
	return r.wait(ctx, done)
}

// stoppedWaiting is the error of a caller whose ctx ended before the delivery
// it waited for. The delivery goes on without it.
func stoppedWaiting(ctx context.Context) *ReportError {
	return notDelivered("stopped waiting while the usage was still being delivered: %w", ctx.Err())
}

func (r *reporter) wait(ctx context.Context, done <-chan struct{}) (ReportResult, error) {
	select {
	case <-ctx.Done():
		return ReportResult{}, stoppedWaiting(ctx)
	case <-done:
		if r.pendingErr != nil {
			return ReportResult{}, r.pendingErr
		}
		return ReportResult{Transport: TransportPostStream}, nil
	}
}

// flush owns the batching window and outcome independently of every waiter.
func (r *reporter) flush(ctx context.Context) func() {
	ctx, cancel := context.WithTimeout(ctx, postStreamDeliveryTimeout)
	defer cancel()
	if r.beforeFlush != nil {
		r.beforeFlush()
	}
	r.mu.Lock()
	measurements, units := r.pending, r.pendingUnits
	r.pending, r.pendingUnits = nil, nil
	r.transition("flush")
	r.mu.Unlock()

	deliveryErr := r.deliver(ctx, measurements, units)
	if deliveryErr != nil {
		var reportErr *ReportError
		if errors.As(deliveryErr, &reportErr) {
			r.pendingErr = reportErr
		} else {
			r.pendingErr = &ReportError{Transport: TransportPostStream, Reason: deliveryErr.Error(), cause: deliveryErr}
		}
	}
	// Publish the outcome before logging: a logger that panics must not leave
	// joined reports and Shutdown waiting forever.
	close(r.pendingDone)
	if r.pendingErr != nil && r.onWarn != nil {
		code := warningDeliveryFailed
		var reportErr *ReportError
		if errors.As(r.pendingErr, &reportErr) && reportErr.Code != "" {
			code = reportErr.Code
		}
		return func() { safeWarn(r.onWarn, "post_stream usage delivery failed: "+code) }
	}
	return nil
}

func (r *reporter) hasStampedUsage() bool { return len(r.stamped) > 0 || r.stampedUnits != nil }

// stamp writes the request's whole usage so far onto the response headers.
// It reports false when the headers can no longer carry it.
func (r *reporter) stamp(measurements []measurement, units map[string]string) (bool, error) {
	if r.response == nil || r.phase == phasePostStreamPending || r.phase == phaseFinalized || !r.response.Open() {
		return false, nil
	}
	if len(r.stamped) > 0 && slices.ContainsFunc(measurements, func(m measurement) bool {
		return !sameDims(r.stamped[0].Dims, m.Dims)
	}) {
		return false, nil
	}
	if err := checkMeasurementCount(len(r.stamped) + len(measurements)); err != nil {
		return false, err
	}
	all := append(slices.Clone(r.stamped), measurements...)
	allUnits, err := sumUnits(r.stampedUnits, units)
	if err != nil {
		return false, err
	}
	payload := headerPayload{Method: strings.ToUpper(r.method), Path: r.path, UnitsConsumed: allUnits}
	if len(r.costs) > 0 {
		payload.CostsVersion = productCostsVersion
		payload.Costs = r.costs
	}
	if len(all) > 0 {
		payload.RawDimsUnits = meterTotals(all)
		payload.MeasurementsVersion = measurementsVersion
		payload.Measurements = all
	}
	if r.secretKey == "" {
		return false, nil
	}
	body, err := asciiHeaderJSON(payload)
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
	r.transition("stamp")
	return true, nil
}

// reporterPhase tracks usage custody independently of the response lifetime.
type reporterPhase uint8

const (
	phaseOpen reporterPhase = iota
	phaseStamped
	phasePostStreamPending
	phaseFinalized
)

func (p reporterPhase) String() string {
	return [...]string{"open", "stamped", "post_stream_pending", "finalized"}[p]
}

var reporterTransitions = map[reporterPhase]map[string]reporterPhase{
	phaseOpen:              {"stamp": phaseStamped, "enqueue": phasePostStreamPending, "finish": phaseOpen},
	phaseStamped:           {"stamp": phaseStamped, "finish": phaseStamped},
	phasePostStreamPending: {"flush": phaseFinalized, "finish": phasePostStreamPending},
	phaseFinalized:         {"finish": phaseFinalized},
}

func (r *reporter) transition(event string) {
	if next, ok := reporterTransitions[r.phase][event]; ok {
		r.phase = next
	}
}

func checkMeasurementCount(count int) error {
	if count > maxUsageMeasurements {
		return usageError(ErrorCodeInvalidMeterValue,
			"a request reports at most %d measurements, received %d: combine values into fewer meters or use the stream meter",
			maxUsageMeasurements, count)
	}
	return nil
}
