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
	"strings"
	"time"

	"github.com/go-logr/logr"
)

// Kusto compensation (APR mechanism only).
//
// A rendered alert processing rule uses RemoveAllActionGroups, which strips
// the Event Hub action group that feeds the alert events stream into Kusto
// alongside the ICM action group. The controller therefore re-establishes
// the downstream record out-of-band: every pass it pulls fired alerts
// Azure marked as suppressed from the Azure Monitor alerts API for each
// configured Azure Monitor Workspace, keeps those belonging to a cataloged
// alert rule, and ingests the ones whose record is missing straight into
// the Kusto table the Event Hub path materializes, joining the data the
// normal path would have delivered.
//
// An alert is isSuppressed once a processing rule removed its action
// groups; the flag is Azure's own evaluation of the rule's schedule,
// conditions and filters, so the controller does not re-evaluate them.
// Alerts suppressed by any processing rule on a cataloged rule are
// compensated: the goal is that suppressed alert data stays recorded in
// Kusto, whoever rendered the suppressing rule. Resolved alerts are
// deliberately excluded: the rendered rules only match firing alerts, so
// resolution records flow to Kusto (and ICM) through the normal path.
//
// De-duplication has two layers. The in-memory set of recently ingested
// alert IDs covers the minutes Kusto's queued ingestion takes to
// materialize a row, during which the table cannot see it yet. The table
// check itself is the durable layer: an alert whose alertId is already
// recorded there — whether it arrived via the normal Event Hub path (the
// alert fired before its rule was suppressed) or via an earlier
// compensation pass — is not ingested again. This is best effort: the
// lookback below bounds recovery, so alerts that fired more than half an
// hour before the controller could first ingest them are not recovered,
// and an alert queued but not yet landed when the controller restarts may
// be ingested once more.

const (
	// compensationLookback bounds the alerts pull window. The normal
	// Event Hub stream delivers an alert's fired record once, at firing
	// time, so compensation only needs to cover the gap between firing and
	// the controller noticing (normally one or two poll intervals); the
	// half hour covers transient API failures and short controller
	// outages. It is also the feature's recovery horizon: an alert that
	// ages past the lookback before a successful ingestion is not
	// recovered. The window is applied server-side by the alerts API (with
	// a small pad; see armAlertsQuerier), so alerts the API considers
	// recently-modified but long-fired may also qualify.
	compensationLookback = 30 * time.Minute
)

// Failure operations of the compensation pass, the ops label of
// alertsuppression_compensation_failures_total.
const (
	failureOpList  = "list"  // pulling suppressed alerts from Azure Monitor
	failureOpQuery = "query" // reading the alert events table for de-duplication
	failureOpSend  = "send"  // ingesting alerts into the alert events table
)

// suppressedAlertQuerier pulls fired alerts Azure marked as suppressed,
// from one Azure Monitor Workspace scope.
type suppressedAlertQuerier interface {
	// list returns the suppressed fired alerts of the given Azure Monitor
	// Workspace scope that started at or after the given time.
	list(ctx context.Context, amwResourceID string, since time.Time) ([]alertRecord, error)
}

// alertEventStore reads and writes the Kusto table holding the alert
// events, the table the normal Event Hub ingestion path materializes.
type alertEventStore interface {
	// existingAlertIDs returns the subset of the given alert IDs that
	// already has a record in the table.
	existingAlertIDs(ctx context.Context, alertIDs []string) (map[string]struct{}, error)
	// ingestAlert ingests one alert as a row of the table.
	ingestAlert(ctx context.Context, alert alertRecord) error
	close() error
}

// amwScope pairs one configured scope with its Azure Monitor Workspace.
type amwScope struct {
	name          string
	amwResourceID string
}

// compensator keeps suppressed alert records flowing to Kusto.
type compensator struct {
	alerts   suppressedAlertQuerier
	store    alertEventStore
	amws     []amwScope
	lookback time.Duration

	// forwarded holds the alert IDs ingested recently and when, covering
	// the queued-ingestion latency window during which the table check
	// cannot see the row yet. Entries age out with the lookback: an entry
	// recorded at ingest time always outlives its alert's pull-window
	// eligibility, so nothing is skipped that would still qualify, and
	// memory is bounded by the last half hour of ingested alerts.
	forwarded map[string]time.Time
}

func newCompensator(alerts suppressedAlertQuerier, store alertEventStore, amws []amwScope) *compensator {
	return &compensator{
		alerts:    alerts,
		store:     store,
		amws:      amws,
		lookback:  compensationLookback,
		forwarded: make(map[string]time.Time),
	}
}

func (c *compensator) close() error {
	return c.store.close()
}

