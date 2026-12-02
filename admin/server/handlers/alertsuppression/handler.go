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

// Package alertsuppression implements the Admin API routes for alert
// suppression desired state: operators (via Geneva Actions) declare what to
// suppress — which alert, a filter on the alert labels, for how long, and
// why — and these routes validate the request against the alert rule
// catalog and write it as desired state to CosmosDB. The alert suppression
// controller in the fleet controller-manager renders that desired state
// into the suppression mechanism (Azure alert processing rules); the Admin
// API itself holds no Azure or ICM suppression permission.
package alertsuppression

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	maxPutBodyBytes int64 = 1 << 20 // 1 MiB

	maxSuppressionWindow = 30 * 24 * time.Hour

	maxJiraLength   = 64
	maxReasonLength = 1024

	maxFilters      = 1000
	maxFilterLength = 512
)

type AlertSuppressionRuleListHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
}

func NewAlertSuppressionRuleListHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertSuppressionRuleListHandler {
	return &AlertSuppressionRuleListHandler{fleetDBClient: fleetDBClient}
}

type AlertSuppressionRuleGetHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
}

func NewAlertSuppressionRuleGetHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertSuppressionRuleGetHandler {
	return &AlertSuppressionRuleGetHandler{fleetDBClient: fleetDBClient}
}

type AlertSuppressionRulePutHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
	now           func() time.Time
}

func NewAlertSuppressionRulePutHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertSuppressionRulePutHandler {
	return &AlertSuppressionRulePutHandler{fleetDBClient: fleetDBClient, now: time.Now}
}

type AlertSuppressionRuleDeleteHandler struct {
	fleetDBClient fleetcosmosstorage.FleetDBClient
}

func NewAlertSuppressionRuleDeleteHandler(fleetDBClient fleetcosmosstorage.FleetDBClient) *AlertSuppressionRuleDeleteHandler {
	return &AlertSuppressionRuleDeleteHandler{fleetDBClient: fleetDBClient}
}

type AlertSuppressionRuleListResponse struct {
	Value []AlertSuppressionRuleSummary `json:"value"`
}

type AlertSuppressionRuleSummary struct {
	Scope         string             `json:"scope"`
	AlertRuleName string             `json:"alertRuleName"`
	Filters       []string           `json:"filters,omitempty"`
	Jira          string             `json:"jira"`
	Reason        string             `json:"reason"`
	Start         metav1.Time        `json:"start"`
	End           metav1.Time        `json:"end"`
	Conditions    []metav1.Condition `json:"conditions,omitempty"`
}

type AlertSuppressionRulePutRequest struct {
	// Filters narrows the suppression to alerts whose alert context contains
	// one of these substrings (e.g. cluster IDs). An empty or omitted list
	// suppresses every instance of the named alert rule.
	Filters []string `json:"filters,omitempty"`
	// Jira is the mandatory tracking reference for the follow-up work that
	// retires the suppression.
	Jira string `json:"jira"`
	// Reason is the operator-supplied justification.
	Reason string `json:"reason"`
	// Start/End bound the suppression window (RFC 3339, UTC). End must be in
	// the future and at most maxSuppressionWindow after start.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func (h *AlertSuppressionRuleListHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope := request.PathValue("scope")
	if _, err := fleetapihelpers.ToAlertScopeResourceIDString(scope); err != nil {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid alert suppression scope %q: %v", scope, err)
	}

	// The route is scoped, so the list is a single-partition query over the
	// scope's suppressions.
	iterator, err := h.fleetDBClient.AlertSuppressionRulesInScope(scope).List(ctx, nil)
	if err != nil {
		return utils.TrackError(err)
	}
	suppressions := make([]*fleetapi.AlertSuppressionRule, 0)
	for _, suppression := range iterator.Items(ctx) {
		if suppression != nil && suppression.ResourceID != nil {
			suppressions = append(suppressions, suppression)
		}
	}
	if err := iterator.GetError(); err != nil {
		return utils.TrackError(err)
	}
	slices.SortFunc(suppressions, func(a, b *fleetapi.AlertSuppressionRule) int {
		return strings.Compare(a.Spec.AlertRuleName, b.Spec.AlertRuleName)
	})

	response := AlertSuppressionRuleListResponse{Value: make([]AlertSuppressionRuleSummary, 0, len(suppressions))}
	for _, suppression := range suppressions {
		response.Value = append(response.Value, summarizeSuppression(suppression))
	}

	_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, response)
	return utils.TrackError(writeErr)
}

func (h *AlertSuppressionRuleGetHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope, alertRuleName, err := alertDocumentIdentity(request)
	if err != nil {
		return err
	}

	suppression, err := h.fleetDBClient.AlertSuppressionRules(scope, alertRuleName).Get(ctx, fleetapi.AlertSuppressionRuleResourceName)
	if err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			return coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeNotFound, "",
				"alert suppression rule %v/%v not found", scope, alertRuleName)
		}
		return utils.TrackError(err)
	}

	_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, summarizeSuppression(suppression))
	return utils.TrackError(writeErr)
}

func (h *AlertSuppressionRulePutHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope, alertRuleName, err := alertDocumentIdentity(request)
	if err != nil {
		return err
	}
	entryResourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid suppression identity %v/%v: %v", scope, alertRuleName, err)
	}
	catalogEntry, err := h.fleetDBClient.AlertRuleCatalogEntries(scope).Get(ctx, entryResourceID.Name)
	if err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			return coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"alert rule %v/%v is not in the alert rule catalog", scope, alertRuleName)
		}
		return utils.TrackError(err)
	}
	// The catalog is the source of truth for the alert rule identity: use its
	// canonical scope and alert rule name (Azure matches AlertRuleName
	// case-sensitively) even when the request spelled them differently.
	scope = catalogEntry.Status.Scope
	alertRuleName = catalogEntry.Status.AlertRuleName

	var body AlertSuppressionRulePutRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, request.Body, maxPutBodyBytes)).Decode(&body); err != nil {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid JSON body: %v", err)
	}
	if err := validatePutRequest(body, h.now()); err != nil {
		return err
	}

	suppressionCRUD := h.fleetDBClient.AlertSuppressionRules(scope, alertRuleName)
	existing, err := suppressionCRUD.Get(ctx, fleetapi.AlertSuppressionRuleResourceName)
	switch {
	case err == nil:
		updated := existing.DeepCopy()
		setSpec(updated, scope, alertRuleName, body)
		suppression, err := suppressionCRUD.Replace(ctx, updated, nil)
		if err != nil {
			if cosmosstorageutils.IsPreconditionFailedError(err) || cosmosstorageutils.IsConflictError(err) {
				return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "",
					"concurrent modification of suppression %v/%v, retry the operation", scope, alertRuleName)
			}
			return utils.TrackError(fmt.Errorf("failed to update suppression: %w", err))
		}
		_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, summarizeSuppression(suppression))
		return utils.TrackError(writeErr)
	case cosmosstorageutils.IsNotFoundError(err):
		created := fleetcosmosstorage.NewAlertSuppressionRule(scope, alertRuleName)
		setSpec(created, scope, alertRuleName, body)
		suppression, err := suppressionCRUD.Create(ctx, created, nil)
		if err != nil {
			if cosmosstorageutils.IsConflictError(err) {
				return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "",
					"concurrent creation of suppression %v/%v, retry the operation", scope, alertRuleName)
			}
			return utils.TrackError(fmt.Errorf("failed to create suppression %v/%v", scope, alertRuleName))
		}
		if err != nil {
			return utils.TrackError(err)
		}
		_, writeErr := coreapihelpers.WriteJSONResponse(w, http.StatusOK, summarizeSuppression(suppression))
		return utils.TrackError(writeErr)
	default:
		return utils.TrackError(err)
	}
}

func (h *AlertSuppressionRuleDeleteHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	scope, alertRuleName, err := alertDocumentIdentity(request)
	if err != nil {
		return err
	}

	if err := h.fleetDBClient.AlertSuppressionRules(scope, alertRuleName).Delete(ctx, fleetapi.AlertSuppressionRuleResourceName); err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return utils.TrackError(err)
	}

	w.WriteHeader(http.StatusNoContent)
	return nil
}

func validatePutRequest(body AlertSuppressionRulePutRequest, now time.Time) error {
	if body.Jira == "" {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"jira\" is required")
	}
	if len(body.Jira) > maxJiraLength {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"jira\" must be at most %d characters", maxJiraLength)
	}
	if body.Reason == "" {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"reason\" is required")
	}
	if len(body.Reason) > maxReasonLength {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"reason\" must be at most %d characters", maxReasonLength)
	}
	if body.End.Before(body.Start) {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"end\" must not be before \"start\"")
	}
	if !body.End.After(now) {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"end\" must be in the future: expired windows are not declarable")
	}
	if body.End.Sub(body.Start) > maxSuppressionWindow {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"suppression window must be at most %s; re-declare the suppression to extend it", maxSuppressionWindow)
	}
	if len(body.Filters) > maxFilters {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"\"filters\" must contain at most %d values", maxFilters)
	}
	for _, filter := range body.Filters {
		if filter == "" {
			return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"\"filters\" must not contain empty values")
		}
		if len(filter) > maxFilterLength {
			return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
				"each filter must be at most %d characters", maxFilterLength)
		}
	}
	return nil
}

func setSpec(document *fleetapi.AlertSuppressionRule, scope, alertRuleName string, body AlertSuppressionRulePutRequest) {
	filters := normalizeFilters(body.Filters)
	document.Spec = fleetapi.AlertSuppressionRuleSpec{
		Scope:         scope,
		AlertRuleName: alertRuleName,
		Filters:       filters,
		Jira:          body.Jira,
		Reason:        body.Reason,
		Start:         metav1.Time{Time: body.Start.UTC()},
		End:           metav1.Time{Time: body.End.UTC()},
	}
	// A new declaration invalidates the previous render status: the
	// controller re-renders and reports a fresh condition.
	document.Status.Conditions = nil
}

func normalizeFilters(filters []string) []string {
	if len(filters) == 0 {
		return nil
	}
	unique := make([]string, 0, len(filters))
	for _, filter := range filters {
		if !slices.Contains(unique, filter) {
			unique = append(unique, filter)
		}
	}
	slices.Sort(unique)
	return unique
}

func summarizeSuppression(suppression *fleetapi.AlertSuppressionRule) AlertSuppressionRuleSummary {
	summary := AlertSuppressionRuleSummary{
		Scope:         suppression.Spec.Scope,
		AlertRuleName: suppression.Spec.AlertRuleName,
		Filters:       suppression.Spec.Filters,
		Jira:          suppression.Spec.Jira,
		Reason:        suppression.Spec.Reason,
		Start:         suppression.Spec.Start,
		End:           suppression.Spec.End,
		Conditions:    suppression.Status.Conditions,
	}
	return summary
}

// alertDocumentIdentity resolves and validates the request's (scope,
// alertRuleName) path values via the fleetapihelpers resource ID helpers,
// which reject unknown scopes and alert rule names that cannot be encoded.
func alertDocumentIdentity(request *http.Request) (scope, alertRuleName string, err error) {
	scope = request.PathValue("scope")
	alertRuleName = request.PathValue("alertRuleName")
	if _, err := fleetapihelpers.ToAlertSuppressionRuleResourceIDString(scope, alertRuleName); err != nil {
		return "", "", coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "",
			"invalid suppression identity %v/%v: %v", scope, alertRuleName, err)
	}
	return scope, alertRuleName, nil
}
