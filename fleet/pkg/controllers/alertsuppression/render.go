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

	"github.com/go-logr/logr"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// reconcileSuppressions renders AlertSuppressionRule desired state into
// actual state: alert processing rules in the dedicated APR resource group that
// remove action groups for matching alerts. Actual state exists only while a
// suppression is in-window and its alert rule is still cataloged; everything
// else — expired windows, cleared suppressions, drifted or orphaned rules —
// converges to absence.
func (c *Controller) reconcileSuppressions(ctx context.Context, logger logr.Logger) error {
	now := c.clock.Now()

	suppressions, err := c.listSuppressions(ctx)
	if err != nil {
		return err
	}
	catalog, err := c.listCatalogEntries(ctx)
	if err != nil {
		return err
	}
	owned, err := c.listOwnedAPRs(ctx)
	if err != nil {
		return err
	}

	// Compute the desired actual state and per-suppression eligibility.
	desired := make(map[string]armalertprocessingrules.AlertProcessingRule)
	ruleOwner := make(map[string]string) // APR name -> owning suppression key
	decisions := make(map[string]*renderDecision)
	for key, suppression := range suppressions {
		decision := &renderDecision{
			inWindow:  IsInWindow(now, suppression.Spec.Start.Time, suppression.Spec.End.Time),
			cataloged: false,
		}
		if catalogKey, err := alertRuleDocumentKey(suppression.Spec.Scope, suppression.Spec.AlertRuleName); err == nil {
			_, decision.cataloged = catalog[catalogKey]
		}
		decisions[key] = decision

		if !decision.inWindow || !decision.cataloged {
			continue
		}
		amwResourceID := c.amwForScope(suppression.Spec.Scope)
		if amwResourceID == "" {
			// The scope was deconfigured after the suppression was written.
			continue
		}
		decision.render = true
		for aprName, rule := range DesiredAPRRules(suppression, amwResourceID) {
			desired[aprName] = rule
			ruleOwner[aprName] = key
		}
	}

	var errs []error
	converged := make(map[string]bool, len(desired))

	// Create or update rules whose rendered form is missing or has drifted.
	for aprName, want := range desired {
		if actual, ok := owned[aprName]; ok && APRMatchesDesired(actual, want) {
			converged[aprName] = true
			continue
		}
		created, err := c.aprClient.createOrUpdate(ctx, c.aprRG, want)
		recordAPIRequest(apiAlertProcessingRules, operationCreate, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("rendering alert processing rule %q: %w", aprName, err))
			continue
		}
		if !converged[aprName] {
			converged[aprName] = APRMatchesDesired(created, want)
		}
	}

	// Delete this controller's rules that are no longer desired: expired
	// windows, cleared suppressions, disappeared alert rules, and rules left
	// over from a filter list that shrank.
	stuck := 0
	for aprName := range owned {
		if _, ok := desired[aprName]; ok {
			continue
		}
		err := c.aprClient.delete(ctx, c.aprRG, aprName)
		recordAPIRequest(apiAlertProcessingRules, operationDelete, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("deleting alert processing rule %q: %w", aprName, err))
			stuck++
			continue
		}
		logger.Info("Deleted alert processing rule", "rule", aprName)
	}
	stuckRules.WithLabelValues(Mechanism, c.subscription).Set(float64(stuck))

	// Attribute convergence back to each suppression that wanted rules.
	for key, decision := range decisions {
		if !decision.render {
			continue
		}
		decision.rendered = true
		for aprName, owner := range ruleOwner {
			if owner == key && !converged[aprName] {
				decision.rendered = false
				break
			}
		}
	}

	// Report per-suppression rendering status and activity metrics.
	c.updateActiveSuppressions(catalog, suppressions, decisions)
	for key, suppression := range suppressions {
		if err := c.updateRenderedCondition(ctx, suppression, decisions[key]); err != nil {
			errs = append(errs, fmt.Errorf("updating status of suppression %q: %w", key, err))
		}
	}

	actualRules.WithLabelValues(Mechanism, c.subscription).Set(float64(len(converged)))

	return errors.Join(errs...)
}

// renderDecision captures why a suppression's actual state should or should
// not exist right now.
type renderDecision struct {
	// inWindow reports whether the suppression window is open.
	inWindow bool
	// cataloged reports whether the alert rule is still in the catalog.
	cataloged bool
	// render is set when the suppression's rules belong in the desired
	// actual state (in-window, cataloged, configured scope).
	render bool
	// rendered reports whether every rule of this suppression converged.
	rendered bool
}

// amwForScope returns the Azure Monitor Workspace resource ID configured for
// the scope, or "" when the scope is not configured.
func (c *Controller) amwForScope(scope string) string {
	for _, s := range c.scopes {
		if s.name == scope {
			return s.amwResourceID
		}
	}
	return ""
}

