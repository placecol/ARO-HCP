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

// Grants one principal both Viewer and Ingestor on a Kusto database, for
// the fleet controller-manager's alert suppression controller (ARO-30656):
// its Kusto compensation reads the alert events table to de-duplicate
// (Viewer) and ingests the alerts its suppressions hide from the Event Hub
// (Ingestor).
//
// The shared modules/logs/kusto/grant-access.bicep cannot express this:
// both of its assignment loops derive the resource name from
// guid(principalId, databaseName) without the role, so a principal
// appearing in both the ingest and read lists collides with itself. Here
// the role is part of the assignment name.
//
// Deployed at the Kusto cluster's resource group scope by
// templates/kusto-alert-events-access.bicep.

@description('Name of the Kusto cluster hosting the database')
param kustoName string

@description('Name of the Kusto database')
param databaseName string

@description('Principal ID of the granted principal')
param principalId string

resource database 'Microsoft.Kusto/clusters/databases@2024-04-13' existing = {
  name: '${kustoName}/${databaseName}'
}

resource principalIngestor 'Microsoft.Kusto/clusters/databases/principalAssignments@2024-04-13' = {
  parent: database
  name: 'grant-${guid(principalId, databaseName, 'Ingestor')}'
  properties: {
    principalId: principalId
    principalType: 'App'
    role: 'Ingestor'
    tenantId: tenant().tenantId
  }
}

resource principalViewer 'Microsoft.Kusto/clusters/databases/principalAssignments@2024-04-13' = {
  parent: database
  name: 'grant-${guid(principalId, databaseName, 'Viewer')}'
  properties: {
    principalId: principalId
    principalType: 'App'
    role: 'Viewer'
    tenantId: tenant().tenantId
  }
}
