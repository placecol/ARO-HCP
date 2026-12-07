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
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testclock "k8s.io/utils/clock/testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	armaprfake "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type fakeAPRServer struct {
	rules       map[string]armalertprocessingrules.AlertProcessingRule
	created     []string
	deleted     []string
	createError error
}

func newFakeAPRServer() *fakeAPRServer {
	return &fakeAPRServer{rules: make(map[string]armalertprocessingrules.AlertProcessingRule)}
}

func (f *fakeAPRServer) newAPRClient(t *testing.T) *armAPRClient {
	t.Helper()
	client, err := armalertprocessingrules.NewClient(
		testSubscription,
		&azfake.TokenCredential{},
		withAPIRequestPolicy(&policy.ClientOptions{
			Transport: armaprfake.NewServerTransport(&armaprfake.Server{
				CreateOrUpdate:              f.createOrUpdate,
				GetByName:                   f.getByName,
				Delete:                      f.delete,
				NewListByResourceGroupPager: f.listByResourceGroup,
			}),
		}),
	)
	require.NoError(t, err)
	return &armAPRClient{client: client}
}

func (f *fakeAPRServer) createOrUpdate(_ context.Context, _ string, _ string, rule armalertprocessingrules.AlertProcessingRule, _ *armalertprocessingrules.ClientCreateOrUpdateOptions) (azfake.Responder[armalertprocessingrules.ClientCreateOrUpdateResponse], azfake.ErrorResponder) {
	if f.createError != nil {
		var errResp azfake.ErrorResponder
		errResp.SetError(f.createError)
		return azfake.Responder[armalertprocessingrules.ClientCreateOrUpdateResponse]{}, errResp
	}
	f.created = append(f.created, *rule.Name)
	stored := rule
	// Mirror the server echoing back a full resource.
	stored.ID = to.Ptr(fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.AlertsManagement/actionRules/%s", testSubscription, testResourceGrp, *rule.Name))
	f.rules[*rule.Name] = stored
	var resp azfake.Responder[armalertprocessingrules.ClientCreateOrUpdateResponse]
	resp.SetResponse(http.StatusOK, armalertprocessingrules.ClientCreateOrUpdateResponse{AlertProcessingRule: stored}, nil)
	return resp, azfake.ErrorResponder{}
}

func (f *fakeAPRServer) getByName(_ context.Context, _ string, ruleName string, _ *armalertprocessingrules.ClientGetByNameOptions) (azfake.Responder[armalertprocessingrules.ClientGetByNameResponse], azfake.ErrorResponder) {
	rule, ok := f.rules[ruleName]
	if !ok {
		var errResp azfake.ErrorResponder
		errResp.SetError(&azcore.ResponseError{StatusCode: http.StatusNotFound})
		return azfake.Responder[armalertprocessingrules.ClientGetByNameResponse]{}, errResp
	}
	var resp azfake.Responder[armalertprocessingrules.ClientGetByNameResponse]
	resp.SetResponse(http.StatusOK, armalertprocessingrules.ClientGetByNameResponse{AlertProcessingRule: rule}, nil)
	return resp, azfake.ErrorResponder{}
}

func (f *fakeAPRServer) delete(_ context.Context, _ string, ruleName string, _ *armalertprocessingrules.ClientDeleteOptions) (azfake.Responder[armalertprocessingrules.ClientDeleteResponse], azfake.ErrorResponder) {
	delete(f.rules, ruleName)
	f.deleted = append(f.deleted, ruleName)
	var resp azfake.Responder[armalertprocessingrules.ClientDeleteResponse]
	resp.SetResponse(http.StatusOK, armalertprocessingrules.ClientDeleteResponse{}, nil)
	return resp, azfake.ErrorResponder{}
}

func (f *fakeAPRServer) listByResourceGroup(_ string, _ *armalertprocessingrules.ClientListByResourceGroupOptions) azfake.PagerResponder[armalertprocessingrules.ClientListByResourceGroupResponse] {
	var pager azfake.PagerResponder[armalertprocessingrules.ClientListByResourceGroupResponse]
	rules := make([]*armalertprocessingrules.AlertProcessingRule, 0, len(f.rules))
	for _, rule := range f.rules {
		rules = append(rules, &rule)
	}
	pager.AddPage(http.StatusOK, armalertprocessingrules.ClientListByResourceGroupResponse{
		List: armalertprocessingrules.List{Value: rules},
	}, nil)
	return pager
}

// fakeRuleGroupLister serves the region's rule groups: paged for listing
// (two groups per page, so tests exercise the paging loop) and by name for
// the cleanup mode's existence checks. A group absent from the slice gets
// a 404; a group present without an entry's rule fails the membership
// check.
type fakeRuleGroupLister struct {
	groups []armprometheusrulegroups.PrometheusRuleGroupResource
	err    error
}

func (f *fakeRuleGroupLister) forEachPage(_ context.Context, _ string, fn func([]armprometheusrulegroups.PrometheusRuleGroupResource) bool) error {
	if f.err != nil {
		return f.err
	}
	const pageSize = 2
	for i := 0; i < len(f.groups); i += pageSize {
		end := min(i+pageSize, len(f.groups))
		if !fn(f.groups[i:end]) {
			return nil
		}
	}
	return nil
}

func (f *fakeRuleGroupLister) get(_ context.Context, _, name string) (armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	for i := range f.groups {
		if f.groups[i].Name != nil && *f.groups[i].Name == name {
			return f.groups[i], nil
		}
	}
	return armprometheusrulegroups.PrometheusRuleGroupResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}
}

