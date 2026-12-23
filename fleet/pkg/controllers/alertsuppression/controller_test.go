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
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testclock "k8s.io/utils/clock/testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// fakeASRServer wraps the in-memory mock suppression rule store with test
// instrumentation: recorded calls and injectable failures.
type fakeASRServer struct {
	*mockASRClient

	mu           sync.Mutex
	createdNames []string
	deletedIDs   []string
	createError  error
	deleteError  error
}

func newFakeASRServer() *fakeASRServer {
	return &fakeASRServer{mockASRClient: newMockASRClient()}
}

func (f *fakeASRServer) create(ctx context.Context, rule SuppressionRule) (SuppressionRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createError != nil {
		return SuppressionRule{}, f.createError
	}
	created, err := f.mockASRClient.create(ctx, rule)
	if err != nil {
		return SuppressionRule{}, err
	}
	f.createdNames = append(f.createdNames, rule.Name)
	return created, nil
}

func (f *fakeASRServer) delete(ctx context.Context, ruleID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteError != nil {
		return f.deleteError
	}
	f.deletedIDs = append(f.deletedIDs, ruleID)
	return f.mockASRClient.delete(ctx, ruleID)
}

// seed inserts a rule into the store without recording it as a
// controller-issued call.
func (f *fakeASRServer) seed(rule SuppressionRule) SuppressionRule {
	created, err := f.mockASRClient.create(context.Background(), rule)
	if err != nil {
		panic(err)
	}
	return created
}

// rules returns the rules currently in the store, keyed by name.
func (f *fakeASRServer) rules() map[string]SuppressionRule {
	rules, _ := f.listByService(context.Background())
	byName := make(map[string]SuppressionRule, len(rules))
	for _, rule := range rules {
		byName[rule.Name] = rule
	}
	return byName
}

// fakeRuleGroupLister serves the region's rule groups.
type fakeRuleGroupLister struct {
	groups []armprometheusrulegroups.PrometheusRuleGroupResource
	err    error
}

func (f *fakeRuleGroupLister) listByResourceGroup(_ context.Context, _ string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.groups, nil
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

func newTestController(t *testing.T, resources []any) (*Controller, *fakeASRServer, *fakeRuleGroupLister) {
	t.Helper()

	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	mockDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, resources)
	require.NoError(t, err)

	asr := newFakeASRServer()
	groups := &fakeRuleGroupLister{}
	now, err := time.Parse(time.RFC3339, testClockTime)
	require.NoError(t, err)

	controller := &Controller{
		name:          AlertSuppressionControllerName,
		pollInterval:  defaultPollInterval,
		retireAfter:   defaultRetireAfter,
		fleetDBClient: mockDB,
		scopes: []scopeConfig{{
			name:          testScope,
			amwResourceID: testAMWResourceID,
		}},
		promRuleGroupRG: testResourceGrp,
		subscription:    testSubscription,
		icmMode:         ICMModeMock,
		icmOwner:        testOwner,
		asrClient:       asr,
		promRuleGroups:  groups,
		clock:           testclock.NewFakeClock(now),
	}

	return controller, asr, groups
}

func ruleGroup(name, amwResourceID string, alerts ...string) armprometheusrulegroups.PrometheusRuleGroupResource {
	rules := make([]*armprometheusrulegroups.PrometheusRule, 0, len(alerts))
	for _, alert := range alerts {
		enabled := true
		rules = append(rules, &armprometheusrulegroups.PrometheusRule{
			Alert:   toPtr(alert),
			Enabled: &enabled,
		})
	}
	enabled := true
	return armprometheusrulegroups.PrometheusRuleGroupResource{
		Name: toPtr(name),
		Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
			Enabled: &enabled,
			Scopes:  []*string{toPtr(amwResourceID)},
			Rules:   rules,
		},
	}
}

func toPtr[T any](v T) *T { return &v }

// suppressedCatalogEntry builds a catalog entry carrying an in-window
// suppression at generation 1 (unacted-on), optionally mutated.
func suppressedCatalogEntry(t *testing.T, scope, alertRuleName string, mutate func(*fleetapi.AlertSuppressionSpec)) *fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entry, err := fleetapihelpers.ToAlertRuleCatalogEntry(scope, alertRuleName)
	require.NoError(t, err)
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
	resourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	require.NoError(t, err)
	return resourceID.String()
}

// runReconcile runs one reconcile pass.
func runReconcile(t *testing.T, controller *Controller) error {
	t.Helper()
	return controller.syncOnce(utils.ContextWithLogger(t.Context(), testr.New(t)), reconcileKey)
}

// advanceClock moves the controller's fake clock forward.
func advanceClock(t *testing.T, controller *Controller, d time.Duration) {
	t.Helper()
	fake, ok := controller.clock.(*testclock.FakeClock)
	require.True(t, ok, "the test controller runs on a fake clock")
	fake.Step(d)
}

// listCatalogEntries returns the catalog entries stored in the test scope's
// partition, keyed by resource ID.
func listCatalogEntries(t *testing.T, controller *Controller) map[string]*fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	list, err := controller.getCatalogEntries(t.Context(), testScope)
	require.NoError(t, err)
	entries := make(map[string]*fleetapi.AlertRuleCatalogEntry, len(list))
	for _, entry := range list {
		entries[entry.ResourceID.String()] = entry
	}
	return entries
}

func catalogEntry(t *testing.T, controller *Controller, scope, alertRuleName string) *fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entryResourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	require.NoError(t, err)
	entry, err := controller.fleetDBClient.AlertRuleCatalogEntries(scope).Get(t.Context(), entryResourceID.Name)
	require.NoError(t, err)
	return entry
}

