package backend

import "net/http"

// The fixed words every Farther Shore backend SDK shares. Each value is
// defined once, here. TestVocabularyMatchesTheSharedFile compares this file
// with the shared vocabulary.json, so a value cannot drift from the other
// SDKs.

// SecretKeyEnv is the one environment variable the SDK reads: [New] reads
// the secret key from it when [WithSecretKey] is not given.
const SecretKeyEnv = "FS_SECRET_KEY"

// WebhookPath is where the platform delivers webhooks. The middleware
// answers it itself, so it never reaches your handlers.
const WebhookPath = "/_fs/webhooks"

// ErrorCode is a stable, machine-readable reason for an error. Every Farther
// Shore backend SDK uses the same codes. [StatusForCode] returns the HTTP
// status a code is answered with.
type ErrorCode string

// Codes that refuse a request, before or by the handler. The answer's body is
// {"error": "<code>"}.
const (
	ErrorCodeMissingSignature    ErrorCode = "missing_signature"
	ErrorCodeMalformedSignature  ErrorCode = "malformed_signature"
	ErrorCodeUnknownKeyID        ErrorCode = "unknown_key_id"
	ErrorCodeJWKSUnavailable     ErrorCode = "jwks_unavailable"
	ErrorCodeBadSignature        ErrorCode = "bad_signature"
	ErrorCodeBodyHashMismatch    ErrorCode = "body_hash_mismatch"
	ErrorCodeRouteMismatch       ErrorCode = "route_mismatch"
	ErrorCodeClockSkew           ErrorCode = "clock_skew"
	ErrorCodeExpiredSignature    ErrorCode = "expired_signature"
	ErrorCodeReplayedNonce       ErrorCode = "replayed_nonce"
	ErrorCodeBodyTooLarge        ErrorCode = "body_too_large"
	ErrorCodeEnvironmentMismatch ErrorCode = "environment_mismatch"
	ErrorCodeEnvironmentUnknown  ErrorCode = "environment_unknown"
	ErrorCodeMissingToken        ErrorCode = "missing_token"
	ErrorCodeInvalidToken        ErrorCode = "invalid_token"
	// ErrorCodeContextUnverified means the request has no verified context:
	// the verifying middleware is not mounted, or the caller claims are
	// invalid.
	ErrorCodeContextUnverified ErrorCode = "context_unverified"
	// ErrorCodePrincipalRequired means the request is verified but carries
	// no caller, on a route that needs one.
	ErrorCodePrincipalRequired      ErrorCode = "principal_required"
	ErrorCodeMemberSubjectRequired  ErrorCode = "member_subject_required"
	ErrorCodeServiceSubjectRequired ErrorCode = "service_subject_required"
	ErrorCodeSurfaceNotAllowed      ErrorCode = "surface_not_allowed"
	// ErrorCodeRouteUnknown means the signature is valid but this backend
	// does not serve the signed route, even after refreshing its
	// configuration.
	ErrorCodeRouteUnknown ErrorCode = "route_unknown"
	// ErrorCodePermissionDenied means the caller lacks a required permission.
	ErrorCodePermissionDenied ErrorCode = "permission_denied"
	// ErrorCodeInvalidJSON means the request body is not the JSON the handler
	// expected. See [DecodeJSON].
	ErrorCodeInvalidJSON ErrorCode = "invalid_json"
	// ErrorCodeInternalError answers an error that is not an SDK [*Error].
	// Its message is never sent.
	ErrorCodeInternalError ErrorCode = "internal_error"
)

// Codes that answer a webhook delivery on [WebhookPath].
const (
	ErrorCodeWebhookSecretsUnavailable ErrorCode = "webhook_secrets_unavailable"
	ErrorCodeWebhookSecretMissing      ErrorCode = "webhook_secret_missing"
	ErrorCodeMethodNotAllowed          ErrorCode = "method_not_allowed"
	ErrorCodePayloadTooLarge           ErrorCode = "payload_too_large"
	ErrorCodeRawBodyUnavailable        ErrorCode = "raw_body_unavailable"
	ErrorCodeInvalidEnvelope           ErrorCode = "invalid_envelope"
	ErrorCodeBusinessMismatch          ErrorCode = "business_mismatch"
	ErrorCodeStoreUnavailable          ErrorCode = "store_unavailable"
	ErrorCodeInFlight                  ErrorCode = "in_flight"
	ErrorCodeHandlerError              ErrorCode = "handler_error"
)