const (
	testScope        = "hcps"
	testSubscription = "00000000-0000-0000-0000-000000000000"
	testResourceGrp  = "test-rg"
	testClockTime    = "2026-11-30T12:00:00Z"
	testAlertRule    = "kubernetes-apps/KubePodNotReady"
)

const testAMWResourceID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Monitor/accounts/hcps-test"

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed
}

func newTestController(t *testing.T, resources []any) (*Controller, *fakeAPRServer, *fakeRuleGroupLister) {
	t.Helper()

	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	mockDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, resources)
	require.NoError(t, err)

	apr := newFakeAPRServer()
	groups := &fakeRuleGroupLister{}
	now, err := time.Parse(time.RFC3339, testClockTime)
	require.NoError(t, err)

	controller := &Controller{
		name:            AlertSuppressionControllerName,
		pollInterval:    defaultPollInterval,
		cleanupInterval: defaultCleanupInterval,
		fleetDBClient:   mockDB,
		scopes: []scopeConfig{{
			name:          testScope,
			amwResourceID: testAMWResourceID,
		}},
		promRuleGroupRG: testResourceGrp,
		aprRG:           testResourceGrp,
		subscription:    testSubscription,
		aprClient:       apr.newAPRClient(t),
		promRuleGroups:  groups,
		clock:           testclock.NewFakeClock(now),
	}

	return controller, apr, groups
}

func ruleGroup(name, amwResourceID string, alerts ...string) armprometheusrulegroups.PrometheusRuleGroupResource {
	rules := make([]*armprometheusrulegroups.PrometheusRule, 0, len(alerts))
	for _, alert := range alerts {
		enabled := true
		rules = append(rules, &armprometheusrulegroups.PrometheusRule{
			Alert:   to.Ptr(alert),
			Enabled: &enabled,
		})
	}
	enabled := true
	return armprometheusrulegroups.PrometheusRuleGroupResource{
		Name: to.Ptr(name),
		Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
			Enabled: &enabled,
			Scopes:  []*string{to.Ptr(amwResourceID)},
			Rules:   rules,
		},
	}
}

// suppressedCatalogEntry builds a catalog entry carrying an in-window
// suppression at generation 1 (unacted-on), optionally mutated.
func suppressedCatalogEntry(t *testing.T, scope, alertRuleName string, mutate func(*fleetapi.AlertSuppressionSpec)) *fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entry := fleetcosmosstorage.NewAlertRuleCatalogEntry(scope, alertRuleName)
	entry.Suppression = &fleetapi.AlertSuppressionSpec{
		Start:  metav1.Time{Time: mustTime(t, "2026-11-30T00:00:00Z")},
		End:    metav1.Time{Time: mustTime(t, "2026-12-01T00:00:00Z")},
		Jira:   "ARO-1234",
		Reason: "known-issue investigation",
	}
	entry.Generation = 1
	if mutate != nil {
		mutate(entry.Suppression)
	}
	return entry
}

// suppressionSpec returns the shared in-window suppression spec, optionally
// mutated, for seeding rendered rules.
func suppressionSpec(t *testing.T, mutate func(*fleetapi.AlertSuppressionSpec)) *fleetapi.AlertSuppressionSpec {
	t.Helper()
	entry := suppressedCatalogEntry(t, testScope, testAlertRule, mutate)
	return entry.Suppression
}

