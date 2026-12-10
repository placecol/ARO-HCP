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

package fleetcosmosstorage

import (
	"strings"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
)

// alertDocumentPartitionKey returns the partition key shared by every alert
// rule catalog entry of a scope: the scope's lowercased name — the root
// ancestor of the entries' resource hierarchy, the same top-level-name
// policy every other fleet document uses (see FleetPartitionKeyDeriver).
func alertDocumentPartitionKey(scope string) string {
	return strings.ToLower(scope)
}

// NewAlertRuleCatalogEntry builds a fresh, metadata-complete catalog entry
// document for the given scope and alert rule name. The caller fills in any
// content before creating the document. It returns an error when the (scope,
// alertRuleName) pair is not a valid alert document identity; the alert rule
// name comes from upstream rule groups, so callers must handle it rather than
// assume it is encodable.
func NewAlertRuleCatalogEntry(scope, alertRuleName string) (*fleetapi.AlertRuleCatalogEntry, error) {
	resourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return nil, err
	}
	return &fleetapi.AlertRuleCatalogEntry{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: alertDocumentPartitionKey(scope),
		},
		Status: fleetapi.AlertRuleCatalogEntryStatus{
			Scope:         scope,
			AlertRuleName: alertRuleName,
		},
	}, nil
}
