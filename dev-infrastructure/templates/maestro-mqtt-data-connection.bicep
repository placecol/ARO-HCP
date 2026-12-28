@description('Name of the existing Kusto cluster')
param kustoName string

@description('ServiceLogs database name')
param databaseName string

@description('Resource ID of the Maestro MQTT diagnostics Event Hub')
param maestroMqttEventHubId string

@description('Consumer group for the Kusto data connection')
param kustoConsumerGroupName string

@description('Name of the Kusto data connection')
param kustoDataConnectionName string

@description('Azure region')
param location string = resourceGroup().location

param kustoEnabled bool
param eventhubEnabled bool

@description('Whether a personal dev Kusto cluster is enabled in this region (kusto.personalDev.enabled). When true, this environment\'s Event Hub streams are consumed by its personal dev Kusto cluster (kustoPersDev service group) and no data connection may be created on the shared cluster.')
param personalDevKustoEnabled bool = false
param maestroMqttEnabled bool

resource kustoCluster 'Microsoft.Kusto/clusters@2024-04-13' existing = if (kustoEnabled) {
  name: kustoName
}

resource maestroMqttDataConnection 'Microsoft.Kusto/clusters/databases/dataConnections@2024-04-13' = if (kustoEnabled && eventhubEnabled && maestroMqttEnabled && !personalDevKustoEnabled) {
  name: '${kustoName}/${databaseName}/${kustoDataConnectionName}'
  location: location
  kind: 'EventHub'
  properties: {
    eventHubResourceId: maestroMqttEventHubId
    consumerGroup: kustoConsumerGroupName
    tableName: 'rawMaestroMqttConnections'
    dataFormat: 'JSON'
    compression: 'None'
    mappingRuleName: 'rawMaestroMqttConnectionsMapping'
    managedIdentityResourceId: kustoCluster.id
  }
}
