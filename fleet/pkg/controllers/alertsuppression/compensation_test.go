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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
)

// fakeSuppressedAlertQuerier serves the fired suppressed alerts and records
// the lookback it was queried with.
type fakeSuppressedAlertQuerier struct {
	alerts []alertRecord
	err    error
	since  time.Time
}

func (f *fakeSuppressedAlertQuerier) list(_ context.Context, _ string, since time.Time) ([]alertRecord, error) {
	f.since = since
	if f.err != nil {
		return nil, f.err
	}
	return f.alerts, nil
}

// fakeAlertStore records the ingested alerts, optionally failing per
// alert, and serves the alert IDs that already have a record.
type fakeAlertStore struct {
	existing  map[string]struct{}
	ingested  []alertRecord
	queryErr  error
	ingestErr error
	failOn    string // alert ID whose ingestion fails; empty fails all
	lagging   bool   // ingested rows stay invisible to existingAlertIDs
	queried   []string
	closed    bool
}

func (f *fakeAlertStore) existingAlertIDs(_ context.Context, alertIDs []string) (map[string]struct{}, error) {
	f.queried = alertIDs
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	existing := make(map[string]struct{})
	for _, id := range alertIDs {
		if _, ok := f.existing[id]; ok {
			existing[id] = struct{}{}
		}
	}
	return existing, nil
}

func (f *fakeAlertStore) ingestAlert(_ context.Context, alert alertRecord) error {
	if f.ingestErr != nil && (f.failOn == "" || f.failOn == alert.ID) {
		return f.ingestErr
	}
	// When lagging is set the store mimics Kusto's queued ingestion: the
	// row does not become visible to existingAlertIDs (the materialized
	// table) until later, so only the controller's in-memory dedup can
	// prevent re-ingestion.
	if !f.lagging {
		if f.existing == nil {
			f.existing = make(map[string]struct{})
		}
		f.existing[alert.ID] = struct{}{}
	}
	f.ingested = append(f.ingested, alert)
	return nil
}

func (f *fakeAlertStore) close() error {
	f.closed = true
	return nil
}

func alertID(guid string) string {
	return "/subscriptions/00000000-0000-0000-0000-000000000000/providers/Microsoft.AlertsManagement/alerts/" + guid
}

// alertResourceID is the AMW-scoped resource ID the alerts API returns for
// the same alert (what canonicalAlertID normalizes into alertID).
func alertResourceID(guid string) string {
	return "/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/hcp-underlay-pers-test/providers/microsoft.monitor/accounts/services-test/providers/Microsoft.AlertsManagement/alerts/" + guid
}

// suppressedAlert builds an alert record shaped like the real ones: Name
// is the "<rule group>/<alert name>" identity the catalog matches on, ID
// is the unique per-instance resource ID.
func suppressedAlert(t *testing.T, guid, alertRuleName string, alertContext any) alertRecord {
	t.Helper()
	contextJSON, err := json.Marshal(alertContext)
	require.NoError(t, err)
	return alertRecord{
		ID:   alertID(guid),
		Name: alertRuleName,
		Properties: alertProperties{
			Essentials: alertEssentials{
				Severity:           "Sev3",
				SignalType:         "Metric",
				MonitorCondition:   "Fired",
				MonitorService:     "Prometheus",
				StartDateTime:      mustTime(t, "2026-11-30T11:00:00Z"),
				TargetResource:     "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.ContainerService/managedClusters/cluster-one",
				TargetResourceType: "Microsoft.ContainerService/managedClusters",
			},
			Context: contextJSON,
		},
	}
}

func catalogedRules(rule, scope string) map[string]string {
	return map[string]string{strings.ToLower(rule): scope}
}

func testLogger(t *testing.T) logr.Logger {
	return testr.New(t)
}

func newTestCompensator(querier suppressedAlertQuerier, store *fakeAlertStore) *compensator {
	return newCompensator(querier, store, []amwScope{{name: testScope, amwResourceID: testAMWResourceID}})
}

func TestCompensateIngestsCatalogedAlerts(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	forwardScope, forwardRule := "forward-scope", "kube-forward-rules/Forwarded"
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", forwardRule, map[string]any{"labels": map[string]string{"region": "westus3"}}),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", "other/UncatalogedRule", nil),
	}}
	store := &fakeAlertStore{}
	compensation := newTestCompensator(querier, store)

	sends := compensationSend.WithLabelValues(forwardScope, forwardRule)
	beforeSends := promtestutil.ToFloat64(sends)
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(forwardRule, forwardScope), now))
	require.Equal(t, beforeSends+1, promtestutil.ToFloat64(sends), "the ingested alert counts once, labeled by scope and alert rule")

	require.WithinDuration(t, now.Add(-compensationLookback), querier.since, time.Second, "the alerts pull is scoped to the lookback")
	require.Len(t, store.ingested, 1, "only the alert of a cataloged rule is ingested")

	row := store.ingested[0].alertEventRow()
	require.Equal(t, alertID("11111111-1111-1111-1111-111111111111"), row.AlertID, "the row's alertId is the canonical Common Alert Schema ID")
	require.Equal(t, forwardRule, row.AlertRule, "the row's alertRule is the <group>/<alert> identity")
	require.Equal(t, "Fired", row.MonitorCondition)
	require.Equal(t, "2026-11-30T11:00:00Z", row.FiredDateTime.UTC().Format(time.RFC3339))
	require.Equal(t, "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.ContainerService/managedClusters/cluster-one", row.TargetResourceID)
	require.Equal(t, "Microsoft.ContainerService/managedClusters", row.TargetResourceType)
	require.Equal(t, "westus3", row.Region, "the region label is unpacked from the alert context")
	require.True(t, row.Suppressed, "the row is marked suppressed")
	require.JSONEq(t, `{"labels":{"region":"westus3"}}`, string(row.AlertContext))
}

