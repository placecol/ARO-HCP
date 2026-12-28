@description('Azure Region Location')
param location string = resourceGroup().location

@description('The SKU of the cluster')
param sku string

@description('Tier used')
param tier string

@description('Toggle if instance should be created/managed')
param manageInstance bool

@description('Name of the service logs database.')
param serviceLogsDatabase string

@description('Name of the hosted control plane logs database.')
param hostedControlPlaneLogsDatabase string

@description('Name of the consolidated logs database (AllAroHcpLogs).')
param allAroHcpLogsDatabase string

@description('Name of the monitoring events database.')
param monitoringEventsDatabase string

@description('CSV separated list of groups to assign admin in the Kusto cluster')
param adminGroups string

@description('CSV separated list of groups to assign viewer in the Kusto cluster')
param viewerGroups string

@description('CSV separated list of identities (apps/managed identities) to assign viewer in the Kusto cluster')
param viewerIdentities string = ''

@description('Name of the global rollout MSI granted AllDatabasesAdmin so the KustoEntityGroups pipeline step (kustoctl) can sync entity groups. Empty disables the grant.')
param globalMSIName string = ''

@description('Resource group of the global rollout MSI (same subscription as this deployment). Required when globalMSIName is set.')
param globalMSIResourceGroup string = ''

@description('ARO-HCP environment (int, stg, prod) tagged on the Kusto cluster so kustoctl can scope entity-group discovery per environment.')
param environment string = ''

@description('Name of the Kusto cluster to create')
param kustoName string

@description('ARO-HCP geography short ID used for global resource discovery')
param geoShortId string

@description('Whether to grant the global Grafana identity Viewer access to ServiceLogs')
param enableGrafanaIntegration bool = false

@description('Global Azure Managed Grafana principal ID')
param grafanaPrincipalId string = ''

@description('Minimum number of nodes for autoscale')
param autoScaleMin int

@description('Maximum number of nodes for autoscale')
param autoScaleMax int

@description('Toggle if autoscale should be enabled')
param enableAutoScale bool

@description('Stop the cluster automatically when it is idle (no data ingestion and no queries) for 5 days. Azure-fixed interval, no auto-restart. See https://learn.microsoft.com/azure/data-explorer/auto-stop-clusters')
param enableAutoStop bool = false

@description('Value of the aroHCPPurpose tag on the Kusto cluster')
param purpose string = 'logs'

@description('Deploy only the databases and tables needed by the EventHub-carried streams. See the same param on modules/logs/kusto/main.bicep for the full rationale (Kusto 50-scripts-per-cluster limit).')
param ehStreamsOnly bool = false

module kusto '../modules/logs/kusto/main.bicep' = if (manageInstance) {
  name: 'kusto-${location}'
  params: {
    location: location
    kustoName: kustoName
    geoShortId: geoShortId
    enableGrafanaIntegration: enableGrafanaIntegration
    grafanaPrincipalId: grafanaPrincipalId
    dstsGroups: []
    sku: sku
    tier: tier
    serviceLogsDatabase: serviceLogsDatabase
    hostedControlPlaneLogsDatabase: hostedControlPlaneLogsDatabase
    allAroHcpLogsDatabase: allAroHcpLogsDatabase
    monitoringEventsDatabase: monitoringEventsDatabase
    adminGroups: adminGroups
    viewerGroups: viewerGroups
    viewerIdentities: viewerIdentities
    globalMSIName: globalMSIName
    globalMSIResourceGroup: globalMSIResourceGroup
    environment: environment
    autoScaleMin: autoScaleMin
    autoScaleMax: autoScaleMax
    enableAutoScale: enableAutoScale
    enableAutoStop: enableAutoStop
    purpose: purpose
    ehStreamsOnly: ehStreamsOnly
  }
}
