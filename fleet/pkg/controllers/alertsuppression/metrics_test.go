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
	"errors"
	"net/http"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/legacyregistry"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

// statusCodeTransport answers every request with the given status code.
type statusCodeTransport struct {
	statusCode int
}

func (t statusCodeTransport) Do(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: t.statusCode,
		Request:    req,
		Body:       http.NoBody,
	}, nil
}

// errorTransport fails every request without an HTTP response.
type errorTransport struct{}

func (errorTransport) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("transport failure")
}

func TestPublishSuppressionMetrics(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	spec := func(jira string, end time.Time) *fleetapi.AlertSuppressionSpec {
		return &fleetapi.AlertSuppressionSpec{
			Jira:  jira,
			Start: metav1.Time{Time: now.Add(-time.Hour)},
			End:   metav1.Time{Time: end},
		}
	}
	// Each subtest owns a dedicated alert rule, keeping its series apart
	// from every other (parallel) test publishing to the global gauges.
	expectNone := func(t *testing.T, alertRule string) {
		t.Helper()
		require.Empty(t, gaugeSeries(t, suppressionWindowStart, testScope, alertRule))
		require.Empty(t, gaugeSeries(t, suppressionWindowEnd, testScope, alertRule))
		require.Empty(t, gaugeSeries(t, suppressionInfo, testScope, alertRule))
	}

	t.Run("an unended suppression publishes its window and jira", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Unended"
		end := now.Add(time.Hour)
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-1", end), now)
		require.Equal(t, map[string]float64{"": float64(now.Add(-time.Hour).Unix())}, gaugeSeries(t, suppressionWindowStart, testScope, alertRule))
		require.Equal(t, map[string]float64{"": float64(end.Unix())}, gaugeSeries(t, suppressionWindowEnd, testScope, alertRule))
		require.Equal(t, map[string]float64{"ARO-1": 1}, gaugeSeries(t, suppressionInfo, testScope, alertRule))
	})

	t.Run("a jira change replaces the info series", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/JiraChange"
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-1", now.Add(time.Hour)), now)
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-2", now.Add(time.Hour)), now)
		require.Equal(t, map[string]float64{"ARO-2": 1}, gaugeSeries(t, suppressionInfo, testScope, alertRule),
			"only the current jira has a series")
	})

	t.Run("a cleared suppression removes its series", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Cleared"
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-1", now.Add(time.Hour)), now)
		publishSuppressionMetrics(testScope, alertRule, nil, now)
		expectNone(t, alertRule)
	})

	t.Run("an ended suppression removes its series", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/Ended"
		end := now.Add(time.Hour)
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-1", end), now)
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-1", end), end)
		expectNone(t, alertRule)
	})

	t.Run("an ended suppression publishes nothing", func(t *testing.T) {
		t.Parallel()
		const alertRule = "metrics-publish/AlreadyEnded"
		publishSuppressionMetrics(testScope, alertRule, spec("ARO-1", now.Add(-time.Minute)), now)
		expectNone(t, alertRule)
	})
}

func TestClassifyAPIRequest(t *testing.T) {
	t.Parallel()

	const subscription = "/subscriptions/00000000-0000-0000-0000-000000000000"
	tests := []struct {
		name      string
		method    string
		path      string
		api       string
		operation string
	}{
		{
			name:      "get one alert processing rule",
			method:    http.MethodGet,
			path:      subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules/rule-one",
			api:       apiAlertProcessingRules,
			operation: operationGet,
		},
		{
			name:      "list alert processing rules",
			method:    http.MethodGet,
			path:      subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules",
			api:       apiAlertProcessingRules,
			operation: operationList,
		},
		{
			name:      "create or update an alert processing rule",
			method:    http.MethodPut,
			path:      subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules/rule-one",
			api:       apiAlertProcessingRules,
			operation: operationCreate,
		},
		{
			name:      "delete an alert processing rule",
			method:    http.MethodDelete,
			path:      subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/actionRules/rule-one",
			api:       apiAlertProcessingRules,
			operation: operationDelete,
		},
		{
			name:      "get one prometheus rule group",
			method:    http.MethodGet,
			path:      subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/prometheusRuleGroups/group-one",
			api:       apiPrometheusRuleGroups,
			operation: operationGet,
		},
		{
			name:      "list prometheus rule groups",
			method:    http.MethodGet,
			path:      subscription + "/resourceGroups/test-rg/providers/Microsoft.AlertsManagement/prometheusRuleGroups",
			api:       apiPrometheusRuleGroups,
			operation: operationList,
		},
		{
			name:      "resource type matching is case insensitive",
			method:    http.MethodGet,
			path:      subscription + "/resourceGroups/test-rg/providers/microsoft.alertsmanagement/actionRules/rule-one",
			api:       apiAlertProcessingRules,
			operation: operationGet,
		},
		{
			name:      "unrecognized requests keep a bounded api label",
			method:    http.MethodPost,
			path:      subscription + "/providers/Microsoft.AlertsManagement/register",
			api:       "other",
			operation: "post",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequest(test.method, "https://management.azure.com"+test.path, nil)
			require.NoError(t, err)
			api, operation := classifyAPIRequest(req)
			require.Equal(t, test.api, api)
			require.Equal(t, test.operation, operation)
		})
	}
}

