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
	"testing"
	"time"
)

// TestAlertPartitionQuery pins the exact SQL the partition pager sends.
// The in-memory mock cannot validate Cosmos DB SQL (it applies the filter
// client-side), so a syntax error — for example referencing the reserved
// keyword "end" as a bare property — only surfaces against the real
// service. This test keeps the query text honest.
func TestAlertPartitionQuery(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 22, 59, 39, 0, time.UTC)

	all := alertPartitionQuery(AlertEntriesAll, now)
	wantAll := "SELECT * FROM c WHERE LENGTH(c.resourceID) > 0 AND (NOT IS_DEFINED(c.deletionTimestamp)) AND (STRINGEQUALS(c.resourceType, \"Microsoft.RedHatOpenShift/alertScopes/alertRuleCatalogEntries\", true))"
	if all != wantAll {
		t.Errorf("all filter query:\n got: %s\nwant: %s", all, wantAll)
	}

	actionable := alertPartitionQuery(AlertEntriesActionable, now)
	// The suppression window end must be bracket-quoted: "end" is a
	// reserved keyword in Cosmos DB SQL (SC1001 otherwise).
	wantActionable := wantAll +
		" AND ((c.properties.generation != c.status.observedGeneration) OR (IS_DEFINED(c.properties.suppression) AND (c.properties.suppression[\"end\"] > \"2026-12-08T22:59:39Z\")))"
	if actionable != wantActionable {
		t.Errorf("actionable filter query:\n got: %s\nwant: %s", actionable, wantActionable)
	}
}
