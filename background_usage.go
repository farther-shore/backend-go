package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/farther-shore/backend-go/internal/wire"
)

// BackgroundUsage is one report of usage that no request caused: a running
// sandbox, stored data, a nightly job.
type BackgroundUsage struct {
	// Usage is the amount, as [Context.Report] takes it.
	Usage
	// Source is the key declared with fs.backgroundUsage in the business.
	Source string
	// SubscriberID is the customer: SignedContext.SubscriberID of one of
	// their requests.
	SubscriberID string
	// ReportURL is where to report: [Context.ReportURL] of one of the
	// customer's requests. Store it with the work.
	ReportURL string
	// EventID is your id for this usage, the same on every retry. A repeated
	// id is counted once, so derive it from the work and the period it covers.
	EventID string
	// OccurredAt is when the usage happened, at most 7 days ago.
	OccurredAt time.Time
}

// Balance is what a customer has left of the unit their usage is drawn in.
type Balance struct {
	Unit string `json:"unit"`
	// Remaining is an exact decimal string. It is never below zero.
	Remaining string `json:"remaining"`
}

// BackgroundUsageResult answers a report that was counted, now or by an
// earlier try with the same EventID.
type BackgroundUsageResult struct {
	// Stop is true when this customer's work should end now.
	Stop bool `json:"stop"`
	// StopReason says why, when Stop is true.
	StopReason BackgroundUsageStopReason `json:"stopReason"`
	// Balance is what is left, for usage drawn from a balance; nil otherwise.
	Balance *Balance `json:"balance"`
}

type backgroundUsageEvent struct {
	Source        string            `json:"source"`
	SubscriberID  string            `json:"subscriberId"`
	EventID       string            `json:"eventId"`
	OccurredAt    string            `json:"occurredAt"`
	UnitsConsumed map[string]string `json:"unitsConsumed,omitempty"`
	Measurement   *measurement      `json:"measurement,omitempty"`
}

// The time format on the wire: UTC, to the millisecond.
const instantFormat = "2006-01-02T15:04:05.000Z"

// ReportBackgroundUsage reports usage that no request caused. The usage is
// drawn from the customer's balance and counted against their limits together
// with their requests, and the result says whether their work should stop.
//
// The work has already happened, so a report is counted even when nothing is
// left. The work can only stop when a report is answered, so report often.
//
// A [*UsageError] means the report is malformed. A [*ReportError] means it is
// not confirmed. When its Status is 0, 429 or 5xx, report it again later with
// the same EventID, which never counts twice. Any other Status is a refusal:
// fix its cause first. Cancelling ctx ends the tries. It needs no startup call,
// so a worker that serves no requests can report too.
func (c *Client) ReportBackgroundUsage(ctx context.Context, usage BackgroundUsage) (BackgroundUsageResult, error) {
	event, err := usage.event(func(message string) { c.logger.Warn(message) })
	if err != nil {
		return BackgroundUsageResult{}, err
	}
	body, err := marshalJSON(event)
	if err != nil {
		return BackgroundUsageResult{}, notDelivered("%w", err)
	}
	defer c.pending.begin()()
	var result BackgroundUsageResult
	err = c.deliverUsage(ctx, usage.ReportURL, c.secretKey, body, func(answer []byte) (err error) {
		result, err = readBackgroundUsageResult(answer)
		return err
	})
	return result, err
}

func readBackgroundUsageResult(answer []byte) (BackgroundUsageResult, error) {
	var reply struct {
		BackgroundUsageResult
		Accepted bool  `json:"accepted"`
		Stop     *bool `json:"stop"`
	}
	err := json.Unmarshal(answer, &reply)
	balance := reply.Balance
	if err != nil || !reply.Accepted || reply.Stop == nil || (balance != nil && (balance.Unit == "" || balance.Remaining == "")) {
		return BackgroundUsageResult{}, errors.New("the platform's answer to the report was not understood")
	}
	reply.BackgroundUsageResult.Stop = *reply.Stop
	return reply.BackgroundUsageResult, nil
}

func (u BackgroundUsage) event(onWarn func(string)) (backgroundUsageEvent, error) {
	for _, field := range []struct{ name, value string }{
		{"Source", u.Source}, {"SubscriberID", u.SubscriberID}, {"EventID", u.EventID},
	} {
		if strings.TrimSpace(field.value) == "" {
			return backgroundUsageEvent{}, usageError(ErrorCodeInvalidBackgroundUsage, "background usage needs %s", field.name)
		}
		// JSON replaces invalid bytes, so two different ids could be sent as one.
		if !utf8.ValidString(field.value) {
			return backgroundUsageEvent{}, usageError(ErrorCodeInvalidBackgroundUsage, "background usage needs a UTF-8 %s", field.name)
		}
	}
	if u.OccurredAt.IsZero() {
		return backgroundUsageEvent{}, usageError(ErrorCodeInvalidBackgroundUsage, "background usage needs OccurredAt")
	}
	if err := checkReportURL(u.ReportURL); err != nil {
		return backgroundUsageEvent{}, err
	}
	event := backgroundUsageEvent{
		Source: u.Source, SubscriberID: u.SubscriberID, EventID: u.EventID,
		OccurredAt: u.OccurredAt.UTC().Format(instantFormat),
	}
	if u.UnitsConsumed != nil {
		if err := validateUnits(u.UnitsConsumed); err != nil {
			return backgroundUsageEvent{}, err
		}
		event.UnitsConsumed = u.UnitsConsumed
	}
	if u.unitsOnly() {
		u.warnUnsentProperties(onWarn)
	} else {
		measured, err := validateMeasurement(u.Usage)
		if err != nil {
			return backgroundUsageEvent{}, err
		}
		if err := checkBackgroundLimits(measured); err != nil {
			return backgroundUsageEvent{}, err
		}
		measured = measured.withProperties(u.Properties, onWarn)
		event.Measurement = &measured
	}
	return event, nil
}

// The platform refuses a background usage report over these, so it is not sent.
const (
	maxBackgroundValue      = 1_000_000_000
	maxBackgroundDimensions = 20
)

func checkBackgroundLimits(m measurement) error {
	for measure, value := range m.Values {
		if value > maxBackgroundValue {
			return usageError(ErrorCodeInvalidMeterValue,
				"Values[%q] must be at most %d in one background usage report", measure, maxBackgroundValue)
		}
	}
	if len(m.Dims) > maxBackgroundDimensions {
		return usageError(ErrorCodeInvalidMeterValue,
			"a background usage report carries at most %d Dims", maxBackgroundDimensions)
	}
	return nil
}

// checkReportURL refuses an address the secret key would reach in the clear.
func checkReportURL(address string) error {
	if secureAddress(address) {
		return nil
	}
	return usageError(ErrorCodeInvalidBackgroundUsage, "ReportURL must be an https address")
}

// secureAddress reports whether address is https, or http on this machine.
func secureAddress(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return false
	}
	scheme := parsed.Scheme + "://"
	if scheme == wire.SchemeHTTPS {
		return true
	}
	host := parsed.Hostname()
	return scheme == wire.SchemeHTTP && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}

// notDelivered builds the error of usage that could not be recorded with a
// call of its own. A %w verb in format records its operand as the cause.
func notDelivered(format string, args ...any) *ReportError {
	wrapped := fmt.Errorf(format, args...)
	return &ReportError{Transport: TransportPostStream, Reason: wrapped.Error(), cause: errors.Unwrap(wrapped)}
}
