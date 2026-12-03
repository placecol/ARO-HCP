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

package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcegraph/armresourcegraph"
)

// CreatePrometheusRuleGroupAlertRule creates or updates a Prometheus rule
// group holding a single enabled alerting rule with the given expression,
// labels, and action groups, scoped to the given Azure Monitor Workspace.
// The fleet controller's alert suppression controller catalogs such rules,
// which is a prerequisite for suppressing them via the alert suppression
// rules routes. The expression controls when the alert fires: pass an inert
// expression (e.g. "vector(0) > 0") to keep the rule cataloged but not
// firing, and a firing expression (e.g. "vector(1)") to arm it. The labels
// land in the fired alert's context, so an AlertContext filter that matches
// a label value (e.g. labels {"cluster": "cluster-one"} and the filter
// "cluster-one") selects the alert. Attach the alert-events Event Hub
// action group (see AlertEventHubActionGroupID) when the test asserts
// suppression: Azure only marks a fired alert's actionStatus.isSuppressed
// when the suppression has a real action to remove, and that action group
// writes to kusto without paging anyone.
func (tc *perItOrDescribeTestContext) CreatePrometheusRuleGroupAlertRule(ctx context.Context, amwResourceID, ruleGroupName, alertName, expression string, labels map[string]string, actionGroupIDs []string) error {
	amw, err := azcorearm.ParseResourceID(amwResourceID)
	if err != nil {
		return fmt.Errorf("failed to parse AMW resource ID %q: %w", amwResourceID, err)
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	client, err := armprometheusrulegroups.NewClient(amw.SubscriptionID, creds, tc.perBinaryInvocationTestContext.getClientFactoryOptions())
	if err != nil {
		return fmt.Errorf("failed to create prometheus rule groups client: %w", err)
	}

	ruleLabels := make(map[string]*string, len(labels))
	for k, v := range labels {
		ruleLabels[k] = to.Ptr(v)
	}
	actions := make([]*armprometheusrulegroups.PrometheusRuleGroupAction, 0, len(actionGroupIDs))
	for _, id := range actionGroupIDs {
		actions = append(actions, &armprometheusrulegroups.PrometheusRuleGroupAction{
			ActionGroupID: to.Ptr(id),
		})
	}

	ruleGroup := armprometheusrulegroups.PrometheusRuleGroupResource{
		Location: to.Ptr(tc.Location()),
		Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
			Scopes:  []*string{to.Ptr(amwResourceID)},
			Enabled: to.Ptr(true),
			// A one minute evaluation interval keeps the e2e timing
			// predictable: an armed alert fires within about a minute.
			Interval: to.Ptr("PT1M"),
			Rules: []*armprometheusrulegroups.PrometheusRule{
				{
					Alert:      to.Ptr(alertName),
					Expression: to.Ptr(expression),
					Enabled:    to.Ptr(true),
					Labels:     ruleLabels,
					Actions:    actions,
					// Auto-resolve when the expression stops matching: the
					// ARM API defaults this to false when omitted, and
					// without it a fired alert stays Fired forever — it can
					// never resolve and refire, so a flapping expression
					// produces exactly one firing.
					ResolveConfiguration: &armprometheusrulegroups.PrometheusRuleResolveConfiguration{
						AutoResolved:  to.Ptr(true),
						TimeToResolve: to.Ptr("PT1M"),
					},
				},
			},
		},
	}
	if _, err := client.CreateOrUpdate(ctx, amw.ResourceGroupName, ruleGroupName, ruleGroup, nil); err != nil {
		return fmt.Errorf("failed to create prometheus rule group %q: %w", ruleGroupName, err)
	}
	return nil
}

// AlertEventHubActionGroupID returns the resource ID of the region's
// alert-events Event Hub action group, created by the monitoring pipeline
// in the regional resource group (the same resource group as the Azure
// Monitor Workspaces) with the fixed name alert-eventhub-action-group.
// Alerts routed to it land in the alert events Event Hub (feeding kusto)
// without paging anyone, so tests can attach it freely.
func AlertEventHubActionGroupID(amwResourceID string) (string, error) {
	amw, err := azcorearm.ParseResourceID(amwResourceID)
	if err != nil {
		return "", fmt.Errorf("failed to parse AMW resource ID %q: %w", amwResourceID, err)
	}
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Insights/actiongroups/alert-eventhub-action-group",
		amw.SubscriptionID, amw.ResourceGroupName), nil
}

