package backend

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// eventProps is a flat set of analytics properties: strings, finite numbers or booleans.
type eventProps map[string]any

// productEventError describes an analytics input or delivery error, with a teaching message.
type productEventError struct {
	Code    productEventErrorCode
	Message string
}

// Error implements error.
func (e *productEventError) Error() string {
	return "farthershore: " + string(e.Code) + ": " + e.Message
}

// Is reports whether target has the same analytics error code.
func (e *productEventError) Is(target error) bool {
	other, ok := target.(*productEventError)
	return ok && other != nil && other.Code == e.Code
}
func eventError(code productEventErrorCode, message string) error {
	return &productEventError{code, message}
}

// trackOptions optionally supplies a retry key and an epoch-millisecond event time.
// Pointers distinguish omitted values from an empty key or time zero.
type trackOptions struct {
	DedupeKey *string
	At        *int64
}

// productEvent is an analytics fact. Customer is required only in signed batches.
type productEvent struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	At         *int64     `json:"at,omitempty"`
	Properties eventProps `json:"properties,omitempty"`
	Customer   string     `json:"customer,omitempty"`
}

var eventNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
var eventIDPattern = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

func utf16Length(s string) int { return len(utf16.Encode([]rune(s))) }
func validEventName(name string) error {
	if len(name) > productEventNameChars || !eventNamePattern.MatchString(name) {
		return eventError(productEventErrorCodeInvalidEventName, "Use lowercase dot-separated names, at most 64 characters, such as report.exported.")
	}
	return nil
}
func validEventTime(at int64) error {
	if at < 0 || at > maxSafeInteger {
		return eventError(productEventErrorCodeInvalidEventTime, "Use a nonnegative safe integer in epoch milliseconds.")
	}
	return nil
}
func validProps(props eventProps) error {
	for key, value := range props {
		if key == "" || trimJSWhitespace(key) != key || utf16Length(key) > productEventPropertyKeyChars {
			return eventError(productEventErrorCodeInvalidEventProperty, "Use trimmed nonempty property keys of at most 128 UTF-16 code units.")
		}
		switch v := value.(type) {
		case string:
			if utf16Length(v) > productEventPropertyStringChars {
				return eventError(productEventErrorCodeInvalidEventProperty, "Shorten property strings to at most 256 UTF-16 code units.")
			}
		case bool:
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return eventError(productEventErrorCodeInvalidEventProperty, "Use finite numbers only.")
			}
		case float32:
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return eventError(productEventErrorCodeInvalidEventProperty, "Use finite numbers only.")
			}
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		default:
			return eventError(productEventErrorCodeInvalidEventProperty, "Flatten properties to strings, finite numbers and booleans.")
		}
	}
	b, err := eventJSON(props)
	if err != nil || len(b) > productEventPropertiesBytes {
		return eventError(productEventErrorCodeInvalidEventProperty, "Remove or shorten properties to fit 2048 serialized UTF-8 bytes.")
	}
	return nil
}

// eventJSON follows ECMAScript number and string serialization. Numeric tokens
// are interpreted as binary64, including integer inputs, as in JSON.parse.
// encoding/json uses ES6 formatting for float64; normalize negative zero too.
func eventJSON(v any) ([]byte, error) {
	if props, ok := v.(eventProps); ok {
		normalized := eventProps{}
		for key, value := range props {
			normalized[key] = eventPropertyNumber(value)
		}
		v = normalized
	}
	b, err := marshalJSON(v)
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	for i := 0; i < len(b); {
		switch c := b[i]; {
		case c == '"':
			i = writeEventJSONString(&out, b, i)
		case c == '-' || (c >= '0' && c <= '9'):
			next, err := writeEventJSONNumber(&out, b, i)
			if err != nil {
				return nil, err
			}
			i = next
		default:
			out.WriteByte(c)
			i++
		}
	}
	return []byte(out.String()), nil
}

// writeEventJSONString copies the string token starting at b[i] and returns
// the index after it. Escaped U+2028/U+2029 are written as the raw characters,
// as ECMAScript's JSON.stringify does. Whole escape tokens are consumed, so a
// doubled backslash followed by u2028 stays untouched.
func writeEventJSONString(out *strings.Builder, b []byte, i int) int {
	start := i
	i++
	for i < len(b) {
		switch b[i] {
		case '\\':
			if i+6 <= len(b) && (string(b[i:i+6]) == `\u2028` || string(b[i:i+6]) == `\u2029`) {
				out.Write(b[start:i])
				if b[i+5] == '8' {
					out.WriteRune('\u2028')
				} else {
					out.WriteRune('\u2029')
				}
				i += 6
				start = i
			} else if b[i+1] == 'u' {
				i += 6
			} else {
				i += 2
			}
		case '"':
			out.Write(b[start : i+1])
			return i + 1
		default:
			i++
		}
	}
	out.Write(b[start:i])
	return i
}

