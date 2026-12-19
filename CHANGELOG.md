# Changelog

All notable changes to this module. It follows
[semantic versioning](https://semver.org); below `v1.0.0` a minor release may
break the API, and every break is listed here.

## [Unreleased]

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