func TestWithAPIRequestPolicyCopiesOptions(t *testing.T) {
	t.Parallel()

	shared := &policy.ClientOptions{}
	armOptions := withAPIRequestPolicy(shared)

	// The caller's options — shared across clients — must not be mutated.
	require.Empty(t, shared.PerRetryPolicies)
	require.Empty(t, shared.PerCallPolicies)
	require.Len(t, armOptions.PerRetryPolicies, 1)
}

// TestAPIRequestPolicyRecordsStatusCodes asserts that the policy records
// every request attempt with its HTTP status code: a 404 response, a
// transport failure without a response, and the SDK client's operations
// against the fake server transport. It is deliberately not parallel: the
// API request counter is package-global, and parallel tests would race
// with these delta assertions.
func TestAPIRequestPolicyRecordsStatusCodes(t *testing.T) {
	ctx := t.Context()
	counter := func(operation, statusCode string) float64 {
		return promtestutil.ToFloat64(apiRequestsTotal.WithLabelValues(apiAlertProcessingRules, operation, statusCode))
	}

	const ruleURL = "https://management.azure.com/subscriptions/" + testSubscription +
		"/resourceGroups/" + testResourceGrp + "/providers/Microsoft.AlertsManagement/actionRules/some-rule"
	newPipeline := func(transport policy.Transporter) runtime.Pipeline {
		return runtime.NewPipeline("test", "v0", runtime.PipelineOptions{}, &policy.ClientOptions{
			Transport: transport,
			// Transport failures are retriable by default; pin the
			// attempt count so the delta assertions are exact.
			Retry:            policy.RetryOptions{MaxRetries: -1},
			PerRetryPolicies: []policy.Policy{apiRequestPolicy{}},
		})
	}

	// A 404 response is recorded with its status code. (The fake server
	// transport cannot produce this: its error responders bypass HTTP, so
	// the 404 path is exercised through a raw pipeline.)
	before := counter(operationGet, "404")
	req, err := runtime.NewRequest(ctx, http.MethodGet, ruleURL)
	require.NoError(t, err)
	resp, err := newPipeline(statusCodeTransport{http.StatusNotFound}).Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, before+1, counter(operationGet, "404"))

	// An attempt that fails without an HTTP response is no_response.
	before = counter(operationCreate, "no_response")
	req, err = runtime.NewRequest(ctx, http.MethodPut, ruleURL)
	require.NoError(t, err)
	_, err = newPipeline(errorTransport{}).Do(req)
	require.Error(t, err)
	require.Equal(t, before+1, counter(operationCreate, "no_response"))

	// The SDK client records every wrapper operation, status codes
	// included, without any telemetry at the call sites.
	apr := newFakeAPRServer()
	client := apr.newAPRClient(t)

	rule := RenderAlertProcessingRule(testScope, testAlertRule, suppressionSpec(t, nil), testAMWResourceID, nil, 0)

	before = counter(operationCreate, "200")
	_, err = client.createOrUpdate(ctx, testResourceGrp, rule)
	require.NoError(t, err)
	require.Equal(t, before+1, counter(operationCreate, "200"))

	before = counter(operationDelete, "200")
	err = client.delete(ctx, testResourceGrp, *rule.Name)
	require.NoError(t, err)
	require.Equal(t, before+1, counter(operationDelete, "200"))

	before = counter(operationList, "200")
	_, err = client.listByResourceGroup(ctx, testResourceGrp)
	require.NoError(t, err)
	require.Equal(t, before+1, counter(operationList, "200"))

	// The policy's samples are exposed through the controller registry.
	count, err := promtestutil.GatherAndCount(legacyregistry.DefaultGatherer, "alertsuppression_api_requests_total")
	require.NoError(t, err)
	require.Positive(t, count)
}