// DeletePrometheusRuleGroup deletes a Prometheus rule group previously
// created by CreatePrometheusRuleGroupAlertRule. The delete is idempotent:
// an absent group is success.
func (tc *perItOrDescribeTestContext) DeletePrometheusRuleGroup(ctx context.Context, amwResourceID, ruleGroupName string) error {
	amw, err := azcorearm.ParseResourceID(amwResourceID)
	if err != nil {
		return fmt.Errorf("failed to parse AMW resource ID %q: %w", amwResourceID, err)
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	client, err := armprometheusrulegroups.NewClient(amw.SubscriptionID, creds, tc.perBinaryInvocationTestContext.getClientFactoryOptions())
	if err != nil {
		return fmt.Errorf("failed to create prometheus rule groups client: %w", err)
	}

	if _, err := client.Delete(ctx, amw.ResourceGroupName, ruleGroupName, nil); err != nil {
		var responseErr *azcore.ResponseError
		if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNoContent {
			return nil
		}
		return fmt.Errorf("failed to delete prometheus rule group %q: %w", ruleGroupName, err)
	}
	return nil
}

// FiredAlert is the fired-alert projection returned by QueryFiredAlerts.
type FiredAlert struct {
	AlertID    string                   `json:"alertId"`
	Essentials FiredAlertEssentialsJSON `json:"essentials"`
}

// FiredAlertEssentialsJSON carries the fired-alert fields the e2e asserts
// on: which rule fired and whether an alert processing rule suppressed the
// alert's notifications.
type FiredAlertEssentialsJSON struct {
	AlertRule        string `json:"alertRule"`
	MonitorCondition string `json:"monitorCondition"`
	ActionStatus     struct {
		IsSuppressed bool `json:"isSuppressed"`
	} `json:"actionStatus"`
}

// QueryFiredAlerts queries Azure Resource Graph for fired instances of the
// given alert rule (the "<rule group>/<alert>" name), returning each
// instance's suppression status. Resource Graph indexes fired alerts with a
// delay of a few minutes, so callers should poll.
func (tc *perItOrDescribeTestContext) QueryFiredAlerts(ctx context.Context, amwResourceID, alertRuleName string) ([]FiredAlert, error) {
	amw, err := azcorearm.ParseResourceID(amwResourceID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse AMW resource ID %q: %w", amwResourceID, err)
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	client, err := armresourcegraph.NewClient(creds, &azcorearm.ClientOptions{
		ClientOptions: tc.perBinaryInvocationTestContext.getClientFactoryOptions().ClientOptions,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create resource graph client: %w", err)
	}

	query := fmt.Sprintf(`alertsmanagementresources
| where type =~ 'microsoft.alertsmanagement/alerts'
| where properties.essentials.monitorCondition == 'Fired'
| where name =~ '%s'
| project alertId=name, essentials=properties.essentials`, alertRuleName)

	resp, err := client.Resources(ctx, armresourcegraph.QueryRequest{
		Subscriptions: []*string{to.Ptr(amw.SubscriptionID)},
		Query:         &query,
		Options: &armresourcegraph.QueryRequestOptions{
			ResultFormat: to.Ptr(armresourcegraph.ResultFormatObjectArray),
		},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to query resource graph for fired alerts of %q: %w", alertRuleName, err)
	}
	data, ok := resp.Data.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected resource graph result type %T", resp.Data)
	}

	alerts := make([]FiredAlert, 0, len(data))
	for _, item := range data {
		record, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unexpected resource graph record type %T", item)
		}
		raw, err := json.Marshal(record)
		if err != nil {
			return nil, fmt.Errorf("failed to re-encode resource graph record: %w", err)
		}
		var alert FiredAlert
		if err := json.Unmarshal(raw, &alert); err != nil {
			return nil, fmt.Errorf("failed to decode fired alert record: %w", err)
		}
		alerts = append(alerts, alert)
	}
	return alerts, nil
}
