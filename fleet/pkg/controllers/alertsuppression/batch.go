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
	"sort"
	"strings"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// passCounters accumulates a reconcile pass's gauge contributions.
type passCounters struct {
	// converged counts rendered rules that currently match their desired
	// form.
	converged int
	// stuck counts rendered rules that could not be deleted.
	stuck int
}

func (p *passCounters) publish(c *Controller) {
	actualRules.WithLabelValues(Mechanism, c.subscription).Set(float64(p.converged))
	stuckRules.WithLabelValues(Mechanism, c.subscription).Set(float64(p.stuck))
}

// reconcileSync is the frequent mode: converge the declared desired state.
// It pages the region's Prometheus rule groups and creates the catalog
// entries of newly discovered alert rules (GetOrCreate's point read skips
// existing ones), then pages the actionable catalog entries — those whose
// declaration the controller has not acted on, plus in-window
// suppressions — and renders each into actual state. Every pass holds at
// most one page in memory.
func (c *Controller) reconcileSync(ctx context.Context, logger logr.Logger) error {
	// catalog build.
	counts := make(map[string]int, len(c.scopes))
	activeSuppressions.Reset()
	err := c.promRuleGroups.forEachPage(ctx, c.promRuleGroupRG, func(groups []armprometheusrulegroups.PrometheusRuleGroupResource) bool {
		for i := range groups {
			c.catalogRuleGroup(ctx, logger, &groups[i], counts)
		}
		return true
	})
	if err != nil {
		return fmt.Errorf("listing prometheus rule groups: %w", err)
	}
	for scope, count := range counts {
		catalogRules.WithLabelValues(scope).Set(float64(count))
	}

	// converge actionable entries.
	counters := &passCounters{}
	var errs []error
	for _, scope := range c.scopes {
		var batchErrs []error
		lister := c.fleetDBClient.AlertDocumentsInScope(scope.name)
		continuationToken := ""
		for {
			page, err := lister.Page(ctx, continuationToken, fleetcosmosstorage.AlertEntriesActionable, c.clock.Now())
			if err != nil {
				batchErrs = append(batchErrs, fmt.Errorf("listing catalog entries for scope %q: %w", scope.name, err))
				break
			}
			for _, entry := range page.Entries {
				if entry == nil || entry.ResourceID == nil {
					continue
				}
				// The gauge emits one series per cataloged rule: 1 while a
				// suppression is declared and in-window, 0 otherwise.
				value := 0
				if entry.Suppression != nil &&
					IsInWindow(c.clock.Now(), entry.Suppression.Start.Time, entry.Suppression.End.Time) {
					value = 1
				}
				activeSuppressions.WithLabelValues(entry.Status.Scope, entry.Status.AlertRuleName).Set(float64(value))
				if err := c.convergeEntry(ctx, logger, entry, counters); err != nil {
					batchErrs = append(batchErrs, fmt.Errorf("reconciling catalog entry %q: %w", entry.ResourceID.String(), err))
				}
			}
			if page.NextContinuationToken == "" {
				break
			}
			continuationToken = page.NextContinuationToken
		}
		if len(batchErrs) > 0 {
			errs = append(errs, batchErrs...)
		}
	}
	counters.publish(c)
	return errors.Join(errs...)
}

// catalogRuleGroup creates the catalog entries of one rule group's alert
// rules — GetOrCreate's point read makes existing entries a no-op — and
// counts the discovered rules for the catalog metric.
//
// Disabled groups and rules are explicitly included, so that suppressions
// are not removed for temporarily disabled rules.
func (c *Controller) catalogRuleGroup(ctx context.Context, logger logr.Logger, group *armprometheusrulegroups.PrometheusRuleGroupResource, counts map[string]int) {
	if group.Name == nil || group.Properties == nil {
		return
	}
	scope, err := c.scopeForRuleGroup(*group)
	if err != nil {
		logger.Error(err, "Skipping rule group whose scopes match multiple configured workspaces")
		return
	}
	if scope == "" {
		logger.V(1).Info("The group is not scoped to one of the configured workspaces, skipping", "ruleGroup", deref(group.Name))
		return
	}
	for _, rule := range group.Properties.Rules {
		if rule == nil || rule.Alert == nil || *rule.Alert == "" {
			continue // recording rule
		}
		alertRuleName := *group.Name + "/" + *rule.Alert
		if _, err := fleetcosmosstorage.GetOrCreateAlertRuleCatalogEntry(ctx, c.fleetDBClient, scope, alertRuleName); err != nil {
			logger.Error(err, "Failed to catalog alert rule", "scope", scope, "alertRuleName", alertRuleName)
			continue
		}
		counts[scope]++
	}
}

