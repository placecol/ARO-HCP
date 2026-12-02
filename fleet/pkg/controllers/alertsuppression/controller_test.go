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
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testclock "k8s.io/utils/clock/testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	armaprfake "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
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
		&azcorearm.ClientOptions{
			ClientOptions: policy.ClientOptions{
				Transport: armaprfake.NewServerTransport(&armaprfake.Server{
					CreateOrUpdate:              f.createOrUpdate,
					Delete:                      f.delete,
					NewListByResourceGroupPager: f.listByResourceGroup,
				}),
			},
		},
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

type fakeRuleGroupLister struct {
	groups []armprometheusrulegroups.PrometheusRuleGroupResource
	err    error
}

func (f *fakeRuleGroupLister) listByResourceGroup(context.Context, string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	return f.groups, f.err
}

type fakeARGQuerier struct {
	records []map[string]any
	queries []string
	err     error
}

func (f *fakeARGQuerier) query(_ context.Context, query string) ([]map[string]any, error) {
	f.queries = append(f.queries, query)
	return f.records, f.err
}

type fakeEventHubProducer struct {
	bodies [][]byte
	closed bool
}

func (f *fakeEventHubProducer) send(_ context.Context, bodies [][]byte) error {
	f.bodies = append(f.bodies, bodies...)
	return nil
}

func (f *fakeEventHubProducer) close(context.Context) error {
	f.closed = true
	return nil
}

const (
	testScope        = "hcps"
	testSubscription = "00000000-0000-0000-0000-000000000000"
	testResourceGrp  = "test-rg"
	testClockTime    = "2026-11-30T12:00:00Z"
)

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed
}

func newTestController(t *testing.T, resources []any) (*Controller, *fakeAPRServer, *fakeRuleGroupLister, *fakeARGQuerier, *fakeEventHubProducer) {
	t.Helper()

	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	mockDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, resources)
	require.NoError(t, err)

	apr := newFakeAPRServer()
	groups := &fakeRuleGroupLister{}
	arg := &fakeARGQuerier{}
	hub := &fakeEventHubProducer{}
	now, err := time.Parse(time.RFC3339, testClockTime)
	require.NoError(t, err)

	controller := &Controller{
		name:          AlertSuppressionControllerName,
		pollInterval:  defaultPollInterval,
		fleetDBClient: mockDB,
		scopes: []scopeConfig{{
			name:          testScope,
			amwResourceID: testAMWResourceID,
		}},
		promRuleGroupRG: testResourceGrp,
		aprRG:           testResourceGrp,
		subscription:    testSubscription,
		aprClient:       apr.newAPRClient(t),
		ruleGroups:      groups,
		argQuerier:      arg,
		dedup:           newForwardedAlerts(),
		clock:           testclock.NewFakeClock(now),
	}
	// The event hub is wired directly (not lazily) when configured in tests.
	controller.eventHub = hub
	controller.eventHubCfg = eventHubConfig{namespace: "ns", hubName: "metric-alerts"}

	return controller, apr, groups, arg, hub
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

func suppressionDocument(t *testing.T, name, scope, alertRuleName string, mutate func(*fleetapi.AlertSuppressionRule)) *fleetapi.AlertSuppressionRule {
	t.Helper()
	doc := fleetcosmosstorage.NewAlertSuppressionRule(scope, alertRuleName)
	doc.Spec.Start = metav1.Time{Time: mustTime(t, "2026-11-30T00:00:00Z")}
	doc.Spec.End = metav1.Time{Time: mustTime(t, "2026-12-01T00:00:00Z")}
	doc.Spec.Jira = "ARO-1234"
	doc.Spec.Reason = "known-issue investigation"
	if mutate != nil {
		mutate(doc)
	}
	return doc
}

func suppressionDocName(t *testing.T, scope, alertRuleName string) string {
	t.Helper()
	name, err := alertRuleDocumentKey(scope, alertRuleName)
	require.NoError(t, err)
	return name
}

func listSuppressions(t *testing.T, controller *Controller) map[string]*fleetapi.AlertSuppressionRule {
	t.Helper()
	suppressions, err := controller.listSuppressions(t.Context())
	require.NoError(t, err)
	return suppressions
}