// storeRendered seeds a rendered rule for the shared suppression spec into
// the fake suppression rule store and returns its name.
func storeRendered(t *testing.T, asr *fakeASRServer, alertRuleName string, mutate func(*SuppressionRule)) string {
	t.Helper()
	rendered := RenderSuppressionRule(testScope, alertRuleName, suppressionSpec(t, nil), testOwner, nil, 0)
	if mutate != nil {
		mutate(&rendered)
	}
	return asr.seed(rendered).Name
}

// observedEntry builds an in-window suppressed entry the controller has
// already acted on, with its single rendered rule recorded.
func observedEntry(t *testing.T, alertRuleName string, mutate func(*fleetapi.AlertSuppressionSpec)) *fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	entry := suppressedCatalogEntry(t, testScope, alertRuleName, mutate)
	entry.Status.ObservedGeneration = entry.Generation
	entry.Status.RenderedRules = []string{ASRResourceName(testScope, alertRuleName, 0)}
	return entry
}

func TestReconcileCatalogsListedRules(t *testing.T) {
	t.Parallel()

	controller, _, groups := newTestController(t, nil)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady", "KubeDeploymentNotReady"),
		ruleGroup("hcp-cluster-operators", testAMWResourceID, "ClusterOperatorDegraded"),
	}

	require.NoError(t, runReconcile(t, controller))
	require.Len(t, listCatalogEntries(t, controller), 3)

	entry := catalogEntry(t, controller, "hcps", "kubernetes-apps/KubePodNotReady")
	require.Equal(t, "hcps", entry.Status.Scope)
	require.Equal(t, "kubernetes-apps/KubePodNotReady", entry.Status.AlertRuleName)

	// A second pass is idempotent: no duplicate documents.
	require.NoError(t, runReconcile(t, controller))
	require.Len(t, listCatalogEntries(t, controller), 3)

	// A deployment adds an alert: it is cataloged on the next pass.
	groups.groups[1] = ruleGroup("hcp-cluster-operators", testAMWResourceID, "ClusterOperatorDegraded", "ClusterOperatorDown")
	require.NoError(t, runReconcile(t, controller))
	require.Contains(t, listCatalogEntries(t, controller), suppressionDocName(t, testScope, "hcp-cluster-operators/ClusterOperatorDown"))
}

func TestReconcileSteadyStateWritesNothing(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, nil),
	})
	db := &countingFleetDBClient{FleetDBClient: controller.fleetDBClient}
	controller.fleetDBClient = db
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady", "KubeDeploymentNotReady"),
	}

	require.NoError(t, runReconcile(t, controller))
	require.NotZero(t, db.writes, "the first pass catalogs and stamps entries")
	require.Len(t, asr.createdNames, 1, "the first pass renders the suppression")
	// The entry cataloged by the first pass is stamped by the second.
	require.NoError(t, runReconcile(t, controller))

	// Nothing changed: the pass is three listings and nothing else.
	db.writes = 0
	require.NoError(t, runReconcile(t, controller))
	require.Zero(t, db.writes, "a steady-state pass writes no catalog documents")
	require.Len(t, asr.createdNames, 1, "a steady-state pass renders nothing")
	require.Empty(t, asr.deletedIDs, "a steady-state pass deletes nothing")
}

// countingFleetDBClient counts catalog entry writes.
type countingFleetDBClient struct {
	fleetcosmosstorage.FleetDBClient
	writes int64
}

func (c *countingFleetDBClient) AlertRuleCatalogEntries(scope string) cosmosstorageutils.ResourceCRUD[fleetapi.AlertRuleCatalogEntry, *fleetapi.AlertRuleCatalogEntry] {
	return &countingCatalogCRUD{ResourceCRUD: c.FleetDBClient.AlertRuleCatalogEntries(scope), writes: &c.writes}
}

type countingCatalogCRUD struct {
	cosmosstorageutils.ResourceCRUD[fleetapi.AlertRuleCatalogEntry, *fleetapi.AlertRuleCatalogEntry]
	writes *int64
}

func (c *countingCatalogCRUD) Create(ctx context.Context, newObj *fleetapi.AlertRuleCatalogEntry, options *azcosmos.ItemOptions) (*fleetapi.AlertRuleCatalogEntry, error) {
	*c.writes++
	return c.ResourceCRUD.Create(ctx, newObj, options)
}

func (c *countingCatalogCRUD) Replace(ctx context.Context, newObj *fleetapi.AlertRuleCatalogEntry, options *azcosmos.ItemOptions) (*fleetapi.AlertRuleCatalogEntry, error) {
	*c.writes++
	return c.ResourceCRUD.Replace(ctx, newObj, options)
}

func TestReconcileSkipsRulesOutsideConfiguredWorkspaces(t *testing.T) {
	t.Parallel()

	controller, _, groups := newTestController(t, nil)
	otherAMW := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.Monitor/accounts/other-workspace"
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("elsewhere", otherAMW, "SomeAlert"),
	}

	require.NoError(t, runReconcile(t, controller))
	require.Empty(t, listCatalogEntries(t, controller), "rule groups on other workspaces are not cataloged")
}

func TestReconcileListingFailureIsFailSafe(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		observedEntry(t, testAlertRule, nil),
	})
	groups.err = errors.New("arm listing failed")
	storeRendered(t, asr, testAlertRule, nil)

	err := runReconcile(t, controller)
	require.Error(t, err)
	require.Contains(t, err.Error(), "listing prometheus rule groups")
	require.Empty(t, asr.deletedIDs, "nothing is acted on when discovery fails")
	require.Nil(t, catalogEntry(t, controller, testScope, testAlertRule).Status.MissingSince,
		"a failed listing records no absences")
}