// writeEventJSONNumber reformats the number token starting at b[i] as binary64
// in ES6 form, with negative zero as 0, and returns the index after it.
func writeEventJSONNumber(out *strings.Builder, b []byte, i int) (int, error) {
	start := i
	for i < len(b) && strings.ContainsRune("0123456789.eE+-", rune(b[i])) {
		i++
	}
	n, err := strconv.ParseFloat(string(b[start:i]), 64)
	if err != nil {
		return i, err
	}
	if n == 0 {
		out.WriteByte('0')
		return i, nil
	}
	number, err := json.Marshal(n)
	if err != nil {
		return i, err
	}
	out.Write(number)
	return i, nil
}

// A Go float32 property denotes its actual value promoted to the contract's binary64.
func eventPropertyNumber(value any) any {
	if f, ok := value.(float32); ok {
		return float64(f)
	}
	return value
}

func encodeEventID(b []byte) string {
	n := new(big.Int).SetBytes(b)
	mask := big.NewInt(31)
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		digit := new(big.Int).And(n, mask).Int64()
		out[i] = productEventBase32[digit]
		n.Rsh(n, 5)
	}
	return string(out)
}

// deriveProductEventID derives the same stable retry identifier in every SDK.
func deriveProductEventID(name, dedupeKey string) (string, error) {
	if err := validEventName(name); err != nil {
		return "", err
	}
	return deriveProductAnalyticsID(productEventIDDomain, name, dedupeKey)
}

type eventFactory struct {
	last   int64
	random [10]byte
}

func (f *eventFactory) create(name string, props eventProps, opts trackOptions) (productEvent, error) {
	e := productEvent{Name: name}
	if err := validEventName(name); err != nil {
		return e, err
	}
	if props != nil {
		if err := validProps(props); err != nil {
			return e, err
		}
		e.Properties = eventProps{}
		for k, v := range props {
			e.Properties[k] = eventPropertyNumber(v)
		}
	}
	if opts.At != nil {
		if err := validEventTime(*opts.At); err != nil {
			return e, err
		}
		at := *opts.At
		e.At = &at
	}
	if opts.DedupeKey != nil {
		id, err := deriveProductEventID(name, *opts.DedupeKey)
		e.ID = id
		return e, err
	}
	now := time.Now().UnixMilli()
	if now < f.last {
		now = f.last
	}
	if now == f.last {
		carry := true
		for i := 9; i >= 0 && carry; i-- {
			f.random[i]++
			carry = f.random[i] == 0
		}
		if carry {
			return e, eventError(productEventErrorCodeInvalidEventID, "ULID randomness exhausted; retry after the clock advances.")
		}
	} else {
		if _, err := rand.Read(f.random[:]); err != nil {
			return e, fmt.Errorf("generate event ID: %w", err)
		}
	}
	f.last = now
	var b [16]byte
	for i := 5; i >= 0; i-- {
		b[i] = byte(now)
		now >>= 8
	}
	copy(b[6:], f.random[:])
	e.ID = encodeEventID(b[:])
	return e, nil
}