func listCatalog(t *testing.T, controller *Controller) map[string]*fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entries, err := controller.listCatalogEntries(t.Context())
	require.NoError(t, err)
	return entries
}

func TestReconcileCatalogCreatesEntriesForDiscoveredRules(t *testing.T) {
	t.Parallel()

	controller, _, groups, _, _ := newTestController(t, nil)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady", "KubeDeploymentNotReady"),
		ruleGroup("hcp-cluster-operators", testAMWResourceID, "ClusterOperatorDegraded"),
	}

	desired, err := controller.reconcileCatalog(t.Context(), testr.New(t))
	require.NoError(t, err)
	require.Len(t, desired, 3)

	entries := listCatalog(t, controller)
	require.Len(t, entries, 3)

	entry, err := controller.fleetDBClient.AlertRuleCatalogEntries("hcps").Get(t.Context(), "kubernetes-apps~KubePodNotReady")
	require.NoError(t, err, "catalog entries are keyed by the encoded join key")
	require.Equal(t, "hcps", entry.Status.Scope)
	require.Equal(t, "kubernetes-apps/KubePodNotReady", entry.Status.AlertRuleName)

	// A second pass is idempotent: no duplicate documents.
	_, err = controller.reconcileCatalog(t.Context(), testr.New(t))
	require.NoError(t, err)
	entries = listCatalog(t, controller)
	require.Len(t, entries, 3)
}

func TestReconcileCatalogSkipsRulesOutsideConfiguredWorkspaces(t *testing.T) {
	t.Parallel()

	controller, _, groups, _, _ := newTestController(t, nil)
	otherAMW := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Monitor/accounts/other-workspace"
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("elsewhere", otherAMW, "SomeAlert"),
		ruleGroup("disabled-group", testAMWResourceID, "SomeAlert"), // disabled below
	}
	groups.groups[1].Properties.Enabled = to.Ptr(false)

	desired, err := controller.reconcileCatalog(t.Context(), testr.New(t))
	require.NoError(t, err)
	require.Empty(t, desired, "rule groups on other workspaces and disabled groups are not cataloged")
}

func TestReconcileCatalogDiscoveryFailureIsFailSafe(t *testing.T) {
	t.Parallel()

	controller, _, groups, _, _ := newTestController(t, nil)
	groups.err = errors.New("arm listing failed")

	desired, err := controller.reconcileCatalog(t.Context(), testr.New(t))
	require.Error(t, err)
	require.Nil(t, desired, "a failed discovery yields no desired set so nothing is cleaned up")

	// The full sync skips the deletion paths on discovery failure, even with
	// stale catalog entries present.
	err = controller.syncOnce(utils.ContextWithLogger(t.Context(), testr.New(t)))
	require.Error(t, err)
	require.NotContains(t, fmt.Sprintf("%v", err), "cleanup:", "cleanup must not run against a partial view")
}

func TestCleanupDisappearedRunsTheDocumentedSequence(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, groups, _, _ := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"), // KubePodNotReady is gone
	}

	// Seed a rendered rule that must be cleaned up with the entry.
	rendered := RenderAlertProcessingRule(
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
		testAMWResourceID, nil, 0)
	apr.rules[*rendered.Name] = rendered

	desired, err := controller.reconcileCatalog(t.Context(), testr.New(t))
	require.NoError(t, err)
	require.NoError(t, controller.cleanupDisappeared(t.Context(), testr.New(t), desired))

	// The rendered actual state was deleted first...
	require.Equal(t, []string{*rendered.Name}, apr.deleted)
	// ...then the desired state, then the catalog entry.
	require.Empty(t, listSuppressions(t, controller), "the suppression document is deleted")
	require.NotContains(t, listCatalog(t, controller), name, "the catalog entry is deleted")
	// The surviving alert rule's entry is untouched.
	require.Len(t, listCatalog(t, controller), 1)
}