// Codes of a [*UsageError]: usage passed to [Context.Report], a [StreamMeter]
// or [Client.ReportBackgroundUsage] is malformed. They are never an HTTP answer.
const (
	ErrorCodeInvalidMeterKey      ErrorCode = "invalid_meter_key"
	ErrorCodeInvalidMeterValue    ErrorCode = "invalid_meter_value"
	ErrorCodeInvalidUnitsConsumed ErrorCode = "invalid_units_consumed"
	// ErrorCodeInvalidBackgroundUsage means the source, customer, id, time or
	// address of a [BackgroundUsage] is missing or malformed.
	ErrorCodeInvalidBackgroundUsage ErrorCode = "invalid_background_usage"
)

// ErrorCodeInvalidConfiguration is returned by [New] for an option it
// cannot honour. It is never an HTTP answer.
const ErrorCodeInvalidConfiguration ErrorCode = "invalid_configuration"

// codeStatus is the HTTP status of every code that is answered over HTTP.
var codeStatus = map[ErrorCode]int{
	ErrorCodeMissingSignature:       http.StatusUnauthorized,
	ErrorCodeMalformedSignature:     http.StatusUnauthorized,
	ErrorCodeUnknownKeyID:           http.StatusUnauthorized,
	ErrorCodeJWKSUnavailable:        http.StatusUnauthorized,
	ErrorCodeBadSignature:           http.StatusUnauthorized,
	ErrorCodeBodyHashMismatch:       http.StatusUnauthorized,
	ErrorCodeRouteMismatch:          http.StatusUnauthorized,
	ErrorCodeClockSkew:              http.StatusUnauthorized,
	ErrorCodeExpiredSignature:       http.StatusUnauthorized,
	ErrorCodeReplayedNonce:          http.StatusUnauthorized,
	ErrorCodeBodyTooLarge:           http.StatusRequestEntityTooLarge,
	ErrorCodeEnvironmentMismatch:    http.StatusUnauthorized,
	ErrorCodeEnvironmentUnknown:     http.StatusUnauthorized,
	ErrorCodeMissingToken:           http.StatusUnauthorized,
	ErrorCodeInvalidToken:           http.StatusUnauthorized,
	ErrorCodeContextUnverified:      http.StatusUnauthorized,
	ErrorCodePrincipalRequired:      http.StatusUnauthorized,
	ErrorCodeMemberSubjectRequired:  http.StatusForbidden,
	ErrorCodeServiceSubjectRequired: http.StatusForbidden,
	ErrorCodeSurfaceNotAllowed:      http.StatusForbidden,
	ErrorCodeRouteUnknown:           http.StatusForbidden,
	ErrorCodePermissionDenied:       http.StatusForbidden,
	ErrorCodeInvalidJSON:            http.StatusBadRequest,
	ErrorCodeInternalError:          http.StatusInternalServerError,

	ErrorCodeWebhookSecretsUnavailable: http.StatusServiceUnavailable,
	ErrorCodeWebhookSecretMissing:      http.StatusServiceUnavailable,
	ErrorCodeMethodNotAllowed:          http.StatusMethodNotAllowed,
	ErrorCodePayloadTooLarge:           http.StatusRequestEntityTooLarge,
	ErrorCodeRawBodyUnavailable:        http.StatusBadRequest,
	ErrorCodeInvalidEnvelope:           http.StatusBadRequest,
	ErrorCodeBusinessMismatch:          http.StatusUnauthorized,
	ErrorCodeStoreUnavailable:          http.StatusServiceUnavailable,
	ErrorCodeInFlight:                  http.StatusServiceUnavailable,
	ErrorCodeHandlerError:              http.StatusInternalServerError,
}

// StatusForCode returns the HTTP status a code is answered with. ok is false
// for a code that is never an HTTP answer (the usage and startup codes) and
// for a code this SDK does not know.
func StatusForCode(code ErrorCode) (status int, ok bool) {
	status, ok = codeStatus[code]
	return status, ok
}

// SignatureRefusalReason says more about a refused signature than its
// [ErrorCode] does. It is the "reason" in the error's Details and in the
// answer's body.
type SignatureRefusalReason string

