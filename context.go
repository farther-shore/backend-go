package backend

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Context is a request the gateway signed and this SDK verified. It says who
// the caller is and reports what the request used.
//
// The middleware attaches one to every request it lets through; read it with
// [FromContext]. It can be handed to a goroutine that outlives the handler,
// to report usage for work finished later.
type Context struct {
	// Environment is the environment the request was made in.
	Environment Environment
	// RequestID identifies this request across the platform.
	RequestID  string
	BusinessID string
	BackendID  string
	// RouteID is the id of the route the gateway matched.
	RouteID       string
	PolicyVersion string
	// SignedAt is when the gateway signed the request.
	SignedAt time.Time
	BodyHash string
	// ReportURL is where usage for this request is reported once its response
	// has started. The gateway signed it. Keep it with work that continues
	// after the request, for [BackgroundUsage] and [AnalyticsEvent].
	ReportURL string
	// EnvironmentEpoch is the version of the environment the request was made
	// in. An environment deleted and created again has a different one.
	EnvironmentEpoch int64

	// Principal is the verified caller, or nil when the request carried none.
	// [RequirePrincipal] refuses such a request.
	Principal *Principal
	// Permissions are the caller's permissions. Nil means the request carried
	// no permission set, which holds no permission. Check them with
	// [HasPermission] and [RequirePermission].
	Permissions []string
	// UnassignedProductPermissions are the permissions the business allows by
	// default for this request.
	UnassignedProductPermissions []string
	// Roles are the caller's role keys, for display and audit.
	Roles []string
	// SignedContext holds the claims Principal was derived from.
	SignedContext *SignedContext

	client        *Client
	reporter      *reporter
	streamWarning string

	meterMu sync.Mutex
	meter   *StreamMeter
}

// Report records what the request used. Pass every measurement for the
// request in one call.
//
// While the response has not started, usage is attached to it as signed
// headers and no network call is made. After that, such as when streaming or
// from a goroutine that outlives the handler, it is delivered with one call
// to [Context.ReportURL], and Report waits for the answer. When ctx ends first
// Report stops waiting and returns a [*ReportError] that wraps ctx's error, but
// the delivery itself continues: a caller that disconnects is still billed.
// [Client.Shutdown] waits for it.
//
// Call it from the handler's own goroutine while the response has not
// started; the response headers are not safe to change from two goroutines.
//
// A [*UsageError] means the usage was malformed. A [*ReportError] means it
// was well formed but not recorded.
func (c *Context) Report(ctx context.Context, usage ...Usage) (ReportResult, error) {
	return c.reporter.report(ctx, usage)
}

// MeterStream returns the meter for a response produced over time. Add to it
// as output is produced. When the handler returns, the middleware reports
// whatever was added and not yet reported, so a caller that disconnects
// mid-stream is still billed for what it received.
//
// A request has one meter: every call returns the same one.
func (c *Context) MeterStream() *StreamMeter {
	c.meterMu.Lock()
	if c.meter == nil {
		c.meter = &StreamMeter{
			report:  c.reporter.report,
			warning: c.streamWarning,
			totals:  map[string]map[string]int64{},
		}
		meter := c.meter
		c.meterMu.Unlock()
		if c.streamWarning != "" && c.client != nil {
			safeWarn(func(message string) { c.client.logger.Warn(message, slog.String(logKeyRouteID, c.RouteID)) }, "farthershore: "+c.streamWarning)
		}
		return meter
	}
	meter := c.meter
	c.meterMu.Unlock()
	return meter
}

func (c *Context) currentMeter() *StreamMeter {
	c.meterMu.Lock()
	defer c.meterMu.Unlock()
	return c.meter
}

// Finish ends the request: it reports stream usage that was added but never
// reported, and stops usage from being attached to the response. The
// middleware and the framework adapters call it when the handler returns;
// call it yourself only when integrating a framework that has no adapter.
//
// It does not hold the response open: once the response has started,
// delivery continues in the background and [Client.Shutdown] waits for it.
// Usage reported after Finish is delivered to the platform directly.
func (c *Context) Finish() {
	if c == nil || c.client == nil || c.reporter == nil {
		return
	}
	c.client.finish(c, c.reporter.responseOpen())
	c.reporter.closeResponse()
}

// Abandon ends a request whose handler failed before it answered: a panic, or
// an error that is answered as a 500. The caller got no result, so the usage
// attached to the response is taken back and an open stream meter is
// discarded; neither is delivered afterwards. The middleware and the
// framework adapters call it; call it yourself only when integrating a
// framework that has no adapter.
//
// Once the response has started it is [Context.Finish]: the caller received
// that output, so nothing is dropped. Usage reported after Abandon, by work
// that carries on, is delivered to the platform directly.
func (c *Context) Abandon() {
	if c == nil || c.client == nil || c.reporter == nil {
		return
	}
	if !c.reporter.responseOpen() {
		c.Finish()
		return
	}
	if meter := c.currentMeter(); meter != nil {
		meter.discard()
	}
	c.reporter.discardStamped()
	c.reporter.closeResponse()
}

// ResponseStarted tells the context that response headers can no longer be
// changed, without ending the stream meter. An adapter calls it when its
// framework sends the response head while the handler's stream is still
// being written, and calls [Context.Finish] when the stream ends.
func (c *Context) ResponseStarted() {
	if c == nil || c.reporter == nil {
		return
	}
	c.reporter.closeResponse()
}