func TestCleanupKeepsEntriesForConfiguredScopeOnly(t *testing.T) {
	t.Parallel()

	// An entry in a scope that is no longer configured is treated as
	// disappeared: deconfiguring a scope retires its catalog.
	controller, apr, groups, _, _ := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("services", "kubernetes-apps/KubePodNotReady"),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	desired, err := controller.reconcileCatalog(t.Context(), testr.New(t))
	require.NoError(t, err)
	require.NoError(t, controller.cleanupDisappeared(t.Context(), testr.New(t), desired))

	entries := listCatalog(t, controller)
	require.Len(t, entries, 1)
	require.Contains(t, entries, suppressionDocName(t, "hcps", "kubernetes-apps/KubePodNotReady"),
		"the configured scope keeps its catalog entry; only the deconfigured scope is retired")
	require.NotContains(t, entries, "services~kubernetes-apps~kubepodnotready")
	require.Empty(t, apr.deleted, "no rules were rendered for the deconfigured scope")
}

func TestReconcileSuppressionsRendersInWindowSuppressions(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, groups, _, _ := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", func(doc *fleetapi.AlertSuppressionRule) {
			doc.Spec.Filters = []string{"cluster-one", "cluster-two", "cluster-three", "cluster-four", "cluster-five", "cluster-six"}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	require.NoError(t, controller.reconcileSuppressions(t.Context(), testr.New(t)))

	// Six filters shard across two rules (five per rule).
	require.Len(t, apr.rules, 2)
	require.Len(t, apr.created, 2)
	shard0 := APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 0)
	shard1 := APRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 1)
	require.Contains(t, apr.rules, shard0)
	require.Contains(t, apr.rules, shard1)

	// The suppression reports Rendered=True.
	suppression := listSuppressions(t, controller)[suppressionDocName(t, "hcps", "kubernetes-apps/KubePodNotReady")]
	condition := metaFindCondition(t, suppression)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, "Rendered", condition.Reason)

	// A second pass converges without more writes.
	require.NoError(t, controller.reconcileSuppressions(t.Context(), testr.New(t)))
	require.Len(t, apr.created, 2, "steady state creates nothing new")
}

func TestReconcileSuppressionsOutOfWindowDeletesRules(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, groups, _, _ := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// Render once, then expire the window.
	require.NoError(t, controller.reconcileSuppressions(t.Context(), testr.New(t)))
	require.Len(t, apr.rules, 1)

	docName := suppressionDocName(t, "hcps", "kubernetes-apps/KubePodNotReady")
	existing := listSuppressions(t, controller)[docName]
	require.NotNil(t, existing)
	expired := existing.DeepCopy()
	expired.Spec.Start = metav1.Time{Time: mustTime(t, "2026-11-29T00:00:00Z")}
	expired.Spec.End = metav1.Time{Time: mustTime(t, "2026-11-30T01:00:00Z")}
	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	_, err := controller.fleetDBClient.AlertSuppressionRules("hcps", "kubernetes-apps/KubePodNotReady").Replace(ctx, expired, nil)
	require.NoError(t, err)

	require.NoError(t, controller.reconcileSuppressions(t.Context(), testr.New(t)))
	require.Empty(t, apr.rules, "rules exist only while a suppression is in-window")

	suppression := listSuppressions(t, controller)[suppressionDocName(t, "hcps", "kubernetes-apps/KubePodNotReady")]
	condition := metaFindCondition(t, suppression)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, "NotInWindow", condition.Reason)
}

func TestReconcileSuppressionsSkipsUncatalogedRules(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, _, _, _ := newTestController(t, []any{
		// No catalog entry for the alert rule: it disappeared upstream and
		// the cleanup sequence is pending.
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
	})

	// Seed a stale rendered rule; it must be deleted even though the
	// suppression is still in-window.
	rendered := RenderAlertProcessingRule(
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
		testAMWResourceID, nil, 0)
	apr.rules[*rendered.Name] = rendered

	require.NoError(t, controller.reconcileSuppressions(t.Context(), testr.New(t)))
	require.Empty(t, apr.rules, "uncataloged alert rules must not be suppressed")

	suppression := listSuppressions(t, controller)[suppressionDocName(t, "hcps", "kubernetes-apps/KubePodNotReady")]
	condition := metaFindCondition(t, suppression)
	require.Equal(t, "AlertRuleNotCataloged", condition.Reason)
}

