package backend

import (
	"encoding/json"
	"strings"
	"testing"
)

// Late usage names the customer only when the request has one, and the route
// only beside a customer. The usage of a request with no customer is still
// billed to its subscription. The test platform cannot sign a subscription
// without a customer, so these requests are built here; the handler's own path
// is TestLateUsageNamesItsCustomerAndRoute.
func TestLateUsageNamesACustomerOnlyWhenTheRequestHasOne(t *testing.T) {
	cases := loadEventsReportCases(t)
	for name, c := range map[string]struct {
		subscriberID, routeID, reportURL string
		wantCustomer, wantRoute          any
	}{
		"a customer and a route": {"org_1", "route_1", cases.ReportURL, "org_1", "route_1"},
		"a customer, no route":   {"org_1", "", cases.ReportURL, "org_1", nil},
		"no customer":            {"", "route_1", cases.ReportURL, nil, nil},
		"no signed address":      {"org_1", "route_1", "", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			client, sent, warned := trackingClient(t, cases.Secret, eventsAccepted)
			meteringOn(client)
			verified, _ := requestTracking(client, &eventHeaders{open: false}, c.subscriberID)
			verified.SignedContext.SubscriptionID, verified.SignedContext.CompiledPlanID = "sub_1", "plan_1"
			verified.RequestID, verified.RouteID, verified.ReportURL = "req_1", c.routeID, c.reportURL

			result, err := verified.Report(t.Context(), Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
			if err != nil || result.Transport != TransportPostStream {
				t.Fatalf("reported by %q: %v", result.Transport, err)
			}
			reports := sent.all()
			if len(reports) != 1 || len(warned.all()) != 0 {
				t.Fatalf("sent %+v, warnings %q", reports, warned.all())
			}
			body := reports[0].body
			var usage map[string]any
			if err := json.Unmarshal([]byte(body), &usage); err != nil {
				t.Fatal(err)
			}
			if usage["subscriptionId"] != "sub_1" || usage["subscriberId"] != c.wantCustomer || usage["routeId"] != c.wantRoute {
				t.Errorf("body %s; want the customer %v and the route %v", body, c.wantCustomer, c.wantRoute)
			}
			// The plan and the time are for analytics too, which needs the customer.
			_, timed := usage["occurredAt"]
			if named := c.wantCustomer != nil; timed != named || (usage["compiledPlanId"] == "plan_1") != named {
				t.Errorf("body %s; want the plan and the time only beside a customer", body)
			}
			// The fields follow the meters, in every backend SDK.
			if c.wantRoute != nil && !strings.Contains(body, `"meters":{"jobs":1},"subscriberId":"org_1","routeId":"route_1","compiledPlanId":"plan_1","occurredAt":"`) {
				t.Errorf("body %s has its fields out of order", body)
			}
		})
	}
}