// failingCatalogListFleetDBClient makes catalog entry listing fail,
// simulating an unreadable Cosmos catalog.
type failingCatalogListFleetDBClient struct {
	fleetcosmosstorage.FleetDBClient
}

func (c *failingCatalogListFleetDBClient) AlertRuleCatalogEntries(scope string) cosmosstorageutils.ResourceCRUD[fleetapi.AlertRuleCatalogEntry, *fleetapi.AlertRuleCatalogEntry] {
	return &failingListCatalogCRUD{ResourceCRUD: c.FleetDBClient.AlertRuleCatalogEntries(scope)}
}

type failingListCatalogCRUD struct {
	cosmosstorageutils.ResourceCRUD[fleetapi.AlertRuleCatalogEntry, *fleetapi.AlertRuleCatalogEntry]
}

func (c *failingListCatalogCRUD) List(ctx context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (cosmosstorageutils.DBClientIterator[fleetapi.AlertRuleCatalogEntry], error) {
	return nil, errors.New("cosmos listing failed")
}

func TestReconcileUnreadableCatalogAbortsThePass(t *testing.T) {
	t.Parallel()

	// A scope's catalog cannot be listed: the whole pass aborts before any
	// cataloging, rendering, or deletion happens, so nothing acts on
	// partial state. The rendered rule and the (unreadable) entry's
	// suppression survive untouched.
	controller, asr, groups := newTestController(t, []any{
		observedEntry(t, testAlertRule, nil),
	})
	controller.fleetDBClient = &failingCatalogListFleetDBClient{FleetDBClient: controller.fleetDBClient}
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	// A would-be orphan: a rendered rule whose entry claim is unknown
	// because the catalog could not be read. It must not be deleted.
	orphan := storeRendered(t, asr, "kubernetes-apps", nil)

	err := runReconcile(t, controller)
	require.Error(t, err)
	require.Contains(t, err.Error(), "listing catalog entries for scope")
	require.Empty(t, asr.deletedIDs, "an unreadable catalog neither deletes rendered rules nor creates anything")
	require.Empty(t, asr.createdNames, "an unreadable catalog aborts the pass before rendering")
	require.Contains(t, asr.rules(), orphan, "rules are not orphan-deleted against an unreadable catalog")
}

func TestReconcileRendersInWindowSuppressions(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Filters = []string{"cluster-one", "cluster-two", "cluster-three", "cluster-four", "cluster-five", "cluster-six"}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	require.NoError(t, runReconcile(t, controller))

	// The ICM ASR API accepts one value per condition, so six correlation
	// IDs shard across six rules, one value each.
	var wantNames []string
	for i := 0; i < 6; i++ {
		wantNames = append(wantNames, ASRResourceName(testScope, testAlertRule, i))
	}
	require.Len(t, asr.rules(), 6)
	require.Len(t, asr.createdNames, 6)

	// The entry is stamped: generation observed, inventory recorded,
	// Rendered=True.
	entry := catalogEntry(t, controller, testScope, testAlertRule)
	require.Equal(t, entry.Generation, entry.Status.ObservedGeneration, "the declaration has been acted on")
	require.Equal(t, wantNames, entry.Status.RenderedRules)
	condition := metaFindCondition(t, entry)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, "Rendered", condition.Reason)
	require.Equal(t, entry.Generation, condition.ObservedGeneration)

	// A second pass converges without more writes.
	require.NoError(t, runReconcile(t, controller))
	require.Len(t, asr.createdNames, 6, "steady state creates nothing new")
	require.Empty(t, asr.deletedIDs, "steady state deletes nothing")
}

func TestReconcileRendersScheduledSuppressions(t *testing.T) {
	t.Parallel()

	// The window has not opened yet: the suppression is rendered at
	// declaration anyway, its rules carrying the window as their effective
	// time, so no later reconcile is needed when the window opens.
	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Start = metav1.Time{Time: mustTime(t, "2026-12-05T00:00:00Z")}
			spec.End = metav1.Time{Time: mustTime(t, "2026-12-06T00:00:00Z")}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	require.NoError(t, runReconcile(t, controller))

	ruleName := ASRResourceName(testScope, testAlertRule, 0)
	require.Contains(t, asr.rules(), ruleName, "a scheduled suppression is rendered at declaration")
	require.True(t, asr.rules()[ruleName].StartTime.Equal(mustTime(t, "2026-12-05T00:00:00Z")),
		"the rendered effective time defers the rule's effect to the window start")

	entry := catalogEntry(t, controller, testScope, testAlertRule)
	require.Equal(t, entry.Generation, entry.Status.ObservedGeneration)
	condition := metaFindCondition(t, entry)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, "Rendered", condition.Reason)
}

func TestReconcileRendersEveryActionableEntry(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, "rule-group/Alert1", nil),
		suppressedCatalogEntry(t, testScope, "rule-group/Alert2", nil),
		suppressedCatalogEntry(t, testScope, "rule-group/Alert3", nil),
		suppressedCatalogEntry(t, testScope, "rule-group-2/Alert4", nil),
		suppressedCatalogEntry(t, testScope, "rule-group-2/Alert5", nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("rule-group", testAMWResourceID, "Alert1", "Alert2", "Alert3"),
		ruleGroup("rule-group-2", testAMWResourceID, "Alert4", "Alert5"),
	}

	require.NoError(t, runReconcile(t, controller))

	require.Len(t, asr.rules(), 5, "every actionable entry was rendered, across rule groups")
	for _, alertRuleName := range []string{"rule-group/Alert1", "rule-group/Alert2", "rule-group/Alert3", "rule-group-2/Alert4", "rule-group-2/Alert5"} {
		require.Contains(t, asr.rules(), ASRResourceName(testScope, alertRuleName, 0))
	}
}

