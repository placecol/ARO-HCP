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
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"k8s.io/component-base/metrics/legacyregistry"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// Reconcile task names, used as the "task" label of the reconcile metrics.
// Each corresponds to one reconcile mode; a task fires once per mode run.
const (
	taskSync          = "sync"
	taskCleanup       = "cleanup"
	taskResultSuccess = "success"
	taskResultError   = "error"
)

var (
	// activeSuppressions tracks the suppression state of every cataloged
	// alert rule: 1 when a suppression is in-window, 0 when not. Emitting
	// a series per catalog entry means the metric always has data (0 rather
	// than absent series when nothing is suppressed). The Jira reference is
	// deliberately not a label — it is free-form operator input with
	// unbounded cardinality.
	activeSuppressions = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_active",
			Help: "1 when the alert rule has an in-window suppression, 0 otherwise. Always present for every cataloged rule.",
		},
		[]string{"scope", "alert_rule"},
	)

	// actualRules tracks rendered rule resources present in the suppression
	// mechanism, against mechanism-specific caps (1000 alert processing rules
	// per subscription for the APR mechanism).
	actualRules = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_actual_rules",
			Help: "Rendered suppression rule resources present in the suppression mechanism.",
		},
		[]string{"mechanism", "subscription"},
	)

	// stuckRules tracks rendered rules that should no longer exist (their
	// suppression window elapsed, the suppression was cleared, or the alert
	// rule disappeared upstream) but could not be deleted. A stuck rule can
	// silently mask real alerts.
	stuckRules = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_stuck_rules",
			Help: "Rendered suppression rules persisting past their window or after their suppression was cleared.",
		},
		[]string{"mechanism", "subscription"},
	)

	// catalogRules tracks alert rules discovered per Azure Monitor Workspace
	// (catalog size).
	catalogRules = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "alertsuppression_catalog_rules",
			Help: "Alert rules discovered per Azure Monitor Workspace (alert rule catalog size).",
		},
		[]string{"scope"},
	)

	// reconcileTotal counts reconcile outcomes per task (load / reconcile /
	// finalize).
	reconcileTotal = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_reconcile_total",
			Help: "Total number of alert suppression reconcile cycles per task and result.",
		},
		[]string{"task", "result"},
	)

	// reconcileErrors counts failed reconcile cycles per task and a bounded
	// error class, so the dashboard and alerts can answer "what kind of
	// failure" (RBAC, throttling, missing resource, ...) without reading
	// logs. The class is derived from the underlying error (see errorClass);
	// raw error strings are deliberately NOT used as label values to keep
	// cardinality bounded.
	reconcileErrors = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_reconcile_errors_total",
			Help: "Failed alert suppression reconcile cycles per task and error class.",
		},
		[]string{"task", "error_class"},
	)

	// reconcileDuration measures reconcile latency per task. Buckets must
	// not use the Prometheus defaults (max 10s): the hourly cleanup task
	// walks the whole alert rule catalog with per-rule Azure API calls,
	// so a single cleanup pass can run well past 10s. Observations beyond
	// the top bucket would land in +Inf and hide the true p99, so the
	// buckets here extend to cover cleanup-scale durations while keeping
	// fine granularity at sync-scale durations (sync runs every poll
	// interval and is expected to stay in the low seconds).
	reconcileDuration = promauto.With(legacyregistry.Registerer()).NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "alertsuppression_reconcile_duration_seconds",
			Help: "Duration of alert suppression reconcile tasks.",
			Buckets: []float64{
				0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600,
			},
		},
		[]string{"task"},
	)

	// apiRequestsTotal counts Azure API request attempts issued by the
	// controller's clients — each retried attempt included — recorded by
	// HTTP status code (see apiRequestPolicy) so dashboards can distinguish
	// benign outcomes (404 on a first-render get or an already-absent
	// delete, 429 throttling absorbed by the retry policy) from real
	// failures.
	apiRequestsTotal = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_api_requests_total",
			Help: "Total number of Azure API request attempts issued by the alert suppression controller, by HTTP status code.",
		},
		[]string{"api", "operation", "status_code"},
	)
)

// API names and operations for the apiRequestsTotal metric.
const (
	apiAlertProcessingRules = "alertprocessingrules"
	apiPrometheusRuleGroups = "prometheusrulegroups"

	operationList   = "list"
	operationGet    = "get"
	operationCreate = "create"
	operationDelete = "delete"
)