func TestReconcileSuppressionsCorrectsDriftAndOrphans(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, groups, _, _ := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// A drifted rule (someone changed its schedule) and an orphan (a rule
	// left over from a filter list that shrank) both converge.
	drifted := RenderAlertProcessingRule(
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
		testAMWResourceID, nil, 0)
	drifted.Properties.Schedule.EffectiveUntil = to.Ptr("2027-01-01T00:00:00")
	apr.rules[*drifted.Name] = drifted

	orphan := RenderAlertProcessingRule(
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
		testAMWResourceID, []string{"gone"}, 1)
	apr.rules[*orphan.Name] = orphan

	// A rule the controller does not own is left alone.
	foreign := armalertprocessingrules.AlertProcessingRule{
		Name:       to.Ptr("someone-elses-rule"),
		Location:   to.Ptr("Global"),
		Properties: &armalertprocessingrules.AlertProcessingRuleProperties{},
	}
	apr.rules["someone-elses-rule"] = foreign

	require.NoError(t, controller.reconcileSuppressions(t.Context(), testr.New(t)))

	require.Len(t, apr.rules, 2, "one re-rendered rule and the untouched foreign rule remain")
	require.Contains(t, apr.rules, *drifted.Name)
	require.Contains(t, apr.rules, "someone-elses-rule")
	require.NotContains(t, apr.rules, *orphan.Name)
	require.Equal(t, []string{*orphan.Name}, apr.deleted)
	require.Equal(t, []string{*drifted.Name}, apr.created)
}

func TestReconcileSuppressionsRenderFailureIsReported(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, groups, _, _ := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	apr.createError = errors.New("arm write failed")

	err := controller.reconcileSuppressions(t.Context(), testr.New(t))
	require.Error(t, err)

	suppression := listSuppressions(t, controller)[suppressionDocName(t, "hcps", "kubernetes-apps/KubePodNotReady")]
	condition := metaFindCondition(t, suppression)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, "RenderFailed", condition.Reason)
}

func TestCompensateForwardsSuppressedCatalogedAlerts(t *testing.T) {
	t.Parallel()

	controller, _, groups, arg, hub := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// Two suppressed fired alerts: one cataloged, one belonging to a rule
	// outside the catalog.
	arg.records = []map[string]any{
		{
			"alertId": "alert-1",
			"essentials": map[string]any{
				"alertRule":        "kubernetes-apps/KubePodNotReady",
				"severity":         "Sev3",
				"monitorCondition": "Fired",
				"signalType":       "Metric",
				"monitorService":   "Platform",
				"startDateTime":    "2026-11-30T11:00:00.0000000Z",
				"targetResource":   "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm",
				"name":             "alert-1",
			},
			"alertContext": map[string]any{"labels": map[string]any{"cluster": "cluster-one"}},
		},
		{
			"alertId":    "alert-2",
			"essentials": map[string]any{"alertRule": "uncataloged/Rule"},
		},
	}

	require.NoError(t, controller.compensate(t.Context(), testr.New(t)))

	require.Len(t, hub.bodies, 1, "only the cataloged alert is forwarded")

	var envelope map[string]any
	require.NoError(t, json.Unmarshal(hub.bodies[0], &envelope))
	data := envelope["data"].(map[string]any)
	essentials := data["essentials"].(map[string]any)
	require.Equal(t, "alert-1", essentials["alertId"])
	require.Equal(t, "kubernetes-apps/KubePodNotReady", essentials["alertRule"])
	require.Equal(t, "Sev3", essentials["severity"])
	require.Equal(t, "Fired", essentials["monitorCondition"])
	require.Equal(t, "Platform", essentials["monitoringService"])
	require.Equal(t, "2026-11-30T11:00:00.0000000Z", essentials["firedDateTime"])
	require.Equal(t, []any{"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm"}, essentials["alertTargetIDs"])
	require.Equal(t, map[string]any{"labels": map[string]any{"cluster": "cluster-one"}}, data["alertContext"])

	// The query targets suppressed fired alerts.
	require.Len(t, arg.queries, 1)
	require.Contains(t, arg.queries[0], "isSuppressed")
	require.Contains(t, arg.queries[0], "Fired")

	// A second pass dedups: the alert is not forwarded again.
	require.NoError(t, controller.compensate(t.Context(), testr.New(t)))
	require.Len(t, hub.bodies, 1)
}

