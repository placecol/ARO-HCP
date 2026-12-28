using '../templates/kusto-personal-dev-data-connection.bicep'

// AKS audit logs data connection for the personal dev Kusto cluster.

param location = '{{ .kusto.personalDev.location }}'

param kustoName = '{{ .kusto.personalDev.kustoName }}'

param eventHubNamespaceName = '{{ .auditLogsEventHub.namespace }}'

param eventHubName = '{{ .auditLogsEventHub.name }}'

param consumerGroupName = '{{ .auditLogsEventHub.kustoConsumerGroupName }}'

param databaseName = '{{ .kusto.serviceLogsDatabase }}'

param kustoDataConnectionName = '{{ .auditLogsEventHub.kustoDataConnectionName }}'

param tableName = 'rawAksEvents'

param mappingRuleName = 'rawAksEventsMapping'
