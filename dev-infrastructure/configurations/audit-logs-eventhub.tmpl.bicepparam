using '../templates/audit-logs-eventhub.bicep'

param auditLogsKustoConsumerGroupName = '{{ .auditLogsEventHub.kustoConsumerGroupName }}'
param auditLogsDiagnosticSettingsRuleName = '{{ .auditLogsEventHub.authRuleName }}'
param auditLogsEventHubName = '{{ .auditLogsEventHub.name }}'
param auditLogsEventHubNamespaceName = '{{ .auditLogsEventHub.namespace }}'
param alertEventsEventHubName = '{{ .alertEventsEventHub.name }}'
param alertEventsKustoConsumerGroupName = '{{ .alertEventsEventHub.kustoConsumerGroupName }}'
param maestroMqttEventHubName = '{{ .maestroMqttEventHub.name }}'
param maestroMqttKustoConsumerGroupName = '{{ .maestroMqttEventHub.kustoConsumerGroupName }}'
param maestroMqttEnabled = {{ .maestroMqttEventHub.enabled }}
param eventhubEnabled = {{ .auditLogsEventHub.enabled }}
// A personal dev environment creates its EventHub only for its personal dev
// Kusto cluster; the template computes the effective enablement.
param personalDevKustoEnabled = {{ .kusto.personalDev.enabled }}
// EV2 substitutes the SKU after compilation; any() accepts its placeholder while preserving the template's allowed values.
param eventHubSku = any('{{ .auditLogsEventHub.sku }}')
param kustoPrincipalId = '__kustoPrincipalId__'
param kustoEnabled = {{ .arobit.kusto.enabled }}