// track records analytics in the signed response headers. track never bills;
// use Report for metering. Call before the response starts, on the handler goroutine.
// Events wait for in-band usage; unsent events produce one logger warning on completion.
func (c *Context) track(name string, props eventProps, options ...trackOptions) error {
	if c == nil || c.reporter == nil {
		return eventError(productEventErrorCodeInvalidBatch, "Track requires a verified request context.")
	}
	if len(options) > 1 {
		return eventError(productEventErrorCodeInvalidBatch, "Pass at most one TrackOptions value.")
	}
	var opts trackOptions
	if len(options) == 1 {
		opts = options[0]
	}
	r := c.reporter
	r.mu.Lock()
	defer r.mu.Unlock()
	e, err := r.eventFactory.create(name, props, opts)
	if err != nil {
		return err
	}
	next := append(append([]productEvent{}, r.events...), e)
	if len(next) > productEventInBandCount {
		return eventError(productEventErrorCodeTooManyEvents, "At most 20 events fit in a response; send a separate signed batch.")
	}
	b, err := eventJSON(next)
	if err != nil {
		return err
	}
	if len(b) > productEventInBandBytes {
		return eventError(productEventErrorCodeEventsTooLarge, "Response events exceed 8192 UTF-8 bytes; send a separate signed batch.")
	}
	if r.response == nil || !r.response.Open() || r.phase == phasePostStreamPending || r.phase == phaseFinalized {
		return eventError(productEventErrorCodeInvalidBatch, "Use SignProductEvents and SendProductEvents for responses without in-band usage.")
	}
	if r.phase == phaseOpen {
		r.events = next
		return nil
	}
	previous := r.events
	r.events = next
	ok, err := r.stamp(nil, nil)
	if !ok || err != nil {
		r.events = previous
		return eventError(productEventErrorCodeInvalidBatch, "Track before response headers start; use SignProductEvents and SendProductEvents for later work.")
	}
	return nil
}

func validateEvent(e productEvent, batch bool) error {
	if !eventIDPattern.MatchString(e.ID) {
		return eventError(productEventErrorCodeInvalidEventID, "Use Track or SignProductEvents to generate a ULID-shaped event ID.")
	}
	if err := validEventName(e.Name); err != nil {
		return err
	}
	if e.At != nil {
		if err := validEventTime(*e.At); err != nil {
			return err
		}
	}
	if e.Properties != nil {
		if err := validProps(e.Properties); err != nil {
			return err
		}
	}
	if batch && (e.Customer == "" || trimJSWhitespace(e.Customer) != e.Customer) {
		return eventError(productEventErrorCodeMissingCustomer, "Supply a nonempty trimmed customer subscriber ID for each batch event.")
	}
	return nil
}

// asciiHeaderJSON escapes every non-ASCII code unit across the whole payload.
func asciiHeaderJSON(value any) ([]byte, error) {
	b, err := eventJSON(value)
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	for _, r := range string(b) {
		if r <= 126 {
			out.WriteRune(r)
		} else {
			for _, unit := range utf16.Encode([]rune{r}) {
				fmt.Fprintf(&out, `\u%04x`, unit)
			}
		}
	}
	return []byte(out.String()), nil
}

// decodeAnalyticsInteger follows JSON.parse's binary64 integer semantics.
func decodeAnalyticsInteger(raw json.RawMessage, malformed, outOfRange error) (int64, error) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return 0, malformed
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, malformed
	}
	parsed, err := number.Float64()
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, outOfRange
	}
	if math.Trunc(parsed) != parsed {
		return 0, malformed
	}
	if parsed < 0 || parsed > float64(maxSafeInteger) {
		return 0, outOfRange
	}
	return int64(parsed), nil
}

// decodeEvent decodes a strict wire event for batch validation.
func decodeEvent(raw json.RawMessage, batch bool) (productEvent, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return productEvent{}, eventError(productEventErrorCodeInvalidBatch, "Each event must be an object.")
	}
	for k := range fields {
		switch k {
		case "id", "name", "at", "properties":
		case "customer":
			if batch {
				continue
			}
			fallthrough
		default:
			return productEvent{}, eventError(productEventErrorCodeInvalidBatch, "Use only documented event fields.")
		}
	}
	var e productEvent
	var decoded struct {
		*productEvent
		At json.RawMessage `json:"at"`
	}
	decoded.productEvent = &e
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return e, eventError(productEventErrorCodeInvalidBatch, "Use documented event field types.")
	}
	if p, ok := fields["properties"]; ok && string(p) == "null" {
		return e, eventError(productEventErrorCodeInvalidEventProperty, "Properties must be a flat object.")
	}
	if at, ok := fields["at"]; ok && string(at) == "null" {
		return e, eventError(productEventErrorCodeInvalidEventTime, "Event time must be an integer.")
	}
	if at, ok := fields["at"]; ok {
		value, err := decodeAnalyticsInteger(at,
			eventError(productEventErrorCodeInvalidBatch, "Use documented event field types."),
			eventError(productEventErrorCodeInvalidEventTime, "Event time must be a nonnegative safe integer in epoch milliseconds."))
		if err != nil {
			return e, err
		}
		e.At = &value
	}
	return e, validateEvent(e, batch)
}