func TestReconcileClearsClearedSuppressions(t *testing.T) {
	t.Parallel()

	// The entry's suppression was cleared (generation bumped) after rules
	// were rendered: the ICM listing drives their removal.
	controller, asr, groups := newTestController(t, nil)
	entry := suppressedCatalogEntry(t, testScope, testAlertRule, nil)
	entry.Suppression = nil
	ruleName := ASRResourceName(testScope, testAlertRule, 0)
	entry.Status.RenderedRules = []string{ruleName}
	_, err := controller.fleetDBClient.AlertRuleCatalogEntries(testScope).Create(t.Context(), entry, nil)
	require.NoError(t, err)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	storeRendered(t, asr, testAlertRule, nil)

	require.NoError(t, runReconcile(t, controller))

	require.Empty(t, asr.rules(), "a cleared suppression removes its rendered rules")
	require.Len(t, asr.deletedIDs, 1)

	stored := catalogEntry(t, controller, testScope, testAlertRule)
	require.Nil(t, stored.Suppression)
	require.Empty(t, stored.Status.RenderedRules)
	require.Equal(t, stored.Generation, stored.Status.ObservedGeneration)
	require.Equal(t, "NotDeclared", metaFindCondition(t, stored).Reason)
}

func TestReconcileRenderFailureKeepsEntryDirty(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	asr.createError = errors.New("icm write failed")

	err := runReconcile(t, controller)
	require.Error(t, err)

	entry := catalogEntry(t, controller, testScope, testAlertRule)
	condition := metaFindCondition(t, entry)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, "RenderFailed", condition.Reason)
	require.Equal(t, entry.Generation, condition.ObservedGeneration, "the failure applies to the attempted declaration")
	require.NotEqual(t, entry.Generation, entry.Status.ObservedGeneration,
		"the observed generation is not advanced on failure; the entry stays dirty for retry")
}

func TestReconcileRejectsWindowsShorterThanTheICMMinimum(t *testing.T) {
	t.Parallel()

	// A window shorter than five minutes cannot be rendered into an ICM
	// rule. The Admin API rejects such declarations; this is the
	// controller's defensive backstop.
	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Start = metav1.Time{Time: mustTime(t, "2026-11-30T11:00:00Z")}
			spec.End = metav1.Time{Time: mustTime(t, "2026-11-30T11:03:00Z")}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	require.NoError(t, runReconcile(t, controller))

	require.Empty(t, asr.rules(), "a too-short window renders no rules")
	entry := catalogEntry(t, controller, testScope, testAlertRule)
	require.Equal(t, "WindowTooShort", metaFindCondition(t, entry).Reason)
}

func TestReconcileCorrectsDriftAndShrunkFilters(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Filters = []string{"cluster-one", "cluster-two", "cluster-three", "cluster-four", "cluster-five", "cluster-six"}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// A rule the controller does not own is left alone.
	asr.seed(SuppressionRule{Name: "someone-elses-rule"})

	require.NoError(t, runReconcile(t, controller))
	require.Len(t, asr.createdNames, 6, "six filters shard across six rules, one value each")
	require.Contains(t, asr.rules(), "someone-elses-rule", "rules the controller does not own are left alone")

	// The operator re-declares with a single filter: the surviving shard's
	// match value is unchanged (the first filter keeps shard 0), and the
	// five surplus shards are deleted.
	rule0 := ASRResourceName(testScope, testAlertRule, 0)
	updated := catalogEntry(t, controller, testScope, testAlertRule).DeepCopy()
	updated.Suppression.Filters = []string{"cluster-one"}
	updated.Generation++
	_, replaceErr := controller.fleetDBClient.AlertRuleCatalogEntries(testScope).Replace(t.Context(), updated, nil)
	require.NoError(t, replaceErr)

	require.NoError(t, runReconcile(t, controller))

	require.Contains(t, asr.rules(), rule0, "the surviving shard keeps its value")
	require.Len(t, asr.deletedIDs, 5, "the surplus shards are deleted")
	require.Len(t, asr.createdNames, 6, "steady state re-creates nothing")
	require.Equal(t, []string{rule0}, catalogEntry(t, controller, testScope, testAlertRule).Status.RenderedRules)
	require.Equal(t, []string{testAlertRule + "/cluster-one"}, asr.rules()[rule0].Conditions[1].Value,
		"the match value composes the alert rule name with the filter")
}

func TestReconcileClearDeletesUnrenderedRecordedRule(t *testing.T) {
	t.Parallel()

	// A render crashed after the ICM write but before the rule was
	// recorded in the entry's inventory (or the status write failed):
	// the entry declares no suppression and records no rule, yet an
	// owned rule exists. The clear path deletes it per the ICM listing,
	// not the (empty) recorded inventory.
	entry := observedEntry(t, testAlertRule, nil)
	entry.Suppression = nil
	entry.Status.RenderedRules = nil
	controller, asr, groups := newTestController(t, []any{entry})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	storeRendered(t, asr, testAlertRule, nil)

	require.NoError(t, runReconcile(t, controller))

	require.Empty(t, asr.rules(), "the unrecorded rule is deleted on clear, per the ICM listing")
	require.Len(t, asr.deletedIDs, 1)
	stored := catalogEntry(t, controller, testScope, testAlertRule)
	require.Empty(t, stored.Status.RenderedRules)
	require.Equal(t, "NotDeclared", metaFindCondition(t, stored).Reason)
}

