# Farther Shore Backend SDK for Go

[![Go Reference](https://pkg.go.dev/badge/github.com/farther-shore/backend-go.svg)](https://pkg.go.dev/github.com/farther-shore/backend-go)

The official Go SDK for backends that run behind [Farther Shore](https://farthershore.com).

Farther Shore's gateway authenticates your customers, enforces their plans and
forwards each request to your backend with a signature. This SDK does three
things on the receiving end:

- **Verifies** that every request came through the gateway and was not changed
  or replayed.
- **Identifies** the caller: which customer organization, and which member or
  service account.
- **Reports usage**, so the request is metered and billed.

The core has no dependencies outside the Go standard library and works with
`net/http` directly. [Gin](#gin) and [Fiber](#fiber) have their own adapters.

> This is the **backend** SDK: it runs inside your API, on your customers'
> requests. It is not a client for the Farther Shore management API.

## Contents

- [Installation](#installation)
- [Quick start](#quick-start)
- [The verified request](#the-verified-request)
- [Reporting usage](#reporting-usage)
- [Streaming responses](#streaming-responses)
- [Frameworks](#frameworks)
- [Webhooks](#webhooks)
- [Errors](#errors)
- [Testing](#testing)
- [Configuration](#configuration)
- [Concurrency and deployment](#concurrency-and-deployment)
- [Versioning](#versioning)

## Installation

```sh
go get github.com/farther-shore/backend-go
```

Requires Go 1.24 or later.

## Quick start

Set your business's secret key in the environment:

```sh
export FS_SECRET_KEY=fsrt_live_...
```

Wrap your router with the middleware, and your handlers with `fs.Handler`:

```go
package main

import (
	"encoding/json"
	"log"
	"net/http"

	backend "github.com/farther-shore/backend-go"
)

func main() {
	fs, err := backend.New() // reads FS_SECRET_KEY
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("POST /v1/widgets", fs.Handler(createWidget, backend.WithPermission("widgets:write")))

	log.Fatal(http.ListenAndServe(":3000", fs.Middleware(mux)))
}

func createWidget(fs *backend.Context, w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Name string `json:"name"`
	}
	if err := backend.DecodeJSON(r, &input); err != nil {
		return err
	}

	// ... create the widget for fs.Principal.OrgID ...

	if _, err := fs.Report(r.Context(), backend.Usage{
		Meter:  "widgets",
		Values: map[string]int64{"created": 1},
	}); err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(map[string]string{"org": fs.Principal.OrgID})
}
```

That is the whole integration. A request that did not come through the gateway
never reaches `createWidget`: the middleware answers it with `401` and
`{"error":"missing_signature"}`. There is no option to turn verification off.

## The verified request

`fs.Middleware` attaches a `*backend.Context` to every request it lets through.
Read it anywhere with `backend.FromContext(r.Context())`, or let `fs.Handler`
pass it to you.

| Field           | What it holds                                                                 |
| --------------- | ----------------------------------------------------------------------------- |
| `Principal`     | The caller: `OrgID` plus a member or service account. `nil` if there is none. |
| `Permissions`   | The caller's permissions.                                                     |
| `Environment`   | Which of your business's environments the request was made in.                |
| `RequestID`     | The request's id across the platform, for logs and support.                   |
| `SignedContext` | The subscription, plan and subscriber the request is served under.            |

A signed request can arrive with no caller. `fs.Handler` refuses those for you;
in a plain handler, say so yourself:

```go
fs, err := backend.RequirePrincipal(backend.FromContext(r.Context()))
if err != nil {
	backend.WriteError(w, err) // 401 {"error":"principal_required"}
	return
}
```

Narrow the caller when a route is only for people, or only for machines:

```go
member, err := backend.RequireMember(fs)   // member.MemberID
service, err := backend.RequireService(fs) // service.ServiceAccountID
```

The gateway has already enforced the permission each route declares. For finer
checks inside a handler:

```go
if err := backend.RequirePermission(fs, "reports:export"); err != nil {
	return err // 403 {"error":"permission_denied"}
}
if backend.HasPermission(fs, "reports:delete") {
	// show the delete button
}
```

A request with no permission set holds no permission. The SDK never treats a
missing set as "allow everything".

## Reporting usage

Report what the request measured, never what it costs. The platform prices it.

```go
_, err := fs.Report(r.Context(), backend.Usage{
	Meter:  "model_usage",
	Values: map[string]int64{"input_tokens": 1200, "output_tokens": 350},
	Dims:   map[string]string{"model": "fast"},
})
```

There is one call and you never choose how it travels:

- **Before the response starts**, usage is attached to the response as signed
  headers. The gateway reads and removes them. No network call is made.
- **After the response starts**, usage is delivered to Farther Shore with one
  call, retried on failure.

A request reports through exactly one of the two, so pass everything a request
used in a single `Report` call, or use the [stream meter](#streaming-responses).
A report made after the handler has returned, from a goroutine it started, is
delivered the second way.

An error means the usage was **not** recorded. `*backend.UsageError` says the
usage was malformed; `*backend.ReportError` says it was well formed but could
not be delivered.

For routes whose cost your backend computes, report consumption of your
business's usage unit as exact decimal strings:

```go
fs.Report(ctx, backend.Usage{UnitsConsumed: map[string]string{"credits": "7.5"}})
```

## Streaming responses

For a response produced over time, add to the request's stream meter as you
go:

```go
func complete(fs *backend.Context, w http.ResponseWriter, r *http.Request) error {
	meter := fs.MeterStream()
	flusher := http.NewResponseController(w)

	for token := range generate(r.Context()) {
		if err := meter.Add(backend.Usage{
			Meter:  "model_usage",
			Values: map[string]int64{"output_tokens": 1},
		}); err != nil {
			return err
		}
		fmt.Fprint(w, token)
		flusher.Flush()
	}
	return nil
}
```

When the handler returns, the middleware reports what was added. That includes
the case where the caller disconnects partway through: they are billed for what
they received. Delivery happens in the background so the response is not held
open; call `fs.Shutdown` when your server stops so nothing is lost.

`http.Flusher` and `http.Hijacker` keep working through the middleware, so
server-sent events and WebSocket upgrades are unaffected.

## Frameworks

Any router built on `net/http` works with the core module as shown above,
including the standard `ServeMux`, chi and gorilla/mux.

Gin and Fiber each have an adapter in its own module, so installing the core
never pulls in a framework you do not use.

### Gin

```sh
go get github.com/farther-shore/backend-go/gin
```

```go
import (
	backend "github.com/farther-shore/backend-go"
	backendgin "github.com/farther-shore/backend-go/gin"
)

router := gin.New()
router.Use(backendgin.Middleware(fs))

router.POST("/v1/widgets", backendgin.Require(backend.WithPermission("widgets:write")), func(c *gin.Context) {
	fsc := backendgin.FromContext(c)
	if _, err := fsc.Report(c.Request.Context(), backend.Usage{
		Meter: "widgets", Values: map[string]int64{"created": 1},
	}); err != nil {
		backendgin.Abort(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"org": fsc.Principal.OrgID})
})
```

Binding works as usual: the middleware leaves the body readable.

### Fiber

```sh
go get github.com/farther-shore/backend-go/fiber
```

For Fiber v3.

```go
import (
	backend "github.com/farther-shore/backend-go"
	backendfiber "github.com/farther-shore/backend-go/fiber"
)

app := fiber.New()
app.Use(backendfiber.Middleware(fs))

app.Post("/v1/widgets", backendfiber.Require(backend.WithPermission("widgets:write")), func(c fiber.Ctx) error {
	fsc := backendfiber.FromContext(c)
	if _, err := fsc.Report(c.Context(), backend.Usage{
		Meter: "widgets", Values: map[string]int64{"created": 1},
	}); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"org": fsc.Principal.OrgID})
})
```

Two things differ in Fiber:

- **Streaming.** Send a metered stream with `backendfiber.SendStreamWriter`
  rather than `c.SendStreamWriter`, so usage is reported when the stream ends.
- **Body size.** Fiber limits request bodies to 4 MiB by default and answers a
  larger one itself. Raise `BodyLimit` if your routes accept more; the platform
  allows up to 10 MiB.

### Other frameworks

`fs.VerifyRequest` is the framework-neutral entry point every adapter is built
on. Give it the method, the path and query exactly as sent, the headers and the
raw body.

Tell the returned context how the response is going, so usage always takes the
right route:

- `Finish()` when the handler has returned. It reports the stream meter, and
  usage reported later is delivered directly instead of being written to a
  response that has already gone.
- `ResponseStarted()` when the response has begun but the handler keeps
  running, as it does for a stream.

## Webhooks

Farther Shore tells your backend when something changes: a subscription is
canceled, a payment fails, a customer adds a member. Register a handler for the
events you care about when you create the client:

```go
fs, err := backend.New(
	backend.WithWebhookHandler(backend.EventSubscriptionCanceled,
		func(ctx context.Context, event *backend.WebhookEvent) error {
			var data backend.SubscriptionData
			if err := event.Decode(&data); err != nil {
				return err
			}
			return revokeAccess(ctx, data.SubscriptionID)
		}),
)
```

That is all. The middleware answers deliveries on `/_fs/webhooks` itself, so
there is no route to add and no signing secret to configure: the client loads
the secret with your secret key. Before a handler runs, the SDK has checked
that the delivery was signed by Farther Shore, is recent, and is for your
business and an environment your key serves.

| Event                                                                         | Data struct                 |
| ----------------------------------------------------------------------------- | --------------------------- |
| `subscription.created`, `subscription.updated`, `subscription.canceled`       | `SubscriptionData`          |
| `payment.succeeded`, `payment.failed`                                         | `PaymentData`               |
| `entitlement.changed`                                                         | `EntitlementChangedData`    |
| `usage.threshold_reached`                                                     | `UsageThresholdReachedData` |
| `balance.low`, `balance.exhausted`                                            | `BalanceData`               |
| `customer.created`, `customer.deleted`                                        | `CustomerData`              |
| `customer.member.added`, `customer.member.updated`, `customer.member.removed` | `CustomerMemberData`        |
| `webhook.test`                                                                | `WebhookTestData`           |

Returning an error answers the delivery with `500`, and Farther Shore sends it
again later. Events with no handler are acknowledged and ignored.

**A delivery can arrive more than once.** Make handlers safe to repeat, or give
the client a `WebhookStore` backed by storage your replicas share, and a
redelivered event is acknowledged without running its handler again:

```go
backend.New(backend.WithWebhookStore(store))
```

In tests, `platform.Webhook(eventType, data)` builds a signed delivery:

```go
req := platform.Webhook(backend.EventSubscriptionCanceled, map[string]any{"subscriptionId": "sub_1"})
recorder := httptest.NewRecorder()
router.ServeHTTP(recorder, req)
```

## Errors

Every refusal is a `*backend.Error` with a stable `Code` and the HTTP `Status`
to answer with. `backend.WriteError` writes it as `{"error":"<code>"}`.

```go
var refused *backend.Error
if errors.As(err, &refused) && refused.Code == backend.CodePermissionDenied {
	// ...
}
```

| Code                                                        | Status | Meaning                                                          |
| ----------------------------------------------------------- | ------ | ---------------------------------------------------------------- |
| `missing_signature`, `malformed_signature`, `bad_signature` | 401    | The request did not come through the gateway, or was changed.    |
| `body_hash_mismatch`                                        | 401    | The body is not the one the gateway signed.                      |
| `expired_signature`, `clock_skew`                           | 401    | The signature is too old. Check the host's clock.                |
| `replayed_nonce`                                            | 401    | This exact request was already accepted once.                    |
| `route_mismatch`, `environment_mismatch`                    | 401    | The request is for another business, backend or environment.     |
| `invalid_token`, `missing_token`                            | 401    | The secret key is missing or was rejected.                       |
| `principal_required`                                        | 401    | The request is verified but has no caller.                       |
| `permission_denied`                                         | 403    | The caller lacks a permission.                                   |
| `member_subject_required`, `service_subject_required`       | 403    | The route is for the other kind of caller.                       |
| `route_unknown`                                             | 403    | Signed correctly, but this backend does not serve the route yet. |
| `body_too_large`                                            | 413    | The body is over 10 MiB.                                         |

## Testing

`backendtest` stands in for Farther Shore, so your tests need no network and no
real key. It signs requests the way the gateway does and shows you the usage
your handlers reported.

```go
func TestCreateWidget(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	router := newRouter(platform.Client())

	req := httptest.NewRequest("POST", "/v1/widgets", strings.NewReader(`{"name":"a"}`))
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

Sign as a service account with `backendtest.Service`, or with no caller by
passing no option. `platform.Reports()` returns usage delivered after a
response started. To test preview environments, start the platform with
`backendtest.WithPreview("env_id")` and sign with `backendtest.Environment`.

## Configuration

`backend.New()` needs only the secret key. Everything else is optional.

| Option                                            | Default                        | Purpose                                                 |
| ------------------------------------------------- | ------------------------------ | ------------------------------------------------------- |
| `WithSecretKey`                                   | `FS_SECRET_KEY`                | The business's secret key.                              |
| `WithAPIURL`                                      | `FS_CORE_URL`, then production | The Farther Shore API. Set only for non-production use. |
| `WithHTTPClient`                                  | `http.DefaultClient`           | The client used to call the Farther Shore API.          |
| `WithNonceStore`                                  | in memory                      | Where accepted request ids are remembered.              |
| `WithWebhookHandler`, `WithUnknownWebhookHandler` | none                           | Handle webhook events.                                  |
| `WithWebhookStore`                                | none                           | Remember handled webhook events across redeliveries.    |
| `WithWebhookSecrets`                              | loaded with the secret key     | Verify webhooks with explicit signing secrets.          |
| `WithLogger`                                      | the standard logger            | Where warnings go.                                      |
| `WithInstanceID`                                  | none                           | Names this process in the health status it reports.     |

`New` makes no network call. The client loads its configuration on the first
request and refreshes it when it goes stale. Call `fs.Ready(ctx)` at startup to
load it eagerly and fail fast on a bad key, and `fs.Shutdown(ctx)` after your
HTTP server has stopped.

Once its configuration is loaded, verifying a request makes no network call.

## Concurrency and deployment

Create one client and share it. It is safe for concurrent use, and works the
same on one large server and across many small replicas.

### One large server

Request verification runs in parallel on every core. Once the client has
loaded its configuration, verifying a request makes no network call and waits
on no shared lock: the configuration and the gateway's keys are read without
locking, and replay protection is split so requests on different cores rarely
touch the same data. On a 14-core laptop, verification costs about 40 µs of
CPU per request, nearly all of it the signature check.

### Many replicas

The client keeps nothing a replica cannot rebuild, so any replica can serve
any request, and replicas can be added or stopped at any time. Each replica
loads its own configuration; there is no leader and nothing to coordinate.

Two things are per-process unless you share them:

- **Replay protection.** A signed request is accepted once. By default each
  process remembers the request ids it has seen, which stops a replay against
  that replica but not against another one. Share that memory so a replayed
  request is refused everywhere:

  ```go
  type redisNonces struct{ client *redis.Client }

  func (s redisNonces) CheckAndRemember(ctx context.Context, id string) (bool, error) {
  	stored, err := s.client.SetNX(ctx, "fs:nonce:"+id, 1, 305*time.Second).Result()
  	return !stored, err
  }

  fs, err := backend.New(backend.WithNonceStore(redisNonces{client}))
  ```

  If the store returns an error the request is refused, never waved through.

- **Webhook de-duplication.** Farther Shore may deliver an event more than
  once, and a redelivery may reach a different replica. Make handlers safe to
  repeat, or share a `WebhookStore` the same way.

### Probes and shutdown

- **Liveness:** any route outside the middleware, such as a `/healthz` you
  define.
- **Readiness:** `fs.IsReady()` is true once the configuration has loaded.
  Until then the replica refuses every request, so keep it out of rotation.
- **Shutdown:** stop your HTTP server first, then call `fs.Shutdown(ctx)`,
  which waits for usage still being delivered. Give the pod a termination
  grace period longer than that.
- **Instance name:** `backend.WithInstanceID` names the replica in the health
  status it reports; the pod name is a good value.

## Versioning

This module follows [semantic versioning](https://semver.org). While it is
below `v1.0.0`, a minor release may include breaking changes; they are called
out in the release notes. The Gin and Fiber adapters are released together with
the core, under the same version number.

## Resources

- [API reference](https://pkg.go.dev/github.com/farther-shore/backend-go)
- [Farther Shore documentation](https://docs.farthershore.com)
- [Go API template](https://github.com/farther-shore/api-template-go)

## Contributing

This repository is published from Farther Shore's main source tree, and each
release replaces its contents. Please open an issue rather than a pull request.

The module keeps a few rules about its own shape, checked on every change by
`.golangci.yml` and `structure_test.go`:

- The core module imports only the Go standard library.
- The Gin and Fiber adapters are built on the public API alone, the same one
  you would use to support another framework.
- Packages depend on each other in one direction, listed in one table.
- Every exported name is documented, and no source file outgrows one sitting.
- The library never prints, panics or exits; it returns errors and logs through
  the logger you give it.

## License

[MIT](LICENSE)
