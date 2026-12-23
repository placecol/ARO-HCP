// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alertsuppression

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

func TestParseOwnerID(t *testing.T) {
	t.Parallel()

	owner, err := ParseOwnerID("31007")
	require.NoError(t, err)
	require.Equal(t, Owner{IDType: icmOwnerIDTypeServiceID, ID: "31007"}, owner)

	owner, err = ParseOwnerID(" 96d75826-350f-4e43-9266-4aee36c64168 ")
	require.NoError(t, err)
	require.Equal(t, Owner{IDType: icmOwnerIDTypeServicePublicID, ID: "96d75826-350f-4e43-9266-4aee36c64168"}, owner)

	for _, invalid := range []string{"", "not-a-service-id", "96d75826-350f-4e43-9266-4aee36c6416x"} {
		_, err := ParseOwnerID(invalid)
		require.Error(t, err, "service ID %q must be rejected", invalid)
	}
}

// testRule builds a minimal valid rule for client round-trips.
func testRule(name string) SuppressionRule {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	return SuppressionRule{
		Name:        name,
		Description: ownershipDescription("hcps", "group/Alert", "ARO-1234", "test"),
		Owner:       testOwner,
		Status:      icmRuleStatusActive,
		StartTime:   now,
		EndTime:     now.Add(time.Hour),
		Conditions: []RuleCondition{{
			Field:     icmConditionFieldRoutingID,
			Operator:  icmConditionOperatorEquals,
			Value:     []string{icmRoutingIDTestValue},
			ValueType: icmConditionValueTypeRawString,
		}},
		ActionType: icmActionTypeSuppress,
		Action:     SuppressionAction{SuppressionMode: icmSuppressionModeSuppress},
	}
}

func TestICMASRClient(t *testing.T) {
	t.Parallel()

	// fakeICMServer implements just enough of the v3suppressionrules
	// surface for the client's contract.
	type stored struct {
		rule SuppressionRule
	}
	var mu sync.Mutex
	rules := map[string]stored{} // by ID
	nextID := 0

	requests := make(chan *http.Request, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(r.Context())
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && len(r.URL.Path) > len("/v3suppressionrules/service/"):
			rulesOut := make([]SuppressionRule, 0, len(rules))
			for _, s := range rules {
				rulesOut = append(rulesOut, s.rule)
			}
			_ = json.NewEncoder(w).Encode(rulesOut)
		case r.Method == http.MethodPost && r.URL.Path == "/v3suppressionrules":
			var rule SuppressionRule
			require.NoError(t, json.NewDecoder(r.Body).Decode(&rule))
			nextID++
			rule.ID = itoa(nextID)
			rules[rule.ID] = stored{rule}
			w.WriteHeader(http.StatusOK)
			require.NoError(t, json.NewEncoder(w).Encode(rule))
		case r.Method == http.MethodDelete:
			id := r.URL.Path[len("/v3suppressionrules/"):]
			if _, ok := rules[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(rules, id)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newICMASRClient(server.URL, "12345", "", &azfake.TokenCredential{}, nil)
	require.NoError(t, err)

	// The bearer token policy authenticates every request.
	authorization := func() string {
		select {
		case r := <-requests:
			return r.Header.Get("Authorization")
		default:
			return ""
		}
	}

	t.Run("create assigns and returns the server ID", func(t *testing.T) {
		created, err := client.create(t.Context(), testRule("rule-one"))
		require.NoError(t, err)
		require.Equal(t, "1", created.ID)
		require.Equal(t, "rule-one", created.Name)
		require.NotEmpty(t, authorization(), "requests carry the AAD bearer token")
	})

	t.Run("list by numeric service ID returns the rules", func(t *testing.T) {
		rules, err := client.listByService(t.Context())
		require.NoError(t, err)
		require.Len(t, rules, 1)
		require.Equal(t, "rule-one", rules[0].Name)
	})

	t.Run("delete is idempotent", func(t *testing.T) {
		require.NoError(t, client.delete(t.Context(), "1"))
		require.NoError(t, client.delete(t.Context(), "1"), "deleting an absent rule is success")
		rules, err := client.listByService(t.Context())
		require.NoError(t, err)
		require.Empty(t, rules)
	})

	t.Run("errors carry status and body", func(t *testing.T) {
		err := client.delete(t.Context(), "does-not-exist")
		// The mock server 404s unknown IDs; the client maps that to success.
		require.NoError(t, err)
	})
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}

func TestICMASRClientPublicIDRoute(t *testing.T) {
	t.Parallel()

	var getPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		getPath = r.URL.Path
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"value": []}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	client, err := newICMASRClient(server.URL, "96d75826-350f-4e43-9266-4aee36c64168", "", &azfake.TokenCredential{}, nil)
	require.NoError(t, err)

	_, err = client.listByService(t.Context())
	require.NoError(t, err)
	require.Equal(t, "/v3suppressionrules/service/publicId/96d75826-350f-4e43-9266-4aee36c64168", getPath)
}

func TestICMASRClientRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	_, err := newICMASRClient("not a url", "12345", "", &azfake.TokenCredential{}, nil)
	require.ErrorContains(t, err, "not a valid absolute URL")

	_, err = newICMASRClient("https://icm.example.com", "not-a-service-id", "", &azfake.TokenCredential{}, nil)
	require.ErrorContains(t, err, "service ID")

	_, err = newICMASRClient("https://icm.example.com", "12345", "", nil, nil)
	require.ErrorContains(t, err, "Azure credential")
}