func suppressionDocName(t *testing.T, scope, alertRuleName string) string {
	t.Helper()
	name, err := alertRuleDocumentKey(scope, alertRuleName)
	require.NoError(t, err)
	return name
}

// runSync and runCleanup run one reconcile of the respective mode.
func runSync(t *testing.T, controller *Controller) error {
	t.Helper()
	return controller.syncOnce(utils.ContextWithLogger(t.Context(), testr.New(t)), syncReconcileKey)
}

func runCleanup(t *testing.T, controller *Controller) error {
	t.Helper()
	return controller.syncOnce(utils.ContextWithLogger(t.Context(), testr.New(t)), cleanupReconcileKey)
}

// listCatalogEntries returns the catalog entries stored in the test scope's
// partition, keyed by resource ID, following every page.
func listCatalogEntries(t *testing.T, controller *Controller) map[string]*fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entries := make(map[string]*fleetapi.AlertRuleCatalogEntry)
	lister := controller.fleetDBClient.AlertDocumentsInScope(testScope)
	continuationToken := ""
	for {
		page, err := lister.Page(t.Context(), continuationToken, fleetcosmosstorage.AlertEntriesAll, time.Time{})
		require.NoError(t, err)
		for _, entry := range page.Entries {
			if entry.ResourceID != nil {
				entries[entry.ResourceID.String()] = entry
			}
		}
		if page.NextContinuationToken == "" {
			return entries
		}
		continuationToken = page.NextContinuationToken
	}
}

func catalogEntry(t *testing.T, controller *Controller, scope, alertRuleName string) *fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entryResourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	require.NoError(t, err)
	entry, err := controller.fleetDBClient.AlertRuleCatalogEntries(scope).Get(t.Context(), entryResourceID.Name)
	require.NoError(t, err)
	return entry
}

func TestSyncCreatesCatalogEntriesForDiscoveredRules(t *testing.T) {
	t.Parallel()

	controller, _, groups := newTestController(t, nil)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady", "KubeDeploymentNotReady"),
		ruleGroup("hcp-cluster-operators", testAMWResourceID, "ClusterOperatorDegraded"),
	}

	require.NoError(t, runSync(t, controller))
	require.Len(t, listCatalogEntries(t, controller), 3)

	entry := catalogEntry(t, controller, "hcps", "kubernetes-apps/KubePodNotReady")
	require.Equal(t, "hcps", entry.Status.Scope)
	require.Equal(t, "kubernetes-apps/KubePodNotReady", entry.Status.AlertRuleName)

	// A second pass is idempotent: no duplicate documents.
	require.NoError(t, runSync(t, controller))
	require.Len(t, listCatalogEntries(t, controller), 3)
}

func TestSyncSkipsRulesOutsideConfiguredWorkspaces(t *testing.T) {
	t.Parallel()

	controller, _, groups := newTestController(t, nil)
	otherAMW := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Monitor/accounts/other-workspace"
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("elsewhere", otherAMW, "SomeAlert"),
	}

	require.NoError(t, runSync(t, controller))
	require.Empty(t, listCatalogEntries(t, controller), "rule groups on other workspaces are not cataloged")
}

func TestSyncListingFailureIsFailSafe(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, nil)
	groups.err = errors.New("arm listing failed")

	err := runSync(t, controller)
	require.Error(t, err)
	require.Contains(t, err.Error(), "listing prometheus rule groups")
	require.Empty(t, apr.deleted, "nothing is acted on when discovery fails")
}

func TestSyncRendersInWindowSuppressions(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Filters = []string{"cluster-one", "cluster-two", "cluster-three", "cluster-four", "cluster-five", "cluster-six"}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	require.NoError(t, runSync(t, controller))

	// Six filters shard across two rules (five per rule).
	shard0 := APRResourceName(testScope, testAlertRule, 0)
	shard1 := APRResourceName(testScope, testAlertRule, 1)
	require.Len(t, apr.rules, 2)
	require.Len(t, apr.created, 2)

	// The entry is stamped: generation observed, inventory recorded,
	// Rendered=True.
	entry := catalogEntry(t, controller, testScope, testAlertRule)
	require.Equal(t, entry.Generation, entry.Status.ObservedGeneration, "the declaration has been acted on")
	require.Equal(t, []string{shard0, shard1}, entry.Status.RenderedAPRs)
	condition := metaFindCondition(t, entry)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, "Rendered", condition.Reason)

	// A second pass converges without more writes.
	require.NoError(t, runSync(t, controller))
	require.Len(t, apr.created, 2, "steady state creates nothing new")
	require.Empty(t, apr.deleted, "steady state deletes nothing")
}

