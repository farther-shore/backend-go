package backend

import (
	"encoding/json"
	"math"
	"time"
)

type webhookFieldKind int

const (
	fieldString webhookFieldKind = iota
	fieldNumber
	fieldNullableString
	fieldNullableNumber
	fieldStrings
)

var (
	balanceFields = map[string]webhookFieldKind{
		"customerId": fieldString, "unitKind": fieldString, "unitCode": fieldString,
		"unitName": fieldString, "available": fieldString, "threshold": fieldString,
		"occurredAt": fieldString,
	}
	paymentFields = map[string]webhookFieldKind{
		"subscriptionId": fieldString, "invoiceId": fieldString, "amount": fieldNullableNumber,
		"currency": fieldNullableString, "reason": fieldString,
	}
	memberFields = func(timestamp string) map[string]webhookFieldKind {
		return map[string]webhookFieldKind{
			"customerId": fieldString, "memberId": fieldString, "email": fieldNullableString,
			"role": fieldString, "roles": fieldStrings, "permissions": fieldStrings,
			"revision": fieldNumber, timestamp: fieldString,
		}
	}
	// webhookDataFields lists, for each known event type, the data fields
	// whose type is checked when present.
	webhookDataFields = map[string]map[string]webhookFieldKind{
		EventSubscriptionCreated: {"subscriptionId": fieldString, "compiledPlanId": fieldNullableString},
		EventSubscriptionUpdated: {
			"subscriptionId": fieldString, "reason": fieldString, "lifecycle": fieldString,
			"compiledPlanId": fieldNullableString,
		},
		EventSubscriptionCanceled: {"subscriptionId": fieldString, "reason": fieldString, "lifecycle": fieldString},
		EventPaymentSucceeded:     paymentFields,
		EventPaymentFailed:        paymentFields,
		EventEntitlementChanged: {
			"compiledPlanId": fieldString, "lineageId": fieldNullableString, "status": fieldString,
		},
		EventUsageThresholdReached: {
			"subscriptionId": fieldString, "subscriberId": fieldString, "limitId": fieldString,
			"threshold": fieldString, "windowStartMs": fieldNumber, "windowEndMs": fieldNumber,
		},
		EventBalanceLow:       balanceFields,
		EventBalanceExhausted: balanceFields,
		EventCustomerCreated: {
			"customerId": fieldString, "email": fieldNullableString, "createdAt": fieldString,
		},
		EventCustomerDeleted: {
			"customerId": fieldString, "email": fieldNullableString, "deletedAt": fieldString,
		},
		EventCustomerMemberAdded:   memberFields("addedAt"),
		EventCustomerMemberUpdated: memberFields("updatedAt"),
		EventCustomerMemberRemoved: memberFields("removedAt"),
		EventWebhookTest:           nil,
	}
)

// knownWebhookEvent validates the envelope of a known event type and builds
// the event handed to its handler.
func knownWebhookEvent(envelope webhookEnvelope, fields map[string]webhookFieldKind, delivery webhookDelivery) (*WebhookEvent, bool) {
	var createdAt, businessID string
	if json.Unmarshal(envelope.CreatedAt, &createdAt) != nil || createdAt == "" {
		return nil, false
	}
	if _, err := time.Parse(time.RFC3339, createdAt); err != nil {
		return nil, false
	}
	if json.Unmarshal(envelope.BusinessID, &businessID) != nil || businessID == "" {
		return nil, false
	}
	environmentID, ok := nullableString(envelope.EnvironmentID)
	if !ok {
		return nil, false
	}
	var data map[string]any
	if json.Unmarshal(envelope.Data, &data) != nil || data == nil {
		return nil, false
	}
	var label EnvironmentLabel
	if label, ok = environmentLabelOf(envelope.Environment, environmentID); !ok {
		return nil, false
	}
	if *envelope.Type == EventWebhookTest {
		_, hasBusiness := data["businessId"].(string)
		_, hasSentAt := data["sentAt"].(string)
		if !hasBusiness || !hasSentAt {
			return nil, false
		}
	}
	for key, kind := range fields {
		value, present := data[key]
		if !present {
			continue
		}
		if !webhookFieldValid(kind, value) {
			return nil, false
		}
	}
	return &WebhookEvent{
		ID:          *envelope.ID,
		Type:        *envelope.Type,
		CreatedAt:   createdAt,
		BusinessID:  businessID,
		Environment: Environment{EnvironmentLabel: label, IsProduction: environmentID == nil},
		Data:        envelope.Data,
		SignedAt:    delivery.signedAt,
	}, true
}

func webhookFieldValid(kind webhookFieldKind, value any) bool {
	finite := func(v any) bool {
		number, ok := v.(float64)
		return ok && !math.IsInf(number, 0) && !math.IsNaN(number)
	}
	switch kind {
	case fieldString:
		_, ok := value.(string)
		return ok
	case fieldNumber:
		return finite(value)
	case fieldNullableString:
		_, ok := value.(string)
		return ok || value == nil
	case fieldNullableNumber:
		return value == nil || finite(value)
	case fieldStrings:
		items, ok := value.([]any)
		for _, item := range items {
			if _, isString := item.(string); !isString {
				return false
			}
		}
		return ok
	}
	return false
}

// webhookSecretCache holds the signing secrets loaded with the secret key.
