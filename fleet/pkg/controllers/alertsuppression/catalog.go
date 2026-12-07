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

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
)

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

// deleteRenderedRules deletes every alert processing rule the controller
// rendered for the given (scope, alertRuleName), identified by the tags
// carried on rendered rules, and drops them from the owned set so later
// batches and the finalize step do not act on them again.
func (c *Controller) deleteRenderedRules(ctx context.Context, owned map[string]armalertprocessingrules.AlertProcessingRule, scope, alertRuleName string) error {
	var errs []error
	for name, rule := range owned {
		if rule.Name == nil {
			continue
		}
		if !strings.EqualFold(deref(rule.Tags[scopeTagKey]), scope) ||
			!strings.EqualFold(deref(rule.Tags[alertRuleTagKey]), alertRuleName) {
			continue
		}
		err := c.aprClient.delete(ctx, c.aprRG, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("deleting alert processing rule %q: %w", name, err))
			continue
		}
		delete(owned, name)
	}
	return errors.Join(errs...)
}

// alertRuleDocumentKey returns the join key shared by the desired rule set
// and the stored catalog entries for a (scope, alertRuleName) pair: the
// lowercased catalog entry resource ID. Stored entries key themselves by
// their own resource ID, so all joins use one form. Invalid identities (bad
// scope or alert rule name) are rejected by the fleetapihelpers resource ID
// helpers.
func alertRuleDocumentKey(scope, alertRuleName string) (string, error) {
	resourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return "", err
	}
	return resourceID.String(), nil
}
