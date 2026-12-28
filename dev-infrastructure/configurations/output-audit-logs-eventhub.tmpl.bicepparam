using '../templates/output-audit-logs-eventhub.bicep'

param auditLogsEventHubNamespaceName = '{{ .auditLogsEventHub.namespace }}'
param auditLogsEventHubAuthRuleName = '{{ .auditLogsEventHub.authRuleName }}'
param kustoEnabled = {{ .arobit.kusto.enabled }}
param eventhubEnabled = {{ .auditLogsEventHub.enabled }}
// A personal dev environment creates its EventHub only for its personal dev
// Kusto cluster; the template computes the effective enablement.
param personalDevKustoEnabled = {{ .kusto.personalDev.enabled }}