func TestReconcileCorrectsDriftOfObservedEntries(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{observedEntry(t, testAlertRule, nil)})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	// The rendered rule's window drifted from the declaration.
	rule0 := storeRendered(t, asr, testAlertRule, func(rule *SuppressionRule) {
		rule.EndTime = mustTime(t, "2027-01-01T00:00:00Z")
	})

	require.NoError(t, runReconcile(t, controller))
	// The ICM API cannot update a rule's effective times: the drifted rule
	// is deleted and re-created.
	require.Equal(t, []string{rule0}, asr.createdNames, "the drifted rule is re-rendered")
	require.True(t, asr.rules()[rule0].EndTime.Equal(mustTime(t, "2026-12-01T00:00:00Z")))
}

func TestReconcileRefreshesUpstreamSpelling(t *testing.T) {
	t.Parallel()

	// A case-only upstream rename is invisible in the folded document
	// identity and the catalog dedup key, but the alert rule name condition
	// ICM matches on is case-sensitive: the stored spelling is refreshed
	// and the rule re-rendered in place — the rendered rule names derive
	// from the lowercased identity, so the existing rule is replaced, not
	// orphaned.
	//
	// A dedicated alert rule keeps the metrics series apart from the other
	// (parallel) tests publishing to the package-global gauges.
	const alertRule = "metrics-rename/SomeAlert"
	const renamed = "metrics-rename/SOMEALERT"
	controller, asr, groups := newTestController(t, []any{observedEntry(t, alertRule, nil)})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("metrics-rename", testAMWResourceID, "SOMEALERT"),
	}
	rule0 := storeRendered(t, asr, alertRule, nil)

	require.NoError(t, runReconcile(t, controller))

	stored := catalogEntry(t, controller, testScope, alertRule)
	require.Equal(t, renamed, stored.Status.AlertRuleName, "the stored spelling is refreshed")
	require.Equal(t, []string{rule0}, asr.createdNames, "the rule is re-rendered under the same name, not orphaned")
	require.Len(t, asr.rules(), 1)
	require.Equal(t, []string{renamed}, asr.rules()[rule0].Conditions[1].Value,
		"the correlation ID match value carries the canonical upstream spelling")
	require.Equal(t, "Rendered", metaFindCondition(t, stored).Reason)

	// The window series moved to the new spelling.
	require.Empty(t, gaugeSeries(t, suppressionWindowStart, testScope, alertRule))
	require.Len(t, gaugeSeries(t, suppressionWindowStart, testScope, renamed), 1)
}

func TestReconcileDeletesRulesOfEndedWindows(t *testing.T) {
	t.Parallel()

	// The suppression's window ended after it was rendered: the next pass
	// removes the (already inert) rendered rules.
	controller, asr, groups := newTestController(t, []any{
		observedEntry(t, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Start = metav1.Time{Time: mustTime(t, "2026-11-29T00:00:00Z")}
			spec.End = metav1.Time{Time: mustTime(t, "2026-11-30T01:00:00Z")}
		}),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	storeRendered(t, asr, testAlertRule, nil)

	require.NoError(t, runReconcile(t, controller))

	require.Empty(t, asr.rules(), "rendered rules exist only while a suppression's window has not ended")
	require.Len(t, asr.deletedIDs, 1)

	stored := catalogEntry(t, controller, testScope, testAlertRule)
	require.Empty(t, stored.Status.RenderedRules)
	require.Equal(t, "WindowEnded", metaFindCondition(t, stored).Reason)
}

func TestReconcileRetiresRulesMissingPastTheGracePeriod(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{observedEntry(t, testAlertRule, nil)})
	// KubePodNotReady is gone: the surviving group no longer carries it.
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
	}
	rule0 := storeRendered(t, asr, testAlertRule, nil)

	// The first pass only records the absence; the suppression survives.
	require.NoError(t, runReconcile(t, controller))
	missing := catalogEntry(t, controller, testScope, testAlertRule)
	require.NotNil(t, missing.Status.MissingSince, "the absence is recorded")
	require.Equal(t, mustTime(t, testClockTime), missing.Status.MissingSince.UTC())
	require.NotNil(t, missing.Suppression, "the suppression survives within the grace period")
	require.Contains(t, asr.rules(), rule0, "the rendered rule survives within the grace period")

	// Just short of the grace period: still not retired.
	advanceClock(t, controller, defaultRetireAfter-time.Minute)
	require.NoError(t, runReconcile(t, controller))
	require.Contains(t, listCatalogEntries(t, controller), suppressionDocName(t, testScope, testAlertRule))

	// Past the grace period: the rendered state is deleted first, then
	// the entry (with the suppression declared on it).
	advanceClock(t, controller, time.Minute)
	require.NoError(t, runReconcile(t, controller))
	require.Len(t, asr.deletedIDs, 1)
	require.NotContains(t, listCatalogEntries(t, controller), suppressionDocName(t, testScope, testAlertRule))
}

