# Farther Shore Backend SDK for Go

[![Go Reference](https://pkg.go.dev/badge/github.com/farther-shore/backend-go.svg)](https://pkg.go.dev/github.com/farther-shore/backend-go)
[![Build Status](https://github.com/farther-shore/backend-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/farther-shore/backend-go/actions/workflows/ci.yml?query=branch%3Amain)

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

- [Requirements](#requirements)
- [Installation](#installation)
- [Documentation](#documentation)
- [Quick start](#quick-start)
- [The verified request](#the-verified-request)
- [Environments and databases](#environments-and-databases)
- [Reporting usage](#reporting-usage)
- [Streaming responses](#streaming-responses)
- [Frameworks](#frameworks)
- [Webhooks](#webhooks)
- [Errors](#errors)
- [Testing](#testing)
- [Configuration](#configuration)
- [Concurrency and deployment](#concurrency-and-deployment)
- [Versioning](#versioning)

## Requirements

Go 1.24 or later. Every change is tested on Go 1.24 and on the newest Go
release.

## Installation

Make sure your project uses Go modules (it has a `go.mod` file in its root),
then add the SDK:

```sh
go get github.com/farther-shore/backend-go
```

and import it:

```go
import backend "github.com/farther-shore/backend-go"
```

## Documentation

- The [Go backend guide](https://docs.farthershore.com/backend/go) walks
  through a service from install to deploy.
- The [Go reference](https://pkg.go.dev/github.com/farther-shore/backend-go)
  documents every exported name.
- The [Go API template](https://github.com/farther-shore/api-template-go) is a
  complete service to start from.

The rest of this page covers the SDK feature by feature.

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

## Environments and databases

One process with one secret key can serve production and every preview
environment. Each verified request says which environment it was made in:

| Field          | Production     | Preview                                      |
| -------------- | -------------- | -------------------------------------------- |
| `ID`           | `nil`          | The environment's stable id.                 |
| `Slug`         | `"production"` | The environment's slug.                      |
| `Name`         | `"production"` | The environment's name.                      |
| `Kind`         | `"production"` | `"preview"`.                                 |
| `Branch`       | `nil`          | The git branch, or `nil` when none is known. |
| `IsProduction` | `true`         | `false`.                                     |

It is set on every verified request, including one with no caller, and on
every webhook event as `event.Environment`. It comes from the signed request,
so it can be trusted to choose where data lives.

A key that serves every environment accepts all of them. A key limited to
production, or to particular environments, refuses a request or webhook for
any other with `environment_mismatch`.

### Serve one environment, or several

A client serves every environment its secret key serves unless you limit it
when you create it. Pass `backend.WithEnvironments` one or more of
`backend.Production()`, `backend.Preview(name)` and `backend.AllPreviews()`:

```go
package main

import (
	"log"

	backend "github.com/farther-shore/backend-go"
)

func main() {
	// Every environment the secret key serves. This is the default.
	everything, err := backend.New()
	if err != nil {
		log.Fatal(err)
	}

	// Production only.
	production, err := backend.New(backend.WithEnvironments(backend.Production()))
	if err != nil {
		log.Fatal(err)
	}

	// One preview, by its slug or its id.
	preview, err := backend.New(backend.WithEnvironments(backend.Preview("pr-41")))
	if err != nil {
		log.Fatal(err)
	}

	// Every preview, and never production.
	previews, err := backend.New(backend.WithEnvironments(backend.AllPreviews()))
	if err != nil {
		log.Fatal(err)
	}

	_, _, _, _ = everything, production, preview, previews
}
```

A request or webhook for an environment outside the limit is refused with
`environment_mismatch`, exactly as one outside the key's own scope is, and
never reaches your handler. The limit only narrows: it cannot make a client
serve an environment its key does not. `backend.New` returns an error for a
limit that selects nothing, such as no selectors or a preview with no name.

Leave it out when one deployment serves production and every preview. Set it
when each environment has its own deployment, so a deployment can never
answer for another environment even if a request is routed to it by mistake.

### One database per environment

Give each preview its own database or database branch, keep the connection
strings in your host's secrets, and choose the pool per request. With
[Supabase branches](https://supabase.com/docs/guides/deployment/branching),
map each environment's slug to its connection string:

```go
package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	backend "github.com/farther-shore/backend-go"
)

// Databases hands out one connection pool per environment.
type Databases struct {
	urls  map[string]string
	mu    sync.Mutex
	pools map[string]*sql.DB
}

// Open reads DATABASE_URLS_JSON: a JSON object from environment slug to
// connection string, with production under "production".
func Open() (*Databases, error) {
	urls := map[string]string{}
	if err := json.Unmarshal([]byte(os.Getenv("DATABASE_URLS_JSON")), &urls); err != nil {
		return nil, fmt.Errorf("DATABASE_URLS_JSON: %w", err)
	}
	return &Databases{urls: urls, pools: map[string]*sql.DB{}}, nil
}

// For returns the pool for a verified environment. An environment with no
// connection string is an error: it never falls back to another database.
func (d *Databases) For(environment backend.Environment) (*sql.DB, error) {
	url, ok := d.urls[environment.Slug]
	if !ok || url == "" {
		return nil, fmt.Errorf("database not configured: %s", environment.Slug)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if pool, ok := d.pools[environment.Slug]; ok {
		return pool, nil
	}
	pool, err := sql.Open("pgx", url)
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(5)
	d.pools[environment.Slug] = pool
	return pool, nil
}
```

Import the `database/sql` driver for your database, such as `pgx`, alongside it, and call
`databases.For(fs.Environment)` inside each handler and
`databases.For(event.Environment)` inside each webhook handler.

With [Neon branches](https://neon.com/docs/introduction/branching), which
follow your git branches, look the connection string up by the verified
branch name instead of the slug:

```go
package storage

import (
	"fmt"

	backend "github.com/farther-shore/backend-go"
)

// branchKey is the key to look up in NEON_BRANCH_URLS_JSON: "production" for
// production, and the verified git branch for a preview.
func branchKey(environment backend.Environment) (string, error) {
	if environment.IsProduction {
		return "production", nil
	}
	if environment.Branch == nil || *environment.Branch == "" {
		return "", fmt.Errorf("no branch known for %s", environment.Slug)
	}
	return *environment.Branch, nil
}
```

Three rules keep environments apart:

- Never keep a "current database" in a package variable. Choose it from the
  environment of the request or event in hand.
- A missing connection string is an error. Production never falls back to a
  preview database, and a preview never falls back to production.
- Keep filtering by `fs.Principal.OrgID` inside each database. Separate
  environments do not replace separating customers.

The SDK does not create, copy or delete databases or branches. In tests,
`backendtest.WithPreviewBranch(id, slug, branch)` adds a preview with its own
slug and branch, and `backendtest.Environment(id)` and
`backendtest.WebhookEnvironment(id)` sign for it.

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
`backendtest.WithPreview("env_id")`, or `backendtest.WithPreviewBranch` for a
preview with its own slug and branch, and sign with `backendtest.Environment`.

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
| `WithEnvironments`                                | every one the key serves       | Limits the client to some environments.                 |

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