type contextKey struct{}

// NewContext returns a copy of parent that carries the verified request.
func NewContext(parent context.Context, verified *Context) context.Context {
	return context.WithValue(parent, contextKey{}, verified)
}

// FromContext returns the verified request the middleware attached, or nil
// when there is none. Pass the result to [RequirePrincipal] to refuse a
// request with no caller.
//
// Pass the request's own context. A framework's context object (a
// *gin.Context, a fiber.Ctx) also compiles here but returns nil: use the
// adapter's FromContext for those.
func FromContext(ctx context.Context) *Context {
	verified, _ := ctx.Value(contextKey{}).(*Context)
	return verified
}

// StreamMeter accumulates the usage of a response produced over time. It is
// safe for concurrent use.
type StreamMeter struct {
	report  func(context.Context, []Usage) (ReportResult, error)
	warning string

	mu       sync.Mutex
	totals   map[string]map[string]int64
	order    []string
	dims     map[string]string
	hasDims  bool
	props    map[string]any
	units    map[string]string
	done     bool
	finished chan struct{}
	result   ReportResult
	err      error
}

// Add accumulates usage. It returns a [*UsageError] when the usage is
// malformed, when its Dims differ from usage added earlier, or when the meter
// has already ended. Properties describe the whole stream: a later value
// replaces an earlier one of the same name.
func (m *StreamMeter) Add(usage Usage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done {
		return usageError(ErrorCodeInvalidMeterValue, "Add was called after the stream meter ended; this request's usage has already been reported")
	}
	if usage.UnitsConsumed != nil {
		if err := validateUnits(usage.UnitsConsumed); err != nil {
			return err
		}
	}
	// Check everything before changing anything, so a refused Add leaves the
	// meter exactly as it was.
	units := m.units
	if usage.UnitsConsumed != nil {
		summed, err := sumUnits(m.units, usage.UnitsConsumed)
		if err != nil {
			return err
		}
		units = summed
	}
	if !usage.unitsOnly() {
		measured, err := validateMeasurement(usage)
		if err != nil {
			return err
		}
		if m.hasDims && !sameDims(m.dims, measured.Dims) {
			return usageError(ErrorCodeInvalidMeterValue, "every measurement on one request carries the same Dims")
		}
		totals := m.totals[measured.Meter]
		for measure, value := range measured.Values {
			if totals[measure] > maxSafeInteger-value {
				return usageError(ErrorCodeInvalidMeterValue, "the running total of %q exceeds 2^53-1", measure)
			}
		}
		m.dims, m.hasDims = measured.Dims, true
		if totals == nil {
			totals = map[string]int64{}
			m.totals[measured.Meter] = totals
			m.order = append(m.order, measured.Meter)
		}
		for measure, value := range measured.Values {
			totals[measure] += value
		}
	}
	m.units = units
	if len(usage.Properties) > 0 {
		if m.props == nil {
			m.props = map[string]any{}
		}
		// Kept until the meter ends, which can be after the handler has
		// returned: a copy of each name, and of each value that is text.
		for name, value := range usage.Properties {
			if plain, ok := plainValue(value); ok {
				value = plain
			}
			m.props[strings.Clone(name)] = value
		}
	}
	return nil
}

// End reports everything added so far, once. Later calls, and calls made
// while the first is still delivering, return the first call's result. A later
// call waits no longer than its own ctx.
// Returning from the handler without calling End is fine: the middleware
// ends the meter.
func (m *StreamMeter) End(ctx context.Context) (ReportResult, error) {
	m.mu.Lock()
	if m.done {
		finished := m.finished
		m.mu.Unlock()
		select {
		case <-finished:
			return m.result, m.err
		case <-ctx.Done():
			return ReportResult{}, stoppedWaiting(ctx)
		}
	}
	m.done = true
	m.finished = make(chan struct{})
	usage := make([]Usage, 0, len(m.order)+1)
	for _, meter := range m.order {
		usage = append(usage, Usage{Meter: meter, Values: m.totals[meter], Dims: m.dims, Properties: m.props})
	}
	if m.units != nil {
		units := Usage{UnitsConsumed: m.units}
		if len(usage) == 0 {
			units.Properties = m.props
		}
		usage = append(usage, units)
	}
	m.mu.Unlock()

	// The delivery runs without the lock, so Add and Ended never wait on the
	// network. result and err are written once, before finished is closed.
	// Deferred so a panic in the delivery cannot leave other callers waiting.
	defer close(m.finished)
	if len(usage) == 0 {
		m.result = ReportResult{Transport: TransportPostStream}
	} else {
		m.result, m.err = m.report(ctx, usage)
	}
	return m.result, m.err
}

// discard ends the meter without reporting what was added. The request
// failed before it answered, so the caller received none of that output.
func (m *StreamMeter) discard() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done {
		return
	}
	m.done = true
	m.finished = make(chan struct{})
	m.result = ReportResult{Transport: TransportPostStream}
	close(m.finished)
}

// Abort ends the meter when the stream stops early. Usage already added is
// still reported: the caller received that output.
func (m *StreamMeter) Abort(ctx context.Context) (ReportResult, error) { return m.End(ctx) }

// Ended reports whether the meter has ended.
func (m *StreamMeter) Ended() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.done
}

// Warning is non-empty when the route does not declare post-stream billing,
// so usage reported after the response starts would not be recorded.
func (m *StreamMeter) Warning() string { return m.warning }
