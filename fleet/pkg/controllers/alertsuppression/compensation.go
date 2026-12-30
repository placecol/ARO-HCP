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
// the downstream record out-of-band: every pass it pulls fired alerts Azure
// marked as suppressed from the Azure Monitor alerts API for each
// configured Azure Monitor Workspace, keeps those belonging to a cataloged
// alert rule, and pushes the ones it has not yet forwarded to the alert
// events Event Hub as Common Alert Schema events, from where Kusto ingests
// them via the normal path.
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
// De-duplication is a best-effort in-memory set of forwarded alert IDs,
// pruned once they age past the lookback below. It does not survive
// restarts or leader changes (bounded duplication of recent alerts), so
// de-duplication is also required on the Kusto side.

const (
	// compensationLookback bounds the alerts pull window and the dedup
	// entry lifetime. The normal Event Hub stream delivers an alert's fired
	// record once, at firing time, so compensation only needs to cover the
	// gap between firing and the controller noticing (normally one or two
	// poll intervals); the half hour covers transient API failures and
	// short controller outages. It is also the feature's recovery horizon:
	// an alert that ages past the lookback before a successful push is not
	// recovered. The window is applied server-side by the alerts API (with
	// a small pad; see armAlertsQuerier), so alerts the API considers
	// recently-modified but long-fired may also qualify.
	compensationLookback = 30 * time.Minute

	// commonAlertSchemaID identifies the payload shape pushed to the alert
	// events Event Hub, matching the events Azure's own Event Hub action
	// group emits. The Kusto ingestion mapping (rawAlertEvents) unpacks
	// raw.data.essentials and raw.data.alertContext.
	commonAlertSchemaID = "azureMonitorCommonAlertSchema"
)

// Failure operations of the compensation pass, the ops label of
// alertsuppression_compensation_failures_total.
const (
	failureOpList = "list"
	failureOpSend = "send"
)

// suppressedAlertQuerier pulls fired alerts Azure marked as suppressed,
// from one Azure Monitor Workspace scope.
type suppressedAlertQuerier interface {
	// list returns the suppressed fired alerts of the given Azure Monitor
	// Workspace scope that started at or after the given time.
	list(ctx context.Context, amwResourceID string, since time.Time) ([]alertRecord, error)
}

// eventProducer pushes alert events onto the alert events Event Hub, one
// event per send.
type eventProducer interface {
	send(ctx context.Context, event []byte) error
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
	producer eventProducer
	amws     []amwScope
	lookback time.Duration

	// forwarded holds the alert IDs already pushed to the Event Hub and
	// when they were forwarded. Entries age out with the lookback: an
	// alert is visible to the pull for lookback after it fired, and it is
	// only ever forwarded after being visible, so a forwarded entry always
	// outlives the alert's visibility and nothing is sent twice.
	forwarded map[string]time.Time
}

func newCompensator(alerts suppressedAlertQuerier, producer eventProducer, amws []amwScope) *compensator {
	return &compensator{
		alerts:    alerts,
		producer:  producer,
		amws:      amws,
		lookback:  compensationLookback,
		forwarded: make(map[string]time.Time),
	}
}

func (c *compensator) close() error {
	return c.producer.close()
}

// alertRecord is one pulled alert, normalized from the Azure Monitor
// alerts API for matching and payload rendering. Name is the alert
// resource's ARM name, which for Prometheus alerts is "<rule group>/<alert
// name>" — the same identity the alert rule catalog uses — while ID is the
// unique per-instance resource ID (two HA Prometheus replicas of one rule
// share a Name but have distinct IDs).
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

// compensate pulls the suppressed fired alerts of every configured Azure
// Monitor Workspace and pushes those belonging to a cataloged alert rule
// (ruleScopes maps lowercased rule names to their scope) that have not
// been forwarded yet to the alert events Event Hub.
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
			if _, forwarded := c.forwarded[alert.ID]; forwarded {
				continue
			}
			candidates = append(candidates, candidate{alert: alert, scope: scope})
		}
	}
	if len(candidates) == 0 {
		c.prune(now)
		return nil
	}

	// Each event is sent in its own batch: the compensator never has to
	// reason about the Event Hub batch size limits, and one failing event
	// cannot fail the others.
	var errs []error
	forwarded := 0
	for _, candidate := range candidates {
		event, err := candidate.alert.commonAlertSchemaEvent()
		if err != nil {
			// Not retryable in a useful way; surface but keep going.
			logger.Error(err, "Cannot encode suppressed alert, skipping", "alertID", candidate.alert.Name)
			continue
		}
		if err := c.producer.send(ctx, event); err != nil {
			compensationFailures.WithLabelValues(candidate.scope, failureOpSend).Inc()
			errs = append(errs, fmt.Errorf("forwarding alert %q: %w", candidate.alert.ID, err))
			continue
		}
		c.forwarded[candidate.alert.ID] = now
		compensationSend.WithLabelValues(candidate.scope, candidate.alert.Name).Inc()
		forwarded++
	}
	if len(errs) > 0 {
		return fmt.Errorf("forwarding suppressed alerts to the event hub: %w", errors.Join(errs...))
	}
	if forwarded > 0 {
		logger.Info("Forwarded suppressed alerts to the alert events hub", "count", forwarded)
	}

	c.prune(now)
	return nil
}

