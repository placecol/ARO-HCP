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
	"net/http"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertsmanagement/armalertsmanagement"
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

// promRuleGroupLister lists the region's Prometheus rule groups.
type promRuleGroupLister interface {
	// listByResourceGroup returns every rule group in the resource group.
	listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error)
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

func (c *armPromRuleGroupLister) listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	pager := c.client.NewListByResourceGroupPager(resourceGroupName, nil)
	var groups []armprometheusrulegroups.PrometheusRuleGroupResource
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, group := range page.Value {
			if group != nil {
				groups = append(groups, *group)
			}
		}
	}
	return groups, nil
}

// armAlertsQuerier pulls fired alerts Azure marked as suppressed from the
// Azure Monitor alerts API, scoped to one Azure Monitor Workspace per
// call. The pull runs with the controller's existing Monitoring Reader on
// the regional resource group: no subscription-wide read and no Resource
// Graph dependency.
type armAlertsQuerier struct {
	credential    azcore.TokenCredential
	clientOptions *policy.ClientOptions
}

var _ suppressedAlertQuerier = &armAlertsQuerier{}

func newArmAlertsQuerier(credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armAlertsQuerier, error) {
	// The scope is bound at client construction, so one client is created
	// per workspace on each pull. Verify construction once up front.
	if _, err := armalertsmanagement.NewAlertsClient("", credential, withAPIRequestPolicy(clientOptions)); err != nil {
		return nil, fmt.Errorf("creating azure monitor alerts client: %w", err)
	}
	return &armAlertsQuerier{credential: credential, clientOptions: clientOptions}, nil
}

func (q *armAlertsQuerier) list(ctx context.Context, amwResourceID string, since time.Time) ([]alertRecord, error) {
	client, err := armalertsmanagement.NewAlertsClient(amwResourceID, q.credential, withAPIRequestPolicy(q.clientOptions))
	if err != nil {
		return nil, err
	}
	// The API's customTimeRange is documented only as "<start>/<end>
	// ISO-8601" without saying which timestamp it applies to; probes
	// against a live workspace show it filtering correctly at minute
	// granularity (on instances where fired == lastModified). The start is
	// padded to guard against boundary and clock-skew edge cases in the
	// undocumented service-side comparison.
	timeRange := fmt.Sprintf("%s/%s", since.Add(-5*time.Minute).UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339))
	pager := client.NewGetAllPager(&armalertsmanagement.AlertsClientGetAllOptions{
		MonitorCondition: to.Ptr(armalertsmanagement.MonitorConditionFired),
		CustomTimeRange:  &timeRange,
		IncludeContext:   to.Ptr(true),
	})

	var alerts []alertRecord
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, alert := range page.Value {
			if alert == nil {
				continue
			}
			record, ok := suppressedRecord(*alert)
			if !ok {
				continue
			}
			alerts = append(alerts, record)
		}
	}
	return alerts, nil
}

// suppressedRecord converts an API alert into the normalized record, and
// reports whether the alert is a suppressed firing one.
func suppressedRecord(alert armalertsmanagement.Alert) (alertRecord, bool) {
	properties := alert.Properties
	if properties == nil || properties.Essentials == nil {
		return alertRecord{}, false
	}
	essentials := properties.Essentials
	if alert.Name == nil || essentials.StartDateTime == nil ||
		essentials.ActionStatus == nil || essentials.ActionStatus.IsSuppressed == nil || !*essentials.ActionStatus.IsSuppressed {
		return alertRecord{}, false
	}

	var context json.RawMessage
	if properties.Context != nil {
		encoded, err := json.Marshal(properties.Context)
		if err != nil {
			return alertRecord{}, false
		}
		context = encoded
	}

	record := alertRecord{
		ID:   canonicalAlertID(deref(alert.ID)),
		Name: deref(alert.Name),
		Properties: alertProperties{
			Essentials: alertEssentials{
				Severity:                         string(*essentials.Severity),
				SignalType:                       string(*essentials.SignalType),
				MonitorCondition:                 string(*essentials.MonitorCondition),
				MonitorService:                   string(*essentials.MonitorService),
				StartDateTime:                    *essentials.StartDateTime,
				TargetResource:                   deref(essentials.TargetResource),
				TargetResourceType:               deref(essentials.TargetResourceType),
				MonitorConditionResolvedDateTime: essentials.MonitorConditionResolvedDateTime,
			},
			Context: context,
		},
	}
	return record, true
}

// canonicalAlertID returns the alert ID in the Common Alert Schema's form,
// /subscriptions/{sub}/providers/Microsoft.AlertsManagement/alerts/{guid},
// which is what the normal Event Hub path records and what the whole
// compensation pipeline therefore keys on. The alerts API returns the
// alert's ARM resource ID scoped to the Azure Monitor Workspace
// (/subscriptions/{sub}/resourcegroups/.../providers/microsoft.monitor/accounts/...),
// so the workspace segment is stripped. Anything that does not match the
// expected shape is returned unchanged.
func canonicalAlertID(alertResourceID string) string {
	const marker = "/providers/microsoft.alertsmanagement/alerts/"
	idx := strings.LastIndex(strings.ToLower(alertResourceID), marker)
	if idx < 0 {
		return alertResourceID
	}
	segments := strings.Split(alertResourceID, "/")
	if len(segments) < 3 || !strings.EqualFold(segments[1], "subscriptions") {
		return alertResourceID
	}
	return "/subscriptions/" + segments[2] + alertResourceID[idx:]
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}