// reconcileCleanup is the infrequent mode: converge the alert rule catalog
// against upstream reality and audit actual state. It pages every catalog
// entry, retiring those whose alert rule disappeared upstream, converging
// the rest (which deletes the rendered rules of elapsed windows and audits
// in-window rules for drift), and finishes with an orphan scan of the
// rendered alert processing rules. Every pass holds at most one page in
// memory (plus the pass-scoped rule group index, bounded by the region's
// group count).
func (c *Controller) reconcileCleanup(ctx context.Context, logger logr.Logger) error {
	counters := &passCounters{}
	groupIndex := ruleGroupIndex{}
	var errs []error

	for _, scope := range c.scopes {
		lister := c.fleetDBClient.AlertDocumentsInScope(scope.name)
		continuationToken := ""
		for {
			page, err := lister.Page(ctx, continuationToken, fleetcosmosstorage.AlertEntriesAll, c.clock.Now())
			if err != nil {
				errs = append(errs, fmt.Errorf("listing catalog entries for scope %q: %w", scope.name, err))
				break
			}
			for _, entry := range page.Entries {
				if entry == nil || entry.ResourceID == nil {
					continue
				}

				discovered, err := c.ruleDiscovered(ctx, entry, groupIndex)
				if err != nil {
					// Only a confirmed absence retires an entry; check
					// errors skip it for this pass.
					errs = append(errs, fmt.Errorf("checking upstream existence of catalog entry %q: %w", entry.ResourceID.String(), err))
					continue
				}
				if !discovered {
					if err := c.retireEntry(ctx, logger, entry, counters); err != nil {
						errs = append(errs, fmt.Errorf("retiring catalog entry %q: %w", entry.ResourceID.String(), err))
					}
					continue
				}

				if err := c.convergeEntry(ctx, logger, entry, counters); err != nil {
					errs = append(errs, fmt.Errorf("reconciling catalog entry %q: %w", entry.ResourceID.String(), err))
				}
			}
			if page.NextContinuationToken == "" {
				break
			}
			continuationToken = page.NextContinuationToken
		}
	}

	if err := c.removeOrphanAPRs(ctx, logger, counters); err != nil {
		errs = append(errs, err)
	}
	counters.publish(c)
	return errors.Join(errs...)
}

// ruleGroupIndex caches, per cleanup pass, the alert names of each rule
// group fetched from ARM. Its size is bounded by the region's rule group
// count, not the rule count.
type ruleGroupIndex map[string]map[string]struct{}

// ruleDiscovered reports whether the entry's alert rule still exists
// upstream: its rule group is fetched (through the pass-scoped index) and
// checked for the rule. Disabled rules count as present, so suppressions
// are not removed for temporarily disabled rules. A missing group is a
// confirmed absence; any other fetch error surfaces to the caller.
func (c *Controller) ruleDiscovered(ctx context.Context, entry *fleetapi.AlertRuleCatalogEntry, index ruleGroupIndex) (bool, error) {
	groupName, alertName, found := strings.Cut(entry.Status.AlertRuleName, "/")
	if !found {
		return false, fmt.Errorf("alert rule name %q has no rule group separator", entry.Status.AlertRuleName)
	}

	alerts, cached := index[groupName]
	if !cached {
		group, err := c.promRuleGroups.get(ctx, c.promRuleGroupRG, groupName)
		if err != nil {
			if isNotFound(err) {
				index[groupName] = nil
				return false, nil
			}
			return false, fmt.Errorf("getting rule group %q: %w", groupName, err)
		}
		alerts = make(map[string]struct{})
		if group.Properties != nil {
			for _, rule := range group.Properties.Rules {
				if rule != nil && rule.Alert != nil && *rule.Alert != "" {
					alerts[*rule.Alert] = struct{}{}
				}
			}
		}
		index[groupName] = alerts
	}
	_, discovered := alerts[alertName]
	return discovered, nil
}

