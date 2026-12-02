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

package fleetapi

import (
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

const (
	StampResourceTypeName = "stamps"

	ManagementClusterResourceTypeName       = "managementClusters"
	ManagementClusterResourceName           = "default"
	ControllerResourceTypeName              = "controllers"
	SchedulingResourceTypeName              = "scheduling"
	SchedulingResourceName                  = "default"
	HCPResourceRequirementsResourceTypeName = "hcpResourceRequirements"
	HCPResourceRequirementsResourceName     = "default"

	ControlPlaneVersionRolloutResourceTypeName = "controlPlaneVersionRollouts"

	AlertScopeResourceTypeName            = "alertScopes"
	AlertRuleCatalogEntryResourceTypeName = "alertRuleCatalogEntries"
	AlertSuppressionRuleResourceTypeName  = "alertSuppressionRules"
	// AlertSuppressionRuleResourceName is the fixed leaf name of the single
	// suppression document nested under each alert rule catalog entry: there
	// is exactly one suppression per alert rule.
	AlertSuppressionRuleResourceName = "default"
)

var (
	DNSClaimResourceType                    = azcorearm.NewResourceType(coreapi.ProviderNamespace, "dnsZones/dnsClaims")
	StampResourceType                       = azcorearm.NewResourceType(coreapi.ProviderNamespace, StampResourceTypeName)
	ManagementClusterResourceType           = azcorearm.NewResourceType(coreapi.ProviderNamespace, StampResourceTypeName+"/"+ManagementClusterResourceTypeName)
	ManagementClusterControllerResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, StampResourceTypeName+"/"+ManagementClusterResourceTypeName+"/"+ControllerResourceTypeName)
	ManagementClusterSchedulingResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, StampResourceTypeName+"/"+ManagementClusterResourceTypeName+"/"+SchedulingResourceTypeName)
	HCPResourceRequirementsResourceType     = azcorearm.NewResourceType(coreapi.ProviderNamespace, HCPResourceRequirementsResourceTypeName)

	ControlPlaneVersionRolloutResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, ControlPlaneVersionRolloutResourceTypeName)

	AlertScopeResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, AlertScopeResourceTypeName)
	// AlertRuleCatalogEntryResourceType is the nested type of catalog entries
	// under an alert scope. The full path (not just the leaf segment) matches
	// the parsed resource type of the nested resource ID, which is what the
	// document envelope and list filters key on.
	AlertRuleCatalogEntryResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, AlertScopeResourceTypeName+"/"+AlertRuleCatalogEntryResourceTypeName)
	// AlertSuppressionRuleResourceType is the nested type of suppression
	// documents under an alert rule catalog entry.
	AlertSuppressionRuleResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, AlertScopeResourceTypeName+"/"+AlertRuleCatalogEntryResourceTypeName+"/"+AlertSuppressionRuleResourceTypeName)
)
