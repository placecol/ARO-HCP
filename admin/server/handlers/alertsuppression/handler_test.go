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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// testAlertRuleNoSeparator / testAlertRuleMultiSeparator cover alert
	// rule names with zero and multiple "/" separators.
	testScope                 = "hcps"
	testAlertRule             = "kubernetes-apps/KubePodNotReady"
	testAlertRuleNoSeparator  = "KubePodNotReady"
	testAlertRuleMultiSegment = "kubernetes-apps/deep/KubePodNotReady"
)

func newTestDB(t *testing.T, withCatalogEntry bool) *fleetcosmosstoragetesting.MockFleetDBClient {
	t.Helper()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	var resources []any
	if withCatalogEntry {
		for _, alertRuleName := range []string{testAlertRule, testAlertRuleNoSeparator, testAlertRuleMultiSegment} {
			resources = append(resources, fleetcosmosstorage.NewAlertRuleCatalogEntry(testScope, alertRuleName))
		}
	}
	mockDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, resources)
	require.NoError(t, err)
	return mockDB
}

func newPutHandler(t *testing.T, withCatalogEntry bool) (*AlertSuppressionRulePutHandler, *fleetcosmosstoragetesting.MockFleetDBClient) {
	t.Helper()
	mockDB := newTestDB(t, withCatalogEntry)
	return NewAlertSuppressionRulePutHandler(mockDB), mockDB
}

func validPutBody() AlertSuppressionRulePutRequest {
	now := time.Now().UTC()
	return AlertSuppressionRulePutRequest{
		Filters: []string{"cluster-two", "cluster-one", "cluster-one"},
		Jira:    "ARO-1234",
		Reason:  "Noisy customer during known-issue investigation",
		Start:   now.Add(-time.Hour),
		End:     now.Add(24 * time.Hour),
	}
}

func TestAlertSuppressionRulePutHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		scope             string
		alertRuleName     string
		wantAlertRuleName string
		body              *AlertSuppressionRulePutRequest
		withCatalogEntry  bool
		expectedCloud     string
		expectedError     string
	}{
		{
			name:             "create for a cataloged alert rule",
			scope:            testScope,
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			name:              "mixed case alert rule names resolve to the same document",
			scope:             testScope,
			alertRuleName:     "Kubernetes-Apps/KubePodNotReady",
			wantAlertRuleName: testAlertRule,
			body:              ptrOf(validPutBody()),
			withCatalogEntry:  true,
		},
		{
			name:             "replace an existing suppression",
			scope:            testScope,
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			name:             "reject uncataloged alert rules",
			scope:            testScope,
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: false,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "not in the alert rule catalog",
		},
		{
			name:             "create for a cataloged alert rule without a separator",
			scope:            testScope,
			alertRuleName:    testAlertRuleNoSeparator,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			name:             "create for a cataloged alert rule with multiple separators",
			scope:            testScope,
			alertRuleName:    testAlertRuleMultiSegment,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			scope:            testScope,
			alertRuleName:    "kubernetes-apps~KubePodNotReady",
			name:             "reject alert rule names containing the document name separator",
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "must not contain",
		},
		{
			scope:            "unknown",
			name:             "reject scopes outside the known set",
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    `must one of: "hcps,services"`,
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "require jira",
			body: func() *AlertSuppressionRulePutRequest {
				body := validPutBody()
				body.Jira = ""
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "\"jira\" is required",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "require reason",
			body: func() *AlertSuppressionRulePutRequest {
				body := validPutBody()
				body.Reason = ""
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "\"reason\" is required",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject expired windows",
			body: func() *AlertSuppressionRulePutRequest {
				body := validPutBody()
				body.Start = time.Now().Add(-48 * time.Hour)
				body.End = time.Now().Add(-time.Hour)
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "\"end\" must be in the future",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject windows longer than the cap",
			body: func() *AlertSuppressionRulePutRequest {
				body := validPutBody()
				body.End = body.Start.Add(90 * 24 * time.Hour)
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "at most",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject end before start",
			body: func() *AlertSuppressionRulePutRequest {
				body := validPutBody()
				body.End = body.Start.Add(-time.Minute)
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "must not be before",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject empty filters",
			body: func() *AlertSuppressionRulePutRequest {
				body := validPutBody()
				body.Filters = []string{"", "cluster-one"}
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "empty values",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler, mockDB := newPutHandler(t, tt.withCatalogEntry)
			// Seed an existing suppression for the replace case.
			if tt.name == "replace an existing suppression" {
				seedSuppression(t, mockDB)
			}

			var bodyReader *strings.Reader
			if tt.body != nil {
				encoded, err := json.Marshal(tt.body)
				require.NoError(t, err)
				bodyReader = strings.NewReader(string(encoded))
			}

			path := fmt.Sprintf("/admin/v1/alertsuppressionrules/%s/%s", tt.scope, tt.alertRuleName)
			req := httptest.NewRequest(http.MethodPut, path, bodyReader)
			req.SetPathValue("scope", tt.scope)
			req.SetPathValue("alertRuleName", tt.alertRuleName)
			req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
			recorder := httptest.NewRecorder()

			handlerErr := handler.ServeHTTP(recorder, req)

			if tt.expectedError != "" {
				require.Error(t, handlerErr)
				var cloudErr *coreapi.CloudError
				require.True(t, errors.As(handlerErr, &cloudErr), "expected CloudError but got %T: %v", handlerErr, handlerErr)
				require.Equal(t, tt.expectedCloud, cloudErr.Code)
				require.Contains(t, cloudErr.Message, tt.expectedError)
				return
			}

			require.NoError(t, handlerErr)
			require.Equal(t, http.StatusOK, recorder.Code)

			var summary AlertSuppressionRuleSummary
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &summary))
			require.Equal(t, testScope, summary.Scope)
			wantAlertRuleName := tt.wantAlertRuleName
			if wantAlertRuleName == "" {
				wantAlertRuleName = tt.alertRuleName
			}
			require.Equal(t, wantAlertRuleName, summary.AlertRuleName)
			require.Equal(t, "ARO-1234", summary.Jira)
			// Filters are deduplicated and sorted for stable rendering.
			require.Equal(t, []string{"cluster-one", "cluster-two"}, summary.Filters)
		})
	}
}

func seedSuppression(t *testing.T, mockDB *fleetcosmosstoragetesting.MockFleetDBClient) *fleetapi.AlertSuppressionRule {
	t.Helper()
	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	doc := fleetcosmosstorage.NewAlertSuppressionRule(testScope, testAlertRule)
	doc.Spec.Jira = "ARO-0000"
	doc.Spec.Reason = "original"
	doc.Spec.Start = metav1.Time{Time: time.Now().UTC()}
	doc.Spec.End = metav1.Time{Time: time.Now().UTC().Add(time.Hour)}
	created, err := mockDB.AlertSuppressionRules(testScope, testAlertRule).Create(ctx, doc, nil)
	require.NoError(t, err)
	return created
}

func TestAlertSuppressionRulePutHandlerResetsRenderStatus(t *testing.T) {
	t.Parallel()

	handler, mockDB := newPutHandler(t, true)
	existing := seedSuppression(t, mockDB)

	// Simulate the controller having reported a render status.
	updated := existing.DeepCopy()
	updated.Status.Conditions = []metav1.Condition{{
		Type:   fleetapi.ConditionTypeAlertSuppressionRendered,
		Status: metav1.ConditionTrue,
		Reason: "Rendered",
	}}
	_, err := mockDB.AlertSuppressionRules(testScope, testAlertRule).Replace(utils.ContextWithLogger(t.Context(), testr.New(t)), updated, nil)
	require.NoError(t, err)

	body := validPutBody()
	encoded, err := json.Marshal(body)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/admin/v1/alertsuppressionrules/"+testScope+"/"+testAlertRule, strings.NewReader(string(encoded)))
	req.SetPathValue("scope", testScope)
	req.SetPathValue("alertRuleName", testAlertRule)
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	require.NoError(t, handler.ServeHTTP(recorder, req))
	require.Equal(t, http.StatusOK, recorder.Code)

	stored, err := mockDB.AlertSuppressionRules(testScope, testAlertRule).Get(utils.ContextWithLogger(t.Context(), testr.New(t)), fleetapi.AlertSuppressionRuleResourceName)
	require.NoError(t, err)
	require.Empty(t, stored.Status.Conditions, "a new declaration invalidates the previous render status")
	require.Equal(t, "ARO-1234", stored.Spec.Jira)
}

func TestAlertSuppressionRuleGetHandler(t *testing.T) {
	t.Parallel()

	t.Run("existing suppression", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertSuppressionRuleGetHandler(mockDB)
		seedSuppression(t, mockDB)

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertsuppressionrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)

		var summary AlertSuppressionRuleSummary
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &summary))
		require.Equal(t, "ARO-0000", summary.Jira)
	})

	t.Run("mixed case alert rule names resolve case-insensitively", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertSuppressionRuleGetHandler(mockDB)
		seedSuppression(t, mockDB)

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertsuppressionrules/"+testScope+"/Kubernetes-Apps/KubePodNotReady", nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", "Kubernetes-Apps/KubePodNotReady")
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)
	})

	t.Run("missing suppression returns 404", func(t *testing.T) {
		t.Parallel()
		handler := NewAlertSuppressionRuleGetHandler(newTestDB(t, true))

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertsuppressionrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		handlerErr := handler.ServeHTTP(recorder, req)
		require.Error(t, handlerErr)
		var cloudErr *coreapi.CloudError
		require.True(t, errors.As(handlerErr, &cloudErr))
		require.Equal(t, http.StatusNotFound, cloudErr.StatusCode)
		require.Contains(t, cloudErr.Message, testAlertRule, "the 404 names the missing suppression")
		require.Contains(t, cloudErr.Message, testScope, "the 404 names the missing scope")
	})
}

