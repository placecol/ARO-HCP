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
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azeventhubs/v2"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcegraph/armresourcegraph"
)

// armAPRClient is the controller's client for the alert processing rules
// ARM API, wrapping *armalertprocessingrules.Client. Tests serve it from
// the SDK's generated fake server (azcore/fake) instead of the real
// service.
type armAPRClient struct {
	client *armalertprocessingrules.Client
}

func newArmAPRClient(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armAPRClient, error) {
	client, err := armalertprocessingrules.NewClient(subscriptionID, credential, &azcorearm.ClientOptions{
		ClientOptions: *clientOptions,
	})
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

// ruleGroupLister is the subset of the Prometheus rule groups ARM API the
// controller uses to maintain the alert rule catalog.
type ruleGroupLister interface {
	listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error)
}

// armRuleGroupLister adapts *armprometheusrulegroups.Client to
// ruleGroupLister.
type armRuleGroupLister struct {
	client *armprometheusrulegroups.Client
}

var _ ruleGroupLister = &armRuleGroupLister{}

func newArmRuleGroupLister(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armRuleGroupLister, error) {
	client, err := armprometheusrulegroups.NewClient(subscriptionID, credential, &azcorearm.ClientOptions{
		ClientOptions: *clientOptions,
	})
	if err != nil {
		return nil, fmt.Errorf("creating prometheus rule groups client: %w", err)
	}
	return &armRuleGroupLister{client: client}, nil
}

func (c *armRuleGroupLister) listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	pager := c.client.NewListByResourceGroupPager(resourceGroupName, nil)
	var groups []*armprometheusrulegroups.PrometheusRuleGroupResource
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		groups = append(groups, page.Value...)
	}
	result := make([]armprometheusrulegroups.PrometheusRuleGroupResource, 0, len(groups))
	for _, group := range groups {
		if group != nil {
			result = append(result, *group)
		}
	}
	return result, nil
}

// argQuerier is the subset of the Azure Resource Graph API the controller
// uses for the kusto compensation.
type argQuerier interface {
	query(ctx context.Context, query string) ([]map[string]any, error)
}

// armARGQuerier adapts *armresourcegraph.Client to argQuerier, scoping every
// query to the configured subscription and returning object-array results.
type armARGQuerier struct {
	client         *armresourcegraph.Client
	subscriptionID string
}

var _ argQuerier = &armARGQuerier{}

func newArmARGQuerier(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armARGQuerier, error) {
	client, err := armresourcegraph.NewClient(credential, &azcorearm.ClientOptions{
		ClientOptions: *clientOptions,
	})
	if err != nil {
		return nil, fmt.Errorf("creating resource graph client: %w", err)
	}
	return &armARGQuerier{client: client, subscriptionID: subscriptionID}, nil
}

func (q *armARGQuerier) query(ctx context.Context, query string) ([]map[string]any, error) {
	resp, err := q.client.Resources(ctx, armresourcegraph.QueryRequest{
		Subscriptions: []*string{&q.subscriptionID},
		Query:         &query,
		Options: &armresourcegraph.QueryRequestOptions{
			ResultFormat: toPtr(armresourcegraph.ResultFormatObjectArray),
		},
	}, nil)
	if err != nil {
		return nil, err
	}
	data, ok := resp.Data.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected resource graph result type %T", resp.Data)
	}
	records := make([]map[string]any, 0, len(data))
	for _, item := range data {
		record, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unexpected resource graph record type %T", item)
		}
		records = append(records, record)
	}
	return records, nil
}

// eventHubProducer is the subset of the Event Hub producer API the
// controller uses to push suppressed alert records downstream.
type eventHubProducer interface {
	send(ctx context.Context, bodies [][]byte) error
	close(ctx context.Context) error
}

// azeventHubProducer adapts *azeventhubs.ProducerClient to eventHubProducer,
// splitting the payloads into as many batches as the hub's batch limits
// require.
type azeventHubProducer struct {
	client *azeventhubs.ProducerClient
}

var _ eventHubProducer = &azeventHubProducer{}

// newEventHubProducer creates a producer for the alert events Event Hub in
// the given namespace. fullyQualifiedNamespace is the hub namespace FQDN
// (e.g. "ns.servicebus.windows.net"); the suffix is derived from the cloud
// configuration.
func newEventHubProducer(fullyQualifiedNamespace, eventHubName string, credential azcore.TokenCredential, _ *policy.ClientOptions) (*azeventHubProducer, error) {
	client, err := azeventhubs.NewProducerClient(fullyQualifiedNamespace, eventHubName, credential, &azeventhubs.ProducerClientOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating event hub producer client: %w", err)
	}
	return &azeventHubProducer{client: client}, nil
}

func (p *azeventHubProducer) send(ctx context.Context, bodies [][]byte) error {
	if len(bodies) == 0 {
		return nil
	}
	batch, err := p.client.NewEventDataBatch(ctx, nil)
	if err != nil {
		return err
	}
	for _, body := range bodies {
		event := &azeventhubs.EventData{Body: body}
		if err := batch.AddEventData(event, nil); err != nil {
			// The batch is full: flush it and start a new one for this event.
			if err := p.client.SendEventDataBatch(ctx, batch, nil); err != nil {
				return err
			}
			if batch, err = p.client.NewEventDataBatch(ctx, nil); err != nil {
				return err
			}
			if err := batch.AddEventData(event, nil); err != nil {
				// A single event exceeding the batch size limit.
				return err
			}
		}
	}
	return p.client.SendEventDataBatch(ctx, batch, nil)
}

func (p *azeventHubProducer) close(ctx context.Context) error {
	return p.client.Close(ctx)
}

// eventHubNamespaceFQDN derives the fully qualified Event Hub namespace
// hostname (e.g. "ns.servicebus.windows.net") from the namespace name and
// the cloud environment.
func eventHubNamespaceFQDN(namespace string, cloudConfiguration cloud.Configuration) (string, error) {
	if namespace == "" {
		return "", fmt.Errorf("event hub namespace must not be empty")
	}
	// azcore's cloud configurations do not carry a Service Bus entry, so the
	// DNS suffix is selected from the cloud's authority host.
	var suffix string
	switch cloudConfiguration.ActiveDirectoryAuthorityHost {
	case cloud.AzureChina.ActiveDirectoryAuthorityHost:
		suffix = "servicebus.chinacloudapi.cn"
	case cloud.AzureGovernment.ActiveDirectoryAuthorityHost:
		suffix = "servicebus.usgovcloudapi.net"
	case cloud.AzurePublic.ActiveDirectoryAuthorityHost:
		suffix = "servicebus.windows.net"
	default:
		return "", fmt.Errorf("cannot determine the event hub namespace suffix for cloud with authority %q",
			cloudConfiguration.ActiveDirectoryAuthorityHost)
	}
	return strings.ToLower(namespace) + "." + suffix, nil
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}

func toPtr[T any](v T) *T {
	return &v
}
