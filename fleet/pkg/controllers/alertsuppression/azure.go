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
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
)

type armAPRClient struct {
	client *armalertprocessingrules.Client
}

func newArmAPRClient(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armAPRClient, error) {
	client, err := armalertprocessingrules.NewClient(subscriptionID, credential, withAPIRequestPolicy(clientOptions))
	if err != nil {
		return nil, fmt.Errorf("creating alert processing rules client: %w", err)
	}
	return &armAPRClient{client: client}, nil
}

func (c *armAPRClient) createOrUpdate(ctx context.Context, resourceGroupName string, rule armalertprocessingrules.AlertProcessingRule) (armalertprocessingrules.AlertProcessingRule, error) {
	if rule.Name == nil {
		return armalertprocessingrules.AlertProcessingRule{}, errors.New("rule has no name")
	}
	resp, err := c.client.CreateOrUpdate(ctx, resourceGroupName, *rule.Name, rule, nil)
	return resp.AlertProcessingRule, err
}

// getByName returns one rendered alert processing rule by name.
func (c *armAPRClient) getByName(ctx context.Context, resourceGroupName, ruleName string) (armalertprocessingrules.AlertProcessingRule, error) {
	resp, err := c.client.GetByName(ctx, resourceGroupName, ruleName, nil)
	return resp.AlertProcessingRule, err
}

// delete removes one rendered alert processing rule. An absent rule is the
// desired state, so a 404 is treated as success; the API request policy
// still records the 404, since it sees the raw response.
func (c *armAPRClient) delete(ctx context.Context, resourceGroupName, ruleName string) error {
	_, err := c.client.Delete(ctx, resourceGroupName, ruleName, nil)
	if isNotFound(err) {
		// An absent rule is the desired state; treat as success.
		return nil
	}
	return err
}

func (c *armAPRClient) listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armalertprocessingrules.AlertProcessingRule, error) {
	pager := c.client.NewListByResourceGroupPager(resourceGroupName, nil)
	var rules []*armalertprocessingrules.AlertProcessingRule
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		rules = append(rules, page.Value...)
	}
	result := make([]armalertprocessingrules.AlertProcessingRule, 0, len(rules))
	for _, rule := range rules {
		if rule != nil {
			result = append(result, *rule)
		}
	}
	return result, nil
}

// promRuleGroupLister lists and reads the region's Prometheus rule groups.
// Listing is paged so callers can process (and release) one page of groups
// at a time instead of holding the region's whole rule set in memory.
type promRuleGroupLister interface {
	// forEachPage calls fn once per page of rule groups listed from the
	// resource group, until fn returns false or the listing is exhausted.
	forEachPage(ctx context.Context, resourceGroupName string, fn func(groups []armprometheusrulegroups.PrometheusRuleGroupResource) bool) error
	// get returns one rule group by name; a missing group surfaces as a
	// not-found error (see isNotFound).
	get(ctx context.Context, resourceGroupName, name string) (armprometheusrulegroups.PrometheusRuleGroupResource, error)
}

type armPromRuleGroupLister struct {
	client *armprometheusrulegroups.Client
}

var _ promRuleGroupLister = &armPromRuleGroupLister{}

func newArmPromRuleGroupLister(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armPromRuleGroupLister, error) {
	client, err := armprometheusrulegroups.NewClient(subscriptionID, credential, withAPIRequestPolicy(clientOptions))
	if err != nil {
		return nil, fmt.Errorf("creating prometheus rule groups client: %w", err)
	}
	return &armPromRuleGroupLister{client: client}, nil
}

func (c *armPromRuleGroupLister) forEachPage(ctx context.Context, resourceGroupName string, fn func(groups []armprometheusrulegroups.PrometheusRuleGroupResource) bool) error {
	pager := c.client.NewListByResourceGroupPager(resourceGroupName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return err
		}
		groups := make([]armprometheusrulegroups.PrometheusRuleGroupResource, 0, len(page.Value))
		for _, group := range page.Value {
			if group != nil {
				groups = append(groups, *group)
			}
		}
		if !fn(groups) {
			return nil
		}
	}
	return nil
}

func (c *armPromRuleGroupLister) get(ctx context.Context, resourceGroupName, name string) (armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	resp, err := c.client.Get(ctx, resourceGroupName, name, nil)
	return resp.PrometheusRuleGroupResource, err
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}

func toPtr[T any](v T) *T {
	return &v
}