func TestCompensateSkipsPullWhenNothingIsCataloged(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	store := &fakeAlertStore{}
	compensation := newTestCompensator(querier, store)

	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), nil, now))
	require.True(t, querier.since.IsZero(), "no pull is issued when the catalog is empty")
	require.Empty(t, store.ingested)
	require.Empty(t, store.queried, "no de-duplication query is issued either")
}

func TestCompensateDeduplicatesAgainstKusto(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	// One rule firing, mirrored by the two HA Prometheus replicas: same
	// name, distinct instance IDs. The first instance's record already
	// arrived via the normal Event Hub path; only the second is missing.
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", testAlertRule, nil),
	}}
	store := &fakeAlertStore{existing: map[string]struct{}{alertID("11111111-1111-1111-1111-111111111111"): {}}}
	compensation := newTestCompensator(querier, store)

	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now))
	require.Len(t, store.ingested, 1, "only the instance without a record is ingested")
	require.Equal(t, alertID("22222222-2222-2222-2222-222222222222"), store.ingested[0].ID)
	require.ElementsMatch(t, []string{
		alertID("11111111-1111-1111-1111-111111111111"),
		alertID("22222222-2222-2222-2222-222222222222"),
	}, store.queried, "both candidate instances are checked against the table")

	// Dedup state is the table itself: after a successful pass every
	// candidate is present and nothing is ingested again, with no
	// controller-side state involved.
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now.Add(time.Minute)))
	require.Len(t, store.ingested, 1)
}

func TestCompensateDeduplicatesAcrossIngestionLatency(t *testing.T) {
	t.Parallel()

	// Kusto's queued ingestion takes minutes to materialize a row; the
	// in-memory dedup layer must cover that window, or every pass
	// re-ingests until the first row lands.
	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	store := &fakeAlertStore{lagging: true}
	compensation := newTestCompensator(querier, store)
	rules := catalogedRules(testAlertRule, testScope)

	for i := range 5 {
		require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now.Add(time.Duration(i)*time.Minute)),
			"pass %d", i)
	}
	require.Len(t, store.ingested, 1, "the in-memory layer holds off re-ingestion while the row is in flight")

	// Once the row lands (lag over), the table layer takes over; the
	// in-memory entry ages out with the lookback without re-ingesting,
	// because the alert is no longer in the pull window by then.
	store.lagging = false
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now.Add(6*time.Minute)))
	require.Len(t, store.ingested, 1)
}

func TestCompensateIngestionIsIndependentPerAlert(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", testAlertRule, nil),
	}}
	// Only the first ingestion fails; the second must still be delivered.
	store := &fakeAlertStore{ingestErr: errors.New("kusto unavailable"), failOn: alertID("11111111-1111-1111-1111-111111111111")}
	compensation := newTestCompensator(querier, store)
	sendFailures := compensationFailures.WithLabelValues(testScope, failureOpSend)
	before := promtestutil.ToFloat64(sendFailures)

	err := compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now)
	require.ErrorContains(t, err, "11111111-1111-1111-1111-111111111111")
	require.Len(t, store.ingested, 1, "only the failing alert is not ingested")
	require.Equal(t, alertID("22222222-2222-2222-2222-222222222222"), store.ingested[0].ID)
	require.Equal(t, before+1, promtestutil.ToFloat64(sendFailures))

	// Next pass only the failed alert is retried.
	store.ingestErr = nil
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now.Add(time.Minute)))
	require.Len(t, store.ingested, 2)
}

