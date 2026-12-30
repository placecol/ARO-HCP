using '../templates/kusto-lookup.bicep'

// Resolves the personal dev Kusto cluster, which hosts the alert events
// table where kusto.personalDev.enabled routes the EventHub streams to it.
param kustoName = '{{ .kusto.personalDev.kustoName }}'

param kustoEnabled = true
