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

package alertsuppression

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// amwForScope returns the Azure Monitor Workspace resource ID configured for
// the scope, or "" when the scope is not configured.
func (c *Controller) amwForScope(scope string) string {
	for _, s := range c.scopes {
		if s.name == scope {
			return s.amwResourceID
		}
	}
	return ""
}

// setRenderedCondition writes the "Rendered" status condition on the entry,
// reflecting whether its suppression's actual state currently exists as
// desired.
func setRenderedCondition(entry *fleetapi.AlertRuleCatalogEntry, now time.Time, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&entry.Status.Conditions, metav1.Condition{
		Type:               fleetapi.ConditionTypeAlertSuppressionRendered,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(now),
	})
}

// persistEntry writes the updated entry back, change-guarded so a steady
// state produces no Cosmos traffic. A conflict (the Admin API rewrote the
// suppression between the page read and this write) skips the entry for
// this cycle: its bumped generation keeps it dirty for the next pass.
func (c *Controller) persistEntry(ctx context.Context, logger logr.Logger, entry, updated *fleetapi.AlertRuleCatalogEntry) error {
	if !controllerutils.NeedsUpdate(entry, updated) {
		return nil
	}
	if _, err := c.fleetDBClient.AlertRuleCatalogEntries(updated.Status.Scope).Replace(ctx, updated, nil); err != nil {
		if isConcurrencyConflict(err) {
			logger.Info("Suppression changed while reconciling, skipping entry for this cycle",
				"scope", updated.Status.Scope, "alertRuleName", updated.Status.AlertRuleName)
			return nil
		}
		return utils.TrackError(fmt.Errorf("updating catalog entry: %w", err))
	}
	return nil
}

// isConcurrencyConflict reports whether the error is an optimistic-
// concurrency failure (the document changed between read and write).
func isConcurrencyConflict(err error) bool {
	return cosmosstorageutils.IsConflictError(err) || cosmosstorageutils.IsPreconditionFailedError(err)
}