func TestReconcileRetiresFromICMInventory(t *testing.T) {
	t.Parallel()

	entry := observedEntry(t, testAlertRule, nil)
	missingSince := metav1.NewTime(mustTime(t, testClockTime).Add(-defaultRetireAfter))
	entry.Status.MissingSince = &missingSince
	entry.Status.RenderedRules = []string{"foreign-rule"}
	controller, asr, groups := newTestController(t, []any{entry})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
	}
	unrecorded := storeRendered(t, asr, testAlertRule, nil)
	asr.seed(SuppressionRule{Name: "foreign-rule"})

	asr.deleteError = errors.New("deleting suppression rule failed")
	require.ErrorContains(t, runReconcile(t, controller), "deleting suppression rule failed")
	docName := suppressionDocName(t, testScope, testAlertRule)
	require.Contains(t, listCatalogEntries(t, controller), docName, "retirement must wait for ICM deletion")
	require.Contains(t, asr.rules(), unrecorded)

	asr.deleteError = nil
	require.NoError(t, runReconcile(t, controller))
	require.Len(t, asr.deletedIDs, 1, "delete the owned rule once, regardless of stored inventory")
	require.Contains(t, asr.rules(), "foreign-rule", "do not delete a foreign rule named in status")
	require.NotContains(t, listCatalogEntries(t, controller), docName)
}

func TestReconcileClearsAbsenceWhenRuleReturns(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{observedEntry(t, testAlertRule, nil)})
	storeRendered(t, asr, testAlertRule, nil)

	// A deployment briefly removes the rule.
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
	}
	require.NoError(t, runReconcile(t, controller))
	require.NotNil(t, catalogEntry(t, controller, testScope, testAlertRule).Status.MissingSince)

	// It returns within the grace period: the absence record is cleared,
	// so a later removal starts a fresh grace period.
	advanceClock(t, controller, time.Hour)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady", "KubeDeploymentNotReady"),
	}
	require.NoError(t, runReconcile(t, controller))
	require.Nil(t, catalogEntry(t, controller, testScope, testAlertRule).Status.MissingSince)
	require.Empty(t, asr.deletedIDs)
}

func TestReconcileSkipsRetirementOnEmptyListing(t *testing.T) {
	t.Parallel()

	// The listing succeeds but holds no alert rule for the scope (an RBAC
	// change, a misconfigured resource group): nothing is marked missing
	// or retired, however long it persists.
	controller, asr, groups := newTestController(t, []any{observedEntry(t, testAlertRule, nil)})
	rule0 := storeRendered(t, asr, testAlertRule, nil)
	groups.groups = nil

	require.NoError(t, runReconcile(t, controller))
	advanceClock(t, controller, 2*defaultRetireAfter)
	require.NoError(t, runReconcile(t, controller))

	entry := catalogEntry(t, controller, testScope, testAlertRule)
	require.Nil(t, entry.Status.MissingSince, "an empty listing records no absences")
	require.NotNil(t, entry.Suppression, "the suppression survives an empty listing")
	require.Contains(t, asr.rules(), rule0)
	require.Empty(t, asr.deletedIDs)
}

func TestReconcileSkipsRetirementOnUnhealthyListing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		groups    []armprometheusrulegroups.PrometheusRuleGroupResource
		configure func(*Controller)
	}{
		{
			name: "group without properties",
			groups: []armprometheusrulegroups.PrometheusRuleGroupResource{
				ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
				{Name: toPtr("broken-group")},
			},
		},
		{
			name: "group without a name",
			groups: []armprometheusrulegroups.PrometheusRuleGroupResource{
				ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
				{Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
					Scopes: []*string{toPtr(testAMWResourceID)},
				}},
			},
		},
		{
			name: "group scoped outside the configured workspaces",
			groups: []armprometheusrulegroups.PrometheusRuleGroupResource{
				ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
				ruleGroup("elsewhere", testAMWResourceID+"/other-workspace", "SomeAlert"),
			},
		},
		{
			name: "a configured scope has no groups",
			groups: []armprometheusrulegroups.PrometheusRuleGroupResource{
				ruleGroup("kubernetes-apps", testAMWResourceID, "KubeDeploymentNotReady"),
			},
			configure: func(controller *Controller) {
				controller.scopes = append(controller.scopes, scopeConfig{
					name:          "services",
					amwResourceID: testAMWResourceID + "/other-scope",
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The entry is already missing past the grace period: an
			// unhealthy listing must hold retirement back, not just the
			// absence recording.
			entry := observedEntry(t, testAlertRule, nil)
			missingSince := metav1.NewTime(mustTime(t, testClockTime).Add(-defaultRetireAfter))
			entry.Status.MissingSince = &missingSince
			controller, asr, groups := newTestController(t, []any{entry})
			groups.groups = tt.groups
			if tt.configure != nil {
				tt.configure(controller)
			}
			rule0 := storeRendered(t, asr, testAlertRule, nil)

			require.NoError(t, runReconcile(t, controller))
			advanceClock(t, controller, 2*defaultRetireAfter)
			require.NoError(t, runReconcile(t, controller))

			require.Contains(t, listCatalogEntries(t, controller), suppressionDocName(t, testScope, testAlertRule),
				"an unhealthy listing retires nothing")
			require.NotNil(t, catalogEntry(t, controller, testScope, testAlertRule).Suppression,
				"the operator-declared suppression survives an unhealthy listing")
			require.Contains(t, asr.rules(), rule0)
			require.Empty(t, asr.deletedIDs)
		})
	}
}