func TestSyncProcessesEntriesAcrossBatches(t *testing.T) {
	t.Parallel()

	// The Cosmos mock pages with two entries per page and the rule group
	// lister with two groups per page, so five rules exercise both
	// continuation loops.
	controller, apr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, "rule-group/Alert1", nil),
		suppressedCatalogEntry(t, testScope, "rule-group/Alert2", nil),
		suppressedCatalogEntry(t, testScope, "rule-group/Alert3", nil),
		suppressedCatalogEntry(t, testScope, "rule-group/Alert4", nil),
		suppressedCatalogEntry(t, testScope, "rule-group/Alert5", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("rule-group", testAMWResourceID, "Alert1", "Alert2", "Alert3"),
		ruleGroup("rule-group-2", testAMWResourceID, "Alert4", "Alert5"),
	}

	require.NoError(t, runSync(t, controller))

	require.Len(t, apr.rules, 5, "every entry was rendered, regardless of which batch held it")
	for _, alert := range []string{"Alert1", "Alert2", "Alert3", "Alert4", "Alert5"} {
		require.Contains(t, apr.rules, APRResourceName(testScope, "rule-group/"+alert, 0))
	}
}

func TestSyncClearsClearedSuppressions(t *testing.T) {
	t.Parallel()

	// The entry's suppression was cleared (generation bumped) after rules
	// were rendered: the recorded inventory drives their removal.
	controller, apr, groups := newTestController(t, nil)
	entry := suppressedCatalogEntry(t, testScope, testAlertRule, nil)
	entry.Suppression = nil
	shard0 := APRResourceName(testScope, testAlertRule, 0)
	entry.Status.RenderedAPRs = []string{shard0}
	_, err := controller.fleetDBClient.AlertRuleCatalogEntries(testScope).Create(t.Context(), entry, nil)
	require.NoError(t, err)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	rendered := RenderAlertProcessingRule(testScope, testAlertRule, suppressionSpec(t, nil), testAMWResourceID, nil, 0)
	apr.rules[*rendered.Name] = rendered

	require.NoError(t, runSync(t, controller))

	require.Empty(t, apr.rules, "a cleared suppression removes its rendered rules")
	require.Equal(t, []string{shard0}, apr.deleted)

	stored := catalogEntry(t, controller, testScope, testAlertRule)
	require.Nil(t, stored.Suppression)
	require.Empty(t, stored.Status.RenderedAPRs)
	require.Equal(t, stored.Generation, stored.Status.ObservedGeneration)
	require.Equal(t, "NotDeclared", metaFindCondition(t, stored).Reason)
}

func TestSyncRenderFailureKeepsEntryDirty(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	apr.createError = errors.New("arm write failed")

	err := runSync(t, controller)
	require.Error(t, err)

	entry := catalogEntry(t, controller, testScope, testAlertRule)
	condition := metaFindCondition(t, entry)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, "RenderFailed", condition.Reason)
	require.NotEqual(t, entry.Generation, entry.Status.ObservedGeneration,
		"the observed generation is not advanced on failure; the entry stays dirty for retry")
}

func TestSyncCorrectsDriftAndShrunkFilters(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Filters = []string{"cluster-one", "cluster-two", "cluster-three", "cluster-four", "cluster-five", "cluster-six"}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// A drifted rule (someone changed its schedule) converges by
	// re-rendering; a rule the controller does not own is left alone.
	drifted := RenderAlertProcessingRule(testScope, testAlertRule, suppressionSpec(t, nil), testAMWResourceID, nil, 0)
	drifted.Properties.Schedule.EffectiveUntil = to.Ptr("2027-01-01T00:00:00")
	apr.rules[*drifted.Name] = drifted
	foreign := armalertprocessingrules.AlertProcessingRule{
		Name:       to.Ptr("someone-elses-rule"),
		Location:   to.Ptr("Global"),
		Properties: &armalertprocessingrules.AlertProcessingRuleProperties{},
	}
	apr.rules["someone-elses-rule"] = foreign

	require.NoError(t, runSync(t, controller))
	require.Len(t, apr.created, 2, "six filters shard across two rules")
	require.Contains(t, apr.rules, *drifted.Name, "the drifted rule was re-rendered")
	require.Contains(t, apr.rules, "someone-elses-rule", "rules the controller does not own are left alone")

	// The operator re-declares with a single filter: the shrank filter list
	// must retire the second shard.
	shard0 := APRResourceName(testScope, testAlertRule, 0)
	shard1 := APRResourceName(testScope, testAlertRule, 1)
	updated := catalogEntry(t, controller, testScope, testAlertRule).DeepCopy()
	updated.Suppression.Filters = []string{"cluster-one"}
	updated.Generation++
	_, err := controller.fleetDBClient.AlertRuleCatalogEntries(testScope).Replace(t.Context(), updated, nil)
	require.NoError(t, err)

	require.NoError(t, runSync(t, controller))

	require.NotContains(t, apr.rules, shard1, "a shrank filter list retires its surplus shard")
	require.Equal(t, []string{shard1}, apr.deleted)
	require.Equal(t, []string{shard0}, catalogEntry(t, controller, testScope, testAlertRule).Status.RenderedAPRs)
}