func TestCompensateFailuresAreCountedPerOp(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	rules := catalogedRules(testAlertRule, "op-scope")

	// A pull failure is attributed to the workspace's scope.
	producer := &fakeAlertStore{}
	compensation := newTestCompensator(&fakeSuppressedAlertQuerier{err: errors.New("azure monitor unavailable")}, producer)
	listFailures := compensationFailures.WithLabelValues(testScope, failureOpList)
	beforeList := promtestutil.ToFloat64(listFailures)
	require.ErrorContains(t, compensation.compensate(t.Context(), testLogger(t), rules, now), "listing suppressed alerts")
	require.Equal(t, beforeList+1, promtestutil.ToFloat64(listFailures))

	// A de-duplication query failure is attributed to each candidate.
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	store := &fakeAlertStore{queryErr: errors.New("kusto unavailable")}
	compensation = newTestCompensator(querier, store)
	queryFailures := compensationFailures.WithLabelValues("op-scope", failureOpQuery)
	beforeQuery := promtestutil.ToFloat64(queryFailures)
	require.ErrorContains(t, compensation.compensate(t.Context(), testLogger(t), rules, now), "reading existing alert events")
	require.Equal(t, beforeQuery+1, promtestutil.ToFloat64(queryFailures))

	// An ingestion failure is attributed to the alert's scope.
	store2 := &fakeAlertStore{ingestErr: errors.New("kusto unavailable")}
	compensation = newTestCompensator(querier, store2)
	sendFailures := compensationFailures.WithLabelValues("op-scope", failureOpSend)
	beforeSend := promtestutil.ToFloat64(sendFailures)
	sends := compensationSend.WithLabelValues("op-scope", testAlertRule)
	beforeSends := promtestutil.ToFloat64(sends)
	require.ErrorContains(t, compensation.compensate(t.Context(), testLogger(t), rules, now), "ingesting suppressed alerts into kusto")
	require.Equal(t, beforeSend+1, promtestutil.ToFloat64(sendFailures))
	require.Equal(t, beforeSends, promtestutil.ToFloat64(sends), "a failed ingestion does not count as delivered")
}

// TestReconcileCompensatesCatalogedSuppressions drives the full reconcile
// pass: a suppressed alert of a cataloged rule is ingested even when the
// entry carries no suppression of its own (the flag is Azure's evaluation
// of whichever rule suppressed the alert), and an ingested alert is not
// ingested twice.
func TestReconcileCompensatesCatalogedSuppressions(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		observedEntry(t, testAlertRule, nil),
	})
	storeRendered(t, apr, testAlertRule, nil)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	store := &fakeAlertStore{}
	controller.compensation = newTestCompensator(querier, store)

	require.NoError(t, runReconcile(t, controller))
	require.Len(t, store.ingested, 1, "the suppressed alert is ingested into the alert events table")

	// A second pass ingests nothing new.
	require.NoError(t, runReconcile(t, controller))
	require.Len(t, store.ingested, 1)
}

// TestReconcileCompensationFailureFailsPass verifies a compensation failure
// is surfaced as a reconcile error.
func TestReconcileCompensationFailureFailsPass(t *testing.T) {
	t.Parallel()

	controller, apr, groups := newTestController(t, []any{
		observedEntry(t, testAlertRule, nil),
	})
	storeRendered(t, apr, testAlertRule, nil)
	groups.groups = []armprometheusrulegroups.PrometheusRuleGroupResource{
		ruleGroup("kubernetes-apps", testAMWResourceID, "KubePodNotReady"),
	}

	controller.compensation = newTestCompensator(
		&fakeSuppressedAlertQuerier{alerts: []alertRecord{
			suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
		}},
		&fakeAlertStore{ingestErr: errors.New("kusto unavailable")},
	)

	require.ErrorContains(t, runReconcile(t, controller), "compensating suppressed alerts")
}

func TestKustoStoreRejectsInvalidIdentifiers(t *testing.T) {
	t.Parallel()

	_, err := newKustoAlertStore("https://kusto.example.com", "https://ingest-kusto.example.com", "Monitoring; drop tables", "alertEvents", nil)
	require.ErrorContains(t, err, "not a valid kusto identifier")

	_, err = newKustoAlertStore("https://kusto.example.com", "https://ingest-kusto.example.com", "MonitoringEvents", "alertEvents; extend x=1", nil)
	require.ErrorContains(t, err, "not a valid kusto identifier")
}

func TestCanonicalAlertID(t *testing.T) {
	t.Parallel()

	require.Equal(t, alertID("8ec89ee2-438a-6cdf-756d-6830e4f6000a"),
		canonicalAlertID(alertResourceID("8ec89ee2-438a-6cdf-756d-6830e4f6000a")),
		"the AMW-scoped resource ID is normalized to the Common Alert Schema form")

	require.Equal(t, alertID("8ec89ee2-438a-6cdf-756d-6830e4f6000a"),
		canonicalAlertID(alertID("8ec89ee2-438a-6cdf-756d-6830e4f6000a")),
		"an already canonical ID is unchanged")

	require.Equal(t, "8ec89ee2-438a-6cdf-756d-6830e4f6000a",
		canonicalAlertID("8ec89ee2-438a-6cdf-756d-6830e4f6000a"),
		"a bare GUID is returned unchanged")
}

func TestKustoEscapeString(t *testing.T) {
	t.Parallel()

	require.Equal(t, `plain`, kustoEscapeString("plain"))
	require.Equal(t, `it\'s`, kustoEscapeString("it's"))
	require.Equal(t, `back\\slash`, kustoEscapeString(`back\slash`))
	require.Equal(t, `both\\\'`, kustoEscapeString(`both\'`))
}