// retireEntry runs the cleanup sequence for one alert rule that is no
// longer present upstream: the rendered actual state is deleted first,
// then the catalog entry — which retires the suppression declared on it
// with it. Each step is idempotent so partial cleanups converge on
// subsequent passes.
func (c *Controller) retireEntry(ctx context.Context, logger logr.Logger, entry *fleetapi.AlertRuleCatalogEntry, counters *passCounters) error {
	logger.Info("Alert rule disappeared upstream, retiring catalog entry",
		"scope", entry.Status.Scope, "alertRuleName", entry.Status.AlertRuleName)

	// 1. Delete the rendered actual state first.
	if err := c.deleteAPRs(ctx, entry.Status.RenderedAPRs, counters); err != nil {
		return fmt.Errorf("deleting rendered rules: %w", err)
	}
	// 2. Delete the catalog entry (and with it the suppression declared
	// on it).
	if err := c.fleetDBClient.AlertRuleCatalogEntries(entry.Status.Scope).Delete(ctx, entry.ResourceID.Name); err != nil {
		return fmt.Errorf("deleting catalog entry: %w", utils.TrackError(err))
	}
	return nil
}

// convergeEntry renders one entry's current suppression declaration into
// actual state — creating or updating the desired alert processing rules,
// deleting rendered rules that are no longer desired (cleared suppression,
// elapsed window, shrank filter list) — then stamps the entry's observed
// generation, rendered inventory, and render condition. The stamp is the
// commit point: an entry whose converge failed keeps its observed
// generation behind and is retried on the next sync.
func (c *Controller) convergeEntry(ctx context.Context, logger logr.Logger, entry *fleetapi.AlertRuleCatalogEntry, counters *passCounters) error {
	updated := entry.DeepCopy()
	scope, alertRuleName := entry.Status.Scope, entry.Status.AlertRuleName
	suppression := entry.Suppression

	switch {
	case suppression == nil:
		// Cleared: remove any rendered rules.
		if err := c.deleteAPRs(ctx, updated.Status.RenderedAPRs, counters); err != nil {
			return fmt.Errorf("deleting rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = nil
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionFalse, "NotDeclared",
			"No suppression is declared for the alert rule.")

	case !IsInWindow(c.clock.Now(), suppression.Start.Time, suppression.End.Time):
		// Not yet or no longer in window: rendered rules must not exist.
		// (Azure enforces the window through the rendered schedule
		// independently; deleting is hygiene.)
		if err := c.deleteAPRs(ctx, updated.Status.RenderedAPRs, counters); err != nil {
			return fmt.Errorf("deleting rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = nil
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionFalse, "NotInWindow",
			"Suppression window is not open; no alert processing rules are rendered.")

	default:
		amwResourceID := c.amwForScope(scope)
		if amwResourceID == "" {
			// The scope was deconfigured after the suppression was
			// written. Only configured scopes are paged, so this is
			// defensive; leave the entry dirty.
			logger.Info("Suppressing scope is no longer configured, skipping entry",
				"scope", scope, "alertRuleName", alertRuleName)
			return nil
		}
		desired := DesiredAPRRules(scope, alertRuleName, suppression, amwResourceID)
		rendered, converged, err := c.renderAPRs(ctx, desired, counters)
		if err != nil || !converged {
			// Report the failure on the condition without advancing the
			// observed generation: the entry stays dirty and is retried.
			failed := entry.DeepCopy()
			setRenderedCondition(failed, c.clock.Now(), metav1.ConditionFalse, "RenderFailed",
				"Rendering the suppression into alert processing rules failed; see controller logs.")
			if persistErr := c.persistEntry(ctx, logger, entry, failed); persistErr != nil {
				logger.Error(persistErr, "Failed to report render failure on the catalog entry",
					"scope", scope, "alertRuleName", alertRuleName)
			}
			if err != nil {
				return fmt.Errorf("rendering alert processing rules: %w", err)
			}
			return errors.New("rendered alert processing rules do not match the desired state")
		}
		// Delete rendered rules that are no longer desired (a filter list
		// that shrank leaves shards behind).
		var stale []string
		for _, name := range updated.Status.RenderedAPRs {
			if _, ok := desired[name]; !ok {
				stale = append(stale, name)
			}
		}
		if err := c.deleteAPRs(ctx, stale, counters); err != nil {
			return fmt.Errorf("deleting stale rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = rendered
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionTrue, "Rendered",
			"Suppression is in-window and rendered into alert processing rules.")
	}

	updated.Status.ObservedGeneration = entry.Generation
	return c.persistEntry(ctx, logger, entry, updated)
}

// renderAPRs creates or updates the desired alert processing rules,
// skipping ones that already match (drift is corrected by re-rendering).
// It returns the sorted names of the desired rules and whether they all
// converged.
func (c *Controller) renderAPRs(ctx context.Context, desired map[string]armalertprocessingrules.AlertProcessingRule, counters *passCounters) (names []string, converged bool, err error) {
	names = make([]string, 0, len(desired))
	converged = true
	var errs []error
	for name, want := range desired {
		names = append(names, name)
		actual, getErr := c.aprClient.getByName(ctx, c.aprRG, name)
		if getErr == nil && APRMatchesDesired(actual, want) {
			counters.converged++
			continue
		}
		if getErr != nil && !isNotFound(getErr) {
			errs = append(errs, fmt.Errorf("getting alert processing rule %q: %w", name, getErr))
			converged = false
			continue
		}
		created, createErr := c.aprClient.createOrUpdate(ctx, c.aprRG, want)
		if createErr != nil {
			errs = append(errs, fmt.Errorf("rendering alert processing rule %q: %w", name, createErr))
			converged = false
			continue
		}
		if APRMatchesDesired(created, want) {
			counters.converged++
		} else {
			converged = false
		}
	}
	sort.Strings(names)
	return names, converged, errors.Join(errs...)
}

// deleteAPRs deletes the named rendered alert processing rules; absent
// rules are success, so the operation is idempotent.
func (c *Controller) deleteAPRs(ctx context.Context, names []string, counters *passCounters) error {
	var errs []error
	for _, name := range names {
		err := c.aprClient.delete(ctx, c.aprRG, name)
		if err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("deleting alert processing rule %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// removeOrphanAPRs deletes the controller's rendered alert processing
// rules that no entry claims — entries deleted out-of-band, or leftovers
// from crashed or older renders. Entries whose declaration is not yet
// acted on (dirty) are skipped: their sync owns convergence.
func (c *Controller) removeOrphanAPRs(ctx context.Context, logger logr.Logger, counters *passCounters) error {
	rules, err := c.aprClient.listByResourceGroup(ctx, c.aprRG)
	if err != nil {
		return fmt.Errorf("listing alert processing rules: %w", err)
	}

	var errs []error
	for _, rule := range rules {
		if rule.Name == nil || !IsOwnedAPR(rule) {
			continue
		}
		scope := deref(rule.Tags[scopeTagKey])
		alertRuleName := deref(rule.Tags[alertRuleTagKey])
		entryResourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
		if err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("alert processing rule %q carries an unreadable identity: %w", deref(rule.Name), err))
			continue
		}
		entry, err := c.fleetDBClient.AlertRuleCatalogEntries(scope).Get(ctx, entryResourceID.Name)
		if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			counters.stuck++
			errs = append(errs, fmt.Errorf("checking owner of alert processing rule %q: %w", deref(rule.Name), utils.TrackError(err)))
			continue
		}

		orphan := false
		switch {
		case cosmosstorageutils.IsNotFoundError(err):
			orphan = true // no entry claims it
		case entry.Generation != entry.Status.ObservedGeneration:
			continue // dirty: the sync pass owns it
		default:
			claimed := false
			for _, name := range entry.Status.RenderedAPRs {
				if name == *rule.Name {
					claimed = true
					break
				}
			}
			orphan = !claimed
		}
		if !orphan {
			continue
		}
		if err := c.aprClient.delete(ctx, c.aprRG, *rule.Name); err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("deleting orphaned alert processing rule %q: %w", *rule.Name, err))
			continue
		}
		logger.Info("Deleted orphaned alert processing rule", "rule", *rule.Name)
	}
	return errors.Join(errs...)
}
