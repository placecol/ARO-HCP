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

package cosmosstorageutils

import (
	"testing"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
)

// TestDerivePartitionKeyAlertDocuments pins the registry's partition-key
// policy for the alert document hierarchy: catalog entries derive the
// lowercased name of their root ancestor — the alert scope — exactly like
// every other fleet document, NOT the provider namespace or the scope's
// resource ID. This guards the ordered deriver registry against a stale
// type switch silently claiming the alert types with the wrong key — the
// mock CRUD and the read-path fallback both consult this registry, so a
// wrong answer here would validate the wrong partition semantics in every
// test while production used the real one.
func TestDerivePartitionKeyAlertDocuments(t *testing.T) {
	t.Parallel()

	entry, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceID("hcps", "kubernetes-apps/KubePodNotReady")
	if err != nil {
		t.Fatalf("failed to build entry resource ID: %v", err)
	}

	const want = "hcps"

	entryDoc := &fleetapi.AlertRuleCatalogEntry{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: entry}}
	if got := DerivePartitionKey(entryDoc); got != want {
		t.Errorf("catalog entry: DerivePartitionKey() = %q, want %q", got, want)
	}
}
