@description('Event Hub namespace name for AKS audit logs')
param auditLogsEventHubNamespaceName string

@description('Event Hub name for AKS audit logs')
param auditLogsEventHubName string

@description('Consumer group name for Kusto data connection')
param auditLogsKustoConsumerGroupName string

@description('Diagnostic settings authorization rule name')
param auditLogsDiagnosticSettingsRuleName string

@description('Event Hub name for alert events')
param alertEventsEventHubName string

@description('Consumer group name for alert events Kusto data connection')
param alertEventsKustoConsumerGroupName string

@description('Event Hub name for Maestro MQTT connection diagnostics')
param maestroMqttEventHubName string

@description('Consumer group name for Maestro MQTT diagnostics Kusto data connection')
param maestroMqttKustoConsumerGroupName string

@description('Principal ID of the Kusto cluster managed identity')
param kustoPrincipalId string

@description('Whether arobit Kusto is enabled in this region')
param kustoEnabled bool = true

@description('Whether the audit logs Event Hub is enabled in this region')
param eventhubEnabled bool

@description('Whether a personal dev Kusto cluster is enabled in this region (kusto.personalDev.enabled). Such an environment deploys its Event Hub into its own regional RG for its personal dev Kusto cluster even though auditLogsEventHub.enabled is false: the hub is created, but the shared cluster is neither granted Data Receiver on it nor given data connections for it.')
param personalDevKustoEnabled bool = false

// Effective Event Hub provisioning: either the regular audit-logs pipeline is
// enabled, or the personal dev Kusto cluster needs the hub.
var eventHubProvisioned = kustoEnabled && (eventhubEnabled || personalDevKustoEnabled)
param maestroMqttEnabled bool

@description('SKU/tier for the audit logs Event Hub namespace. Premium is not available in all regions; Standard is the fallback.')
@allowed([
  'Standard'
  'Premium'
])
param eventHubSku string = 'Premium'

// Event Hub namespace for AKS audit logs
resource eventHubNamespace 'Microsoft.EventHub/namespaces@2024-01-01' = if (eventHubProvisioned) {
  name: auditLogsEventHubNamespaceName
  location: resourceGroup().location
  sku: {
    name: eventHubSku
    tier: eventHubSku
    capacity: 1
  }
  properties: {
    disableLocalAuth: true
    minimumTlsVersion: '1.2'
    publicNetworkAccess: 'Disabled'
  }

  resource networkRuleSet 'networkRuleSets@2024-01-01' = {
    name: 'default'
    properties: {
      defaultAction: 'Deny'
      publicNetworkAccess: 'Disabled'
      trustedServiceAccessEnabled: true
    }
  }

  // Authorization rule for diagnostic settings
  resource diagnosticSettingsAuthRule 'authorizationRules@2024-01-01' = {
    name: auditLogsDiagnosticSettingsRuleName
    properties: {
      rights: [
        'Send'
      ]
    }
  }

  // Event Hub for svc AKS audit logs
  resource eventHub 'eventhubs@2024-01-01' = {
    name: auditLogsEventHubName
    properties: {
      messageRetentionInDays: 7
      partitionCount: 2
    }

    // Consumer group for svc Kusto data connection
    resource kustoConsumerGroup 'consumergroups@2024-01-01' = {
      name: auditLogsKustoConsumerGroupName
    }
  }

  // Event Hub for alert events
  resource alertEventsEventHub 'eventhubs@2024-01-01' = {
    name: alertEventsEventHubName
    properties: {
      messageRetentionInDays: 7
      partitionCount: 2
    }

    // Consumer group for alert events Kusto data connection
    resource kustoConsumerGroup 'consumergroups@2024-01-01' = {
      name: alertEventsKustoConsumerGroupName
    }
  }

  resource maestroMqttEventHub 'eventhubs@2024-01-01' = if (maestroMqttEnabled) {
    name: maestroMqttEventHubName
    properties: {
      messageRetentionInDays: 7
      partitionCount: 2
    }

    resource kustoConsumerGroup 'consumergroups@2024-01-01' = {
      name: maestroMqttKustoConsumerGroupName
    }
  }
}

var eventHubDataReceiverRole = 'a638d3c7-ab3a-418d-83e6-5f17a39d4fde'
resource eventHubDataReceiverRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (eventHubProvisioned && !personalDevKustoEnabled && kustoPrincipalId != '') {
  scope: eventHubNamespace::eventHub
  name: guid(eventHubNamespace::eventHub.id, kustoPrincipalId, eventHubDataReceiverRole)
  properties: {
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', eventHubDataReceiverRole)
    principalId: kustoPrincipalId
    principalType: 'ServicePrincipal'
  }
}

resource alertEventsEventHubDataReceiverRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (eventHubProvisioned && !personalDevKustoEnabled && kustoPrincipalId != '') {
  scope: eventHubNamespace::alertEventsEventHub
  name: guid(eventHubNamespace::alertEventsEventHub.id, kustoPrincipalId, eventHubDataReceiverRole)
  properties: {
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', eventHubDataReceiverRole)
    principalId: kustoPrincipalId
    principalType: 'ServicePrincipal'
  }
}

resource maestroMqttEventHubDataReceiverRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (eventHubProvisioned && maestroMqttEnabled && !personalDevKustoEnabled && kustoPrincipalId != '') {
  scope: eventHubNamespace::maestroMqttEventHub
  name: guid(eventHubNamespace::maestroMqttEventHub.id, kustoPrincipalId, eventHubDataReceiverRole)
  properties: {
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', eventHubDataReceiverRole)
    principalId: kustoPrincipalId
    principalType: 'ServicePrincipal'
  }
}

output auditLogsEventHubId string = eventHubProvisioned ? eventHubNamespace::eventHub.id : ''
output alertEventsEventHubId string = eventHubProvisioned ? eventHubNamespace::alertEventsEventHub.id : ''
output maestroMqttEventHubId string = eventHubProvisioned && maestroMqttEnabled
  ? eventHubNamespace::maestroMqttEventHub.id
  : ''
output eventHubNamespaceName string = eventHubProvisioned ? eventHubNamespace.name : ''
output auditLogsEventHubAuthRuleId string = eventHubProvisioned
  ? eventHubNamespace::diagnosticSettingsAuthRule.id
  : ''
