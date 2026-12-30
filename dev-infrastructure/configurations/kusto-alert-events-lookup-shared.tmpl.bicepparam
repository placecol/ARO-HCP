using '../templates/kusto-lookup.bicep'

// Resolves the shared Kusto cluster, which hosts the alert events table
// where the EventHub streams are not routed to a personal dev cluster.
param kustoName = '{{ .kusto.kustoName }}'

param kustoEnabled = {{ .arobit.kusto.enabled }}