// alertRecord is one pulled alert, normalized from the Azure Monitor
// alerts API for matching and row rendering. Name is the alert
// resource's ARM name, which for Prometheus alerts is "<rule group>/<alert
// name>" — the same identity the alert rule catalog uses — while ID is the
// alert's canonical (Common Alert Schema) ID
// /subscriptions/{sub}/providers/Microsoft.AlertsManagement/alerts/{guid},
// unique per instance (two HA Prometheus replicas of one rule share a Name
// but have distinct IDs).
type alertRecord struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Properties alertProperties `json:"properties"`
}

type alertProperties struct {
	Essentials alertEssentials `json:"essentials"`
	Context    json.RawMessage `json:"context"`
}

// alertEssentials carries the row fields of an alert's essentials. Field
// names follow the ARM alert resource; the alert rule identity lives on
// the resource's name (see alertRecord) because essentials.alertRule
// carries the rule group's resource ID instead.
type alertEssentials struct {
	Severity                         string     `json:"severity"`
	SignalType                       string     `json:"signalType"`
	MonitorCondition                 string     `json:"monitorCondition"`
	MonitorService                   string     `json:"monitorService"`
	StartDateTime                    time.Time  `json:"startDateTime"`
	MonitorConditionResolvedDateTime *time.Time `json:"monitorConditionResolvedDateTime"`
	TargetResource                   string     `json:"targetResource"`
	TargetResourceType               string     `json:"targetResourceType"`
}

// compensate ingests every pulled suppressed alert that belongs to a
// cataloged alert rule (ruleScopes maps lowercased rule names to their
// scope) and whose record is missing from the alert events table.
func (c *compensator) compensate(ctx context.Context, logger logr.Logger, ruleScopes map[string]string, now time.Time) error {
	if len(ruleScopes) == 0 {
		// Nothing is cataloged; there is nothing to compensate for.
		return nil
	}
	since := now.Add(-c.lookback)

	type candidate struct {
		alert alertRecord
		scope string
	}
	candidates := make([]candidate, 0)
	for _, amw := range c.amws {
		alerts, err := c.alerts.list(ctx, amw.amwResourceID, since)
		if err != nil {
			compensationFailures.WithLabelValues(amw.name, failureOpList).Inc()
			return fmt.Errorf("listing suppressed alerts of scope %q: %w", amw.name, err)
		}
		for _, alert := range alerts {
			// The alert resource's name is the catalog's "<rule
			// group>/<alert name>" identity; essentials.alertRule carries
			// the rule group's resource ID instead and never matches.
			scope, ok := ruleScopes[strings.ToLower(alert.Name)]
			if !ok {
				continue
			}
			candidates = append(candidates, candidate{alert: alert, scope: scope})
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	alertIDs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		alertIDs = append(alertIDs, candidate.alert.ID)
	}
	existing, err := c.store.existingAlertIDs(ctx, alertIDs)
	if err != nil {
		for _, candidate := range candidates {
			compensationFailures.WithLabelValues(candidate.scope, failureOpQuery).Inc()
		}
		return fmt.Errorf("reading existing alert events: %w", err)
	}

	// Each alert is ingested on its own: one failing ingestion cannot
	// fail the others, and only what actually lands counts as delivered.
	var errs []error
	ingested := 0
	for _, candidate := range candidates {
		if _, ok := existing[candidate.alert.ID]; ok {
			continue
		}
		if _, ok := c.forwarded[candidate.alert.ID]; ok {
			continue
		}
		if err := c.store.ingestAlert(ctx, candidate.alert); err != nil {
			compensationFailures.WithLabelValues(candidate.scope, failureOpSend).Inc()
			errs = append(errs, fmt.Errorf("ingesting alert %q: %w", candidate.alert.ID, err))
			continue
		}
		c.forwarded[candidate.alert.ID] = now
		compensationSend.WithLabelValues(candidate.scope, candidate.alert.Name).Inc()
		ingested++
	}
	c.pruneForwarded(now)
	if len(errs) > 0 {
		return fmt.Errorf("ingesting suppressed alerts into kusto: %w", errors.Join(errs...))
	}
	if ingested > 0 {
		logger.Info("Ingested suppressed alerts into the kusto alert events table", "count", ingested)
	}
	return nil
}

// pruneForwarded drops the dedup entries that aged past the lookback,
// bounding memory to the alerts of the last half hour.
func (c *compensator) pruneForwarded(now time.Time) {
	for alertID, forwarded := range c.forwarded {
		if now.Sub(forwarded) >= c.lookback {
			delete(c.forwarded, alertID)
		}
	}
}

// region returns the alert context's region label, mirroring the Kusto
// alert events transform. Best effort: empty when the context carries no
// region.
func (a alertRecord) region() string {
	var context struct {
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(a.Properties.Context, &context); err != nil {
		return ""
	}
	return context.Labels["region"]
}
