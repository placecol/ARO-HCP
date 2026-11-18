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
	"context"
	"strings"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// alertDocumentPartitionKey is the partition key shared by every
// AlertRuleCatalogEntry and AlertSuppressionRule document: the lowercased ARO
// provider namespace (see cosmosstorageutils.ProviderNamespacePartitionKeyDeriver).
func alertDocumentPartitionKey() string {
	return strings.ToLower(coreapi.ProviderNamespace)
}

// NewAlertRuleCatalogEntry builds a fresh, metadata-complete catalog entry
// document for the given scope and alert rule name. The caller fills in any
// content before creating the document.
func NewAlertRuleCatalogEntry(scope, alertRuleName string) *fleetapi.AlertRuleCatalogEntry {
	return &fleetapi.AlertRuleCatalogEntry{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)),
			PartitionKey: alertDocumentPartitionKey(),
		},
		Status: fleetapi.AlertRuleCatalogEntryStatus{
			Scope:         scope,
			AlertRuleName: alertRuleName,
		},
	}
}

// NewAlertSuppressionRule builds a fresh, metadata-complete suppression
// desired-state document for the given scope and alert rule name. The caller
// fills in the spec before creating the document.
func NewAlertSuppressionRule(scope, alertRuleName string) *fleetapi.AlertSuppressionRule {
	return &fleetapi.AlertSuppressionRule{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(fleetapihelpers.ToAlertSuppressionRuleResourceID(scope, alertRuleName)),
			PartitionKey: alertDocumentPartitionKey(),
		},
		Spec: fleetapi.AlertSuppressionRuleSpec{
			Scope:         scope,
			AlertRuleName: alertRuleName,
		},
	}
}

// GetOrCreateAlertRuleCatalogEntry gets the catalog entry for the given
// scope and alert rule name, creating it if it does not exist yet. The
// catalog entry content is immutable (its identity determines its content),
// so an existing entry is returned as-is.
func GetOrCreateAlertRuleCatalogEntry(
	ctx context.Context, fleetDBClient FleetDBClient, scope, alertRuleName string,
) (*fleetapi.AlertRuleCatalogEntry, error) {
	crud := fleetDBClient.AlertRuleCatalogEntries()

	resourceID, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	name := resourceID.Name

	existing, err := crud.Get(ctx, name)
	switch {
	case err == nil:
		return existing, nil
	case cosmosstorageutils.IsNotFoundError(err):
		// fall through
	default:
		return nil, utils.TrackError(err)
	}

	entry, err := crud.Create(ctx, NewAlertRuleCatalogEntry(scope, alertRuleName), nil)
	switch {
	case err == nil:
		return entry, nil
	case cosmosstorageutils.IsConflictError(err):
		// fall through — another writer won the race
	default:
		return nil, utils.TrackError(err)
	}

	entry, err = crud.Get(ctx, name)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	return entry, nil
}
