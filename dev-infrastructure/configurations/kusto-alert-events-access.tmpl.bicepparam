using '../templates/kusto-alert-events-access.bicep'

param kustoResourceId = '__kustoResourceId__'
param databaseName = '{{ .kusto.monitoringEventsDatabase }}'
param fleetPrincipalId = '__fleetPrincipalId__'
