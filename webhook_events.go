package backend

import (
	"encoding/json"
	"time"
)

// Webhook event types. Farther Shore delivers these to [WebhookPath].
const (
	EventSubscriptionCreated   = "subscription.created"
	EventSubscriptionUpdated   = "subscription.updated"
	EventSubscriptionCanceled  = "subscription.canceled"
	EventPaymentSucceeded      = "payment.succeeded"
	EventPaymentFailed         = "payment.failed"
	EventEntitlementChanged    = "entitlement.changed"
	EventUsageThresholdReached = "usage.threshold_reached"
	EventBalanceLow            = "balance.low"
	EventBalanceExhausted      = "balance.exhausted"
	EventCustomerCreated       = "customer.created"
	EventCustomerDeleted       = "customer.deleted"
	EventCustomerMemberAdded   = "customer.member.added"
	EventCustomerMemberUpdated = "customer.member.updated"
	EventCustomerMemberRemoved = "customer.member.removed"
	// EventWebhookTest is sent when a test delivery is requested.
	EventWebhookTest = "webhook.test"
)

// MaxWebhookBodyBytes is the largest webhook body accepted (1 MiB).
const MaxWebhookBodyBytes = 1 << 20

const (
	webhookIDHeader        = "webhook-id"
	webhookTimestampHeader = "webhook-timestamp"
	webhookSignatureHeader = "webhook-signature"
	webhookTolerance       = 300
	webhookSecretsPath     = "/v1/runtime/webhook-secrets"
	webhookSecretsDeadline = 5 * time.Second
	webhookSecretsMaxCache = 300 * time.Second
	webhookForcedRefresh   = 10 * time.Second
)

// WebhookEvent is one verified event from Farther Shore.
type WebhookEvent struct {
	// ID is unique per event and the same across redeliveries of it.
	ID   string
	Type string
	// CreatedAt is the event's creation time, as sent (RFC 3339).
	CreatedAt   string
	BusinessID  string
	Environment Environment
	// Data is the event's payload. Decode it with [WebhookEvent.Decode] into
	// the struct for the event's type, such as [SubscriptionData].
	Data json.RawMessage
	// SignedAt is when the delivery was signed.
	SignedAt time.Time
}

// Decode unmarshals the event's data into v.
func (e *WebhookEvent) Decode(v any) error { return json.Unmarshal(e.Data, v) }

// SubscriptionData is the data of subscription.created, subscription.updated
// and subscription.canceled events.
type SubscriptionData struct {
	SubscriptionID string  `json:"subscriptionId"`
	CompiledPlanID *string `json:"compiledPlanId"`
	Reason         string  `json:"reason"`
	Lifecycle      string  `json:"lifecycle"`
}

// PaymentData is the data of payment.succeeded and payment.failed events.
type PaymentData struct {
	SubscriptionID string   `json:"subscriptionId"`
	InvoiceID      string   `json:"invoiceId"`
	Amount         *float64 `json:"amount"`
	Currency       *string  `json:"currency"`
	Reason         string   `json:"reason"`
}

// EntitlementChangedData is the data of entitlement.changed events.
type EntitlementChangedData struct {
	CompiledPlanID string  `json:"compiledPlanId"`
	LineageID      *string `json:"lineageId"`
	Status         string  `json:"status"`
}

// UsageThresholdReachedData is the data of usage.threshold_reached events.
type UsageThresholdReachedData struct {
	SubscriptionID string `json:"subscriptionId"`
	SubscriberID   string `json:"subscriberId"`
	LimitID        string `json:"limitId"`
	Threshold      string `json:"threshold"`
	WindowStartMs  int64  `json:"windowStartMs"`
	WindowEndMs    int64  `json:"windowEndMs"`
}

// BalanceData is the data of balance.low and balance.exhausted events.
// Available and Threshold are exact decimal strings.
type BalanceData struct {
	CustomerID  string `json:"customerId"`
	UnitKind    string `json:"unitKind"`
	UnitCode    string `json:"unitCode"`
	UnitName    string `json:"unitName"`
	DisplayName string `json:"displayName"`
	Available   string `json:"available"`
	Threshold   string `json:"threshold"`
	OccurredAt  string `json:"occurredAt"`
}

// CustomerData is the data of customer.created and customer.deleted events.
type CustomerData struct {
	CustomerID string  `json:"customerId"`
	Email      *string `json:"email"`
	CreatedAt  string  `json:"createdAt"`
	DeletedAt  string  `json:"deletedAt"`
}

// CustomerMemberData is the data of customer.member.added,
// customer.member.updated and customer.member.removed events.
type CustomerMemberData struct {
	CustomerID  string   `json:"customerId"`
	MemberID    string   `json:"memberId"`
	Email       *string  `json:"email"`
	Role        string   `json:"role"`
	Roles       []string `json:"roles"`
	Permissions []string `json:"permissions"`
	Revision    int64    `json:"revision"`
	AddedAt     string   `json:"addedAt"`
	UpdatedAt   string   `json:"updatedAt"`
	RemovedAt   string   `json:"removedAt"`
}

// WebhookTestData is the data of webhook.test events.
type WebhookTestData struct {
	BusinessID string `json:"businessId"`
	SentAt     string `json:"sentAt"`
}