const (
	// SignatureRefusalReasonCertificateInvalid means the signing certificate
	// is malformed, forged, or for another purpose.
	SignatureRefusalReasonCertificateInvalid SignatureRefusalReason = "certificate_invalid"
	// SignatureRefusalReasonUnknownPlatformRoot means the certificate names a
	// platform root this release does not trust. Upgrade the SDK.
	SignatureRefusalReasonUnknownPlatformRoot SignatureRefusalReason = "unknown_platform_root"
	// SignatureRefusalReasonCertificateExpired means the certificate is
	// outside its validity period. Check this host's clock.
	SignatureRefusalReasonCertificateExpired SignatureRefusalReason = "certificate_expired"
	// SignatureRefusalReasonKeyNotAuthorized means the request does not name
	// this client's secret key. Check that the key is current.
	SignatureRefusalReasonKeyNotAuthorized SignatureRefusalReason = "key_not_authorized"
)

// Transport says how a usage report reached the platform.
type Transport string

const (
	// TransportResponseHeaders means the usage rode the response as signed
	// headers, with no extra network call.
	TransportResponseHeaders Transport = "in_band"
	// TransportPostStream means the usage was delivered with a separate call
	// after the response had started.
	TransportPostStream Transport = "post_stream"
)

// BackgroundUsageStopReason says why a customer's background work should stop.
type BackgroundUsageStopReason string

const (
	// BackgroundUsageStopReasonBalanceExhausted means their balance is used up.
	BackgroundUsageStopReasonBalanceExhausted BackgroundUsageStopReason = "balance_exhausted"
	// BackgroundUsageStopReasonLimitReached means they reached a limit.
	BackgroundUsageStopReasonLimitReached BackgroundUsageStopReason = "limit_reached"
	// BackgroundUsageStopReasonCustomerInactive means their subscription no
	// longer serves them.
	BackgroundUsageStopReasonCustomerInactive BackgroundUsageStopReason = "customer_inactive"
)

// SubjectKind says whether the caller is a member (a person) or a service
// account.
type SubjectKind string

const (
	// SubjectKindMember is a person in the customer's organization, signed
	// in or using a personal API key.
	SubjectKindMember SubjectKind = "member"
	// SubjectKindService is an organization-owned service account.
	SubjectKindService SubjectKind = "service"
)

// MemberVia says how a member authenticated.
type MemberVia string

const (
	// MemberViaSession is a member signed in to the business's site.
	MemberViaSession MemberVia = "session"
	// MemberViaAPIKey is a member using a personal API key.
	MemberViaAPIKey MemberVia = "api_key"
)

// CredentialKind is the credential a request was made with. Read it with
// [Context.CredentialKind].
type CredentialKind string

const (
	// CredentialKindPortalSession is a member signed in to the business's
	// site.
	CredentialKindPortalSession CredentialKind = "portal_session"
	// CredentialKindAPIKey is a personal API key or any service account key.
	CredentialKindAPIKey CredentialKind = "api_key"
)

// EnvironmentKind says whether an environment is production or a preview.
type EnvironmentKind string

const (
	// EnvironmentKindProduction is the business's live environment.
	EnvironmentKindProduction EnvironmentKind = "production"
	// EnvironmentKindPreview is any environment other than production.
	EnvironmentKindPreview EnvironmentKind = "preview"
)

// ReplayMode says how far replay protection reaches. Read it with
// [Client.ReplayProtection].
type ReplayMode string

const (
	// ReplayModeSingleInstance is the default in-memory store: it covers this
	// process only.
	ReplayModeSingleInstance ReplayMode = "single-instance"
	// ReplayModeShared is a store passed with [WithNonceStore]: it covers
	// every replica that shares it.
	ReplayModeShared ReplayMode = "shared"
)

// WebhookClaimState says what a [WebhookStore] knows about a delivery id.
type WebhookClaimState string

const (
	// WebhookClaimStateFresh means the event has not been seen: handle it.
	WebhookClaimStateFresh WebhookClaimState = "fresh"
	// WebhookClaimStateInFlight means another delivery of the event is being
	// handled.
	WebhookClaimStateInFlight WebhookClaimState = "in_flight"
	// WebhookClaimStateProcessed means the event was already handled.
	WebhookClaimStateProcessed WebhookClaimState = "processed"
	// WebhookClaimStateSaturated means the store is full: handle the event
	// untracked.
	WebhookClaimStateSaturated WebhookClaimState = "saturated"
)

// WebhookVerificationReason says why a webhook signature was not accepted.
// It is the "error" of the delivery's answer.
type WebhookVerificationReason string