// prune drops dedup entries older than the lookback, bounding memory to
// the alerts of the last half hour.
func (c *compensator) prune(now time.Time) {
	for alertID, forwarded := range c.forwarded {
		if now.Sub(forwarded) >= c.lookback {
			delete(c.forwarded, alertID)
		}
	}
}

// commonAlertSchemaEvent renders the alert into the Common Alert Schema
// payload shape the alert events Event Hub stream (and its Kusto ingestion
// mapping) expects — the same shape Azure's own Event Hub action group
// emits, which is suppressed for this alert. The marker rides in
// data.customProperties, the schema's key/value extension point (real
// events carry it null): an alert whose actions were suppressed never
// flows through the normal path, so a suppressed marker can only ever
// mean this record came from compensation.
func (a alertRecord) commonAlertSchemaEvent() ([]byte, error) {
	var resolved string
	if t := a.Properties.Essentials.MonitorConditionResolvedDateTime; t != nil {
		resolved = t.UTC().Format(time.RFC3339)
	}

	event := struct {
		SchemaID string `json:"schemaId"`
		Data     struct {
			Essentials commonAlertSchemaEssentials `json:"essentials"`
			// AlertContext is the alert's firing context; the ARM alert
			// resource calls it "context".
			AlertContext     json.RawMessage   `json:"alertContext"`
			CustomProperties map[string]string `json:"customProperties"`
		} `json:"data"`
	}{}
	event.SchemaID = commonAlertSchemaID
	event.Data.Essentials = commonAlertSchemaEssentials{
		// The Common Alert Schema's alertId is the alert's full ARM
		// resource ID, not the bare GUID name, so compensated records
		// group together with normal-path records in Kusto.
		AlertID: a.ID,
		// The Common Alert Schema's alertRule is "<rule group>/<alert
		// name>" — the alert resource's name — while the alerts API's
		// essentials.alertRule carries the rule group's resource ID.
		AlertRule:          a.Name,
		Severity:           a.Properties.Essentials.Severity,
		SignalType:         a.Properties.Essentials.SignalType,
		MonitorCondition:   a.Properties.Essentials.MonitorCondition,
		MonitorService:     a.Properties.Essentials.MonitorService,
		FiredDateTime:      a.Properties.Essentials.StartDateTime.UTC().Format(time.RFC3339),
		ResolvedDateTime:   resolved,
		AlertTargetIDs:     []string{a.Properties.Essentials.TargetResource},
		TargetResourceType: a.Properties.Essentials.TargetResourceType,
	}
	event.Data.AlertContext = a.Properties.Context
	event.Data.CustomProperties = map[string]string{suppressedMarker: "true"}

	return json.Marshal(event)
}

// suppressedMarker is the customProperties key marking an event as
// belonging to a suppressed alert.
const suppressedMarker = "suppressed"

// commonAlertSchemaEssentials carries the Common Alert Schema fields the
// Kusto alertEvents transform unpacks; it is a subset of the fields
// Azure's own Event Hub action group emits.
type commonAlertSchemaEssentials struct {
	AlertID            string   `json:"alertId"`
	AlertRule          string   `json:"alertRule"`
	Severity           string   `json:"severity"`
	SignalType         string   `json:"signalType"`
	MonitorCondition   string   `json:"monitorCondition"`
	MonitorService     string   `json:"monitorService"`
	FiredDateTime      string   `json:"firedDateTime"`
	ResolvedDateTime   string   `json:"resolvedDateTime,omitempty"`
	AlertTargetIDs     []string `json:"alertTargetIDs"`
	TargetResourceType string   `json:"targetResourceType"`
}