func TestCleanupRetiresDisappearedRules(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, nil),
	})
	// KubePodNotReady is gone: the surviving group no longer carries it.
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
	}

	shard0 := APRResourceName(testScope, testAlertRule, 0)
	entry := catalogEntry(t, controller, testScope, testAlertRule)
	entry.Status.RenderedAPRs = []string{shard0}
	_, err := controller.fleetDBClient.AlertRuleCatalogEntries(testScope).Replace(t.Context(), entry, nil)
	require.NoError(t, err)
	rendered := RenderAlertProcessingRule(testScope, testAlertRule, suppressionSpec(t, nil), testAMWResourceID, nil, 0)
	apr.rules[*rendered.Name] = rendered

	require.NoError(t, runCleanup(t, controller))

	// The rendered actual state was deleted first, then the entry (with the
	// suppression declared on it).
	require.Equal(t, []string{shard0}, apr.deleted)
	require.NotContains(t, listCatalogEntries(t, controller), suppressionDocName(t, testScope, testAlertRule))
}

func TestCleanupRetiresRulesOfMissingGroups(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry(testScope, "gone-group/SomeAlert"),
	})
	// The rule's group is absent from the region entirely.
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	require.NoError(t, runCleanup(t, controller))

	require.Empty(t, listCatalogEntries(t, controller),
		"entries of rules whose group is gone are retired; cleanup does not create entries")
	require.Empty(t, apr.deleted, "no APRs were rendered for the retired rule")
}

func TestCleanupDeletesRulesOfElapsedWindows(t *testing.T) {
	t.Parallel()

	// The suppression's window elapsed after it was rendered; the entry is
	// not dirty, so only the cleanup mode removes the rendered rules.
	entry := suppressedCatalogEntry(t, testScope, testAlertRule, nil)
	entry.Suppression.Start = metav1.Time{Time: mustTime(t, "2026-11-29T00:00:00Z")}
	entry.Suppression.End = metav1.Time{Time: mustTime(t, "2026-11-30T01:00:00Z")}
	entry.Status.ObservedGeneration = entry.Generation
	shard0 := APRResourceName(testScope, testAlertRule, 0)
	entry.Status.RenderedAPRs = []string{shard0}

	controller, apr, groups := newTestController(t, []any{entry})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	rendered := RenderAlertProcessingRule(testScope, testAlertRule, suppressionSpec(t, nil), testAMWResourceID, nil, 0)
	apr.rules[*rendered.Name] = rendered

	require.NoError(t, runCleanup(t, controller))

	require.Empty(t, apr.rules, "rendered rules exist only while a suppression is in-window")
	require.Equal(t, []string{shard0}, apr.deleted)

	stored := catalogEntry(t, controller, testScope, testAlertRule)
	require.Empty(t, stored.Status.RenderedAPRs)
	require.Equal(t, "NotInWindow", metaFindCondition(t, stored).Reason)
}

func TestCleanupDeletesOrphanedAPRs(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// An orphan: a rendered rule whose entry does not exist.
	orphan := RenderAlertProcessingRule(testScope, "kubernetes-apps/GoneRule", suppressionSpec(t, nil), testAMWResourceID, nil, 0)
	apr.rules[*orphan.Name] = orphan

	// A rule the controller does not own is left alone.
	foreign := armalertprocessingrules.AlertProcessingRule{
		Name:       to.Ptr("someone-elses-rule"),
		Location:   to.Ptr("Global"),
		Properties: &armalertprocessingrules.AlertProcessingRuleProperties{},
	}
	apr.rules["someone-elses-rule"] = foreign

	require.NoError(t, runCleanup(t, controller))

	require.NotContains(t, apr.rules, *orphan.Name, "rendered rules no entry claims are deleted")
	require.Contains(t, apr.rules, "someone-elses-rule", "rules the controller does not own are left alone")
	require.Equal(t, []string{*orphan.Name}, apr.deleted, "only the orphan is deleted; the dirty entry's rules belong to its sync")
}