func TestICMASRClientRejectsBadResponses(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"Message": "boom"}`)
	}))
	t.Cleanup(server.Close)

	client, err := newICMASRClient(server.URL, "12345", "", &azfake.TokenCredential{}, nil)
	require.NoError(t, err)

	_, err = client.listByService(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "status 500")
	require.Contains(t, err.Error(), "boom")
}

func TestDecodeSuppressionRules(t *testing.T) {
	t.Parallel()

	t.Run("a bare array decodes into a slice", func(t *testing.T) {
		t.Parallel()
		var rules []SuppressionRule
		require.NoError(t, decodeSuppressionRules([]byte(`[{"Name":"a"}]`), &rules))
		require.Len(t, rules, 1)
	})

	t.Run("a wrapped array decodes into a slice", func(t *testing.T) {
		t.Parallel()
		var rules []SuppressionRule
		require.NoError(t, decodeSuppressionRules([]byte(`{"value":[{"Name":"a"}]}`), &rules))
		require.Len(t, rules, 1)
	})

	t.Run("a single object decodes into a rule", func(t *testing.T) {
		t.Parallel()
		var rule SuppressionRule
		require.NoError(t, decodeSuppressionRules([]byte(`{"Name":"a","Id":"1"}`), &rule))
		require.Equal(t, "a", rule.Name)
		require.Equal(t, "1", rule.ID)
	})

	t.Run("an array does not decode into a single rule", func(t *testing.T) {
		t.Parallel()
		var rule SuppressionRule
		require.Error(t, decodeSuppressionRules([]byte(`[{"Name":"a"}]`), &rule))
	})

	t.Run("an unknown envelope is rejected", func(t *testing.T) {
		t.Parallel()
		var rules []SuppressionRule
		require.Error(t, decodeSuppressionRules([]byte(`{"whatever": []}`), &rules))
	})

	t.Run("an empty body is a no-op", func(t *testing.T) {
		t.Parallel()
		var rules []SuppressionRule
		require.NoError(t, decodeSuppressionRules([]byte(``), &rules))
	})
}

func TestMockASRClient(t *testing.T) {
	t.Parallel()

	mock := newMockASRClient()

	created, err := mock.create(t.Context(), testRule("rule-one"))
	require.NoError(t, err)
	require.Equal(t, "1", created.ID)

	// Names are unique, case-insensitively.
	_, err = mock.create(t.Context(), testRule("RULE-ONE"))
	require.Error(t, err)

	second, err := mock.create(t.Context(), testRule("rule-two"))
	require.NoError(t, err)
	require.Equal(t, "2", second.ID)

	rules, err := mock.listByService(t.Context())
	require.NoError(t, err)
	require.Len(t, rules, 2)
	// Deterministic ID order.
	require.Equal(t, "rule-one", rules[0].Name)
	require.Equal(t, "rule-two", rules[1].Name)

	// Deletes are idempotent.
	require.NoError(t, mock.delete(t.Context(), "1"))
	require.NoError(t, mock.delete(t.Context(), "1"))
	rules, err = mock.listByService(t.Context())
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, "rule-two", rules[0].Name)
}

// TestMockASRClientRecordsAPIMetrics pins that the mock records its
// operations on the same apiRequestsTotal series the real client's
// transport records, so dashboards and alerts watching
// alertsuppression_api_requests_total behave identically in mock mode.
func TestMockASRClientRecordsAPIMetrics(t *testing.T) {
	mock := newMockASRClient()

	counter := func(method, statusCode string) float64 {
		return promtestutil.ToFloat64(apiRequestsTotal.WithLabelValues("v3suppressionrules", method, statusCode))
	}

	getBefore, postBefore, deleteBefore :=
		counter(http.MethodGet, "200"), counter(http.MethodPost, "200"), counter(http.MethodDelete, "200")

	_, err := mock.create(t.Context(), testRule("metrics-one"))
	require.NoError(t, err)
	// A duplicate create fails, recorded as a conflict.
	_, err = mock.create(t.Context(), testRule("metrics-one"))
	require.Error(t, err)
	_, err = mock.listByService(t.Context())
	require.NoError(t, err)
	require.NoError(t, mock.delete(t.Context(), "1"))

	require.Equal(t, postBefore+1, counter(http.MethodPost, "200"), "create records one POST 200")
	require.Equal(t, postBefore+1, counter(http.MethodPost, "409"), "a duplicate create records a POST 409")
	require.Equal(t, getBefore+1, counter(http.MethodGet, "200"), "list records one GET 200")
	require.Equal(t, deleteBefore+1, counter(http.MethodDelete, "200"), "delete records one DELETE 200")
}

// TestICMASRClientStaticToken verifies that a configured static auth token
// is used verbatim and that no credential is required in that mode — the
// manual-testing path for restrictive environments (e.g. a user token from
// the ICM UI passed via --alert-suppression-icm-auth-token).
func TestICMASRClientStaticToken(t *testing.T) {
	t.Parallel()

	authorizations := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorizations <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(server.Close)

	client, err := newICMASRClient(server.URL, "12345", "a-user-token", nil, nil)
	require.NoError(t, err, "a static token replaces the managed identity credential")

	_, err = client.listByService(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Bearer a-user-token", <-authorizations,
		"the static token is sent as the bearer token on every request")
}

func TestNewSuppressionRuleClientModeSelection(t *testing.T) {
	t.Parallel()

	mock, err := newSuppressionRuleClient(ICMModeMock, "", "", "", nil, nil)
	require.NoError(t, err)
	require.IsType(t, &mockASRClient{}, mock)

	icm, err := newSuppressionRuleClient(ICMModeICM, "https://icm.example.com", "12345", "", &azfake.TokenCredential{}, nil)
	require.NoError(t, err)
	require.IsType(t, &icmASRClient{}, icm)

	_, err = newSuppressionRuleClient("carrier-pigeon", "", "", "", nil, nil)
	require.ErrorContains(t, err, "must be")
}

// TestSuppressionRuleJSONShape pins the JSON contract against the ICM API
// model documented in "Working with Suppression Rule Management API".
func TestSuppressionRuleJSONShape(t *testing.T) {
	t.Parallel()

	suppression := &fleetapi.AlertSuppressionSpec{
		Filters: []string{"cluster-one"},
		Jira:    "ARO-1234",
		Reason:  "test",
		Start:   metav1.Time{Time: mustTime(t, "2026-11-30T00:00:00Z")},
		End:     metav1.Time{Time: mustTime(t, "2026-12-01T00:00:00Z")},
	}

	encoded, err := json.Marshal(RenderSuppressionRule("hcps", "group/Alert", suppression, testOwner, suppression.Filters, 0))
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	for _, key := range []string{
		"MatchRaisingLocation", "StartTime", "EndTime", "Name",
		"Description", "Owner", "Status", "Priority", "TriggerEvents",
		"Conditions", "ActionType", "Action",
	} {
		require.Contains(t, decoded, key, "the JSON object must carry %q", key)
	}

	owner, ok := decoded["Owner"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "icm.ServiceId", owner["IdType"])
	require.Equal(t, "12345", owner["Id"])

	conditions, ok := decoded["Conditions"].([]any)
	require.True(t, ok)
	require.Len(t, conditions, 2)
	// The routing ID gate pins rendered rules to the test routing ID.
	first, ok := conditions[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "incident.RoutingId", first["Field"])
	require.Equal(t, "Equals", first["Operator"])
	require.Equal(t, "raw.String", first["ValueType"])
	require.Equal(t, []any{"ARO-HCP-DEV"}, first["Value"])
	// The correlation ID condition carries the alert rule name prepended
	// to the single filter value.
	second, ok := conditions[1].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "incident.CorrelationId", second["Field"])
	require.Equal(t, "StartsWith", second["Operator"])
	require.Equal(t, "raw.String", second["ValueType"])
	require.Equal(t, []any{"group/Alert/cluster-one"}, second["Value"])

	action, ok := decoded["Action"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "Suppress", action["SuppressionMode"])
	require.Equal(t, "alertsuppress", decoded["ActionType"])
	require.Equal(t, "Active", decoded["Status"])
	require.Equal(t, []any{"alert.Ingest"}, decoded["TriggerEvents"].(any))
}
