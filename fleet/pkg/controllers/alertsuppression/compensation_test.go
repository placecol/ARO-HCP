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

// fakeEventProducer records the pushed events. When err is set it fails
// every send, except when failOn (1-based send index) is set, in which
// case only that send fails.
type fakeEventProducer struct {
	events [][]byte
	err    error
	failOn int
	sends  int
	closed bool
}

func (f *fakeEventProducer) send(_ context.Context, event []byte) error {
	f.sends++
	if f.err != nil && (f.failOn == 0 || f.failOn == f.sends) {
		return f.err
	}
	f.events = append(f.events, event)
	return nil
}

func (f *fakeEventProducer) close() error {
	f.closed = true
	return nil
}

// suppressedAlert builds an alert record shaped like the real ones: Name
// is the "<rule group>/<alert name>" identity the catalog matches on, ID
// is the unique per-instance resource ID.
func suppressedAlert(t *testing.T, guid, alertRuleName string, alertContext any) alertRecord {
	t.Helper()
	contextJSON, err := json.Marshal(alertContext)
	require.NoError(t, err)
	return alertRecord{
		ID:   "/subscriptions/00000000-0000-0000-0000-000000000000/providers/Microsoft.AlertsManagement/alerts/" + guid,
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

func newTestCompensator(querier suppressedAlertQuerier, producer *fakeEventProducer) *compensator {
	return newCompensator(querier, producer, []amwScope{{name: testScope, amwResourceID: testAMWResourceID}})
}

func TestCompensateForwardsCatalogedAlerts(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	forwardScope, forwardRule := "forward-scope", "kube-forward-rules/Forwarded"
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", forwardRule, map[string]any{"clusterID": "cluster-one"}),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", "other/UncatalogedRule", nil),
	}}
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(querier, producer)

	sends := compensationSend.WithLabelValues(forwardScope, forwardRule)
	beforeSends := promtestutil.ToFloat64(sends)
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(forwardRule, forwardScope), now))
	require.Equal(t, beforeSends+1, promtestutil.ToFloat64(sends), "the forwarded alert counts once, labeled by scope and alert rule")

	require.Len(t, producer.events, 1, "only the alert of a cataloged rule is forwarded")
	require.WithinDuration(t, now.Add(-compensationLookback), querier.since, time.Second, "the alerts pull is scoped to the lookback")

	var event struct {
		SchemaID string `json:"schemaId"`
		Data     struct {
			Essentials       commonAlertSchemaEssentials `json:"essentials"`
			AlertContext     json.RawMessage             `json:"alertContext"`
			CustomProperties map[string]string           `json:"customProperties"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(producer.events[0], &event))
	require.Equal(t, commonAlertSchemaID, event.SchemaID)
	// The Common Alert Schema's alertId is the full ARM resource ID, so
	// compensated records group together with normal-path records.
	require.Equal(t, "/subscriptions/00000000-0000-0000-0000-000000000000/providers/Microsoft.AlertsManagement/alerts/11111111-1111-1111-1111-111111111111", event.Data.Essentials.AlertID)
	require.Equal(t, forwardRule, event.Data.Essentials.AlertRule)
	require.Equal(t, "Fired", event.Data.Essentials.MonitorCondition)
	require.Equal(t, "2026-11-30T11:00:00Z", event.Data.Essentials.FiredDateTime)
	require.Equal(t, []string{"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.ContainerService/managedClusters/cluster-one"}, event.Data.Essentials.AlertTargetIDs)
	require.JSONEq(t, `{"clusterID":"cluster-one"}`, string(event.Data.AlertContext))
	// The suppressed marker rides in customProperties, the Common Alert
	// Schema's key/value extension point (real events carry it null).
	require.Equal(t, map[string]string{"suppressed": "true"}, event.Data.CustomProperties)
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

func TestCompensateDeduplicatesPerInstance(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	// One rule firing, mirrored by the two HA Prometheus replicas: same
	// name, distinct instance IDs. The normal Event Hub path delivers one
	// event per instance, so compensation must forward both; only a
	// previously forwarded instance is deduplicated.
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", testAlertRule, nil),
	}}
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(querier, producer)

	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now))
	require.Len(t, producer.events, 2, "both instances of the same rule are forwarded")

	// A second pass forwards nothing new.
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now.Add(time.Minute)))
	require.Len(t, producer.events, 2)
}

func TestCompensateFailuresAreCountedAndRetried(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	retryScope, retryRule := "retry-scope", "kube-retry-rules/Retry"
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", retryRule, nil),
	}}
	producer := &fakeEventProducer{err: errors.New("event hub unavailable")}
	compensation := newTestCompensator(querier, producer)

	rules := catalogedRules(retryRule, retryScope)
	sendFailures := compensationFailures.WithLabelValues(retryScope, failureOpSend)
	before := promtestutil.ToFloat64(sendFailures)
	sends := compensationSend.WithLabelValues(retryScope, retryRule)
	beforeSends := promtestutil.ToFloat64(sends)

	require.ErrorContains(t, compensation.compensate(t.Context(), testLogger(t), rules, now), "event hub unavailable")
	require.Equal(t, before+1, promtestutil.ToFloat64(sendFailures), "the send failure is attributed to the catalog entry's scope")
	require.Equal(t, beforeSends, promtestutil.ToFloat64(sends), "a failed send does not count as forwarded")

	// The alert was not recorded as forwarded, so it is retried next pass
	// while it is still within the lookback.
	producer.err = nil
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), rules, now.Add(time.Minute)))
	require.Len(t, producer.events, 1)
	require.Equal(t, beforeSends+1, promtestutil.ToFloat64(sends), "the successful retry counts as forwarded")
}

func TestCompensateSendIsIndependentPerAlert(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	querier := &fakeSuppressedAlertQuerier{alerts: []alertRecord{
		suppressedAlert(t, "11111111-1111-1111-1111-111111111111", testAlertRule, nil),
		suppressedAlert(t, "22222222-2222-2222-2222-222222222222", testAlertRule, nil),
	}}
	// Only the first send fails; the second must still be delivered.
	producer := &fakeEventProducer{err: errors.New("event hub unavailable"), failOn: 1}
	compensation := newTestCompensator(querier, producer)
	sendFailures := compensationFailures.WithLabelValues("independent-scope", failureOpSend)
	before := promtestutil.ToFloat64(sendFailures)

	err := compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, "independent-scope"), now)
	require.ErrorContains(t, err, "11111111-1111-1111-1111-111111111111")
	require.Len(t, producer.events, 1, "only the failing alert is not delivered")
	require.Equal(t, "/subscriptions/00000000-0000-0000-0000-000000000000/providers/Microsoft.AlertsManagement/alerts/22222222-2222-2222-2222-222222222222", alertName(t, producer.events[0]))
	require.Equal(t, before+1, promtestutil.ToFloat64(sendFailures))
	require.Len(t, compensation.forwarded, 1, "only the delivered alert is recorded as forwarded")

	// Next pass only the failed alert is retried.
	producer.err = nil
	require.NoError(t, compensation.compensate(t.Context(), testLogger(t), catalogedRules(testAlertRule, testScope), now.Add(time.Minute)))
	require.Len(t, producer.events, 2)
}

func alertName(t *testing.T, event []byte) string {
	t.Helper()
	var parsed struct {
		Data struct {
			Essentials commonAlertSchemaEssentials `json:"essentials"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(event, &parsed))
	return parsed.Data.Essentials.AlertID
}

func TestCompensatePullFailuresAreAttributedToScope(t *testing.T) {
	t.Parallel()

	now := mustTime(t, testClockTime)
	producer := &fakeEventProducer{}
	compensation := newTestCompensator(
		&fakeSuppressedAlertQuerier{err: errors.New("azure monitor unavailable")},
		producer,
	)
	// List failures are attributed to the workspace's scope (the
	// compensator's configured AMW), not to the catalog map.
	failures := compensationFailures.WithLabelValues(testScope, failureOpList)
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