const (
	// WebhookVerificationReasonMissingHeaders means a signature header is
	// absent. It is answered with 400.
	WebhookVerificationReasonMissingHeaders WebhookVerificationReason = "missing_headers"
	// WebhookVerificationReasonInvalidTimestamp means the timestamp header
	// is not a number of seconds. It is answered with 401.
	WebhookVerificationReasonInvalidTimestamp WebhookVerificationReason = "invalid_timestamp"
	// WebhookVerificationReasonTimestampOutOfTolerance means the delivery was
	// signed outside the signature window: more than 60 seconds ago, give or
	// take 5 seconds of clock difference. It is answered with 401.
	WebhookVerificationReasonTimestampOutOfTolerance WebhookVerificationReason = "timestamp_out_of_tolerance"
	// WebhookVerificationReasonNoMatchingSignature means the signature or its
	// certificate is not good for this body and this secret key. It is answered
	// with 401.
	WebhookVerificationReasonNoMatchingSignature WebhookVerificationReason = "no_matching_signature"
)

// WebhookOutcome says what happened to a delivery that was accepted. It is
// answered with 200 and the body {"ok": true, "kind": "<outcome>", "id": "<event id>"}.
type WebhookOutcome string

const (
	// WebhookOutcomeHandled means the event's handler ran and succeeded.
	WebhookOutcomeHandled WebhookOutcome = "handled"
	// WebhookOutcomeIgnored means no handler is registered for the event's
	// type.
	WebhookOutcomeIgnored WebhookOutcome = "ignored"
	// WebhookOutcomeUnknownType means this version of the SDK does not know
	// the event's type.
	WebhookOutcomeUnknownType WebhookOutcome = "unknown_type"
	// WebhookOutcomeDuplicate means the [WebhookStore] says the event was
	// already handled.
	WebhookOutcomeDuplicate WebhookOutcome = "duplicate"
)

// WebhookEventType is the type of a platform event. Farther Shore delivers
// these to [WebhookPath].
type WebhookEventType string

// The events a backend can receive. Decode an event's Data with
// [WebhookEvent.Decode] into its data struct, such as [SubscriptionData].
const (
	WebhookEventTypeSubscriptionCreated   WebhookEventType = "subscription.created"
	WebhookEventTypeSubscriptionUpdated   WebhookEventType = "subscription.updated"
	WebhookEventTypeSubscriptionCanceled  WebhookEventType = "subscription.canceled"
	WebhookEventTypePaymentSucceeded      WebhookEventType = "payment.succeeded"
	WebhookEventTypePaymentFailed         WebhookEventType = "payment.failed"
	WebhookEventTypeEntitlementChanged    WebhookEventType = "entitlement.changed"
	WebhookEventTypeUsageThresholdReached WebhookEventType = "usage.threshold_reached"
	WebhookEventTypeBalanceLow            WebhookEventType = "balance.low"
	WebhookEventTypeBalanceExhausted      WebhookEventType = "balance.exhausted"
	WebhookEventTypeCustomerCreated       WebhookEventType = "customer.created"
	WebhookEventTypeCustomerDeleted       WebhookEventType = "customer.deleted"
	WebhookEventTypeCustomerMemberAdded   WebhookEventType = "customer.member.added"
	WebhookEventTypeCustomerMemberUpdated WebhookEventType = "customer.member.updated"
	WebhookEventTypeCustomerMemberRemoved WebhookEventType = "customer.member.removed"
	// WebhookEventTypeWebhookTest is sent when a test delivery is requested.
	WebhookEventTypeWebhookTest WebhookEventType = "webhook.test"
)

// productEventErrorCode is a stable analytics validation or delivery error code.
type productEventErrorCode string

// product analytics wire version, limits and domains shared by all backend SDKs.
const (
	productEventsVersion = 1

	// productEventReportCount is the most events one events report carries.
	productEventReportCount = 20

	productEventBatchCount = 500

	productEventBatchBytes = 256 * 1024

	productEventNameChars = 64

	productEventPropertyKeyChars = 128

	productEventPropertyStringChars = 256

	productEventPropertiesBytes = 2 * 1024

	productEventIDDomain = "farthershore:product-event-id:v1\n"

	productEventsSigningDomain = "farthershore:product-events:v1\n"

	productEventBase32 = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

	productEventErrorCodeInvalidEventID productEventErrorCode = "invalid_event_id"

	productEventErrorCodeInvalidEventName productEventErrorCode = "invalid_event_name"

	productEventErrorCodeInvalidEventProperty productEventErrorCode = "invalid_event_property"

	productEventErrorCodeInvalidEventTime productEventErrorCode = "invalid_event_time"

	productEventErrorCodeTooManyEvents productEventErrorCode = "too_many_events"

	productEventErrorCodeEventsTooLarge productEventErrorCode = "events_too_large"

	productEventErrorCodeMissingCustomer productEventErrorCode = "missing_customer"

	productEventErrorCodeInvalidSignature productEventErrorCode = "invalid_signature"

	productEventErrorCodeInvalidBatch productEventErrorCode = "invalid_batch"
)

