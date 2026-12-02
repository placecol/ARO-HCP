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
	"strings"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type alertRuleIdentity struct {
	scope         string
	alertRuleName string
}

func (c *Controller) reconcileCatalog(ctx context.Context, logger logr.Logger) (map[string]alertRuleIdentity, error) {
	// Ensure the alert scope parent documents exist: every catalog entry and
	// suppression is nested under its scope's document, and the scope's name
	// is the partition key for all of them.
	if err := c.reconcileScopes(ctx, logger); err != nil {
		return nil, err
	}

	desired, err := c.discoverAlertRules(ctx, logger)
	if err != nil {
		return nil, err
	}

	existing, err := c.listCatalogEntries(ctx)
	if err != nil {
		return nil, err
	}

	var errs []error
	for name, identity := range desired {
		if _, ok := existing[name]; ok {
			continue
		}
		if _, err := fleetcosmosstorage.GetOrCreateAlertRuleCatalogEntry(ctx, c.fleetDBClient, identity.scope, identity.alertRuleName); err != nil {
			errs = append(errs, fmt.Errorf("creating catalog entry %q: %w", name, err))
		} else {
			logger.Info("Added alert rule to catalog", "scope", identity.scope, "alertRuleName", identity.alertRuleName)
		}
	}
	c.recordCatalogMetrics(desired)

	return desired, errors.Join(errs...)
}

// reconcileScopes ensures one AlertScope document exists per configured
// scope, carrying the scope's Azure Monitor Workspace resource ID.
func (c *Controller) reconcileScopes(ctx context.Context, logger logr.Logger) error {
	var errs []error
	for _, scope := range c.scopes {
		if _, err := fleetcosmosstorage.GetOrCreateAlertScope(ctx, c.fleetDBClient, scope.name, scope.amwResourceID); err != nil {
			errs = append(errs, fmt.Errorf("ensuring alert scope %q: %w", scope.name, err))
		}
	}
	if len(errs) > 0 {
		logger.Error(errors.Join(errs...), "Failed to ensure alert scope documents")
	}
	return errors.Join(errs...)
}

func (c *Controller) discoverAlertRules(ctx context.Context, logger logr.Logger) (map[string]alertRuleIdentity, error) {
	groups, err := c.ruleGroups.listByResourceGroup(ctx, c.promRuleGroupRG)
	recordAPIRequest(apiPrometheusRuleGroups, operationList, err)
	if err != nil {
		return nil, fmt.Errorf("listing prometheus rule groups: %w", err)
	}

	desired := make(map[string]alertRuleIdentity)
	var errs []error
	for i := range groups {
		group := groups[i]
		if group.Name == nil || group.Properties == nil {
			continue
		}
		if group.Properties.Enabled != nil && !*group.Properties.Enabled {
			continue
		}
		scope, err := c.scopeForRuleGroup(group)
		if err != nil {
			logger.Error(err, "Skipping rule group whose scopes match multiple configured workspaces")
			continue
		}
		if scope == "" {
			// The group is not scoped to one of the configured workspaces;
			// its alerts are out of this controller's reach.
			continue
		}
		for _, rule := range group.Properties.Rules {
			if rule == nil || rule.Alert == nil || *rule.Alert == "" {
				continue // recording rule
			}
			if rule.Enabled != nil && !*rule.Enabled {
				continue // a disabled rule cannot fire
			}
			alertRuleName := *group.Name + "/" + *rule.Alert
			key, err := alertRuleDocumentKey(scope, alertRuleName)
			if err != nil {
				logger.Error(err, "Skipping alert rule whose name cannot be encoded as a catalog entry",
					"scope", scope, "ruleGroup", *group.Name, "alert", *rule.Alert)
				continue
			}
			desired[key] = alertRuleIdentity{scope: scope, alertRuleName: alertRuleName}
		}
	}
	return desired, errors.Join(errs...)
}

func (c *Controller) scopeForRuleGroup(group armprometheusrulegroups.PrometheusRuleGroupResource) (string, error) {
	var matched string
	for _, scopeID := range group.Properties.Scopes {
		if scopeID == nil {
			continue
		}
		for _, scope := range c.scopes {
			if strings.EqualFold(scope.amwResourceID, *scopeID) {
				if matched != "" && matched != scope.name {
					return "", fmt.Errorf("rule group %q is scoped to workspaces of both %q and %q",
						deref(group.Name), matched, scope.name)
				}
				matched = scope.name
			}
		}
	}
	return matched, nil
}

