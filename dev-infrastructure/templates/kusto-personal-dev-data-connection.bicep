@description('Name of the personal dev Kusto cluster that consumes the Event Hub')
param kustoName string

@description('Azure Region Location')
param location string = resourceGroup().location

@description('Event Hub namespace name (in the same resource group as the Kusto cluster)')
param eventHubNamespaceName string

@description('Event Hub name')
param eventHubName string

@description('Consumer group name for the Kusto data connection')
param consumerGroupName string

@description('Target Kusto database name')
param databaseName string

@description('Kusto data connection resource name')
param kustoDataConnectionName string

@description('Target table name for the data connection')
param tableName string

@description('Ingestion mapping rule name for the data connection')
param mappingRuleName string

@description('Data format for the data connection')
@allowed([
  'JSON'
  'MULTIJSON'
])
param dataFormat string = 'JSON'

// The personal dev Kusto cluster and its Event Hubs live in the same resource
// group (the personal dev environment's regional RG), so this template both
// grants the cluster's identity Azure Event Hubs Data Receiver on the hub and
// creates the data connection. The shared-cluster equivalent of the role grant
// lives in templates/audit-logs-eventhub.bicep instead, because there the
// Event Hub and the shared cluster are in different resource groups.
resource kustoCluster 'Microsoft.Kusto/clusters@2024-04-13' existing = {
  name: kustoName
}

resource eventHubNamespace 'Microsoft.EventHub/namespaces@2024-01-01' existing = {
  name: eventHubNamespaceName
}

resource eventHub 'Microsoft.EventHub/namespaces/eventhubs@2024-01-01' existing = {
  parent: eventHubNamespace
  name: eventHubName
}

var eventHubDataReceiverRole = 'a638d3c7-ab3a-418d-83e6-5f17a39d4fde'
resource kustoDataReceiverRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  scope: eventHub
  // The role assignment name must be calculable at the start of the
  // deployment, so it is derived from the cluster resource ID rather than its
  // (runtime) principal ID; the principal ID itself is read at runtime below.
  name: guid(eventHub.id, kustoCluster.id, eventHubDataReceiverRole)
  properties: {
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', eventHubDataReceiverRole)
    principalId: kustoCluster.identity.principalId
    principalType: 'ServicePrincipal'
  }
}

// Kusto Event Hub data connection. Consumption checkpoints per consumer
// group: while the cluster is stopped, events accumulate on the Event Hub
// (7-day retention) and are ingested from the checkpoint on restart.
resource kustoDataConnection 'Microsoft.Kusto/clusters/databases/dataConnections@2024-04-13' = {
  name: '${kustoName}/${databaseName}/${kustoDataConnectionName}'
  location: location
  kind: 'EventHub'
  properties: {
    eventHubResourceId: eventHub.id
    consumerGroup: consumerGroupName
    tableName: tableName
    dataFormat: dataFormat
    compression: 'None'
    mappingRuleName: mappingRuleName
    managedIdentityResourceId: kustoCluster.id
  }
  dependsOn: [
    kustoDataReceiverRoleAssignment
  ]
}
