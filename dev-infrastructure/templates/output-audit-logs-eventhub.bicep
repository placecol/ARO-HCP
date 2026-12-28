@description('Toggle if kusto instance is expected to exist')
param kustoEnabled bool

@description('Toggle if eventhub instance is expected to exist')
param eventhubEnabled bool

@description('Whether a personal dev Kusto cluster is enabled in this region (kusto.personalDev.enabled). Such an environment deploys its Event Hub into its own regional RG even though auditLogsEventHub.enabled is false, and AKS audit-log diagnostic settings must resolve the auth rule to send to it.')
param personalDevKustoEnabled bool = false

var eventHubProvisioned = kustoEnabled && (eventhubEnabled || personalDevKustoEnabled)

@description('Event Hub namespace for AKS audit logs')
param auditLogsEventHubNamespaceName string

@description('Name of the event hub authorization rule for AKS audit logs')
param auditLogsEventHubAuthRuleName string

resource auditLogsEventHubNamespace 'Microsoft.EventHub/namespaces@2024-01-01' existing = if (eventHubProvisioned) {
  name: auditLogsEventHubNamespaceName

  resource diagnosticSettingsAuthRule 'authorizationRules@2024-01-01' existing = {
    name: auditLogsEventHubAuthRuleName
  }
}

output auditLogsEventHubAuthRuleId string = eventHubProvisioned
  ? auditLogsEventHubNamespace::diagnosticSettingsAuthRule.id
  : ''