// recordAPIRequest records one Azure API request attempt by its HTTP
// status code, so the Azure API Request Rate dashboard shows what ARM
// actually returned (200, 404, 429, ...) rather than a generic ok/error.
// Attempts that fail without an HTTP response (network errors,
// cancellations) are recorded as no_response.
func recordAPIRequest(apiName, operation string, resp *http.Response) {
	result := "no_response"
	if resp != nil {
		result = strconv.Itoa(resp.StatusCode)
	}
	apiRequestsTotal.WithLabelValues(apiName, operation, result).Inc()
}

// apiRequestPolicy is an azcore per-retry pipeline policy that records
// every Azure API request attempt the controller's clients issue, so the
// API request metric is maintained consistently without per-call-site
// telemetry in the reconcile logic. Because it sits inside the retry
// loop, what it counts matches what ARM sees: retried attempts are each
// recorded — including 429s the retry policy absorbs — as are outcomes
// the SDK otherwise swallows, like the 404 of an idempotent delete.
type apiRequestPolicy struct{}

// Do implements policy.Policy.
func (apiRequestPolicy) Do(req *policy.Request) (*http.Response, error) {
	api, operation := classifyAPIRequest(req.Raw())
	resp, err := req.Next()
	recordAPIRequest(api, operation, resp)
	return resp, err
}

// withAPIRequestPolicy returns ARM client options carrying clientOptions
// plus the API request policy, installed per-retry. The options are
// copied; the caller's struct — shared across clients — is not mutated.
func withAPIRequestPolicy(clientOptions *policy.ClientOptions) *azcorearm.ClientOptions {
	options := azcorearm.ClientOptions{ClientOptions: *clientOptions}
	options.PerRetryPolicies = make([]policy.Policy, len(clientOptions.PerRetryPolicies), len(clientOptions.PerRetryPolicies)+1)
	copy(options.PerRetryPolicies, clientOptions.PerRetryPolicies)
	options.PerRetryPolicies = append(options.PerRetryPolicies, apiRequestPolicy{})
	return &options
}

// classifyAPIRequest derives the metric's api and operation labels from
// the request line. Both clients talk to the Microsoft.AlertsManagement
// provider, so the resource type path segment identifies the API; the
// HTTP method plus whether the path addresses one resource or its
// collection identifies the operation. Unrecognized requests (e.g.
// resource provider registration) keep a bounded "other" api label with
// the lowercased method as the operation.
func classifyAPIRequest(req *http.Request) (api, operation string) {
	api = "other"
	operation = strings.ToLower(req.Method)

	// Request paths address one resource or its collection:
	// /subscriptions/{sub}/resourceGroups/{rg}/providers/Microsoft.AlertsManagement/<type>[/{name}]
	segments := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	for i := 0; i+2 < len(segments); i++ {
		if !strings.EqualFold(segments[i], "providers") {
			continue
		}
		resourceType := segments[i+1] + "/" + segments[i+2]
		switch {
		case strings.EqualFold(resourceType, "microsoft.alertsmanagement/actionrules"):
			api = apiAlertProcessingRules
		case strings.EqualFold(resourceType, "microsoft.alertsmanagement/prometheusrulegroups"):
			api = apiPrometheusRuleGroups
		}
		switch req.Method {
		case http.MethodGet:
			// A trailing resource name addresses one resource; its
			// absence addresses the collection.
			operation = operationList
			if i+3 < len(segments) {
				operation = operationGet
			}
		case http.MethodPut, http.MethodPatch:
			operation = operationCreate
		case http.MethodDelete:
			operation = operationDelete
		}
		return api, operation
	}
	return api, operation
}

// errorClass classifies a reconcile error into a bounded set of dashboard-
// and alert-friendly categories. Azure API responses carry the most
// actionable signal (authorization, throttling, missing or conflicting
// resources), so azcore.ResponseError status codes drive the mapping;
// everything else falls back to a small number of generic classes.
func errorClass(err error) string {
	if err == nil {
		return ""
	}
	var respErr *azcore.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.StatusCode {
		case http.StatusForbidden, http.StatusUnauthorized:
			return "authz"
		case http.StatusTooManyRequests:
			return "throttled"
		case http.StatusNotFound:
			return "notfound"
		case http.StatusConflict, http.StatusPreconditionFailed:
			return "conflict"
		default:
			return "azure"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "other"
}
