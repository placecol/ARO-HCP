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
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// suppressedFiredAlertsQuery is the Azure Resource Graph query for fired
// alerts whose notifications were suppressed by an alert processing rule.
// The fired-alerts table is indexed by ARG, and suppressed instances are
// marked through essentials.actionStatus.isSuppressed.
const suppressedFiredAlertsQuery = `alertsmanagementresources
| where type =~ 'microsoft.alertsmanagement/alerts'
| where properties.essentials.monitorCondition == 'Fired'
| where tobool(properties.essentials.actionStatus.isSuppressed) == true
| project alertId=name, essentials=properties.essentials, alertContext=properties.context`

const (
	// dedupTTL bounds how long a forwarded alert ID is remembered. Alerts
	// stay fired for days; forwarding each once per controller lifetime per
	// TTL window is enough because kusto-side deduplication is required
	// anyway (the compensation is best-effort by design).
	dedupTTL = 24 * time.Hour

	// maxTrackedAlerts bounds the in-memory dedup set. The pruner runs on
	// every compensate pass; this cap only guards pathological query sizes.
	maxTrackedAlerts = 10000
)

// compensate is the kusto compensation of the APR mechanism: removing all
// action groups also removes the Event Hub action group that feeds kusto,
// so fired alerts that fall under a suppression are read from Azure
// Resource Graph and pushed to the alert events Event Hub — the same hub
// the action group would have written to, ingested by the normal downstream
// path. It is a no-op when the Event Hub is not configured.
func (c *Controller) compensate(ctx context.Context, logger logr.Logger) error {
	producer, err := c.ensureEventHubProducer(ctx, logger)
	if err != nil || producer == nil {
		return err
	}

	catalog, err := c.listCatalogEntries(ctx)
	if err != nil {
		return err
	}
	// Map each cataloged alert rule name to its scope(s) for the failure
	// metric. Rule names are unique per scope in practice; when the same
	// name is cataloged in two scopes the alert is counted for both.
	ruleScopes := make(map[string][]string)
	for _, entry := range catalog {
		ruleScopes[entry.Status.AlertRuleName] = append(ruleScopes[entry.Status.AlertRuleName], entry.Status.Scope)
	}

	records, err := c.argQuerier.query(ctx, suppressedFiredAlertsQuery)
	recordAPIRequest(apiResourceGraph, operationQuery, err)
	if err != nil {
		return fmt.Errorf("querying resource graph for suppressed fired alerts: %w", err)
	}

	now := c.clock.Now()
	var bodies [][]byte
	var alertIDs []string
	var alertRuleNames []string
	for _, record := range records {
		alertRuleName, _ := recordString(record["essentials"], "alertRule")
		if _, cataloged := ruleScopes[alertRuleName]; !cataloged {
			// Suppressed by something outside this controller's catalog;
			// not our alert to compensate.
			continue
		}
		alertID, _ := record["alertId"].(string)
		if alertID == "" || c.dedup.seen(alertID, now) {
			continue
		}
		body, err := json.Marshal(commonAlertEnvelope(record))
		if err != nil {
			// A record that cannot be serialized is skipped, not fatal: the
			// next pass retries it unless it is marked below.
			logger.Error(err, "Failed to serialize suppressed alert record", "alertId", alertID)
			continue
		}
		bodies = append(bodies, body)
		alertIDs = append(alertIDs, alertID)
		alertRuleNames = append(alertRuleNames, alertRuleName)
	}
	if len(bodies) == 0 {
		return nil
	}

	if err := producer.send(ctx, bodies); err != nil {
		recordAPIRequest(apiEventHub, operationSend, err)
		// Count each alert we could not keep flowing to kusto.
		for _, alertRuleName := range alertRuleNames {
			for _, scope := range ruleScopes[alertRuleName] {
				compensationFailures.WithLabelValues(scope).Inc()
			}
		}
		return fmt.Errorf("pushing %d suppressed alert records to the event hub: %w", len(bodies), err)
	}
	recordAPIRequest(apiEventHub, operationSend, nil)

	for _, alertID := range alertIDs {
		c.dedup.mark(alertID, now)
	}
	c.dedup.prune(now, dedupTTL)

	logger.Info("Forwarded suppressed alert records to kusto event hub", "count", len(bodies))
	return nil
}

