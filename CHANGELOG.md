# Changelog

All notable changes to this module. It follows
[semantic versioning](https://semver.org); below `v1.0.0` a minor release may
break the API, and every break is listed here.

## [Unreleased]

## [0.6.1] - 2026-12-29

- The `gin` and `fiber` modules require `golang.org/x/net` v0.64.0, which fixes
  two ways a request could use excessive CPU (GO-2026-7051, GO-2026-7052).
- The `gin` module requires Gin 1.13. Gin's own release notes list what changes
  for your router, such as `Any` now also matching the `QUERY` method.

## [0.6.0] - 2026-12-28

- `Usage.Properties` takes up to three values that describe a measurement for
  analytics: booleans, or text of up to 64 bytes on one line. They are never
  rated and need no declaration. One that cannot be stored is left out with a
  logged warning, and so are the properties of a report with no measurement.
- Usage reported after the response has started names the request's customer,
  route and plan, and when it was reported, so it appears in analytics like
  usage reported before it, on the right day even when it is retried.
- `Context.Track` records that something happened for the request's customer,
  for analytics: `fsc.Track("report.exported", properties)`. Events are never
  billed and need no declaration. An event keeps up to 8 properties (numbers,
  bools and text of up to 64 bytes on one line). It returns nothing and never
  fails the request: what cannot be recorded is left out with a logged warning.
- The SDK sends a tracked event to Farther Shore in the background, on a call
  of its own. Your response never waits for it, and nothing about the response
  changes it: an event tracked by a handler that then fails, or after the
  response has started, is sent all the same. The usage of a failed request is
  not billed, as before.
- An event that is not recorded is one logged warning that names it, whatever
  the reason: `track("report.exported") was not recorded: <reason>`. That
  covers a name or time that is not valid, a request that names no customer, a
  refusal by the platform and a platform out of reach. A warning prints a
  name of yours in quotes, on one line, and cut to its first 64 characters.
- `Flush` and `Shutdown` wait for tracked events still being sent, and for the
  warning of one that failed. On a host that freezes your code once it has
  answered, defer a flush in the handler, so a handler that fails still
  delivers what it tracked: `Flush` does not wait for the response, so it is
  safe there.
- `Client.Track` records an `AnalyticsEvent` that no request caused, for the
  customer and report address saved from one of their requests. It never
  fails the job either, and tries again while the platform is busy.
- `WithDedupeKey` makes a repeat count once: the same name and key for the
  same customer records an event once, and the same key for two customers
  records two. An empty key is no key. With a dedupe key, also pass the time
  it happened (`WithEventTime`), so a retry on a later day is not counted
  again on that day.
- A property whose type is defined over a string, a bool or a number, such as
  `type Format string` or an int-based enum, is stored as its plain value, on
  an event and in `Usage.Properties`. A `json.Number` is the number it spells.
- `backendtest`: `Platform.Tracked` returns the events the platform received,
  each with its customer and, when a request tracked it, the request. It lists
  an event once per id, as the platform counts it. Flush the client first.

### Fixed

- Usage and events keep copies of the text they are given. Fiber lends the
  strings of `c.Query` and `c.Params` only until the handler returns, so a
  stream meter reported after it, or a tracked event, could carry the text of
  the next request on the connection.

### Changed

- `Client.Flush(ctx)` waits for the usage being delivered when it is called,
  and for none that starts later, so a handler can defer it without waiting on
  other requests.

## [0.5.0] - 2026-12-27

Farther Shore now signs requests and webhooks with platform signatures v2, and
sends nothing else. **Every earlier version refuses every request and webhook;
upgrade to this one.** Verifying needs no key download and no webhook secret:
the SDK carries the public keys it trusts, and your secret key is the only
value to configure.

### Breaking changes

- Requests are verified with platform signatures v2 only. A signature is good
  for 60 seconds, give or take 5 seconds of clock difference, instead of five
  minutes. Keep your hosts' clocks in sync.
- `NonceRetention` is 70 seconds (was 605). A shared `NonceStore` that uses the
  constant needs no change; replace a hard-coded `605` with `70`, or better,
  with the constant.
- `WithEnvironments(...)` and `AllPreviews()` are removed. Write
  `WithEnvironment(backend.Production())` or
  `WithEnvironment(backend.Preview("pr-41"))` to serve one environment, and no
  option to serve every environment the secret key serves. To serve several but
  not all, check `Context.Environment` in a middleware of your own.
- `Preview(name)` matches a preview's name, such as `pr-41`, as well as its slug
  and id.
- When the platform cannot be reached, the cached configuration keeps working
  for five minutes after its refresh was due, not five minutes after it was
  loaded. While it is usable, a request waits at most 2 seconds for a refresh
  that is due, and after a failed one no request waits for the next 30 seconds.
  A request under a newer policy version, on a route the client knows, waits at
  most 2 seconds too.
- When the platform rejects the secret key, or answers for another deployment,
  every request is refused until a configuration load succeeds, even while the
  cached configuration is fresh. A request for a new route or environment that
  finds this out is refused with `invalid_token` or `environment_mismatch`.
- `Preview(name)` refuses names that stand for production or for several
  environments, such as `production`, `all` and `*`: `New` returns
  `invalid_configuration`. A name that fits two previews, such as one's name and
  another's slug, selects neither: the request is refused with
  `environment_mismatch`.
- `WithWebhookSecrets(...)` is removed. Delete it: webhooks are signed for your
  secret key, and there is no signing secret to load, configure or rotate.
- A request for a backend other than the client's own is always refused with
  `route_mismatch`. The client no longer accepts several backends.
- Usage reported after the response has started is delivered to the address the
  gateway signed into the request.
- A `Report` or `StreamMeter.End` that stops waiting because its context ended
  returns a `*ReportError` that wraps `ctx.Err()`, not `ctx.Err()` itself. Write
  `errors.Is(err, context.Canceled)` instead of `err == context.Canceled`. The
  delivery still goes on.
- `clock_skew`, `webhook_secrets_unavailable` and `webhook_secret_missing` are
  still defined but no longer returned. A signature outside its window is
  `expired_signature`.
- `backendtest`: `Platform.WebhookSecret`, `WebhookSecret(...)` and
  `ProductionOnlyWebhooks()` are removed; use `WebhookForSecretKey(key)` to sign
  a webhook that must be refused, and `ProductionOnly()` for a production-only
  key. `SignWebhook(req, secret, id, at, body)` is now the method
  `platform.SignWebhook(req, body, options...)`. `Platform.AddBackend` is
  removed: a client serves one backend. `Platform.URL` is an `https` address;
  reach it with `platform.HTTPClient()`.

### Added

- `WithBackend(name)` with `WithEnvironment(selector)` binds a client to one
  exact deployment. A request or webhook for another backend, environment or
  environment version is refused. A later configuration that names another
  deployment is never used: requests are refused with `environment_mismatch`
  until one names the client's own deployment again.
- `WithBasePath("/api")` serves a backend whose origin has a path, such as
  `https://example.com/api`. The gateway signs the path your customer called, so
  every request, webhook and usage report was refused when your host passed the
  prefix on. Write the path percent-encoded, as it appears in the URL.
  `Client.PublicPath` gives an adapter of your own the path without it; compare
  that with `WebhookPath`.
- `Context.ReportURL` and `Context.EnvironmentEpoch`. With `ReportURL`,
  `Client.ReportBackgroundUsage` works: save it with the work it bills.
- `SignatureRefusalReason` says why a signature was refused:
  `key_not_authorized`, `unknown_platform_root`, `certificate_expired` or
  `certificate_invalid`. It is the `reason` in the error's `Details` and in the
  answer.
- `VerifyWebhook(secretKey, request)` checks a webhook without a client, and
  returns a `*WebhookVerificationError` when it is not accepted.
- `WithRejectedWebhookHandler` and `WithDuplicateWebhookHandler` observe
  deliveries that never reach a handler.
- `Client.ReadyWithRoutes(ctx, routes...)` compares the routes a process serves
  with the declared ones and reports a difference. `backendgin.Routes(engine)`
  and `backendfiber.Routes(app)` list an app's routes.
- Every refused request is logged once at `Warn`, with its code, reason and
  message. `Client.LogRefusal` does the same for an adapter of your own.
- `PlatformRoot`, `PinnedPlatformRoots()` and `WithTrustedRoots(...)`, for tests
  that sign their own requests.
- `backendtest`: `ForSecretKey`, `Epoch`, `WebhookForSecretKey`,
  `Platform.AddPreview`, `Platform.Root` and `Platform.HTTPClient`.
- `Context.Abandon` and `ResponseHeaderRemover`, for integrating a framework
  that has no adapter: they end a request whose handler failed.
- `Client.Flush(ctx)` waits for usage still being delivered and leaves the
  client open. Call it before a handler returns on a host that stops the
  process once a response is sent. It returns the context's error if the
  deadline comes first.
- `Client.CheckSignature` proves a signature from the headers alone, for an
  adapter of your own to call before it reads a body. `VerifyRequest` does
  not repeat the work.
- `backendtest.SentAs` signs a request whose signature does not verify.
- The `net/http` response writer keeps `io.ReaderFrom`, so `io.Copy` and
  `http.ServeContent` keep the server's fast file copy.
- README: recipes for chi, gorilla/mux and Echo, tested against those routers;
  how to deploy on a host that stops the process after each response; what is
  and is not supported for gRPC and Connect; and notes on response-header
  logging, `http.TimeoutHandler`, Gin's redirects and panic recovery.

### Changed

- A failed request is not billed. When a handler panics before its response
  starts, or returns an error that is answered as a `500` through `Handler` or
  Fiber's error handler, the usage attached to the response is taken back and
  an open stream meter is discarded, where both were recorded. A refusal and a
  status the handler chose keep their usage.
- The signature is proven from the headers before the request body is read.
  A request without a valid signature is refused with its `401` whatever its
  size, where one with a body over 10 MiB was answered `413`. A changed body
  signed for another secret key is `unknown_key_id`, where it was
  `body_hash_mismatch`. Fiber still buffers the body itself, before any
  handler runs.

### Fixed

- A `WebhookStore` that panics no longer ends the process. A panic in `Claim` is
  answered with `store_unavailable`, and one in `Settle` does not change the
  answer.
- A `WebhookStore` that fails or panics is logged at `Error`, with the delivery's
  id, its event type and the error.
- A configuration answer that cannot be read or is not a valid configuration,
  such as a proxy's HTML page, no longer refuses requests while the cached
  configuration is usable. Neither does a request whose own deadline ends while
  it waits for a refresh.
- `Ready` and request verification stop waiting for the configuration when
  their context ends, without stopping a load other callers wait for.
- A second `StreamMeter.End` stops waiting when its own context ends.
- `backendtest` fails the test instead of panicking.
- Warnings about one request carry `request_id` and `route_id`.
- A request body that a handler in front of the middleware already read is
  answered `400 raw_body_unavailable`. A request signed as having no body was
  verified against the nothing that was left, so a body added on the way
  passed. `ReadBody` returns this error for a body shorter than its declared
  length.
- `ReadBody` also returns `raw_body_unavailable` for a declared length with
  `http.NoBody` or no body behind it: a handler in front replaced the body
  after reading it.
- Fiber: with `StreamRequestBody`, a body stream that a handler in front
  already read is answered `400 raw_body_unavailable` when the request
  declares its length. It was verified as an empty body.
- A request whose body arrives after its signature window has closed is
  answered `401 expired_signature`, though its headers arrived in time.
- A request body cut short by an `http.MaxBytesReader` in front of the
  middleware is answered `413 body_too_large`, not `401 body_hash_mismatch`.
- Fiber: with `StreamRequestBody`, a body over the app's `BodyLimit` is
  answered `413 body_too_large` in the SDK's shape, not `401`.
- Gin and Fiber: mounting the middleware twice, or wrapping a Gin engine in
  `Client.Middleware` as well, verifies a request once instead of refusing it.

## [0.4.2] - 2026-12-18

- `Client.ReportBackgroundUsage` reports usage that no request caused, such as a
  running sandbox or stored data. The result says whether the customer's work
  should stop and what is left of their balance. Not available yet: this SDK
  does not yet read the report address from a verified request, so background
  usage reporting works only in the Node SDK for now.

## [0.4.0] - 2026-12-11

- Escape the entire response-metering payload to ASCII before signing its exact
  header bytes, preserving Unicode request paths.

## 0.3.2

### Documentation

- Added a README warning noting that this SDK is currently broken and not suitable for production use until platform signatures v2 support lands.

## 0.3.1

### Fixed

- A malformed permission token now means nothing: a requirement such as `a:` (empty verb), `*:read` (starred subject) or the empty string is denied, and a malformed or non-string grant satisfies nothing. The same rule now holds in every SDK.

## 0.3.0

The Go SDK now shares one vocabulary with the Node, Python and Rust SDKs: the
same error codes with the same HTTP statuses, and the same typed value sets.

### Breaking changes

- `Code` is renamed `ErrorCode`, and its constants `CodeX` are renamed
  `ErrorCodeX`, such as `ErrorCodePermissionDenied`.
- `ErrorCode` now holds every code the SDK uses, including
  `ErrorCodeInvalidJSON`, `ErrorCodeInternalError` and the webhook codes
  (`ErrorCodeWebhookSecretsUnavailable`, `ErrorCodeWebhookSecretMissing`,
  `ErrorCodeMethodNotAllowed`, `ErrorCodePayloadTooLarge`,
  `ErrorCodeRawBodyUnavailable`, `ErrorCodeInvalidEnvelope`,
  `ErrorCodeBusinessMismatch`, `ErrorCodeStoreUnavailable`,
  `ErrorCodeInFlight`, `ErrorCodeHandlerError`).
- `StatusForCode` now returns `(status int, ok bool)` from one table. `ok` is
  false for the usage codes and `invalid_configuration`, which are never an
  HTTP answer. An `*Error` always carries its code's status from that table:
  - a body that could not be read is `401 body_hash_mismatch` (was `400`);
  - a secret key the platform rejects is `401 invalid_token`, and a platform
    error while loading the configuration is `401` with its code (both were
    the platform's own HTTP status);
  - `invalid_configuration` has no status (was `500`); `WriteError` answers
    such an error with `500 internal_error`.
- `WithLogger` takes a `*slog.Logger` instead of a printf function. The
  default is `slog.Default()`; the SDK no longer calls `log.Printf`.
  `WithLogger(nil)` is an `invalid_configuration` error.
- The SDK no longer reads `FS_CORE_URL`. Set the API URL in code with
  `WithAPIURL`. `New` reads `FS_SECRET_KEY` only when `WithSecretKey` is not
  given.
- `SubjectMember` and `SubjectService` are renamed `SubjectKindMember` and
  `SubjectKindService`.
- `Subject.Via` is a `MemberVia` (`MemberViaSession`, `MemberViaAPIKey`).
- `EnvironmentLabel.Kind` is an `EnvironmentKind` (`EnvironmentKindProduction`,
  `EnvironmentKindPreview`).
- The package function `CredentialKind(ctx) string` is replaced by the method
  `(*Context).CredentialKind() (CredentialKind, bool)`, returning
  `CredentialKindPortalSession` or `CredentialKindAPIKey`.
- The webhook event constants `EventX` are renamed `WebhookEventTypeX` and
  typed `WebhookEventType`. `WebhookEvent.Type`, `WithWebhookHandler` and
  `backendtest.Platform.Webhook` take a `WebhookEventType`.
- `WebhookClaimState` is a string type, and its constants are renamed
  `WebhookClaimStateFresh`, `WebhookClaimStateInFlight`,
  `WebhookClaimStateProcessed` and `WebhookClaimStateSaturated`.
- `Report` on a context that request verification did not produce returns a
  `context_unverified` `*Error` instead of a plain error.

### Added

- `MemberVia`, `CredentialKind`, `EnvironmentKind`, `ReplayMode`,
  `WebhookVerificationReason`, `WebhookOutcome` and `WebhookEventType` typed
  value sets.
- `(*Client).ReplayProtection()` returns `ReplayModeSingleInstance` with the
  default in-memory store and `ReplayModeShared` with a store passed to
  `WithNonceStore`.
- `NonceRetention` (605 seconds): how long a shared `NonceStore` must keep an
  accepted request id.
- `*Error`, `*UsageError` and `*ReportError` implement `Unwrap`, so
  `errors.Is` and `errors.As` reach the underlying cause, such as a network
  error or `context.DeadlineExceeded`.
- `(*Error).Is` matches another `*Error` by code:
  `errors.Is(err, &backend.Error{Code: backend.ErrorCodePermissionDenied})`.
- `IsPlatformHeader` reports whether a header belongs to the platform, for
  adapters to other frameworks.

### Fixed

- The README's shared replay-store example kept request ids for 305 seconds,
  which reopens a replay window; it now uses `NonceRetention` (605 seconds).
- The Gin adapter stores the verified request under an unexported key type
  instead of the string key `"farthershore"`.

## 0.2.0 and earlier

See the release notes on GitHub.
