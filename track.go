package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// TrackOption says more about an event given to [Context.Track]: when it
// happened, or the key that makes a repeat count once.
type TrackOption func(*trackOptions)

// WithEventTime says when the event happened, when that is not now. The zero
// time means now.
func WithEventTime(at time.Time) TrackOption {
	return func(options *trackOptions) { options.At = eventTime(at) }
}

// WithDedupeKey names the event: the same name and key for the same customer
// records it once, however often a retry tracks it. Derive the key from the
// work the event is about, such as a job's id, and pass [WithEventTime] with
// it, so a retry on a later day is not counted again on that day. An empty
// key is no key.
func WithDedupeKey(key string) TrackOption {
	return func(options *trackOptions) { options.DedupeKey = dedupeKey(key) }
}

// eventTime is at in milliseconds since 1970, or nil for the zero time.
func eventTime(at time.Time) *int64 {
	if at.IsZero() {
		return nil
	}
	milliseconds := at.UnixMilli()
	return &milliseconds
}

func dedupeKey(key string) *string {
	if key == "" {
		return nil
	}
	return &key
}

// Track records that something happened for this request's customer, for
// analytics: a report was exported, a search found nothing. Events are never
// billed and need no declaration in the business; use [Context.Report] for
// usage.
//
// properties describe the event, and may be nil. An event keeps up to 8 of
// them: a name is lowercase letters, digits and "_", and a value is a number,
// a bool or up to 64 bytes of text on one line. A value of a type defined
// over one of those, such as a string constant of your own type, is stored as
// the plain value.
//
//	fsc.Track("report.exported", map[string]any{"format": "pdf", "pages": 12})
//
// Track never fails the request and never panics. What cannot be recorded is
// left out, and a logged warning says what and why.
//
// The SDK sends the event to Farther Shore in the background. Your response
// never waits for it, and nothing about the response changes what becomes of
// the event: it is sent whether the handler goes on to answer, fail or
// stream. [Client.Flush] and [Client.Shutdown] wait for it. On a host that
// freezes your code once it has answered, defer a call to Flush in the
// handler, so a handler that fails still delivers it.
//
// Only events from production are kept. A preview's events are discarded
// without a warning.
func (c *Context) Track(name string, properties map[string]any, options ...TrackOption) {
	if c == nil || c.reporter == nil {
		safeWarn(defaultWarn, notRecordedWarning(name, "this context was not produced by request verification"))
		return
	}
	var given trackOptions
	for _, option := range options {
		if option != nil {
			option(&given)
		}
	}
	recordEvent(name, properties, given, c.reporter.onWarn, c.reporter.track)
}

// defaultWarn logs where a client with no logger of its own does.
func defaultWarn(message string) { slog.Default().Warn(message) }

// AnalyticsEvent is an analytics event that no request caused, for
// [Client.Track]: a nightly export finished, a sandbox started.
type AnalyticsEvent struct {
	// SubscriberID is the customer: SignedContext.SubscriberID of one of
	// their requests.
	SubscriberID string
	// ReportURL is where to send it: [Context.ReportURL] of one of the
	// customer's requests. Store it with the work.
	ReportURL string
	// Name says what happened, in lowercase words joined by dots, such as
	// "export.finished".
	Name string
	// Properties describe the event, as [Context.Track] takes them: up to 8
	// numbers, bools and short texts.
	Properties map[string]any
	// At is when it happened. The zero time means now.
	At time.Time
	// DedupeKey is the same on every retry: the same name and key for the
	// same customer records the event once, so a job that runs again does
	// not count twice. Set At with it, so a retry on a later day is not
	// counted again on that day. Empty gives every call a new event.
	DedupeKey string
}

// Track records an analytics event that no request caused. Inside a request,
// use [Context.Track], which needs no customer or address.
//
// Events are analytics only: they are never billed and need no declaration in
// the business. Save the customer's SubscriberID and ReportURL from one of
// their requests, as for [Client.ReportBackgroundUsage].
//
//	fs.Track(ctx, backend.AnalyticsEvent{
//		SubscriberID: job.SubscriberID,
//		ReportURL:    job.ReportURL,
//		Name:         "export.finished",
//		Properties:   map[string]any{"format": "csv", "rows": job.Rows},
//		At:           job.FinishedAt,
//		DedupeKey:    job.ID,
//	})
//
// Track never fails the job and never panics: an event that cannot be
// recorded is dropped, and a logged warning says why. It returns once the
// platform has answered, trying again while the platform is busy; cancelling
// ctx ends the tries. It needs no startup call, so a worker that serves no
// requests can track too.
func (c *Client) Track(ctx context.Context, event AnalyticsEvent) {
	if c == nil {
		safeWarn(defaultWarn, notRecordedWarning(event.Name, "there is no client; check the error New returned"))
		return
	}
	// Counted from the first moment, so Flush and Shutdown wait for it.
	defer c.pending.begin()()
	options := trackOptions{At: eventTime(event.At), DedupeKey: dedupeKey(event.DedupeKey)}
	warn := func(message string) { c.logger.Warn(message) }
	recordEvent(event.Name, event.Properties, options, warn, func(name string, stored eventProps, options trackOptions) error {
		// The dedupe key is this customer's own.
		factory := eventFactory{customer: &event.SubscriberID}
		created, err := factory.create(name, stored, options)
		if err != nil {
			return err
		}
		return c.sendEvents(ctx, event.ReportURL, eventsReport{SubscriberID: event.SubscriberID, Events: []productEvent{created}})
	})
}

// recordEvent is Track for a builder to call anywhere, over a track that
// refuses with an error. Analytics must never break a request, so it returns
// nothing and never panics: what cannot be recorded is left out and named in
// a warning.
func recordEvent(
	name string, properties map[string]any, options trackOptions, onWarn func(string),
	track func(name string, stored eventProps, options trackOptions) error,
) {
	defer func() {
		if failure := recover(); failure != nil {
			safeWarn(onWarn, notRecordedWarning(name, fmt.Sprint(failure)))
		}
	}()
	stored, dropped := keepStorable(properties, maxEventProperties, storedEventValue)
	if len(dropped) > 0 {
		safeWarn(onWarn, fmt.Sprintf("%s left out what analytics cannot store: properties %s. "+
			"An event carries up to %d; a name is lowercase letters, digits and \"_\", "+
			"a value is a number, a boolean or up to %d bytes of text on one line. The event keeps the rest.",
			tracked(name), quotedNames(dropped), maxEventProperties, maxPropertyBytes))
	}
	if err := track(name, stored, options); err != nil {
		safeWarn(onWarn, notRecordedWarning(name, notRecorded(err)))
	}
}

// notRecordedWarning is the warning of an event that was dropped.
func notRecordedWarning(name, reason string) string {
	return tracked(name) + " " + warningNotRecorded + reason
}

// tracked names a call in a warning the way every backend SDK does:
// track("report.exported").
func tracked(name string) string { return "track(" + quoted(name) + ")" }

// notRecorded says why an event was not recorded, for a builder to read.
func notRecorded(err error) string {
	var refused *productEventError
	if errors.As(err, &refused) {
		if refused.Code == productEventErrorCodeInvalidEventTime {
			return "the event's time must be 1970 or later"
		}
		return refused.Message
	}
	return undelivered(err)
}
