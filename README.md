# Farther Shore Backend SDK for Go

> [!WARNING]
> **Currently broken — not suitable for production use yet.** This SDK has not yet been updated for Farther Shore's platform signatures v2 cutover and will reject live gateway requests and webhooks. Use [`@farthershore/backend`](https://www.npmjs.com/package/@farthershore/backend) (`0.32.0+`) for production backends until v2 support lands here.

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

Terminal post-stream delivery failures emit one warning through the client logger, even when every waiting caller has cancelled. Warnings identify the lane and error code and omit request bodies.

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
- **Gin adapter:** Go 1.26 or later, with Gin 1.12 or later.
- **Fiber adapter:** Go 1.26 or later, with Fiber v3.

Any router built on `net/http` works with the core module alone, including the
standard `ServeMux`, chi and gorilla/mux.

## Installation

In a project that uses Go modules:

```sh
go get github.com/farther-shore/backend-go
```

The package is named `backend`. Import it under that name:

```go
import backend "github.com/farther-shore/backend-go"
```

Add an adapter only if you use its framework:

```sh
go get github.com/farther-shore/backend-go/gin    # package backendgin
go get github.com/farther-shore/backend-go/fiber  # package backendfiber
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
`{"error":"missing_signature"}`. Verification cannot be turned off.

## The verified request

`fs.Middleware` verifies every request and attaches a `*backend.Context` to
each one it lets through. Read it with `backend.FromContext(r.Context())`, or
wrap a handler with `fs.Handler` to receive it as an argument.

| Field           | What it holds                                                                    |
| --------------- | -------------------------------------------------------------------------------- |
| `Principal`     | The caller: `OrgID` plus one `Subject`, a member or a service account. Or `nil`. |
| `Permissions`   | The caller's permissions. `nil` holds no permission.                             |
| `Roles`         | The caller's role keys, for display and audit.                                   |
| `Environment`   | The environment the request was made in.                                         |
| `RequestID`     | The request's id across the platform, for logs and support.                      |
| `RouteID`       | The route the gateway matched.                                                   |
| `SignedContext` | The subscription, plan and subscriber the request is served under.               |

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

To limit a client to some environments, pass `backend.WithEnvironments` one or
more of `backend.Production()`, `backend.Preview(slugOrID)` and
`backend.AllPreviews()`. A request or webhook for any other environment is
refused with `environment_mismatch` and never reaches a handler. The limit can
only narrow what the secret key serves.

```go
fs, err := backend.New(backend.WithEnvironments(backend.Production()))
```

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
  a goroutine that outlives the handler, usage is delivered with one call,
  retried on failure. Delivery stops at `ctx`'s deadline, but not when `ctx` is
  merely cancelled: a caller that disconnects is still billed.

A request reports through exactly one of the two, so pass everything a request
used to a single `Report` call, or use the stream meter. An error means the
usage was **not** recorded: a `*backend.UsageError` means it was malformed, and
a `*backend.ReportError` means it was well formed but not delivered.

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
`http.Hijacker` keep working through the middleware, so server-sent events and
WebSocket upgrades are unaffected.

### Units only

For a route whose cost your backend computes, report consumption of your
business's usage unit as exact decimal strings, with no meter:

```go
_, err := fsc.Report(r.Context(), backend.Usage{UnitsConsumed: map[string]string{"credits": "7.5"}})
```

### Background usage: no request

> **Not available yet.** This SDK does not yet read the report address from a
> verified request, so its reports cannot reach the platform. Background usage
> reporting works only in the Node SDK for now.

Some usage has no request behind it: a running sandbox, stored data, a nightly
job. Declare it in your business with `fs.backgroundUsage()`, save the
customer's `SubscriberID` and the report address when they start the work, and
report while it runs:

```go
minute := time.Now().Truncate(time.Minute)
result, err := client.ReportBackgroundUsage(ctx, backend.BackgroundUsage{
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

`ReportURL` is the report address of one of the customer's requests. The amount
is what `Report` takes: units, a measurement, or both. It is drawn from the same
balance and counted against the same limits as the customer's requests. The work
has already happened, so a report is counted even when nothing is left, and
`Stop` tells you to end the work. `StopReason` is a
`backend.BackgroundUsageStopReason`. The work can only stop when a report is
answered, so report often. Report within 7 days of `OccurredAt`; the same
`EventID` counts once. When a `*ReportError` has `Status` 0, 429 or 5xx, send
the report again. Any other status is a refusal: keep the report and fix its
cause first.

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
itself, so there is no route to add and no signing secret to configure: the
client loads the signing secret with your secret key. It reads the raw body
before any framework parses it, then checks that the delivery was signed by
Farther Shore within the last five minutes, and that it is for your business
and for an environment your key serves. Only then does a handler run.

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

**A delivery can arrive more than once,** and a redelivery can reach another
replica. Make handlers safe to repeat, or give the client a
`backend.WebhookStore` backed by storage your replicas share: a redelivered
event is then acknowledged as `duplicate` without running its handler again.

```go
fs, err := backend.New(backend.WithWebhookStore(store))
```

In tests, `platform.Webhook(eventType, data)` builds a signed delivery. See
[Testing](#testing).

## Frameworks

### net/http

The [quick start](#quick-start) is the `net/http` integration. Mount
`fs.Middleware` once, outside every route the gateway calls, so it also covers
requests that match no route.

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

Two things differ in Fiber. Send a metered stream with
`backendfiber.SendStreamWriter` rather than `c.SendStreamWriter`, so its usage
is reported when the stream ends. And Fiber limits request bodies to 4 MiB by
default and answers a larger one itself; raise `BodyLimit` if your routes
accept more (the platform allows up to 10 MiB).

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
Answer `backend.WebhookPath` with `fs.HandleWebhook`.

## Configuration

Every option is set in code. **Only the secret key comes from the
environment**: `backend.New` reads `FS_SECRET_KEY` (`backend.SecretKeyEnv`)
when `backend.WithSecretKey` is not given, and reads nothing else.

| Option                      | Type                                 | Default                          | Purpose                                                              |
| --------------------------- | ------------------------------------ | -------------------------------- | -------------------------------------------------------------------- |
| `WithSecretKey`             | `string`                             | `FS_SECRET_KEY`                  | The business's secret key, `fsrt_live_…` or `fsrt_test_…`.           |
| `WithAPIURL`                | `string`                             | the production Farther Shore API | The Farther Shore API. Set it only to test against another platform. |
| `WithHTTPClient`            | `*http.Client`                       | `http.DefaultClient`             | The client the SDK calls the Farther Shore API with.                 |
| `WithLogger`                | `*slog.Logger`                       | `slog.Default()`                 | Where the SDK logs. `nil` is a configuration error.                  |
| `WithNonceStore`            | `backend.NonceStore`                 | in memory, this process only     | Where accepted request ids are remembered, for replay protection.    |
| `WithEnvironments`          | `...EnvironmentSelector`             | every environment the key serves | Limits the client to some environments.                              |
| `WithWebhookHandler`        | `WebhookEventType`, `WebhookHandler` | none                             | Handles one event type.                                              |
| `WithUnknownWebhookHandler` | `WebhookHandler`                     | none                             | Handles event types newer than this SDK.                             |
| `WithWebhookStore`          | `backend.WebhookStore`               | none: every delivery runs        | Remembers handled events across redeliveries.                        |
| `WithWebhookSecrets`        | `...string`                          | loaded with the secret key       | Verifies webhooks with explicit signing secrets instead.             |
| `WithInstanceID`            | `string`                             | none                             | Names this process in the health status it reports.                  |

`backend.New` makes no network call and returns an `*backend.Error` for a
missing or malformed key (`missing_token`, `invalid_token`) or an option it
cannot honour (`invalid_configuration`). The client loads its configuration on
the first request and refreshes it when it goes stale. Call `fs.Ready(ctx)` at
startup to load it eagerly and fail fast on a rejected key.

**Logging.** The SDK writes to the `*slog.Logger` you give it and never prints.
It logs at `Warn` when a signed request names a route this backend does not
serve and when a stream meter is used on a route without post-stream billing,
and at `Error` when usage could not be delivered after the response or a
webhook handler failed. Records carry `request_id`, `route_id`, `webhook_id`,
`event_type` and `error` attributes where they apply.

**Timeouts and retries** are fixed. Usage delivered after the response is
retried up to three times (after 100, 250 and 500 ms, or as `Retry-After`
asks, up to 10 s) on a network error, `429` or `5xx`, with 10 s per attempt.
An accepted batch owns its delivery with a 70 s total timeout. Caller contexts
only bound how long Report waits; cancellation or a deadline does not discard
the batch. Shutdown waits for accepted batches, including their batching window.
Loading the configuration has a 10 s deadline, the gateway's public keys 5 s,
and the webhook signing secrets 5 s.

## Errors

Every error the SDK returns is one of three types:

```
error
├── *backend.Error        a request is refused, or the client cannot start: Code, Status, Message
├── *backend.UsageError   usage passed to Report or a stream meter is malformed: Code, Message
└── *backend.ReportError  usage was well formed but not recorded: Transport, Reason, and the platform's
                          own Code, Message and Status when it refused the delivery
```

Each has `Unwrap`, so `errors.Is` and `errors.As` reach the cause, such as a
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

| Code                          | Status | Meaning                                                                       |
| ----------------------------- | ------ | ----------------------------------------------------------------------------- |
| `missing_signature`           | 401    | The request carries no gateway signature.                                     |
| `malformed_signature`         | 401    | A signature header is missing or cannot be decoded.                           |
| `unknown_key_id`              | 401    | The request was signed with a key the gateway does not publish.               |
| `jwks_unavailable`            | 401    | The client could not load its configuration or the gateway's public keys.     |
| `bad_signature`               | 401    | The signature does not match: the request was changed after signing.          |
| `body_hash_mismatch`          | 401    | The body is not the one the gateway signed, or could not be read.             |
| `route_mismatch`              | 401    | The request is for another business or backend.                               |
| `clock_skew`                  | 401    | The signature is just outside the window. Check the host's clock.             |
| `expired_signature`           | 401    | The signature is older than five minutes.                                     |
| `replayed_nonce`              | 401    | This exact request was already accepted, or the replay store failed.          |
| `body_too_large`              | 413    | The body is over 10 MiB.                                                      |
| `environment_mismatch`        | 401    | The request is for an environment this client or key does not serve.          |
| `environment_unknown`         | 401    | The signed environment is not one of the business's environments.             |
| `missing_token`               | 401    | No secret key was given (returned by `New`).                                  |
| `invalid_token`               | 401    | The secret key is malformed, or the platform rejected it.                     |
| `context_unverified`          | 401    | No verified request: the middleware is not mounted, or the caller is invalid. |
| `principal_required`          | 401    | The request is verified but carries no caller.                                |
| `member_subject_required`     | 403    | The route is for members, and the caller is a service account.                |
| `service_subject_required`    | 403    | The route is for service accounts, and the caller is a member.                |
| `surface_not_allowed`         | 403    | The request came through a surface the route does not allow.                  |
| `route_unknown`               | 403    | Signed correctly, but this backend does not serve the route yet.              |
| `permission_denied`           | 403    | The caller lacks a required permission.                                       |
| `invalid_json`                | 400    | The request body is not the JSON the handler expected.                        |
| `internal_error`              | 500    | The handler returned an error that is not the SDK's own.                      |
| `webhook_secrets_unavailable` | 503    | The webhook signing secrets could not be loaded.                              |
| `webhook_secret_missing`      | 503    | No webhook signing secret covers this key.                                    |
| `method_not_allowed`          | 405    | A webhook delivery was not a `POST`.                                          |
| `payload_too_large`           | 413    | A webhook body is over 1 MiB.                                                 |
| `raw_body_unavailable`        | 400    | A webhook body could not be read.                                             |
| `invalid_envelope`            | 400    | A webhook body is not a valid event.                                          |
| `business_mismatch`           | 401    | A webhook is for another business.                                            |
| `store_unavailable`           | 503    | The `WebhookStore` failed, so the delivery is asked again later.              |
| `in_flight`                   | 503    | Another delivery of the event is being handled.                               |
| `handler_error`               | 500    | The webhook handler returned an error or panicked.                            |
| `invalid_meter_key`           | none   | A `UsageError`: a meter, measure or dimension name is invalid.                |
| `invalid_meter_value`         | none   | A `UsageError`: a value is negative, too large or inconsistent.               |
| `invalid_units_consumed`      | none   | A `UsageError`: a `UnitsConsumed` key or amount is invalid.                   |
| `invalid_background_usage`    | none   | A `UsageError`: a `BackgroundUsage` field is missing or malformed.            |
| `invalid_configuration`       | none   | Returned by `New` for an option it cannot honour.                             |

## Testing

Package `backendtest` stands in for Farther Shore, so tests need no network
and no real key. Its `Platform` serves the configuration and keys the client
loads, signs requests the way the gateway does, builds signed webhooks, and
records usage.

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
  `SignedBody` (a body changed after signing) and `Environment(id)`.
- **Environments.** Start the platform with `backendtest.WithPreview(id)` or
  `WithPreviewBranch(id, slug, branch)`; `ProductionOnly()` makes the key
  serve production alone.
- **Usage.** `backendtest.HeaderUsage(header)` reads usage that rode the
  response. `platform.Reports()` returns usage delivered after the response;
  `platform.FailNextReports(n)` and `platform.DelayReports(d)` inject failures
  and latency into that delivery.
- **Webhooks.** `platform.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data)`
  returns a signed delivery to serve through your router, with options such as
  `backendtest.WebhookID(id)` to model a redelivery and
  `backendtest.WebhookEnvironment(id)`. `backendtest.SignWebhook` signs one by
  hand.

## Concurrency and deployment

**Share one client.** A `*backend.Client` is safe for concurrent use. Create
it once at startup and pass it to every handler. Every method that does I/O
takes a `context.Context`.

**One large server.** Verification runs in parallel on every core. With its
configuration loaded, verifying a request waits on no shared lock and makes no
network call, except to refresh after a new route, environment or policy
version appears, and to refresh the gateway's public keys every five minutes.

**Many replicas.** The client keeps nothing a replica cannot rebuild, so any
replica can serve any request and replicas can be added or stopped at any
time. Two things are per process unless you share them:

- **Replay protection.** Each signed request is accepted once. The default
  store remembers request ids in this process only, so a captured request
  could be replayed once against each other replica within its five-minute
  window. Pass a store every replica shares. It must remember each id for
  `backend.NonceRetention` (605 seconds: two replay windows plus the clock-skew
  allowance); a shorter retention reopens a replay window. If the store returns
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
  (for example `SET key 1 NX EX 605`), and pass the store with
  `backend.WithNonceStore`. `fs.ReplayProtection()` then returns
  `backend.ReplayModeShared` instead of `backend.ReplayModeSingleInstance`.

- **Webhook de-duplication.** Share a `backend.WebhookStore` the same way, or
  make handlers safe to repeat.

**Probes and shutdown.**

- Liveness: any route outside the middleware, such as `/healthz`.
- Readiness: `fs.IsReady()` is true once the configuration has loaded. Until
  then the replica refuses every request.
- Shutdown: stop the HTTP server first (`server.Shutdown(ctx)`), then call
  `fs.Shutdown(ctx)`, which waits for usage still being delivered. Give the
  process a termination grace period longer than that.
- `backend.WithInstanceID` names the replica in the health status it reports;
  a pod or host name is a good value.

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