// cleanupDisappeared runs the cleanup sequence for alert rules that are no
// longer present upstream: the rendered actual state is deleted first, then
// the desired state that references the rule, then the catalog entry.
// Desired state is never removed before the actual state it owns, so no
// orphaned suppression rule is left behind. Absent resources are treated as
// success, making the sequence safe to re-run.
//
// Entries in scopes that are no longer configured are cleaned up as well:
// the desired set is the union over the configured scopes, so deconfiguring
// a scope retires its catalog and suppressions.
func (c *Controller) cleanupDisappeared(ctx context.Context, logger logr.Logger, desired map[string]alertRuleIdentity) error {
	existing, err := c.listCatalogEntries(ctx)
	if err != nil {
		return err
	}

	// Collect the disappeared rules first so the rendered actual state is
	// listed at most once per cleanup pass, and only when there is
	// something to clean up.
	disappeared := make(map[string]*fleetapi.AlertRuleCatalogEntry)
	for key, entry := range existing {
		if _, ok := desired[key]; !ok {
			disappeared[key] = entry
		}
	}
	if len(disappeared) == 0 {
		return nil
	}

	owned, err := c.listOwnedAPRs(ctx)
	if err != nil {
		return err
	}

	var errs []error
	for key, entry := range disappeared {
		scope := entry.Status.Scope
		alertRuleName := entry.Status.AlertRuleName
		logger.Info("Alert rule disappeared upstream, running cleanup sequence",
			"scope", scope, "alertRuleName", alertRuleName)

		// 1. Delete the rendered actual state first.
		if err := c.deleteRenderedRules(ctx, owned, scope, alertRuleName); err != nil {
			errs = append(errs, fmt.Errorf("deleting rendered rules for %q: %w", key, err))
			continue
		}
		// 2. Delete the desired state that references the alert rule. An
		// absent document is success, so the sequence is idempotent.
		if err := c.fleetDBClient.AlertSuppressionRules(scope, alertRuleName).Delete(ctx, fleetapi.AlertSuppressionRuleResourceName); err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			errs = append(errs, fmt.Errorf("deleting suppression %q: %w", key, utils.TrackError(err)))
			continue
		}
		// 3. Remove the catalog entry.
		if err := c.fleetDBClient.AlertRuleCatalogEntries(scope).Delete(ctx, entry.ResourceID.Name); err != nil {
			errs = append(errs, fmt.Errorf("deleting catalog entry %q: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// deleteRenderedRules deletes every alert processing rule the controller
// rendered for the given (scope, alertRuleName), identified by the tags
// carried on rendered rules. The caller supplies the owned alert processing
// rules (see listOwnedAPRs).
func (c *Controller) deleteRenderedRules(ctx context.Context, owned map[string]armalertprocessingrules.AlertProcessingRule, scope, alertRuleName string) error {
	var errs []error
	for _, rule := range owned {
		if rule.Name == nil {
			continue
		}
		if !strings.EqualFold(deref(rule.Tags[scopeTagKey]), scope) ||
			!strings.EqualFold(deref(rule.Tags[alertRuleTagKey]), alertRuleName) {
			continue
		}
		err := c.aprClient.delete(ctx, c.aprRG, *rule.Name)
		recordAPIRequest(apiAlertProcessingRules, operationDelete, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("deleting alert processing rule %q: %w", *rule.Name, err))
		}
	}
	return errors.Join(errs...)
}

// listCatalogEntries lists the alert rule catalog from CosmosDB, keyed by the
// lowercased catalog entry resource ID (unique across scopes). Catalog
// entries are partitioned by their alert scope's name, so this is a
// cross-partition query.
func (c *Controller) listCatalogEntries(ctx context.Context) (map[string]*fleetapi.AlertRuleCatalogEntry, error) {
	entries := make(map[string]*fleetapi.AlertRuleCatalogEntry)
	iterator, err := c.fleetDBClient.GlobalListers().AlertRuleCatalogEntries().List(ctx, nil)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	for _, entry := range iterator.Items(ctx) {
		if entry == nil || entry.ResourceID == nil {
			continue
		}
		entries[entry.ResourceID.String()] = entry
	}
	if err := iterator.GetError(); err != nil {
		return nil, utils.TrackError(err)
	}
	return entries, nil
}

// alertRuleDocumentKey returns the join key shared by the desired catalog
// set, the stored catalog entries, and the suppressions for a (scope,
// alertRuleName) pair: the lowercased catalog entry resource ID. Stored
// documents carry the same value — entries key themselves by their own
// resource ID and suppressions by their parent (catalog entry) resource ID —
// so all joins use one form. Invalid identities (bad scope or alert rule
// name) are rejected by the fleetapihelpers resource ID helpers.
func alertRuleDocumentKey(scope, alertRuleName string) (string, error) {
	resourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return "", err
	}
	return resourceID.String(), nil
}

func (c *Controller) recordCatalogMetrics(desired map[string]alertRuleIdentity) {
	counts := make(map[string]int, len(c.scopes))
	for _, scope := range c.scopes {
		counts[scope.name] = 0
	}
	for _, identity := range desired {
		counts[identity.scope]++
	}
	for scope, count := range counts {
		catalogRules.WithLabelValues(scope).Set(float64(count))
	}
}
