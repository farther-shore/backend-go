package wire

// The names this SDK puts on, or reads from, the wire: header names, endpoint
// paths, JSON keys and fixed tokens. Each is spelled here once. The values
// builders see (error codes and the other typed sets) live in the root
// package's vocabulary.go instead.

// Request headers the gateway signs, and response headers that carry usage.
const (
	HeaderSignature        = "x-fs-signature-v2"
	HeaderCertificate      = "x-fs-certificate"
	HeaderKeyIDs           = "x-fs-key-ids"
	HeaderEnvironmentEpoch = "x-fs-environment-epoch"
	HeaderReportURL        = "x-fs-report-url"
	HeaderRequestID        = "x-fs-request-id"
	HeaderTimestamp        = "x-fs-timestamp"
	HeaderBusinessID       = "x-fs-business-id"
	HeaderEnvironmentID    = "x-fs-environment-id"
	HeaderBackendID        = "x-fs-backend-id"
	HeaderRouteID          = "x-fs-route-id"
	HeaderPolicyVersion    = "x-fs-policy-version"
	HeaderBodyHash         = "x-fs-body-hash"
	HeaderContext          = "x-fs-context"

	HeaderMetering          = "x-fs-metering"
	HeaderMeteringSignature = "x-fs-metering-sig"
	HeaderMeteringToken     = "x-fs-metering-token"

	// HeaderWebhookEvent names the event type of a webhook delivery. The SDK
	// reads the type from the signed body; only the test kit sets it.
	HeaderWebhookEvent = "x-fs-webhook-event"

	// HeaderPrefix is the prefix of every header the platform owns.
	HeaderPrefix = "x-fs-"
)

// Headers of a signed webhook delivery. It also carries [HeaderCertificate]
// and [HeaderKeyIDs].
const (
	HeaderWebhookSignature = "x-fs-webhook-signature"
	HeaderWebhookID        = "x-fs-webhook-id"
	HeaderWebhookTimestamp = "x-fs-webhook-timestamp"
)

// Standard HTTP header names and values.
const (
	HeaderAuthorization = "Authorization"
	HeaderContentType   = "Content-Type"
	HeaderAccept        = "Accept"
	HeaderRetryAfter    = "Retry-After"
	HeaderAllow         = "Allow"

	BearerPrefix        = "Bearer "
	ContentTypeJSON     = "application/json"
	ContentTypeJSONUTF8 = "application/json; charset=utf-8"

	SchemeHTTP  = "http://"
	SchemeHTTPS = "https://"
)

// Platform endpoints, relative to the API URL, and its default.
const (
	DefaultAPIURL      = "https://core.farthershore.com"
	BootstrapPath      = "/v1/runtime/bootstrap"
	HealthPath         = "/v1/runtime/health"
	DriftPath          = "/v1/runtime/drift"
	MeteringEventsPath = "/v1/metering/events"
)

// Keys of the JSON bodies the SDK writes and the platform answers with.
const (
	FieldError       = "error"
	FieldMessage     = "message"
	FieldOK          = "ok"
	FieldKind        = "kind"
	FieldID          = "id"
	FieldRouteID     = "routeId"
	FieldStatus      = "status"
	FieldInstanceID  = "instanceId"
	FieldSDKVersion  = "sdkVersion"
	FieldSDKLanguage = "sdkLanguage"

	// FieldTarget names the one deployment a client is bound to, by its
	// FieldBackend and FieldEnvironment.
	FieldTarget      = "target"
	FieldBackend     = "backend"
	FieldEnvironment = "environment"

	// FieldReason says why a signature was refused, when that is more than
	// its error code says.
	FieldReason = "reason"

	// SDKLanguage is the language this SDK reports to the platform.
	SDKLanguage = "go"

	// HealthReady and HealthStopping are the statuses a process reports.
	HealthReady    = "ready"
	HealthStopping = "stopping"
)

// Keys of a webhook envelope's environment label.
const (
	LabelID     = "id"
	LabelSlug   = "slug"
	LabelName   = "name"
	LabelKind   = "kind"
	LabelBranch = "branch"
)

// Claim keys of the x-fs-context payload.
const (
	ClaimVersion                      = "cv"
	ClaimSub                          = "sub"
	ClaimClientID                     = "client_id"
	ClaimAct                          = "act"
	ClaimOrg                          = "org"
	ClaimBusinessID                   = "businessId"
	ClaimCompiledPlanID               = "compiledPlanId"
	ClaimSubscriptionID               = "subscriptionId"
	ClaimSubscriberID                 = "subscriberId"
	ClaimEnvironmentID                = "environmentId"
	ClaimSubjectKey                   = "subjectKey"
	ClaimSubjectKind                  = "subjectKind"
	ClaimServiceAccountID             = "serviceAccountId"
	ClaimRoles                        = "roles"
	ClaimPermissions                  = "permissions"
	ClaimDeniedPermissions            = "deniedPermissions"
	ClaimUnassignedProductPermissions = "unassignedProductPermissions"
	ClaimUnassignedPermissionDecision = "unassignedPermissionDecision"

	// ClaimFormatVersion is the claim format this SDK reads.
	ClaimFormatVersion = 2

	DecisionAllow = "allow"
	DecisionDeny  = "deny"
)

// Secret key prefixes and key scopes.
const (
	SecretKeyLivePrefix = "fsrt_live_"
	SecretKeyTestPrefix = "fsrt_test_"

	// ScopeAll covers every environment; ScopeNonProduction covers every
	// preview; ScopeKindPrefix starts a scope that covers one environment
	// kind, and ScopeEnvironmentPrefix one that covers a single preview. A
	// scope that covers production only is spelled like that kind.
	ScopeAll               = "all"
	ScopeNonProduction     = "non-production"
	ScopeKindPrefix        = "kind:"
	ScopeEnvironmentPrefix = "env:"
)

// Product analytics batch transport and usage-signing key derivation.
const (
	ProductEventsPath       = "/v1/events"
	ProductEventsMethod     = "POST"
	HeaderEventsKeyID       = "x-fs-events-key-id"
	HeaderEventsSignature   = "x-fs-events-signature"
	EventsContentTypeHeader = "content-type"
	UsageSigningInfo        = "fs-usage-signing-v1"
)
