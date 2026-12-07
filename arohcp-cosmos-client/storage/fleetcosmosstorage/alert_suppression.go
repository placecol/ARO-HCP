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
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/utils"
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
// content before creating the document.
func NewAlertRuleCatalogEntry(scope, alertRuleName string) *fleetapi.AlertRuleCatalogEntry {
	return &fleetapi.AlertRuleCatalogEntry{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)),
			PartitionKey: alertDocumentPartitionKey(scope),
		},
		Status: fleetapi.AlertRuleCatalogEntryStatus{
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
	crud := fleetDBClient.AlertRuleCatalogEntries(scope)

	name, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID(scope, alertRuleName)
	if err != nil {
		return nil, utils.TrackError(err)
	}

	existing, err := crud.Get(ctx, name.Name)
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

	entry, err = crud.Get(ctx, name.Name)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	return entry, nil
}

// AlertPartitionPage is one page of alert rule catalog entries retrieved
// from a single-partition query over an alert scope's partition.
type AlertPartitionPage struct {
	// Entries are the catalog entries of this page, each carrying its
	// optional suppression.
	Entries []*fleetapi.AlertRuleCatalogEntry
	// NextContinuationToken continues the query after this page; empty
	// when the partition is exhausted.
	NextContinuationToken string
}

// AlertEntryFilter selects which catalog entries a paged listing returns.
type AlertEntryFilter int

const (
	// AlertEntriesAll returns every catalog entry of the partition.
	AlertEntriesAll AlertEntryFilter = iota
	// AlertEntriesActionable returns the entries needing the controller's
	// attention: those whose suppression declaration the controller has
	// not yet acted on (Generation != Status.ObservedGeneration), and
	// those with an in-window suppression (window end after now, for
	// drift checks and window transitions).
	AlertEntriesActionable
)

// AlertPartitionLister lists the alert rule catalog entries of one alert
// scope's partition one CosmosDB results page at a time, so callers can
// apply their business logic to a batch before retrieving the next one.
type AlertPartitionLister interface {
	// Page returns the entries of the results page that follows
	// continuationToken ("" starts from the beginning of the partition)
	// together with the token that continues the query after this page.
	// now bounds the in-window disjunct of the actionable filter.
	Page(ctx context.Context, continuationToken string, filter AlertEntryFilter, now time.Time) (AlertPartitionPage, error)
}

// alertPartitionPageSize is the CosmosDB page size of partition queries:
// the number of catalog entries one reconcile batch processes.
const alertPartitionPageSize = 100

// alertPartitionLister lists an alert scope's catalog entries one page at a
// time, driving the CosmosDB SDK's query pager directly.
type alertPartitionLister struct {
	container    *azcosmos.ContainerClient
	partitionKey string
}

var _ AlertPartitionLister = &alertPartitionLister{}

// alertPartitionQuery builds the single-partition query for catalog
// entries. The actionable filter adds the dirty-or-in-window clause; "end"
// is a reserved keyword in Cosmos DB SQL, so the property is bracket-quoted
// as ["end"].
func alertPartitionQuery(filter AlertEntryFilter, now time.Time) string {
	query := fmt.Sprintf(
		"SELECT * FROM c WHERE LENGTH(c.resourceID) > 0 AND (NOT IS_DEFINED(c.deletionTimestamp)) AND (STRINGEQUALS(c.resourceType, %q, true))",
		fleetapi.AlertRuleCatalogEntryResourceType.String())
	if filter == AlertEntriesActionable {
		// Entries the controller has not acted on yet, plus in-window
		// suppressions (end after now; RFC 3339 UTC strings compare
		// lexicographically). The timestamp is controller-formatted, not
		// user input, so inlining it is injection-safe.
		query += fmt.Sprintf(
			" AND ((c.properties.generation != c.status.observedGeneration) OR (IS_DEFINED(c.properties.suppression) AND (c.properties.suppression[\"end\"] > %q)))",
			now.UTC().Truncate(time.Second).Format(time.RFC3339))
	}
	return query
}

func (l *alertPartitionLister) Page(ctx context.Context, continuationToken string, filter AlertEntryFilter, now time.Time) (AlertPartitionPage, error) {
	query := alertPartitionQuery(filter, now)

	queryOptions := azcosmos.QueryOptions{
		PageSizeHint: alertPartitionPageSize,
	}
	if continuationToken != "" {
		queryOptions.ContinuationToken = &continuationToken
	}
	pager := l.container.NewQueryItemsPager(query, azcosmos.NewPartitionKeyString(l.partitionKey), &queryOptions)

	response, err := pager.NextPage(ctx)
	if err != nil {
		return AlertPartitionPage{}, utils.TrackError(err)
	}

	page := AlertPartitionPage{}
	if response.ContinuationToken != nil {
		page.NextContinuationToken = *response.ContinuationToken
	}
	for _, item := range response.Items {
		var document cosmosstorageutils.TypedDocument
		if err := json.Unmarshal(item, &document); err != nil {
			return page, utils.TrackError(fmt.Errorf("decoding alert document: %w", err))
		}
		entry, err := AlertDocumentFromTyped[fleetapi.AlertRuleCatalogEntry](&document)
		if err != nil {
			return page, err
		}
		if entry != nil {
			page.Entries = append(page.Entries, entry)
		}
	}
	return page, nil
}

// AlertDocumentFromTyped decodes one raw typed document from an alert
// partition into its typed internal form, restoring metadata (resource ID,
// partition key, etag) the same way the typed CRUD read paths do.
func AlertDocumentFromTyped[T any](document *cosmosstorageutils.TypedDocument) (*T, error) {
	if document == nil {
		return nil, nil
	}
	var content T
	if len(document.Properties) > 0 {
		if err := json.Unmarshal(document.Properties, &content); err != nil {
			return nil, utils.TrackError(fmt.Errorf("decoding alert document %q content: %w", document.ResourceID, err))
		}
	}
	internal, err := cosmosstorageutils.CosmosGenericToInternal[T](&cosmosstorageutils.GenericDocument[T]{
		TypedDocument: *document,
		Content:       content,
	})
	if err != nil {
		return nil, utils.TrackError(err)
	}
	return internal, nil
}

// alertPartitionKeyFromScope validates the scope and returns its partition
// key. Shared by the client constructors that scope to a partition.
func alertPartitionKeyFromScope(scope string) string {
	if _, err := fleetapihelpers.ToAlertScopeResourceIDString(scope); err != nil {
		panic(fmt.Sprintf("invalid alert scope %q: %v", scope, err))
	}
	return alertDocumentPartitionKey(scope)
}