// listSuppressions lists all AlertSuppressionRule desired-state documents,
// keyed by the lowercased resource ID of each suppression's parent (its
// alert rule catalog entry) — the same key form the catalog uses, so the two
// sets join directly. Suppressions are partitioned by their alert scope's
// name, so this is a cross-partition query.
func (c *Controller) listSuppressions(ctx context.Context) (map[string]*fleetapi.AlertSuppressionRule, error) {
	suppressions := make(map[string]*fleetapi.AlertSuppressionRule)
	iterator, err := c.fleetDBClient.GlobalListers().AlertSuppressionRules().List(ctx, nil)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	for _, suppression := range iterator.Items(ctx) {
		if suppression == nil || suppression.ResourceID == nil || suppression.ResourceID.Parent == nil {
			continue
		}
		suppressions[suppression.ResourceID.Parent.String()] = suppression
	}
	if err := iterator.GetError(); err != nil {
		return nil, utils.TrackError(err)
	}
	return suppressions, nil
}

// listOwnedAPRs lists the alert processing rules in the regional resource
// group that this controller rendered (identified by its ownership tag),
// keyed by rule name. Everything else in the resource group is left alone.
func (c *Controller) listOwnedAPRs(ctx context.Context) (map[string]armalertprocessingrules.AlertProcessingRule, error) {
	rules, err := c.aprClient.listByResourceGroup(ctx, c.aprRG)
	recordAPIRequest(apiAlertProcessingRules, operationList, err)
	if err != nil {
		return nil, fmt.Errorf("listing alert processing rules: %w", err)
	}
	owned := make(map[string]armalertprocessingrules.AlertProcessingRule)
	for _, rule := range rules {
		if rule.Name == nil || !IsOwnedAPR(rule) {
			continue
		}
		owned[*rule.Name] = rule
	}
	return owned, nil
}

// updateRenderedCondition writes the "Rendered" status condition on a
// suppression document, reflecting whether its actual state currently exists
// as desired. Writes are change-guarded, so a steady state produces no
// Cosmos traffic.
func (c *Controller) updateRenderedCondition(
	ctx context.Context,
	suppression *fleetapi.AlertSuppressionRule,
	decision *renderDecision,
) error {
	condition := metav1.Condition{
		Type:               fleetapi.ConditionTypeAlertSuppressionRendered,
		Status:             metav1.ConditionFalse,
		Reason:             "NotInWindow",
		Message:            "Suppression window is not open; no alert processing rules are rendered.",
		LastTransitionTime: metav1.NewTime(c.clock.Now()),
	}

	switch {
	case decision.render && decision.rendered:
		condition.Status = metav1.ConditionTrue
		condition.Reason = "Rendered"
		condition.Message = "Suppression is in-window and rendered into alert processing rules."
	case decision.render:
		condition.Reason = "RenderFailed"
		condition.Message = "Rendering the suppression into alert processing rules failed; see controller logs."
	case decision.inWindow && !decision.cataloged:
		// The alert rule disappeared upstream; the cleanup sequence retires
		// the suppression and its rendered rules.
		condition.Reason = "AlertRuleNotCataloged"
		condition.Message = "The alert rule is no longer in the alert rule catalog; cleanup is pending."
	}

	updated := suppression.DeepCopy()
	meta.SetStatusCondition(&updated.Status.Conditions, condition)
	if !controllerutils.NeedsUpdate(suppression, updated) {
		return nil
	}
	if _, err := c.fleetDBClient.AlertSuppressionRules(suppression.Spec.Scope, suppression.Spec.AlertRuleName).Replace(ctx, updated, nil); err != nil {
		return utils.TrackError(err)
	}
	return nil
}

// updateActiveSuppressions recomputes the suppression-state gauge: one
// series per cataloged alert rule, 1 when suppressed, 0 when not. This
// guarantees the metric always has data (0 rather than absent series)
// because the catalog is the full universe of suppressible rules.
func (c *Controller) updateActiveSuppressions(
	catalog map[string]*fleetapi.AlertRuleCatalogEntry,
	suppressions map[string]*fleetapi.AlertSuppressionRule,
	decisions map[string]*renderDecision,
) {
	activeSuppressions.Reset()
	for _, entry := range catalog {
		activeSuppressions.WithLabelValues(
			entry.Status.Scope,
			entry.Status.AlertRuleName,
		).Set(0)
	}
	for name, suppression := range suppressions {
		if decisions[name] == nil || !decisions[name].render {
			continue
		}
		activeSuppressions.WithLabelValues(
			suppression.Spec.Scope,
			suppression.Spec.AlertRuleName,
		).Set(1)
	}
}