func TestCompensateReportsFailures(t *testing.T) {
	t.Parallel()

	controller, _, _, arg, hub := newTestController(t, []any{
		fleetcosmosstorage.NewAlertRuleCatalogEntry("hcps", "kubernetes-apps/KubePodNotReady"),
	})
	arg.records = []map[string]any{
		{
			"alertId":    "alert-1",
			"essentials": map[string]any{"alertRule": "kubernetes-apps/KubePodNotReady"},
		},
	}

	// Make the producer fail by replacing it with a failing fake.
	controller.eventHub = &failingEventHubProducer{}

	err := controller.compensate(t.Context(), testr.New(t))
	require.ErrorContains(t, err, "pushing 1 suppressed alert records")
	require.Empty(t, hub.bodies)

	// The alert is not marked as forwarded, so a later pass retries it.
	require.False(t, controller.dedup.seen("alert-1", controller.clock.Now()))
}

func TestCompensateNoopWithoutConfiguration(t *testing.T) {
	t.Parallel()

	controller, _, _, arg, _ := newTestController(t, nil)
	controller.eventHub = nil
	controller.eventHubCfg = eventHubConfig{}

	require.NoError(t, controller.compensate(t.Context(), testr.New(t)))
	require.Empty(t, arg.queries, "without an event hub the resource graph is not queried")
}

type failingEventHubProducer struct{}

func (failingEventHubProducer) send(context.Context, [][]byte) error { return errors.New("hub down") }
func (failingEventHubProducer) close(context.Context) error          { return nil }

func TestSyncOnceRunsAllTasks(t *testing.T) {
	t.Parallel()

	name := "hcps~kubernetes-apps~KubePodNotReady"
	controller, apr, groups, arg, hub := newTestController(t, []any{
		suppressionDocument(t, name, "hcps", "kubernetes-apps/KubePodNotReady", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	arg.records = []map[string]any{
		{
			"alertId":    "alert-1",
			"essentials": map[string]any{"alertRule": "kubernetes-apps/KubePodNotReady"},
		},
	}

	require.NoError(t, controller.syncOnce(utils.ContextWithLogger(t.Context(), testr.New(t))))

	// The full flow ran: catalog entry created, suppression rendered, and
	// the suppressed alert compensated.
	require.Len(t, listCatalog(t, controller), 1)
	require.Len(t, apr.rules, 1)
	require.Len(t, hub.bodies, 1)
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

func TestEHNamespaceFQDN(t *testing.T) {
	t.Parallel()

	fqdn, err := eventHubNamespaceFQDN("Hcp-Test-Auditlogs-eh", testClientOptions(t).Cloud)
	require.NoError(t, err)
	require.Equal(t, "hcp-test-auditlogs-eh.servicebus.windows.net", fqdn)

	_, err = eventHubNamespaceFQDN("ns", unknownCloudConfiguration())
	require.ErrorContains(t, err, "cannot determine")
}

func TestForwardedAlertsPrune(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	dedup := newForwardedAlerts()
	dedup.mark("old", now.Add(-2*dedupTTL))
	dedup.mark("new", now)

	dedup.prune(now, dedupTTL)
	require.False(t, dedup.seen("old", now))
	require.True(t, dedup.seen("new", now))
}

// helpers

func metaFindCondition(t *testing.T, suppression *fleetapi.AlertSuppressionRule) metav1.Condition {
	t.Helper()
	for _, condition := range suppression.Status.Conditions {
		if condition.Type == fleetapi.ConditionTypeAlertSuppressionRendered {
			return condition
		}
	}
	t.Fatalf("suppression has no %s condition", fleetapi.ConditionTypeAlertSuppressionRendered)
	return metav1.Condition{}
}

func testClientOptions(t *testing.T) *policy.ClientOptions {
	t.Helper()
	return &policy.ClientOptions{Cloud: cloud.AzurePublic}
}

func unknownCloudConfiguration() cloud.Configuration {
	return cloud.Configuration{ActiveDirectoryAuthorityHost: "https://login.unknown.example/"}
}
