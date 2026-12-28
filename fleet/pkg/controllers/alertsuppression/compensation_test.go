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

// fakeEventProducer records the pushed events.
type fakeEventProducer struct {
	events [][]byte
	err    error
	closed bool
}

func (f *fakeEventProducer) send(_ context.Context, events [][]byte) error {
	if f.err != nil {
		return f.err
	}
	f.events = append(f.events, events...)
	return nil
}

func (f *fakeEventProducer) close() error {
	f.closed = true
	return nil
}

func suppressedAlert(t *testing.T, id, alertRule string, alertContext any) alertRecord {
	t.Helper()
	contextJSON, err := json.Marshal(alertContext)
	require.NoError(t, err)
	return alertRecord{
		ID:   "/subscriptions/00000000-0000-0000-0000-000000000000/providers/Microsoft.AlertsManagement/alerts/" + id,
		Name: id,
		Properties: alertProperties{
			Essentials: alertEssentials{
				AlertRule:          alertRule,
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

func newTestCompensator(querier suppressedAlertQuerier, producer *fakeEventProducer) *compensator {
	return newCompensator(querier, producer, []amwScope{{name: testScope, amwResourceID: testAMWResourceID}})
}

func TestCompensateForwardsCatalogedAlerts(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, map[string]any{"clusterID": "cluster-one"}),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", "other/UncatalogedRule", nil),
	}}
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(querier, producer)

	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now))

	require.Len(t, producer.events, 1, "only the alert of a cataloged rule is forwarded")
	require.WithinDuration(t, now.Add(-compensationLookback), querier.since, time.Second, "the alerts pull is scoped to the lookback")

	var event struct {
		SchemaID string `json:"schemaId"`
		Data     struct {
			Essentials   commonAlertSchemaEssentials `json:"essentials"`
			AlertContext json.RawMessage             `json:"alertContext"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(producer.events[0], &event))
	require.Equal(t, commonAlertSchemaID, event.SchemaID)
	require.Equal(t, "11111111-1111-1111-1111-111111111111", event.Data.Essentials.AlertID)
	require.Equal(t, testAlertRule, event.Data.Essentials.AlertRule)
	require.Equal(t, "Fired", event.Data.Essentials.MonitorCondition)
	require.Equal(t, "2026-11-30T11:00:00Z", event.Data.Essentials.FiredDateTime)
	require.Equal(t, []string{"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.ContainerService/managedClusters/cluster-one"}, event.Data.Essentials.AlertTargetIDs)
	require.JSONEq(t, `{"clusterID":"cluster-one"}`, string(event.Data.AlertContext))
}

func TestCompensateSkipsPullWhenNothingIsCataloged(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(querier, producer)

	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), nil, now))
	require.True(t, querier.since.IsZero(), "no pull is issued when the catalog is empty")
	require.Empty(t, producer.events)
}

func TestCompensateDeduplicatesAndAgesOut(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(querier, producer)
	rules := catalogedRules(testAlertRule, testScope)

	// First pass forwards; second pass deduplicates.
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now))
	require.Len(t, producer.events, 1)
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now.Add(time.Minute)))
	require.Len(t, producer.events, 1, "a forwarded alert is not forwarded again")

	// The dedup entry ages out with the lookback; within the lookback the
	// alert is no longer returned by the pull either (it fired too long
	// ago), so nothing is re-sent.
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now.Add(compensationLookback+time.Minute)))
	require.Len(t, producer.events, 1)
	require.Empty(t, compensation.forwarded, "the dedup entry is pruned once it ages past the lookback")
}

func TestCompensateFailuresAreCountedAndRetried(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
	}}
	producer := &fakeEventProducer{err: errors.New("event hub unavailable")}
	compensation := newTestCompensator(querier, producer)
	rules := catalogedRules(testAlertRule, testScope)
	failures := compensationFailures.WithLabelValues(testScope)
	before := promtestutil.ToFloat64(failures)

	require.ErrorContains(t, compensation.compensate(t.Context(), testLogger(t), rules, now), "event hub unavailable")
	require.Equal(t, before+1, promtestutil.ToFloat64(failures), "the failure is attributed to the catalog entry's scope")

	// The alert was not recorded as forwarded, so it is retried next pass
	// while it is still within the lookback.
	producer.err = nil
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now.Add(time.Minute)))
	require.Len(t, producer.events, 1)
}

func TestCompensatePullFailuresAreAttributedToScope(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(
		&fakeSuppressedAlertQuerier{err: errors.New("azure monitor unavailable")},
		producer,
	)
	failures := compensationFailures.WithLabelValues(testScope)
	before := promtestutil.ToFloat64(failures)

	require.ErrorContains(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now), "listing suppressed alerts")
	require.Equal(t, before+1, promtestutil.ToFloat64(failures), "a pull failure is attributed to the workspace's scope")
}

// TestReconcileCompensatesCatalogedSuppressions drives the full reconcile
// pass: a suppressed alert of a cataloged rule is forwarded even when the
// entry carries no suppression of its own (the flag is Azure's evaluation
// of whichever rule suppressed the alert), and a forwarded alert is not
// forwarded twice.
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
	producer := &fakeEventProducer{}
	controller.compensation = newTestCompensator(querier, producer)

	require.NoError(t, runReconcile(t, controller))
	require.Len(t, producer.events, 1, "the suppressed alert is forwarded to the alert events hub")

	// A second pass forwards nothing new.
	require.NoError(t, runReconcile(t, controller))
	require.Len(t, producer.events, 1)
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
		&fakeEventProducer{err: errors.New("event hub unavailable")},
	)

	require.ErrorContains(t, runReconcile(t, controller), "compensating suppressed alerts")
}
