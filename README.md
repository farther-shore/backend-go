# Farther Shore Backend SDK for Go

[![Go Reference](https://pkg.go.dev/badge/github.com/farther-shore/backend-go.svg)](https://pkg.go.dev/github.com/farther-shore/backend-go)
[![Build Status](https://github.com/farther-shore/backend-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/farther-shore/backend-go/actions/workflows/ci.yml?query=branch%3Amain)

The Go SDK for an API server that runs behind [Farther Shore](https://farthershore.com).
Farther Shore's gateway authenticates your customers, enforces their plans and
forwards each request to your server with a signature. Inside your server, this
SDK verifies that a request came through the gateway unchanged and was not
replayed, tells you who the caller is and what they may do, reports the usage
the request produced, and receives Farther Shore's webhooks.

The core module depends on the Go standard library alone and works with
`net/http`. Gin and Fiber have adapters in their own modules. The
[API reference](https://pkg.go.dev/github.com/farther-shore/backend-go) documents
every exported name, and the [Go backend guide](https://docs.farthershore.com/backend/go)
walks through a service from install to deploy.

This is the backend SDK: it runs inside your API, on your customers' requests.
It is not a client for the Farther Shore management API.

## Contents

- [Requirements](#requirements)
- [Installation](#installation)
- [Quick start](#quick-start)
- [The verified request](#the-verified-request)
- [Reporting usage](#reporting-usage)
- [Webhooks](#webhooks)
- [Frameworks](#frameworks)
- [Configuration](#configuration)
- [Errors](#errors)
- [Testing](#testing)
- [Concurrency and deployment](#concurrency-and-deployment)
- [Versioning and support](#versioning-and-support)
- [Contributing, security and license](#contributing-security-and-license)

## Requirements

- **Core module:** Go 1.24 or later. CI tests it on Go 1.24 and on the newest
  Go release.
- **Gin adapter:** Go 1.26 or later, with Gin 1.13 or later.
- **Fiber adapter:** Go 1.26 or later, with Fiber v3.

Any router built on `net/http` works with the core module alone, including the
standard `ServeMux`, chi, gorilla/mux and Echo. See [Frameworks](#frameworks).

## Installation

In a project that uses Go modules:

```sh
go get github.com/farther-shore/backend-go@latest
```

Use version 0.5.0 or newer. Older versions check a signature Farther Shore no
longer sends, so they refuse every request and webhook.

The package is named `backend`. Import it under that name:

```go
import backend "github.com/farther-shore/backend-go"
```

Add an adapter only if you use its framework:

```sh
go get github.com/farther-shore/backend-go/gin@latest    # package backendgin
go get github.com/farther-shore/backend-go/fiber@latest  # package backendfiber
```

## Quick start

Set your business's secret key in the environment. It is the only value the
SDK reads from the environment.

```sh
export FS_SECRET_KEY=fsrt_live_...
```

```go
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	backend "github.com/farther-shore/backend-go"
)

func main() {
	fs, err := backend.New() // reads the secret key from FS_SECRET_KEY
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/widgets", fs.Handler(createWidget, backend.WithPermission("widgets:write")))
	server := &http.Server{Addr: ":3000", Handler: fs.Middleware(mux), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func createWidget(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
	usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
	if _, err := fsc.Report(r.Context(), usage); err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(map[string]string{"org": fsc.Principal.OrgID})
}
```

`fs` is the client: create one and share it. `fsc` is the verified request,
a `*backend.Context`. A request that did not come through the gateway never
reaches `createWidget`: the middleware answers it with `401` and
`{"error":"missing_signature"}`. Verification cannot be turned off. There
are no keys to download or rotate: the SDK carries the public keys it trusts,
and each request says which secret key it was signed for.

## The verified request

`fs.Middleware` verifies every request and attaches a `*backend.Context` to
each one it lets through. Read it with `backend.FromContext(r.Context())`, or
wrap a handler with `fs.Handler` to receive it as an argument.

| Field              | What it holds                                                                    |
| ------------------ | -------------------------------------------------------------------------------- |
| `Principal`        | The caller: `OrgID` plus one `Subject`, a member or a service account. Or `nil`. |
| `Permissions`      | The caller's permissions. `nil` holds no permission.                             |
| `Roles`            | The caller's role keys, for display and audit.                                   |
| `Environment`      | The environment the request was made in.                                         |
| `RequestID`        | The request's id across the platform, for logs and support.                      |
| `RouteID`          | The route the gateway matched.                                                   |
| `ReportURL`        | Where usage is reported once the response has started. The gateway signed it.    |
| `EnvironmentEpoch` | The version of the environment. One deleted and created again has another.       |
| `SignedContext`    | The subscription, plan and subscriber the request is served under.               |

A `Subject` has a `Kind` (`backend.SubjectKindMember` or
`backend.SubjectKindService`). A member has a `MemberID` and a `Via`
(`backend.MemberViaSession` or `backend.MemberViaAPIKey`); a service account has
a `ServiceAccountID`. `KeyID` names the API key whenever one was used.

### The caller

A signed request can carry no caller. `fs.Handler` refuses those; in a plain
handler, refuse them yourself:

```go
fsc, err := backend.RequirePrincipal(backend.FromContext(r.Context()))
if err != nil {
	backend.WriteError(w, err) // 401 {"error":"principal_required"}
	return
}
```

Narrow the caller when a route is only for people, or only for machines:

```go
member, err := backend.RequireMember(fsc)   // 403 member_subject_required otherwise
service, err := backend.RequireService(fsc) // 403 service_subject_required otherwise
```

`fsc.CredentialKind()` returns `backend.CredentialKindPortalSession` for a
member signed in to your site and `backend.CredentialKindAPIKey` for any API
key, with `false` when there is no caller.

### Permissions

The gateway has already enforced the permission each route declares. For finer
checks inside a handler:

```go
if err := backend.RequirePermission(fsc, "reports:export"); err != nil {
	return err // 403 {"error":"permission_denied"}
}
canDelete := backend.HasPermission(fsc, "reports:delete")
```

A permission is granted by the exact key, by `"<subject>:*"`, or by `"*"`. A
request with no permission set holds no permission; the SDK never treats a
missing set as "allow everything".

### Environments

One process with one secret key can serve production and every preview.
`fsc.Environment` says which one a request was made in. It comes from the
signed request, so it can be trusted to choose where data lives.

| Field          | Production                          | Preview                                   |
| -------------- | ----------------------------------- | ----------------------------------------- |
| `ID`           | `nil`                               | The environment's stable id.              |
| `Slug`, `Name` | The production environment's names. | The environment's slug and name.          |
| `Kind`         | `backend.EnvironmentKindProduction` | `backend.EnvironmentKindPreview`          |
| `Branch`       | `nil`                               | The git branch, or `nil` when none known. |
| `IsProduction` | `true`                              | `false`                                   |

To bind a process to one deployment, name its backend and its environment. The
client then loads that deployment's configuration alone, and refuses a request
or webhook for any other backend, environment or version of the environment:

```go
fs, err := backend.New(
	backend.WithBackend("api"), // the backend's slug or id
	backend.WithEnvironment(backend.Production()),
)
```

`backend.Preview(name)` selects a preview instead, by its name, slug or id. It
never selects more than one environment: there is no wildcard, `Preview` never
selects production, and a name that fits two previews (one's name is another's
slug) selects neither, so their requests are refused with `environment_mismatch`.
`backend.WithEnvironment` can be used without `backend.WithBackend` to refuse
every other environment with `environment_mismatch`; it only narrows what the
secret key serves. `backend.WithBackend` needs an environment beside it.

What a client serves is fixed by its first configuration load. If a later load
says otherwise, its answer is not used, and every request is refused with
`environment_mismatch` until a load names the same deployment again.

To give each environment its own database, keep one connection string per
environment slug (or per `Branch`, for database branches that follow git) and
choose the pool from `fsc.Environment` on every request, and from
`event.Environment` in every webhook handler. Never keep a "current database"
in a package variable, and treat a missing connection string as an error rather
than falling back to production. Keep filtering by `fsc.Principal.OrgID`
inside each database: separate environments do not separate customers.

## Reporting usage

Report what a request measured, never what it costs. The platform prices it.

```go
result, err := fsc.Report(r.Context(), backend.Usage{
	Meter:  "model_usage",
	Values: map[string]int64{"input_tokens": 1200, "output_tokens": 350},
	Dims:   map[string]string{"model": "fast"},
})
```

`Meter`, the keys of `Values` and the keys of `Dims` are the names declared in
your business. You never choose how usage travels; `result.Transport` says how
it went:

- `backend.TransportResponseHeaders`: before the response starts, usage rides
  the response as signed headers. The gateway reads and removes them. No
  network call is made.
- `backend.TransportPostStream`: after the response has started, such as from
  a goroutine that outlives the handler, usage is delivered with one call to
  `fsc.ReportURL`, retried on failure. `Report` waits for the answer until `ctx`
  ends, then returns a `*backend.ReportError` that wraps `ctx.Err()`. The
  delivery itself goes on: a caller that disconnects is still billed.

To break usage down in analytics by something you do not price by, add
`Properties: map[string]any{"region": "eu", "cached": true}`. Properties are
booleans or text of up to 64 bytes on one line, up to 3 on a measurement, and
need no declaration. They need a `Meter` and `Values`: a report of units only
is still counted, but leaves its properties out with a logged warning.

A request reports through exactly one of the two, so pass everything a request
used to a single `Report` call, or use the stream meter. An error means the
usage is not known to be recorded: a `*backend.UsageError` means it was
malformed, and a `*backend.ReportError` that it was well formed but not
delivered, or not yet when the wait ended.

Two things follow from usage riding the response headers:

- **Keep those headers out of your logs.** They carry a credential for your
  business, which the gateway checks and removes before the response reaches
  your customer. Middleware of yours that logs or traces response headers
  sees them first: leave out every header `backend.IsPlatformHeader` names.
- **Do not wrap the middleware in something that replaces the response.**
  `http.TimeoutHandler` gives the handler a private copy of the headers and
  discards it on a timeout, so usage reported as headers is lost while
  `Report` says it was sent. Put a deadline on the request instead, with
  `http.NewResponseController(w).SetWriteDeadline` or the server's own
  timeouts.

### After the response: streaming

For a response produced over time, add to the request's stream meter as you
go. When the handler returns, the middleware reports what was added, once,
including when the caller disconnects partway through.

```go
func complete(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
	meter := fsc.MeterStream()
	for token := range generate(r.Context()) {
		if err := meter.Add(backend.Usage{Meter: "model_usage", Values: map[string]int64{"output_tokens": 1}}); err != nil {
			return err
		}
		fmt.Fprint(w, token)
		_ = http.NewResponseController(w).Flush()
	}
	return nil // the middleware ends the meter
}
```

`meter.End(ctx)` reports early; `meter.Abort(ctx)` ends a stream that stopped
early and still reports what was added. A route must declare post-stream
billing for usage reported after the response starts to be recorded;
`meter.Warning()` is non-empty when it does not. `http.Flusher` and
`http.Hijacker` keep working through the middleware, so
server-sent events and WebSocket upgrades are unaffected, and so does the
server's fast file copy behind `io.Copy` and `http.ServeContent`.

When the handler returns with the response already started, the middleware
delivers the meter's usage in the background. On a host that stops your
process as soon as the response is sent, end the meter yourself first; see
[Functions and per-request hosts](#functions-and-per-request-hosts).

### Units only

For a route whose cost your backend computes, report consumption of your
business's usage unit as exact decimal strings, with no meter:

```go
_, err := fsc.Report(r.Context(), backend.Usage{UnitsConsumed: map[string]string{"credits": "7.5"}})
```

### Background usage: no request

Some usage has no request behind it: a running sandbox, stored data, a nightly
job. Declare it in your business with `fs.backgroundUsage()`, save the
customer's `SubscriberID` and the report address from the request that starts
the work, and report while it runs:

```go
sandbox.SubscriberID = fsc.SignedContext.SubscriberID
sandbox.ReportURL = fsc.ReportURL
```

```go
minute := time.Now().Truncate(time.Minute)
result, err := fs.ReportBackgroundUsage(ctx, backend.BackgroundUsage{
	Source:       "sandbox_compute",
	SubscriberID: sandbox.SubscriberID,
	ReportURL:    sandbox.ReportURL,
	EventID:      sandbox.ID + ":" + minute.Format(time.RFC3339),
	OccurredAt:   minute,
	Usage:        backend.Usage{UnitsConsumed: map[string]string{"compute_ms": "60000"}},
})
if err != nil {
	return err // not confirmed
}
if result.Stop {
	sandbox.Stop()
}
```

`ReportURL` is `fsc.ReportURL` of any of the customer's requests. The amount is
what `Report` takes: units, a measurement, or both. It is drawn from the same
balance and counted against the same limits as the customer's requests. The work
has already happened, so a report is counted even when nothing is left, and
`Stop` tells you to end the work. `StopReason` is a
`backend.BackgroundUsageStopReason`. The work can only stop when a report is
answered, so report often. Report within 7 days of `OccurredAt`; the same
`EventID` counts once. When a `*ReportError` has `Status` 0, 429 or 5xx, send
the report again. Any other status is a refusal: keep the report and fix its
cause first.

### Analytics events

Usage is what you bill. An event is anything else worth counting: an export, a
search, a failed import. Track it from a handler and chart it later. Events are
never billed and need no declaration in your business.

```go
fsc.Track("report.exported", map[string]any{"format": "pdf", "pages": 12})
```

A name is lowercase words joined by dots. The properties describe the event:
up to 8 values, each a number, a boolean or up to 64 bytes of text on one
line, under names of lowercase letters, digits and `_`. A value of a type of
your own, such as `type Format string`, is stored as its plain value. Group
and filter by text; sum numbers.

`Track` can never break a request. It returns nothing and never panics: an
event or a property that cannot be recorded is left out, and a warning in your
logs says which and why. There are two:

```text
track("report.exported") was not recorded: <reason>
track("report.exported") left out what analytics cannot store: properties <names>. …
```

The first is every reason an event is lost: a name or time that is not valid,
a request that names no customer, a refusal by Farther Shore, or Farther Shore
out of reach.

The SDK sends the event to Farther Shore in the background. Your response
never waits for it, and nothing about the response changes it: an event
tracked by a handler that then fails, or after the response has started, is
sent all the same. `fs.Flush` waits for the events being sent when it is
called, and `fs.Shutdown` until none is left; the warning of one that failed
is logged by then. On a host that freezes your code once it has answered,
defer a flush in the handler: see
[Functions and per-request hosts](#functions-and-per-request-hosts).

An event is recorded for the customer who made the request. A request that
names no customer records none.

Work with no request behind it, such as a nightly job, tracks with
`fs.Track`, the customer and the report address you saved, as background
usage does. Both are required: an event without them is dropped with a
warning.

```go
fs.Track(ctx, backend.AnalyticsEvent{
	SubscriberID: job.SubscriberID, // fsc.SignedContext.SubscriberID
	ReportURL:    job.ReportURL,    // fsc.ReportURL
	Name:         "export.finished",
	Properties:   map[string]any{"format": "csv", "rows": 1200},
	At:           job.FinishedAt,
	DedupeKey:    job.ID, // a retried job records the event once
})
```

`At` is when the event happened. Left out, the event is recorded at the time
it arrives. A dedupe key is the same on every retry: the same name and key for
the same customer records it once. With a dedupe key, also pass the time it happened, so a retry on a later
day is not counted again on that day. In a request, pass
`backend.WithEventTime(at)` and `backend.WithDedupeKey(key)` to `Track`:

```go
fsc.Track("export.finished", map[string]any{"rows": 1200},
	backend.WithEventTime(finishedAt), backend.WithDedupeKey(exportID))
```

Only events from production are kept: a preview's events are discarded without
a warning. An event appears in analytics about a minute after it is tracked:

```sh
farthershore analytics catalog fields my-business
farthershore analytics query my-business --metric "event_count(name=report.exported)" --by property.format --grain none --last 7d
```

The first command lists every event and property you sent, each with a query
that charts it. A breakdown or filter by a property hides groups with fewer
than five customers.

## Webhooks

Farther Shore tells your backend when something changes: a subscription is
canceled, a payment fails, a customer adds a member. Register a handler per
event type when you create the client:

```go
fs, err := backend.New(
	backend.WithWebhookHandler(backend.WebhookEventTypeSubscriptionCanceled,
		func(ctx context.Context, event *backend.WebhookEvent) error {
			var data backend.SubscriptionData
			if err := event.Decode(&data); err != nil {
				return err
			}
			return revokeAccess(ctx, data.SubscriptionID)
		}),
)
```

The middleware answers deliveries on `backend.WebhookPath` (`/_fs/webhooks`)
itself, so there is no route to add and no signing secret to configure:
deliveries are signed the way requests are. It reads the raw body before any
framework parses it, then checks that the delivery was signed by Farther Shore
for your secret key within the last 60 seconds, and that it is for your
business and for an environment this client serves. Only then does a handler
run. Farther Shore signs each redelivery anew.

| Event type constant                                                       | Data struct                 |
| ------------------------------------------------------------------------- | --------------------------- |
| `WebhookEventTypeSubscriptionCreated`, `…Updated`, `…Canceled`            | `SubscriptionData`          |
| `WebhookEventTypePaymentSucceeded`, `…PaymentFailed`                      | `PaymentData`               |
| `WebhookEventTypeEntitlementChanged`                                      | `EntitlementChangedData`    |
| `WebhookEventTypeUsageThresholdReached`                                   | `UsageThresholdReachedData` |
| `WebhookEventTypeBalanceLow`, `…BalanceExhausted`                         | `BalanceData`               |
| `WebhookEventTypeCustomerCreated`, `…CustomerDeleted`                     | `CustomerData`              |
| `WebhookEventTypeCustomerMemberAdded`, `…MemberUpdated`, `…MemberRemoved` | `CustomerMemberData`        |
| `WebhookEventTypeWebhookTest`                                             | `WebhookTestData`           |

An accepted delivery is answered `200 {"ok": true, "kind": "<outcome>", "id": "<event id>"}`,
where the outcome is a `backend.WebhookOutcome`: `handled`, `ignored` (no
handler for a known type), `unknown_type` (a type newer than this SDK; handle
those with `backend.WithUnknownWebhookHandler`) or `duplicate`. A handler that
returns an error or panics is answered `500 handler_error`, and Farther Shore
delivers the event again later. A signature that is not accepted is answered
with a `backend.WebhookVerificationReason`: `400 missing_headers`, or `401`
with `invalid_timestamp`, `timestamp_out_of_tolerance` or
`no_matching_signature`.

To log or count deliveries that never reach a handler, pass
`backend.WithRejectedWebhookHandler`, which receives a
`backend.WebhookRejection` with the reason for each refusal, and
`backend.WithDuplicateWebhookHandler`. They only observe: a panic in one is
swallowed and never changes the answer.

**A delivery can arrive more than once,** and a redelivery can reach another
replica. Make handlers safe to repeat, or give the client a
`backend.WebhookStore` backed by storage your replicas share: a redelivered
event is then acknowledged as `duplicate` without running its handler again.

```go
fs, err := backend.New(backend.WithWebhookStore(store))
```

To receive deliveries without a client, such as in a separate worker, check
the signature with `backend.VerifyWebhook`. It makes no network call, and
leaves it to you to check the business and environment it returns:

```go
verified, err := backend.VerifyWebhook(secretKey, backend.WebhookRequest{
	Header: func(name string) (string, bool) { return r.Header.Get(name), r.Header.Get(name) != "" },
	Body:   body, // the raw bytes, before any parsing
})
if err != nil {
	return err // a *backend.WebhookVerificationError
}
```

In tests, `platform.Webhook(eventType, data)` builds a signed delivery. See
[Testing](#testing).

## Frameworks

### net/http

The [quick start](#quick-start) is the `net/http` integration. Mount
`fs.Middleware` once, outside every route the gateway calls, so it also covers
requests that match no route. Mounting it again further in, or using
`fs.Handler` inside it, verifies nothing twice.

Mount it before anything that reads the request body. A body that a handler
in front already read is answered `400 raw_body_unavailable` when the request
declares its length. A body sent with no `Content-Length` (chunked, or over
HTTP/2 without one) and read in front of the middleware cannot be told from a
request with no body, so the SDK verifies an empty one.

Put your panic-recovery middleware outside `fs.Middleware`. The SDK lets a
panic pass through, after it has closed the response to further usage, so a
recovery middleware further out answers it as usual.

A failed request is not billed. When a handler panics before its response
starts, or returns an error that is answered as a `500` (through
`fs.Handler`, or through Fiber's error handler), the usage it had reported and
its open stream meter are dropped: the caller got no result. A refusal such as
`403 permission_denied` and a status your handler chose, a `404` say, keep the
usage. Once the response has started nothing is dropped. A framework with no
adapter gets the same with `Context.Abandon` in place of `Context.Finish`.

### chi

chi middleware is `net/http` middleware, and chi runs it before it looks for a
route, so `Use` covers unmatched paths too:

```go
router := chi.NewRouter()
router.Use(fs.Middleware)
router.Get("/v1/widgets/{id}", func(w http.ResponseWriter, r *http.Request) {
	fsc, err := backend.RequirePrincipal(backend.FromContext(r.Context()))
	if err != nil {
		backend.WriteError(w, err)
		return
	}
	fmt.Fprint(w, fsc.Principal.OrgID, chi.URLParam(r, "id"))
})
```

### gorilla/mux

Wrap the router; do not `Use` the middleware. gorilla runs `Use` middleware
only for a request that matched a route, so an unsigned request for an unknown
path would get a 404 without being checked.

```go
router := mux.NewRouter()
router.HandleFunc("/v1/widgets/{id}", getWidget).Methods(http.MethodGet)
http.ListenAndServe(":8080", fs.Middleware(router))
```

### Echo

Wrap the Echo instance, in v4 and v5 alike, and read the verified request
from the request's context. An error you return goes to Echo's own error
handler, which knows nothing of the SDK's errors, so answer those with
`backend.WriteError`:

```go
e := echo.New()
e.GET("/v1/widgets/:id", func(c *echo.Context) error { // echo.Context in v4
	fsc, err := backend.RequirePrincipal(backend.FromContext(c.Request().Context()))
	if err != nil {
		backend.WriteError(c.Response(), err)
		return nil
	}
	return c.String(http.StatusOK, fsc.Principal.OrgID)
})
http.ListenAndServe(":8080", fs.Middleware(e))
```

The chi, gorilla/mux and Echo recipes are tested against those routers on
every change.

### Gin

```go
import (
	"net/http"

	backend "github.com/farther-shore/backend-go"
	backendgin "github.com/farther-shore/backend-go/gin"
	"github.com/gin-gonic/gin"
)

func newRouter(fs *backend.Client) *gin.Engine {
	router := gin.New()
	router.Use(backendgin.Middleware(fs))
	router.POST("/v1/widgets", backendgin.Require(backend.WithPermission("widgets:write")), func(c *gin.Context) {
		fsc := backendgin.FromContext(c)
		usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
		if _, err := fsc.Report(c.Request.Context(), usage); err != nil {
			backendgin.Abort(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"org": fsc.Principal.OrgID})
	})
	return router
}
```

The middleware leaves the body readable, so binding works as usual.
`backendgin.Abort` answers an SDK error the way `backend.WriteError` does.

- Read the verified request with `backendgin.FromContext(c)` or
  `backend.FromContext(c.Request.Context())`. `backend.FromContext(c)` compiles
  but returns nil.
- Gin answers a trailing-slash or fixed-path redirect before any middleware
  runs, so an unsigned request for such a path gets a redirect, not a 401. No
  handler runs. To have every request verified first, turn the redirects off:
  `router.RedirectTrailingSlash = false` and `router.RedirectFixedPath = false`.
- Mounting the middleware twice, or wrapping the engine in `fs.Middleware` as
  well, verifies a request once.

### Fiber

```go
import (
	backend "github.com/farther-shore/backend-go"
	backendfiber "github.com/farther-shore/backend-go/fiber"
	"github.com/gofiber/fiber/v3"
)

func newApp(fs *backend.Client) *fiber.App {
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	app.Post("/v1/widgets", backendfiber.Require(backend.WithPermission("widgets:write")), func(c fiber.Ctx) error {
		fsc := backendfiber.FromContext(c)
		usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
		if _, err := fsc.Report(c.Context(), usage); err != nil {
			return err
		}
		return c.JSON(fiber.Map{"org": fsc.Principal.OrgID})
	})
	return app
}
```

Fiber differs in a few ways:

- **Streams.** Send a metered stream with `backendfiber.SendStreamWriter`
  rather than `c.SendStreamWriter`, so its usage is reported when the stream
  ends. With plain `c.SendStreamWriter` the meter has already ended by the
  time the writer runs, and usage added inside it is refused.
- **Body limit.** Fiber limits request bodies to 4 MiB by default and answers
  a larger one itself, before any middleware; raise `BodyLimit` if your routes
  accept more (the platform allows up to 10 MiB).
- **Errors.** A `*backend.Error` a handler returns is answered in the SDK's
  shape. Any other error goes to your app's `ErrorHandler`, unlike
  `fs.Handler` on `net/http`, which answers it `500 internal_error`.
- **Context.** Read the verified request with `backendfiber.FromContext(c)`.
  `backend.FromContext(c)` compiles but returns nil; pass it `c.Context()`.
- Mounting the middleware twice verifies a request once.

### Other frameworks

`fs.VerifyRequest(ctx, backend.Request{...})` is the framework-neutral call
every adapter is built on. Give it the method, the path and query exactly as
sent (not decoded), a header lookup, the raw body (or `BodyExempt` for a
content type `backend.BodyHashExempt` names), and optionally a
`backend.ResponseHeaders` so usage can ride the response. It returns the
verified `*backend.Context` or a `*backend.Error`. Then remove the request's
platform headers (`backend.IsPlatformHeader`), and tell the context how the
response went: `Finish()` when the handler has returned, and
`ResponseStarted()` when the response has begun but the handler keeps running.
After answering a request that did not verify, pass the error to
`fs.LogRefusal` so the reason is in your logs.

Before you read a body, call `fs.CheckSignature(ctx, &request)` with the same
`backend.Request`, its body still unset. It proves the signature from the
headers alone, so nothing is buffered for a sender without a valid one, and
`VerifyRequest` then does not repeat the work. `fs.VerifyHTTP` does both for a
`net/http` request.

Before you verify, check whether the request is a webhook: when
`fs.PublicPath(path) == backend.WebhookPath`, answer it with
`fs.HandleWebhook`. Compare the public path, not the path as received, which
still has the prefix `backend.WithBasePath` names.

### gRPC and Connect

Not supported as streams. The middleware reads a whole request body before the
handler runs, so a client-streaming or bidirectional call would wait for the
client to finish, and a refusal is a JSON body with an HTTP status, not a gRPC
status. A unary Connect call served over `net/http` verifies like any other
POST.

## Configuration

Every option is set in code. **Only the secret key comes from the
environment**: `backend.New` reads `FS_SECRET_KEY` (`backend.SecretKeyEnv`)
when `backend.WithSecretKey` is not given, and reads nothing else.

| Option                        | Type                                              | Default                          | Purpose                                                                         |
| ----------------------------- | ------------------------------------------------- | -------------------------------- | ------------------------------------------------------------------------------- |
| `WithSecretKey`               | `string`                                          | `FS_SECRET_KEY`                  | The business's secret key, `fsrt_live_…` or `fsrt_test_…`.                      |
| `WithAPIURL`                  | `string`                                          | the production Farther Shore API | The Farther Shore API. Set it only to test against another platform.            |
| `WithHTTPClient`              | `*http.Client`                                    | `http.DefaultClient`             | The client the SDK calls the Farther Shore API with.                            |
| `WithLogger`                  | `*slog.Logger`                                    | `slog.Default()`                 | Where the SDK logs. `nil` is a configuration error.                             |
| `WithNonceStore`              | `backend.NonceStore`                              | in memory, this process only     | Where accepted request ids are remembered, for replay protection.               |
| `WithBackend`                 | `string`                                          | the one the key selects          | Binds the client to one backend. Needs `WithEnvironment`.                       |
| `WithEnvironment`             | `EnvironmentSelector`                             | every environment the key serves | Limits the client to one environment.                                           |
| `WithBasePath`                | `string`                                          | none                             | The path of this backend's origin, such as `/api`, when your host passes it on. |
| `WithWebhookHandler`          | `WebhookEventType`, `WebhookHandler`              | none                             | Handles one event type.                                                         |
| `WithUnknownWebhookHandler`   | `WebhookHandler`                                  | none                             | Handles event types newer than this SDK.                                        |
| `WithWebhookStore`            | `backend.WebhookStore`                            | none: every delivery runs        | Remembers handled events across redeliveries.                                   |
| `WithRejectedWebhookHandler`  | `func(context.Context, WebhookRejection)`         | none                             | Observes deliveries that were refused.                                          |
| `WithDuplicateWebhookHandler` | `func(context.Context, string, WebhookEventType)` | none                             | Observes deliveries of an event already handled.                                |
| `WithTrustedRoots`            | `...PlatformRoot`                                 | `PinnedPlatformRoots()`          | Trusts a test platform's signatures instead. For tests only.                    |
| `WithInstanceID`              | `string`                                          | none                             | Names this process in the health status it reports.                             |

`backend.New` makes no network call and returns an `*backend.Error` for a
missing or malformed key (`missing_token`, `invalid_token`) or an option it
cannot honour (`invalid_configuration`). The client loads its configuration on
the first request and refreshes it when it goes stale. Call `fs.Ready(ctx)` at
startup to load it eagerly and fail fast on a rejected key; it stops waiting
when `ctx` ends.

**Checking your routes.** `fs.ReadyWithRoutes` does what `fs.Ready` does and
also compares the routes this process serves with the ones your business
declares. It confirms declared routes that were waiting for a backend to serve
them, and reports a difference to Farther Shore:

```go
report, err := fs.ReadyWithRoutes(ctx,
	backend.Route{Method: http.MethodPost, Path: "/v1/widgets"},
	backend.Route{Method: http.MethodGet, Path: "/v1/widgets/{id}"},
)
if err != nil {
	return err // the configuration did not load
}
if !report.InSync {
	slog.Warn("this process does not serve exactly the declared routes")
}
```

`http.ServeMux` cannot list its routes, so name them. With an adapter, pass
`backendgin.Routes(router)...` or `backendfiber.Routes(app)...`. A comparison
that could not be reported is in `report.ReportError` and never stops startup.

**Logging.** The SDK writes to the `*slog.Logger` you give it and never prints.
It logs at `Warn` when a request is refused (with its `code`, `reason` and
`message`), when a signed request names a route this backend does not serve,
when a stream meter is used on a route without post-stream billing, and when
usage could not be delivered after the response, once per request even if every
caller has stopped waiting. It logs at `Error` when a webhook handler or your
`backend.WebhookStore` failed.
Records carry `request_id`, `route_id`, `webhook_id`, `event_type` and `error`
attributes where they apply, and never a header's value, a key or a body.

**Timeouts and retries** are fixed. Usage delivered after the response is
retried up to three times (after 100, 250 and 500 ms, or as `Retry-After`
asks, up to 10 s) on a network error, `429` or `5xx`, with 10 s per attempt.
An accepted batch owns its delivery with a 70 s total timeout. Caller contexts
only bound how long Report waits; cancellation or a deadline does not discard
the batch. Shutdown waits for accepted batches, including their batching window.
Loading the configuration has a 10 s deadline. While the cached configuration is
still usable, a request waits at most 2 s for a refresh that is due, or that a
newer policy version asks for, and goes on with the cached one if it fails. After
a due refresh fails, the next attempt waits 30 s. The cached configuration stays
usable for 5 minutes after its refresh was due.

Two answers are never ignored this way: the platform rejects the secret key
(`invalid_token`), or answers for another deployment (`environment_mismatch`).
From then on every request is refused, even while the cached configuration is
fresh, until a load succeeds. Each request tries one.

## Errors

Every error the SDK returns is one of four types:

```
error
├── *backend.Error        a request is refused, or the client cannot start: Code, Status, Message
├── *backend.UsageError   usage passed to Report or a stream meter is malformed: Code, Message
├── *backend.ReportError  usage was well formed but not recorded: Transport, Reason, and the platform's
│                         own Code, Message and Status when it refused the delivery
└── *backend.WebhookVerificationError  VerifyWebhook did not accept a delivery: Reason, Detail
```

The first three have `Unwrap`, so `errors.Is` and `errors.As` reach the cause, such as a
network error or `context.DeadlineExceeded`. An `*backend.Error` also matches
another `*backend.Error` with the same code, so branch on a code with
`errors.Is`:

```go
if errors.Is(err, &backend.Error{Code: backend.ErrorCodePermissionDenied}) {
	// the caller lacks a permission
}
var refused *backend.Error
if errors.As(err, &refused) {
	log.Printf("refused: %s (%d)", refused.Code, refused.Status)
}
```

`backend.WriteError` (and `backendgin.Abort`, and the Fiber middleware) answers
an `*backend.Error` with its status and `{"error":"<code>"}`, a malformed JSON
body from `backend.DecodeJSON` with `400 invalid_json`, and anything else with
`500 internal_error` without exposing its message. `backend.StatusForCode`
returns a code's status. Every code is a `backend.ErrorCode` constant, named
`ErrorCode` plus the code in Go casing (`backend.ErrorCodeRouteUnknown`). The
same codes and statuses are used by every Farther Shore backend SDK.

A refused signature can say more in `Details["reason"]`, which is also in the
answer: `{"error":"unknown_key_id","reason":"key_not_authorized"}`. It is a
`backend.SignatureRefusalReason`:

| Reason                  | With code           | What to do                                                           |
| ----------------------- | ------------------- | -------------------------------------------------------------------- |
| `key_not_authorized`    | `unknown_key_id`    | The request is for another secret key. Check that yours is current.  |
| `unknown_platform_root` | `bad_signature`     | This release does not trust the signer. Upgrade the SDK.             |
| `certificate_expired`   | `expired_signature` | The signer's certificate is outside its validity. Check the clock.   |
| `certificate_invalid`   | `bad_signature`     | The signer's certificate is malformed or forged. Refuse and move on. |

| Code                          | Status | Meaning                                                                                |
| ----------------------------- | ------ | -------------------------------------------------------------------------------------- |
| `missing_signature`           | 401    | The request carries no gateway signature.                                              |
| `malformed_signature`         | 401    | A signature header is missing or cannot be decoded.                                    |
| `unknown_key_id`              | 401    | The request was signed for a secret key other than this one.                           |
| `jwks_unavailable`            | 401    | The client could not load its configuration.                                           |
| `bad_signature`               | 401    | The signature does not match: the request was changed, or the gateway did not sign it. |
| `body_hash_mismatch`          | 401    | The body is not the one the gateway signed, or could not be read.                      |
| `route_mismatch`              | 401    | The request is for another business or backend.                                        |
| `clock_skew`                  | 401    | Not returned since 0.5.0; see `expired_signature`.                                     |
| `expired_signature`           | 401    | The signature is older than 60 seconds, or from the future. Check the host's clock.    |
| `replayed_nonce`              | 401    | This exact request was already accepted, or the replay store failed.                   |
| `body_too_large`              | 413    | The body is over 10 MiB.                                                               |
| `environment_mismatch`        | 401    | The request is for an environment this client or key does not serve.                   |
| `environment_unknown`         | 401    | The signed environment is not one of the business's environments.                      |
| `missing_token`               | 401    | No secret key was given (returned by `New`).                                           |
| `invalid_token`               | 401    | The secret key is malformed, or the platform rejected it.                              |
| `context_unverified`          | 401    | No verified request: the middleware is not mounted, or the caller is invalid.          |
| `principal_required`          | 401    | The request is verified but carries no caller.                                         |
| `member_subject_required`     | 403    | The route is for members, and the caller is a service account.                         |
| `service_subject_required`    | 403    | The route is for service accounts, and the caller is a member.                         |
| `surface_not_allowed`         | 403    | The request came through a surface the route does not allow.                           |
| `route_unknown`               | 403    | Signed correctly, but this backend does not serve the route yet.                       |
| `permission_denied`           | 403    | The caller lacks a required permission.                                                |
| `invalid_json`                | 400    | The request body is not the JSON the handler expected.                                 |
| `internal_error`              | 500    | The handler returned an error that is not the SDK's own.                               |
| `webhook_secrets_unavailable` | 503    | Not returned since 0.5.0: webhooks need no signing secret.                             |
| `webhook_secret_missing`      | 503    | Not returned since 0.5.0: webhooks need no signing secret.                             |
| `method_not_allowed`          | 405    | A webhook delivery was not a `POST`.                                                   |
| `payload_too_large`           | 413    | A webhook body is over 1 MiB.                                                          |
| `raw_body_unavailable`        | 400    | The request or webhook body was read before the SDK saw it.                            |
| `invalid_envelope`            | 400    | A webhook body is not a valid event.                                                   |
| `business_mismatch`           | 401    | A webhook is for another business.                                                     |
| `store_unavailable`           | 503    | The `WebhookStore` failed, so the delivery is asked again later.                       |
| `in_flight`                   | 503    | Another delivery of the event is being handled.                                        |
| `handler_error`               | 500    | The webhook handler returned an error or panicked.                                     |
| `invalid_meter_key`           | none   | A `UsageError`: a meter, measure or dimension name is invalid.                         |
| `invalid_meter_value`         | none   | A `UsageError`: a value is negative, too large or inconsistent.                        |
| `invalid_units_consumed`      | none   | A `UsageError`: a `UnitsConsumed` key or amount is invalid.                            |
| `invalid_background_usage`    | none   | A `UsageError`: a `BackgroundUsage` field is missing or malformed.                     |
| `invalid_configuration`       | none   | Returned by `New` for an option it cannot honour.                                      |

## Testing

Package `backendtest` stands in for Farther Shore, so tests need no network
and no real key. Its `Platform` serves the configuration the client loads,
signs requests and webhooks the way Farther Shore does, and records usage. Each
platform signs under a root key of its own, and `platform.Client()` returns a
client that trusts it. A signature made by a test platform is refused by every
other client.

```go
func TestCreateWidget(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/widgets", fs.Handler(createWidget, backend.WithPermission("widgets:write")))
	router := fs.Middleware(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/widgets", strings.NewReader(`{"name":"a"}`))
	platform.Sign(req, backendtest.Member("org_1", "mem_1", "widgets:write"))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	usage, _ := backendtest.HeaderUsage(recorder.Header())
	if usage["widgets"]["created"] != 1 {
		t.Errorf("usage = %v", usage)
	}
}
```

- **Callers.** `backendtest.Member(org, member, permissions...)`,
  `backendtest.Service(org, serviceAccount, keyID, permissions...)`, or no
  option for a request with no caller.
- **Signing overrides.** `backendtest.At(time)`, `RequestID`, `Route`,
  `Backend`, `SignedBody` (a body changed after signing), `Environment(id)`,
  `Epoch(n)` (another version of the environment) and `ForSecretKey(key)` (a
  request signed for another secret key).
- **Environments.** Start the platform with `backendtest.WithPreview(id)` or
  `WithPreviewBranch(id, slug, branch)`; `ProductionOnly()` makes the key
  serve production alone. `platform.AddPreview(id)` adds one later.
- **Usage.** `backendtest.HeaderUsage(header)` reads usage that rode the
  response. `platform.Reports()` returns usage delivered after the response;
  `platform.FailNextReports(n)` and `platform.DelayReports(d)` inject failures
  and latency into that delivery.
- **Events.** Flush the client, then read the fake platform's tracked events.
  Each names its customer and, when a request tracked it, the request:

  ```go
  if err := fs.Flush(context.Background()); err != nil {
  	t.Fatal(err)
  }
  events := platform.Tracked()
  if len(events) != 1 || events[0].Name != "report.exported" || events[0].SubscriberID != "org_1" {
  	t.Errorf("tracked = %+v", events)
  }
  ```

- **Webhooks.** `platform.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data)`
  returns a signed delivery to serve through your router, with options such as
  `backendtest.WebhookID(id)` to model a redelivery and
  `backendtest.WebhookEnvironment(id)`. `platform.SignWebhook(req, body)` signs
  one you built by hand.
- **Your own client.** To build the client yourself, pass
  `backend.WithTrustedRoots(platform.Root())`,
  `backend.WithHTTPClient(platform.HTTPClient())`,
  `backend.WithAPIURL(platform.URL)` and
  `backend.WithSecretKey(backendtest.SecretKey)`.

## Concurrency and deployment

**Share one client.** A `*backend.Client` is safe for concurrent use. Create
it once at startup and pass it to every handler. Every method that does I/O
takes a `context.Context`.

**One large server.** Verification runs in parallel on every core. With its
configuration loaded, verifying a request waits on no shared lock and makes no
network call, except to refresh its configuration when it goes stale or when a
verified request names a new route, environment or policy version.

**Many replicas.** The client keeps nothing a replica cannot rebuild, so any
replica can serve any request and replicas can be added or stopped at any
time. Two things are per process unless you share them:

- **Replay protection.** Each signed request is accepted once. The default
  store remembers request ids in this process only, so a captured request
  could be replayed once against each other replica within its one-minute
  window. Pass a store every replica shares. It must remember each id for
  `backend.NonceRetention` (70 seconds: the 60-second window plus 5 seconds of
  clock difference on each side); a shorter retention reopens a replay window. If the store returns
  an error, the request is refused, never waved through.

  ```go
  type sharedNonces struct {
  	setIfAbsent func(ctx context.Context, key string, ttl time.Duration) (bool, error)
  }

  func (s sharedNonces) CheckAndRemember(ctx context.Context, id string) (bool, error) {
  	stored, err := s.setIfAbsent(ctx, "fs:nonce:"+id, backend.NonceRetention)
  	return !stored, err
  }
  ```

  Back `setIfAbsent` with your store's atomic set-if-absent with an expiry
  (for example `SET key 1 NX EX 70`), and pass the store with
  `backend.WithNonceStore`. `fs.ReplayProtection()` then returns
  `backend.ReplayModeShared` instead of `backend.ReplayModeSingleInstance`.

- **Webhook de-duplication.** Share a `backend.WebhookStore` the same way, or
  make handlers safe to repeat.

**Probes and shutdown.**

- Liveness: any route outside the middleware, such as `/healthz`.
- Readiness: call `fs.Ready(ctx)` or `fs.ReadyWithRoutes(ctx, routes...)` at
  startup. `fs.IsReady()` is true once the configuration has loaded. Until
  then the replica refuses every request.
- Shutdown: stop the HTTP server first (`server.Shutdown(ctx)`), then call
  `fs.Shutdown(ctx)`, which waits for usage and tracked events still being
  delivered. Give the process a termination grace period longer than that.
- `backend.WithInstanceID` names the replica in the health status it reports;
  a pod or host name is a good value.

### Functions and per-request hosts

Some hosts stop or freeze your process once the response is sent: a function
platform, or a container platform that only gives you CPU while a request is
being served. Nothing may be left running in the background there.

- **Usage reported before the response starts** rides the response headers
  and needs nothing more.
- **A streamed response** must end its meter before the handler returns.
  `End` waits for the delivery, and the detached context keeps it going when
  the caller has gone:

  ```go
  _, err := meter.End(context.WithoutCancel(r.Context()))
  ```

- **`fsc.Report` after the response has started** already waits for the
  delivery; give it a context that outlives the caller in the same way.
- **A tracked event** is sent in the background, which such a host cuts off.
  Flush before the handler returns, as below.
- **Anything else still being delivered**, such as a report made from a
  goroutine, is waited for by `fs.Flush` too. Defer it as the handler's first
  step, so a handler that fails still delivers what it tracked. It waits for
  what is being delivered when it is called, and never for what another
  request sends later. It does not wait for the response, so it is safe inside
  a handler. It leaves the client open for the next request, unlike
  `Shutdown`, and returns the context's error if the deadline comes first:

  ```go
  defer func() {
  	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
  	defer cancel()
  	if err := fs.Flush(ctx); err != nil {
  		log.Printf("usage or events still being delivered: %v", err)
  	}
  }()
  ```

- **Replay protection** is per process, so share a nonce store as described
  above: a host that starts a process per request remembers nothing.
- If the host puts an adapter between its event and `net/http`, check that the
  path and query reach your handler exactly as sent. The signature covers
  those bytes.

If your platform has a mode that keeps CPU available between requests, that
mode needs none of this.

## Versioning and support

The module follows [semantic versioning](https://semver.org). While it is below
`v1.0.0`, a minor release may break the API; every break is listed in
[CHANGELOG.md](CHANGELOG.md). The Gin and Fiber adapters are released with the
core under the same version. Fixes go to the newest minor release only.

The core module supports Go 1.24 and every newer release, and CI tests the
oldest and the newest. The adapters follow their frameworks' minimum, Go 1.26
today. Raising the minimum Go version is a minor release.

## Contributing, security and license

This repository is published from Farther Shore's main source tree, and each
release replaces its contents, so please open an issue rather than a pull
request. Do not report a suspected vulnerability in a public issue: report it
privately through this repository's Security tab.

The module keeps rules about its own shape, checked on every change by
`.golangci.yml` and `structure_test.go`: the core module imports the standard
library alone; the adapters use the public API alone; packages depend on each
other in one direction; every exported name is documented; the SDK reads no
environment variable but the secret key; and it never prints, panics or exits.

Released under the [MIT license](LICENSE).
