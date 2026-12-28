using '../templates/kusto-personal-dev-data-connection.bicep'

// Alert events data connection for the personal dev Kusto cluster.

param location = '{{ .kusto.personalDev.location }}'

param kustoName = '{{ .kusto.personalDev.kustoName }}'

param eventHubNamespaceName = '{{ .auditLogsEventHub.namespace }}'

param eventHubName = '{{ .alertEventsEventHub.name }}'

param consumerGroupName = '{{ .alertEventsEventHub.kustoConsumerGroupName }}'

param databaseName = '{{ .kusto.monitoringEventsDatabase }}'

param kustoDataConnectionName = '{{ .alertEventsEventHub.kustoDataConnectionName }}'

param tableName = 'rawAlertEvents'

param mappingRuleName = 'rawAlertEventsMapping'
