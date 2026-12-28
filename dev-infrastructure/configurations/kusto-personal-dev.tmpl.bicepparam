using '../templates/kusto.bicep'

// Personal dev Kusto cluster (kusto.personalDev.*). Deployed by the
// kustoPersDev service group in the region pipeline into the personal dev
// environment's regional RG. Only the EventHub-carried streams (alert events
// and AKS audit logs) are routed to this cluster; arobit service logs keep
// flowing to the shared cluster. The deployment is trimmed to the tables
// those streams need because the full standard deployment exceeds the Kusto
// service limit of 50 scripts per cluster (54 scripts).

param location = '{{ .kusto.personalDev.location }}'

param sku = '{{ .kusto.personalDev.sku }}'

param tier = '{{ .kusto.personalDev.tier }}'

param kustoName = '{{ .kusto.personalDev.kustoName }}'

param geoShortId = '{{ .azureGeoShortId }}'

param manageInstance = {{ .kusto.personalDev.enabled }}

param serviceLogsDatabase = '{{ .kusto.serviceLogsDatabase }}'

param hostedControlPlaneLogsDatabase = '{{ .kusto.hostedControlPlaneLogsDatabase }}'

param allAroHcpLogsDatabase = '{{ .kusto.allAroHcpLogsDatabase }}'

param monitoringEventsDatabase = '{{ .kusto.monitoringEventsDatabase }}'

param adminGroups = '{{ .kusto.adminGroups }}'

param viewerGroups = '{{ .kusto.viewerGroups }}'

param viewerIdentities = '{{ .kusto.viewerIdentities }}'

// No entity-groups sync against personal dev clusters: the global rollout MSI
// must not get AllDatabasesAdmin on them.
param globalMSIName = ''

param globalMSIResourceGroup = '{{ .global.rg }}'

param environment = '{{ .environmentName }}'

param autoScaleMin = {{ .kusto.personalDev.autoScaleMin }}

param autoScaleMax = {{ .kusto.personalDev.autoScaleMax }}

param enableAutoScale = {{ .kusto.personalDev.enableAutoScale }}

param enableAutoStop = {{ .kusto.personalDev.enableAutoStop }}

param purpose = '{{ .kusto.personalDev.purpose }}'

// Deploy only MonitoringEvents (alertEvents) and the ServiceLogs staging
// tables (rawAksEvents, rawMaestroMqttConnections) that the EventHub data
// connections write to; skip the arobit-ingested tables and AllAroHcpLogs.
param ehStreamsOnly = true
