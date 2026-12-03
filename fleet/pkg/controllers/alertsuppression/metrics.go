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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"k8s.io/component-base/metrics/legacyregistry"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

// Reconcile task names, used as the "task" label of the reconcile metrics.
const (
	taskCatalog       = "catalog"
	taskCleanup       = "cleanup"
	taskRender        = "render"
	taskCompensation  = "compensation"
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

	// reconcileTotal counts reconcile outcomes per task (catalog / cleanup /
	// render / compensation).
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

	// reconcileDuration measures reconcile latency per task.
	reconcileDuration = promauto.With(legacyregistry.Registerer()).NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "alertsuppression_reconcile_duration_seconds",
			Help: "Duration of alert suppression reconcile tasks.",
		},
		[]string{"task"},
	)

	// apiRequestsTotal counts ARM and Azure Resource Graph API calls issued
	// by the controller, including throttled (429) responses.
	apiRequestsTotal = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_api_requests_total",
			Help: "Total number of Azure API requests issued by the alert suppression controller.",
		},
		[]string{"api", "operation", "result"},
	)

	// compensationFailures counts suppressed fired alerts the controller
	// could not keep flowing to kusto (APR mechanism only).
	compensationFailures = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertsuppression_compensation_failures_total",
			Help: "Suppressed alerts the alert suppression controller could not keep flowing to kusto.",
		},
		[]string{"scope"},
	)
)

// API names and operations for the apiRequestsTotal metric.
const (
	apiAlertProcessingRules = "alertprocessingrules"
	apiPrometheusRuleGroups = "prometheusrulegroups"
	apiResourceGraph        = "resourcegraph"
	apiEventHub             = "eventhub"

	operationList   = "list"
	operationCreate = "create"
	operationDelete = "delete"
	operationQuery  = "query"
	operationSend   = "send"
)

// recordAPIRequest records the outcome of one Azure API call. Throttled
// responses are distinguished so reconcile falling behind Azure rate limits
// is observable (see the AlertSuppressionApiThrottled alert).
func recordAPIRequest(apiName, operation string, err error) {
	result := "ok"
	if err != nil {
		result = "error"
		var respErr *azcore.ResponseError
		if errors.As(err, &respErr) && respErr.StatusCode == http.StatusTooManyRequests {
			result = "throttled"
		}
	}
	apiRequestsTotal.WithLabelValues(apiName, operation, result).Inc()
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
