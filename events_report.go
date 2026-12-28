package backend

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

// eventsReport is the body of a tracked analytics event, which always goes on
// a call of its own. Field order is part of the documented format.
type eventsReport struct {
	EventsVersion int `json:"eventsVersion"`
	// SubscriberID is the customer the events are about.
	SubscriberID string `json:"subscriberId"`
	// RequestID names the request the events happened in, when there is one.
	RequestID string         `json:"requestId,omitempty"`
	Events    []productEvent `json:"events"`
}

// sendEvents signs the events like a usage report and posts them to the
// report address the gateway signed into one of the customer's requests.
func (c *Client) sendEvents(ctx context.Context, reportURL string, report eventsReport) error {
	// JSON replaces invalid bytes, so the events would go to another customer.
	if strings.TrimSpace(report.SubscriberID) == "" || !utf8.ValidString(report.SubscriberID) {
		return errors.New("the event needs the customer: SignedContext.SubscriberID of one of their requests")
	}
	if !secureAddress(reportURL) {
		return errors.New("the event needs ReportURL: the https address in Context.ReportURL of one of the customer's requests")
	}
	report.EventsVersion = productEventsVersion
	body, err := eventJSON(report)
	if err != nil {
		return err
	}
	return c.deliverUsage(ctx, reportURL, c.secretKey, body, func([]byte) error { return nil })
}

// sendRequestEvents sends the events a request tracked for the customer
// subscriberID, naming the request beside them. Events are not metering: the
// platform decides whether to take them, and its refusal is the warning.
func (c *Client) sendRequestEvents(ctx context.Context, verified *Context, subscriberID string, events []productEvent) error {
	return c.sendEvents(ctx, verified.ReportURL, eventsReport{
		SubscriberID: subscriberID,
		RequestID:    verified.RequestID,
		Events:       events,
	})
}

// sendEvent starts the event's own call, in the background, so the handler
// never waits for the platform. A send that fails is a warning that names the
// event, like every other reason it was not recorded, and never an error.
func (r *reporter) sendEvent(e productEvent) {
	run := func() func() {
		// The request may have ended, so the send gets a context of its own.
		ctx, cancel := context.WithTimeout(context.Background(), postStreamDeliveryTimeout)
		defer cancel()
		// Logged before the send ends, so Flush returns after the warning.
		if err := r.postEvents(ctx, []productEvent{e}); err != nil {
			safeWarn(r.onWarn, notRecordedWarning(e.Name, undelivered(err)))
		}
		return nil
	}
	if r.spawn != nil {
		r.spawn(run)
		return
	}
	go run()
}

// undelivered says why a report was not delivered, without the prefix an
// error returned to a caller carries.
func undelivered(err error) string {
	var failed *ReportError
	if errors.As(err, &failed) {
		return failed.Reason
	}
	return err.Error()
}