// productCostErrorCode describes malformed cost statements or failed delivery.
type productCostErrorCode string

// product cost versions, limits, fields and domains are shared wire vocabulary.
const (
	productCostsVersion = 1

	productCostInBandCount = 20

	productCostInBandBytes = 4096

	productCostBatchCount = 500

	productCostBatchBytes = 256 * 1024

	productCostCategoryChars = 64

	productCostProviderChars = 128

	productCostModelChars = 128

	productCostQuantityKeyChars = 64

	productCostQuantityCount = 4

	productCostRequestIDChars = 128

	productCostIDDomain = "farthershore:product-cost-id:v1\n"

	productCostErrorCodeInvalidCostID productCostErrorCode = productCostErrorCode(productEventErrorCodeInvalidEventID)

	productCostErrorCodeInvalidCostCategory productCostErrorCode = "invalid_cost_category"

	productCostErrorCodeInvalidCostQuantity productCostErrorCode = "invalid_cost_quantity"

	productCostErrorCodeInvalidCostAmount productCostErrorCode = "invalid_cost_amount"

	productCostErrorCodeInvalidCostCurrency productCostErrorCode = "invalid_cost_currency"

	productCostErrorCodeInvalidCostTime productCostErrorCode = productCostErrorCode(productEventErrorCodeInvalidEventTime)

	productCostErrorCodeTooManyCosts productCostErrorCode = "too_many_costs"

	productCostErrorCodeCostsTooLarge productCostErrorCode = "costs_too_large"

	productCostErrorCodeMissingCustomer productCostErrorCode = productCostErrorCode(productEventErrorCodeMissingCustomer)

	productCostErrorCodeInvalidSignature productCostErrorCode = productCostErrorCode(productEventErrorCodeInvalidSignature)

	productCostErrorCodeInvalidBatch productCostErrorCode = productCostErrorCode(productEventErrorCodeInvalidBatch)

	productCostFieldID = "id"

	productCostFieldCategory = "category"

	productCostFieldProvider = "provider"

	productCostFieldModel = "model"

	productCostFieldQuantities = "quantities"

	productCostFieldAmount = "amount"

	productCostFieldCurrency = "currency"

	productCostFieldAt = "at"

	productCostFieldCustomer = "customer"

	productCostFieldRequestID = "requestId"

	productCostFieldCosts = "costs"

	productCostFieldVersion = "costsVersion"

	productCostReportedBasis = "reported"

	productCostQuantitiesBasis = "quantities:"

	productCostsUnsentWarning = "analytics costs were not sent: use SignProductEvents and SendProductEvents for responses without in-band usage."
)

// maxUsageMeasurements bounds measurements on either request usage transport.
const maxUsageMeasurements = 50

// productEventErrorCodes is the vocabulary accepted in batch rejection responses.
var productEventErrorCodes = map[productEventErrorCode]struct{}{
	productEventErrorCodeInvalidEventID:       {},
	productEventErrorCodeInvalidEventName:     {},
	productEventErrorCodeInvalidEventProperty: {},
	productEventErrorCodeInvalidEventTime:     {},
	productEventErrorCodeTooManyEvents:        {},
	productEventErrorCodeEventsTooLarge:       {},
	productEventErrorCodeMissingCustomer:      {},
	productEventErrorCodeInvalidSignature:     {},
	productEventErrorCodeInvalidBatch:         {},
}

// productCostErrorCodes is the vocabulary accepted in batch rejection responses.
var productCostErrorCodes = map[productCostErrorCode]struct{}{
	productCostErrorCodeInvalidCostID:       {},
	productCostErrorCodeInvalidCostCategory: {},
	productCostErrorCodeInvalidCostQuantity: {},
	productCostErrorCodeInvalidCostAmount:   {},
	productCostErrorCodeInvalidCostCurrency: {},
	productCostErrorCodeInvalidCostTime:     {},
	productCostErrorCodeTooManyCosts:        {},
	productCostErrorCodeCostsTooLarge:       {},
	productCostErrorCodeMissingCustomer:     {},
	productCostErrorCodeInvalidSignature:    {},
	productCostErrorCodeInvalidBatch:        {},
}