func TestReconcileDeletesOrphanedRules(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	// An orphan: a rendered rule whose entry does not exist.
	orphan := storeRendered(t, asr, "kubernetes-apps", nil)

	// A rule the controller does not own is left alone.
	asr.seed(SuppressionRule{Name: "someone-elses-rule"})

	require.NoError(t, runReconcile(t, controller))

	require.NotContains(t, asr.rules(), orphan, "rendered rules no entry claims are deleted")
	require.Contains(t, asr.rules(), "someone-elses-rule", "rules the controller does not own are left alone")
	require.Contains(t, asr.rules(), ASRResourceName(testScope, testAlertRule, 0), "the entry's own rule is kept")
	require.Len(t, asr.deletedIDs, 1, "only the orphan is deleted")
}

func TestSuppressionMetricsFollowEntryLifecycle(t *testing.T) {
	t.Parallel()

	// A dedicated alert rule keeps this test's series apart from the
	// other (parallel) tests publishing to the package-global gauges.
	const alertRule = "metrics-lifecycle/SomeAlert"
	controller, _, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, alertRule, nil),
	})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("metrics-lifecycle", testAMWResourceID, "SomeAlert", "OtherAlert"),
	}

	require.NoError(t, runReconcile(t, controller))
	require.Equal(t, map[string]float64{"": float64(mustTime(t, "2026-11-30T00:00:00Z").Unix())},
		gaugeSeries(t, suppressionWindowStart, testScope, alertRule), "the pass publishes the window start")
	require.Equal(t, map[string]float64{"": float64(mustTime(t, "2026-12-01T00:00:00Z").Unix())},
		gaugeSeries(t, suppressionWindowEnd, testScope, alertRule), "the pass publishes the window end")

	// The rule disappears upstream: retiring the entry past the grace
	// period removes its series.
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("metrics-lifecycle", testAMWResourceID, "OtherAlert"),
	}
	require.NoError(t, runReconcile(t, controller))
	advanceClock(t, controller, defaultRetireAfter)
	require.NoError(t, runReconcile(t, controller))
	require.Empty(t, gaugeSeries(t, suppressionWindowStart, testScope, alertRule))
	require.Empty(t, gaugeSeries(t, suppressionWindowEnd, testScope, alertRule))
}

func TestNewControllerValidation(t *testing.T) {
	t.Parallel()

	credential := &azfake.TokenCredential{}
	options := testClientOptions(t)
	mockDB := fleetcosmosstoragetesting.NewMockFleetDBClient()

	icmConfig := Config{
		Scopes:          map[string]string{"hcps": testAMWResourceID},
		PromRuleGroupRG: testResourceGrp,
		ICMMode:         ICMModeICM,
		ICMServiceID:    "12345",
		ICMBaseURL:      "https://icm.example.com",
	}

	t.Run("empty config yields a no-op controller", func(t *testing.T) {
		t.Parallel()
		controller, err := NewController(Config{}, mockDB, credential, options)
		require.NoError(t, err)
		require.False(t, controller.enabled())
	})

	t.Run("scopes without a rule groups resource group fail", func(t *testing.T) {
		t.Parallel()
		_, err := NewController(Config{Scopes: map[string]string{"hcps": testAMWResourceID}}, mockDB, credential, options)
		require.ErrorContains(t, err, "resource group")
	})

	t.Run("icm mode without a service ID fails", func(t *testing.T) {
		t.Parallel()
		config := icmConfig
		config.ICMServiceID = ""
		_, err := NewController(config, mockDB, credential, options)
		require.ErrorContains(t, err, "ICM service ID")
	})

	t.Run("icm mode without a base URL fails", func(t *testing.T) {
		t.Parallel()
		config := icmConfig
		config.ICMBaseURL = ""
		_, err := NewController(config, mockDB, credential, options)
		require.ErrorContains(t, err, "ICM base URL")
	})

	t.Run("an invalid service ID fails", func(t *testing.T) {
		t.Parallel()
		config := icmConfig
		config.ICMServiceID = "not-a-service-id"
		_, err := NewController(config, mockDB, credential, options)
		require.ErrorContains(t, err, "service ID")
	})

	t.Run("an unknown mode fails", func(t *testing.T) {
		t.Parallel()
		config := icmConfig
		config.ICMMode = "carrier-pigeon"
		_, err := NewController(config, mockDB, credential, options)
		require.ErrorContains(t, err, "must be")
	})

	t.Run("rule groups resource group without scopes fails", func(t *testing.T) {
		t.Parallel()
		_, err := NewController(Config{
			PromRuleGroupRG: testResourceGrp,
			ICMMode:         ICMModeMock,
		}, mockDB, credential, options)
		require.ErrorContains(t, err, "scope")
	})

	t.Run("non-workspace resource IDs fail", func(t *testing.T) {
		t.Parallel()
		config := icmConfig
		config.Scopes = map[string]string{"hcps": "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm"}
		_, err := NewController(config, mockDB, credential, options)
		require.ErrorContains(t, err, "not an Azure Monitor Workspace")
	})

	t.Run("configured controller is enabled", func(t *testing.T) {
		t.Parallel()
		controller, err := NewController(icmConfig, mockDB, credential, options)
		require.NoError(t, err)
		require.True(t, controller.enabled())
		require.Equal(t, defaultPollInterval, controller.pollInterval)
		require.Equal(t, defaultRetireAfter, controller.retireAfter)
		require.Equal(t, ICMModeICM, controller.icmMode)
		require.Equal(t, Owner{IDType: icmOwnerIDTypeServiceID, ID: "12345"}, controller.icmOwner)
	})

	t.Run("mock mode needs no ICM configuration", func(t *testing.T) {
		t.Parallel()
		controller, err := NewController(Config{
			Scopes:          map[string]string{"hcps": testAMWResourceID},
			PromRuleGroupRG: testResourceGrp,
			ICMMode:         ICMModeMock,
		}, mockDB, credential, options)
		require.NoError(t, err)
		require.True(t, controller.enabled())
		require.IsType(t, &mockASRClient{}, controller.asrClient)
	})

	t.Run("a public (GUID) service ID is accepted", func(t *testing.T) {
		t.Parallel()
		config := icmConfig
		config.ICMServiceID = "96d75826-350f-4e43-9266-4aee36c64168"
		controller, err := NewController(config, mockDB, credential, options)
		require.NoError(t, err)
		require.Equal(t, Owner{IDType: icmOwnerIDTypeServicePublicID, ID: "96d75826-350f-4e43-9266-4aee36c64168"}, controller.icmOwner)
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

// gaugeSeries gathers the collector through a private registry and returns
// the values of its series for (scope, alertRule), keyed by the series'
// jira label ("" for series without one).
func gaugeSeries(t *testing.T, collector prometheus.Collector, scope, alertRule string) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(collector))
	families, err := registry.Gather()
	require.NoError(t, err)

	series := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["scope"] == scope && labels["alert_rule"] == alertRule {
				series[labels["jira"]] = metric.GetGauge().GetValue()
			}
		}
	}
	return series
}