// ensureEventHubProducer lazily creates the Event Hub producer. The producer
// is created on first use (and retried on later passes after a failure) so
// a temporarily unavailable hub never prevents the controller from starting
// or suppressions from being rendered.
func (c *Controller) ensureEventHubProducer(ctx context.Context, logger logr.Logger) (eventHubProducer, error) {
	if !c.compensationConfigured() {
		return nil, nil
	}
	if c.eventHub != nil {
		return c.eventHub, nil
	}

	fqdn, err := eventHubNamespaceFQDN(c.eventHubCfg.namespace, c.azureOpts.Cloud)
	if err != nil {
		return nil, err
	}
	producer, err := newEventHubProducer(fqdn, c.eventHubCfg.hubName, c.azureCred, c.azureOpts)
	if err != nil {
		// Report but do not fail the reconcile: suppression rendering is
		// more important than the compensation, and the next pass retries.
		logger.Error(err, "Failed to create event hub producer for kusto compensation",
			"namespace", c.eventHubCfg.namespace, "eventHub", c.eventHubCfg.hubName)
		return nil, nil
	}
	c.eventHub = producer
	return producer, nil
}

// commonAlertEnvelope rebuilds a Common Alert Schema event from an Azure
// Resource Graph alert record, in the envelope the alert events Event Hub
// data connection and kusto ingestion expect:
//
//	{"data": {"essentials": {...}, "alertContext": {...}}}
//
// The mapping is best-effort by design (the enhancement requires
// kusto-side deduplication anyway): the essentials fields the kusto
// transform reads (alertId, alertRule, severity, monitorCondition,
// signalType, monitoringService, firedDateTime, resolvedDateTime,
// alertTargetIDs, targetResourceType) are rebuilt from the ARG record,
// and the alert context is passed through unchanged.
func commonAlertEnvelope(record map[string]any) map[string]any {
	essentials, _ := record["essentials"].(map[string]any)
	if essentials == nil {
		essentials = map[string]any{}
	}

	var alertTargets []any
	if target := firstNonNil(essentials, "targetResource"); target != nil {
		alertTargets = []any{target}
	}

	alertID, _ := record["alertId"].(string)
	if name := firstNonNil(essentials, "name"); name != nil {
		alertID, _ = name.(string)
	}

	return map[string]any{
		"data": map[string]any{
			"essentials": map[string]any{
				"alertId":            alertID,
				"alertRule":          firstNonNil(essentials, "alertRule"),
				"severity":           firstNonNil(essentials, "severity"),
				"monitorCondition":   firstNonNil(essentials, "monitorCondition"),
				"signalType":         firstNonNil(essentials, "signalType"),
				"monitoringService":  firstNonNil(essentials, "monitorService"),
				"firedDateTime":      firstNonNil(essentials, "startDateTime"),
				"resolvedDateTime":   firstNonNil(essentials, "monitorConditionResolvedDateTime"),
				"alertTargetIDs":     alertTargets,
				"targetResourceType": firstNonNil(essentials, "targetResourceType"),
			},
			"alertContext": record["alertContext"],
		},
	}
}

// recordString reads a string field out of a nested ARG record value.
func recordString(value any, key string) (string, bool) {
	m, ok := value.(map[string]any)
	if !ok {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok
}

// firstNonNil returns the first present, non-nil value among the keys, or
// nil when none is set. ARG projections omit absent fields entirely.
func firstNonNil(record map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := record[key]; ok && value != nil {
			return value
		}
	}
	return nil
}

// forwardedAlerts is the best-effort, in-memory dedup set of alert IDs whose
// records have already been pushed to the Event Hub.
type forwardedAlerts struct {
	mu        sync.Mutex
	forwarded map[string]time.Time
}

func newForwardedAlerts() forwardedAlerts {
	return forwardedAlerts{forwarded: make(map[string]time.Time)}
}

func (f *forwardedAlerts) seen(alertID string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.forwarded[alertID]
	return ok
}

func (f *forwardedAlerts) mark(alertID string, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forwarded[alertID] = now
}

// prune drops entries older than ttl and caps the set size.
func (f *forwardedAlerts) prune(now time.Time, ttl time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, at := range f.forwarded {
		if now.Sub(at) > ttl {
			delete(f.forwarded, id)
		}
	}
	if len(f.forwarded) <= maxTrackedAlerts {
		return
	}
	// Drop-oldest until under the cap.
	ids := make([]string, 0, len(f.forwarded))
	times := make([]time.Time, 0, len(f.forwarded))
	for id, at := range f.forwarded {
		ids = append(ids, id)
		times = append(times, at)
	}
	for i := 1; i < len(times); i++ {
		for j := i; j > 0 && times[j].Before(times[j-1]); j-- {
			times[j], times[j-1] = times[j-1], times[j]
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
	for _, id := range ids[:len(ids)-maxTrackedAlerts] {
		delete(f.forwarded, id)
	}
}
