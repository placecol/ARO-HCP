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

// Event Hubs role assignments required by the fleet controller-manager's
// alert suppression controller for its Kusto compensation (ARO-30656):
//
// The suppression's alert processing rules use RemoveAllActionGroups, which
// also strips the Event Hub action group that feeds the alert events stream
// into Kusto. The controller compensates by pulling the suppressed alerts
// from the Azure Monitor alerts API and pushing them to the alert events
// Event Hub itself, which requires Data Sender on it.
//
// The role is scoped to the single alert events Event Hub the controller
// pushes to. The namespace and hub are deployed by the region pipeline's
// auditLogsEventHub step, which the Region entrypoint runs before the
// service deployments.

@description('The name of the Fleet managed identity')
param fleetMIName string

@description('The resource group containing the Fleet managed identity')
param fleetMIResourceGroup string

@description('The name of the alert events Event Hub namespace')
param alertEventsEventHubNamespaceName string

@description('The name of the alert events Event Hub')
param alertEventsEventHubName string

@description('Whether the arobit Kusto cluster is enabled in this region')
param kustoEnabled bool = false

@description('Whether the audit logs Event Hub is enabled in this region')
param eventhubEnabled bool = false

@description('Whether a personal dev Kusto cluster is enabled in this region (kusto.personalDev.enabled). Such an environment deploys its Event Hub into its own regional RG for its personal dev Kusto cluster even though auditLogsEventHub.enabled is false: the hub is created, but the shared cluster is neither granted Data Receiver on it nor given data connections for it.')
param personalDevKustoEnabled bool = false

param useLeasedInfrastructureIdentities bool = false
param infrastructureIdentityResourceGroup string = ''

// Mirrors the hub's own provisioning condition in
// templates/audit-logs-eventhub.bicep: the assignment is only created
// where the alert events Event Hub exists.
var eventHubProvisioned = kustoEnabled && (eventhubEnabled || personalDevKustoEnabled)

// Azure Event Hubs Data Sender
// https://www.azadvertizer.net/azrolesadvertizer/2b629674-e913-4c01-ae53-ef4638d8f975.html
var eventHubDataSenderRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  '2b629674-e913-4c01-ae53-ef4638d8f975'
)

var identityScope = resourceGroup(useLeasedInfrastructureIdentities
  ? infrastructureIdentityResourceGroup
  : fleetMIResourceGroup)

resource fleetMSI 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' existing = {
  scope: identityScope
  name: fleetMIName
}

resource eventHubNamespace 'Microsoft.EventHub/namespaces@2024-01-01' existing = {
  name: alertEventsEventHubNamespaceName
}

resource alertEventsEventHub 'Microsoft.EventHub/namespaces/eventhubs@2024-01-01' existing = {
  parent: eventHubNamespace
  name: alertEventsEventHubName
}

resource alertEventsDataSender 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (eventHubProvisioned) {
  scope: alertEventsEventHub
  name: guid(alertEventsEventHub.id, fleetMSI.id, eventHubDataSenderRoleId)
  properties: {
    roleDefinitionId: eventHubDataSenderRoleId
    principalId: fleetMSI.properties.principalId
    principalType: 'ServicePrincipal'
  }
}
