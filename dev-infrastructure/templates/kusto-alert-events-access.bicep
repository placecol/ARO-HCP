// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Viewer and Ingestor on the alert events database for the fleet
// controller-manager's alert suppression controller (ARO-30656): its Kusto
// compensation reads the alert events table to de-duplicate and ingests the
// alerts its suppressions hide from the Event Hub — the audit-logs Event
// Hub namespace is locked down to trusted Azure services, so the
// controller ingests directly, the pattern the arobit forwarder already
// established (cluster workload identity, database-scoped permissions).
// Deployed by the fleet pipeline against the cluster hosting the alert
// events table (the personal dev cluster where kusto.personalDev.enabled
// routes the EventHub streams to it, the shared cluster otherwise); the
// cluster's resource ID comes from the pipeline's kusto-lookup output and
// the fleet managed identity's principal ID from the fleet pipeline's
// service lookup.

import * as res from '../modules/resource.bicep'

@description('Resource ID of the Kusto cluster hosting the alert events table')
param kustoResourceId string

@description('Name of the Kusto database holding the alert events table')
param databaseName string

@description('Principal ID of the Fleet managed identity')
param fleetPrincipalId string

var kustoRef = res.kustoRefFromId(kustoResourceId)

module grantAccess '../modules/logs/kusto/grant-access.bicep' = if (kustoResourceId != '') {
  name: 'grantKusto-alertevents-${uniqueString(resourceGroup().name)}'
  params: {
    ingestAccessPrincipalIds: [fleetPrincipalId]
    readAccessPrincipalIds: [fleetPrincipalId]
    databaseName: databaseName
    kustoName: kustoRef.name
  }
  scope: resourceGroup(kustoRef.resourceGroup.subscriptionId, kustoRef.resourceGroup.name)
}