func testClientOptions(t *testing.T) *policy.ClientOptions {
	t.Helper()
	return &policy.ClientOptions{Cloud: cloud.AzurePublic}
}

// panickingRuleGroupLister panics on every listing, standing in for any bug
// reached during a reconcile pass.
type panickingRuleGroupLister struct{}

func (panickingRuleGroupLister) listByResourceGroup(context.Context, string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	panic("boom")
}

func TestReconcileRecoversFromPanics(t *testing.T) {
	t.Parallel()

	controller, _, _ := newTestController(t, nil)
	controller.promRuleGroups = panickingRuleGroupLister{}

	var err error
	require.NotPanics(t, func() { err = runReconcile(t, controller) },
		"a panic in the controller must never escape and crash the fleet controller-manager")
	require.ErrorIs(t, err, errRecoveredPanic)
	require.Contains(t, err.Error(), "boom")
	require.Equal(t, "panic", errorClass(err))
}

func TestReconcileSkipsUncatalogableRules(t *testing.T) {
	t.Parallel()

	controller, _, groups := newTestController(t, nil)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		// "~" is the document name separator and cannot be encoded.
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady", "Not~Encodable"),
	}

	require.NoError(t, runReconcile(t, controller), "an unencodable upstream name is not a pass failure")
	entries := listCatalogEntries(t, controller)
	require.Len(t, entries, 1)
	require.Contains(t, entries, suppressionDocName(t, testScope, testAlertRule))
}

func TestReconcileLeavesMalformedEntriesAlone(t *testing.T) {
	t.Parallel()

	// The stored identity disagrees with the document's resource ID.
	malformedAlertRule := "kubernetes-apps/SomethingElse"
	malformed := observedEntry(t, testAlertRule, nil)
	malformed.Status.AlertRuleName = malformedAlertRule
	malformed.Suppression = nil
	controller, asr, groups := newTestController(t, []any{malformed})
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	// Rendered rules carry the stored identity they were rendered under, so
	// the malformed entry's ownership-indexed rules survive the orphan
	// sweep.
	rendered := storeRendered(t, asr, malformedAlertRule, nil)
	// A rule owned by an identity no malformed entry claims is an orphan.
	orphaned := storeRendered(t, asr, testAlertRule, nil)

	require.NoError(t, runReconcile(t, controller))
	require.NotContains(t, asr.rules(), orphaned, "a rule no malformed entry claims is orphan-deleted")
	require.Contains(t, asr.rules(), rendered, "rules indexed under a malformed entry's stored identity are not treated as orphans")
	stored := catalogEntry(t, controller, testScope, testAlertRule)
	require.Equal(t, malformedAlertRule, stored.Status.AlertRuleName, "a malformed entry is not rewritten")
	require.Empty(t, stored.Status.Conditions)
}

func TestReconcilePublishesOwnedRuleCount(t *testing.T) {
	t.Parallel()

	controller, asr, groups := newTestController(t, []any{
		suppressedCatalogEntry(t, testScope, testAlertRule, func(spec *fleetapi.AlertSuppressionSpec) {
			spec.Filters = []string{"a", "b", "c", "d", "e", "f"}
		}),
	})
	// A private subscription label keeps parallel tests off this series.
	controller.subscription = "owned-rule-count-test"
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}
	// An orphan that the pass deletes, and a rule the controller does not own.
	storeRendered(t, asr, "kubernetes-apps/Gone", nil)
	asr.seed(SuppressionRule{Name: "not-ours"})

	ownedRules := func() float64 {
		return promtestutil.ToFloat64(actualRules.WithLabelValues(Mechanism, controller.subscription))
	}

	require.NoError(t, runReconcile(t, controller))
	require.Equal(t, float64(6), ownedRules(), "six rendered shards; the orphan was deleted and foreign rules are not counted")

	// Clearing the suppression deletes the rule.
	entry := catalogEntry(t, controller, testScope, testAlertRule)
	entry.Suppression = nil
	entry.Generation++
	_, replaceErr := controller.fleetDBClient.AlertRuleCatalogEntries(testScope).Replace(t.Context(), entry, nil)
	require.NoError(t, replaceErr)
	require.NoError(t, runReconcile(t, controller))
	require.Zero(t, ownedRules())
}