func TestAlertSuppressionRuleListHandler(t *testing.T) {
	t.Parallel()

	mockDB := newTestDB(t, true)
	handler := NewAlertSuppressionRuleListHandler(mockDB)
	seedSuppression(t, mockDB)

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertsuppressionrules/"+testScope, nil)
	req.SetPathValue("scope", testScope)
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	recorder := httptest.NewRecorder()

	require.NoError(t, handler.ServeHTTP(recorder, req))
	require.Equal(t, http.StatusOK, recorder.Code)

	var response AlertSuppressionRuleListResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Len(t, response.Value, 1)
}

func TestAlertSuppressionRuleListHandlerRejectsUnknownScope(t *testing.T) {
	t.Parallel()

	handler := NewAlertSuppressionRuleListHandler(newTestDB(t, true))

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertsuppressionrules/unknown", nil)
	req.SetPathValue("scope", "unknown")
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	recorder := httptest.NewRecorder()

	handlerErr := handler.ServeHTTP(recorder, req)
	require.Error(t, handlerErr)
	var cloudErr *coreapi.CloudError
	require.True(t, errors.As(handlerErr, &cloudErr), "expected CloudError but got %T: %v", handlerErr, handlerErr)
	require.Equal(t, coreapi.CloudErrorCodeInvalidRequestContent, cloudErr.Code)
	require.Contains(t, cloudErr.Message, "must one of")
}

func TestAlertSuppressionRuleDeleteHandler(t *testing.T) {
	t.Parallel()

	t.Run("existing suppression returns 204", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertSuppressionRuleDeleteHandler(mockDB)
		seedSuppression(t, mockDB)

		req := httptest.NewRequest(http.MethodDelete, "/admin/v1/alertsuppressionrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusNoContent, recorder.Code)

		_, err := mockDB.AlertSuppressionRules(testScope, testAlertRule).Get(utils.ContextWithLogger(t.Context(), testr.New(t)), fleetapi.AlertSuppressionRuleResourceName)
		require.Error(t, err, "the desired state is deleted; the controller clears the rendered actual state")
	})

	t.Run("absent suppression is still 204", func(t *testing.T) {
		t.Parallel()
		handler := NewAlertSuppressionRuleDeleteHandler(newTestDB(t, true))

		req := httptest.NewRequest(http.MethodDelete, "/admin/v1/alertsuppressionrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusNoContent, recorder.Code)
	})
}

func TestValidatePutRequestTimeBoundaries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	// A window ending exactly now is already expired.
	body := validPutBody()
	body.Start = now.Add(-time.Hour)
	body.End = now
	err := validatePutRequest(body, now)
	require.ErrorContains(t, err, "future")

	// The maximum window is accepted; one second more is rejected.
	body.End = body.Start.Add(maxSuppressionWindow)
	require.NoError(t, validatePutRequest(body, now))
	body.End = body.Start.Add(maxSuppressionWindow + time.Second)
	require.ErrorContains(t, validatePutRequest(body, now), "at most")
}

func ptrOf[T any](v T) *T {
	return &v
}