func TestNewControllerValidation(t *testing.T) {
	t.Parallel()

	credential := &azfake.TokenCredential{}
	options := testClientOptions(t)
	mockDB := fleetcosmosstoragetesting.NewMockFleetDBClient()

	t.Run("empty config yields a no-op controller", func(t *testing.T) {
		t.Parallel()
		controller, err := NewController(Config{}, mockDB, credential, options)
		require.NoError(t, err)
		require.False(t, controller.enabled())
	})

	t.Run("scopes without resource groups fail", func(t *testing.T) {
		t.Parallel()
		_, err := NewController(Config{Scopes: map[string]string{"hcps": testAMWResourceID}}, mockDB, credential, options)
		require.ErrorContains(t, err, "resource group")
	})

	t.Run("rule groups resource group without the APR resource group fails", func(t *testing.T) {
		t.Parallel()
		_, err := NewController(Config{
			Scopes:          map[string]string{"hcps": testAMWResourceID},
			PromRuleGroupRG: testResourceGrp,
		}, mockDB, credential, options)
		require.ErrorContains(t, err, "alert processing rules resource group")
	})

	t.Run("resource groups without scopes fail", func(t *testing.T) {
		t.Parallel()
		_, err := NewController(Config{
			PromRuleGroupRG: testResourceGrp,
			AprRG:           testResourceGrp,
		}, mockDB, credential, options)
		require.ErrorContains(t, err, "scope")
	})

	t.Run("non-workspace resource IDs fail", func(t *testing.T) {
		t.Parallel()
		_, err := NewController(Config{
			Scopes:          map[string]string{"hcps": "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm"},
			PromRuleGroupRG: testResourceGrp,
			AprRG:           testResourceGrp,
		}, mockDB, credential, options)
		require.ErrorContains(t, err, "not an Azure Monitor Workspace")
	})

	t.Run("configured controller is enabled", func(t *testing.T) {
		t.Parallel()
		controller, err := NewController(Config{
			Scopes:          map[string]string{"hcps": testAMWResourceID},
			PromRuleGroupRG: testResourceGrp,
			AprRG:           "dedicated-apr-rg",
		}, mockDB, credential, options)
		require.NoError(t, err)
		require.True(t, controller.enabled())
		require.Equal(t, defaultPollInterval, controller.pollInterval)
		require.Equal(t, defaultCleanupInterval, controller.cleanupInterval)
		require.Equal(t, "dedicated-apr-rg", controller.aprRG)
	})
}

func TestNormalizeScopesSortsAndValidates(t *testing.T) {
	t.Parallel()

	svcAMW := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Monitor/accounts/services-test"
	scopes, subscription, err := normalizeScopes(map[string]string{
		"services": svcAMW,
		"hcps":     testAMWResourceID,
	})
	require.NoError(t, err)
	require.Equal(t, []scopeConfig{{"hcps", testAMWResourceID}, {"services", svcAMW}}, scopes)
	require.Equal(t, testSubscription, subscription)

	otherSubscription := "/subscriptions/11111111-1111-1111-1111-111111111111/resourceGroups/test-rg/providers/Microsoft.Monitor/accounts/hcps-test"
	_, _, err = normalizeScopes(map[string]string{
		"hcps":     testAMWResourceID,
		"services": otherSubscription,
	})
	require.ErrorContains(t, err, "one subscription")
}

// helpers

func metaFindCondition(t *testing.T, entry *fleetapi.AlertRuleCatalogEntry) metav1.Condition {
	t.Helper()
	for _, condition := range entry.Status.Conditions {
		if condition.Type == fleetapi.ConditionTypeAlertSuppressionRendered {
			return condition
		}
	}
	t.Fatalf("catalog entry has no %s condition", fleetapi.ConditionTypeAlertSuppressionRendered)
	return metav1.Condition{}
}

func testClientOptions(t *testing.T) *policy.ClientOptions {
	t.Helper()
	return &policy.ClientOptions{Cloud: cloud.AzurePublic}
}
