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

package fleetapi

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// ConditionTypeAlertSuppressionRendered reports whether the alert suppression
// controller has successfully rendered an in-window suppression into actual
// state (alert processing rules in the regional resource group).
const ConditionTypeAlertSuppressionRendered = "Rendered"

// AlertRuleCatalogEntry is a top-level document in the Fleet container
// recording one alert rule discovered on one of the region's Azure Monitor
// Workspaces. It is the known source of truth the Admin API validates
// operator-supplied suppressions against, so every suppression is scoped to a
// single known alert rule. The alert suppression controller is the sole
// writer: it polls the Prometheus rule groups scoped to each configured
// workspace and renders the observed alert rules into these documents.
//
// The resource name is the encoded join key "<scope>~<alertRuleName>" (see
// fleetapihelpers.ToAlertRuleCatalogEntryResourceIDString), so catalog
// entries and suppression rules that refer to the same alert rule share the
// same document name under their respective resource types. All
// AlertRuleCatalogEntry documents share
// a single partition keyed by the provider namespace (see
// ProviderNamespacePartitionKeyDeriver); the catalog is bounded by the number
// of alert rules deployed to the region's workspaces, and a single-partition
// query lists all of them.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type AlertRuleCatalogEntry struct {
	coreapi.CosmosMetadata `json:"cosmosMetadata"`

	// Status contains the observed catalog entry content.
	Status AlertRuleCatalogEntryStatus `json:"status"`
}

// AlertRuleCatalogEntryStatus contains the decoded identity of a cataloged
// alert rule. The pair (Scope, AlertRuleName) is the join key between the
// catalog and AlertSuppressionRule documents.
type AlertRuleCatalogEntryStatus struct {
	// Scope identifies the regional Azure Monitor Workspace the alert rule
	// was discovered in (e.g. "hcps" or "services"). Alert rules are
	// cataloged per scope because a suppression only silences alerts
	// evaluated by the workspace it is scoped to.
	// Written by: AlertSuppressionController
	Scope string `json:"scope"`

	// AlertRuleName is the fully qualified Azure Monitor alert rule name
	// (for example "<rule group>/<alert name>"); it may contain any number
	// of "/" separators. This is the value the AlertRuleName condition of a
	// rendered alert processing rule matches on.
	// Written by: AlertSuppressionController
	AlertRuleName string `json:"alertRuleName"`
}

// AlertSuppressionRule is a top-level document in the Fleet container holding
// operator-declared desired state for the suppression of one alert rule's
// notifications. Operators declare intent through the Admin API (Geneva
// Actions invocation path); the Admin API validates the request against the
// alert rule catalog and writes this document. The alert suppression
// controller reconciles the desired state into actual state — alert
// processing rules that remove action groups for matching alerts — which
// only exists while the suppression is in-window.
//
// Suppressed alerts keep firing and stay visible in Azure Monitor; the
// controller compensates the removed Event Hub flow so their data still
// reaches kusto downstream.
//
// The resource name is the encoded join key "<scope>~<alertRuleName>" (see
// fleetapihelpers.ToAlertSuppressionRuleResourceIDString). All AlertSuppressionRule documents
// share a single partition keyed by the provider namespace (see
// ProviderNamespacePartitionKeyDeriver); active suppressions are few, and a
// single-partition query lists all of them.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type AlertSuppressionRule struct {
	coreapi.CosmosMetadata `json:"cosmosMetadata"`

	Spec   AlertSuppressionRuleSpec   `json:"spec"`
	Status AlertSuppressionRuleStatus `json:"status"`
}

// AlertSuppressionRuleSpec contains the desired state of a suppression. The
// Admin API is the sole writer of this section; the controller never
// modifies it (it deletes whole documents during cleanup of alert rules that
// disappeared upstream).
type AlertSuppressionRuleSpec struct {
	// Scope identifies the regional Azure Monitor Workspace whose alerts the
	// suppression silences. Must match a scope in the alert rule catalog.
	// Written by: Admin API PUT AlertSuppressionRule
	Scope string `json:"scope"`

	// AlertRuleName is the fully qualified Azure Monitor alert rule name
	// (for example "<rule group>/<alert name>") being suppressed; it may
	// contain any number of "/" separators. Must exist in the alert rule
	// catalog, so every suppression is scoped to a single alert rule.
	// Written by: Admin API PUT AlertSuppressionRule
	AlertRuleName string `json:"alertRuleName"`

	// Filters narrows the suppression to alerts whose alert context
	// contains one of these substrings (e.g. cluster IDs). An empty list
	// suppresses every instance of the named alert rule.
	// Written by: Admin API PUT AlertSuppressionRule
	//
	// +optional
	Filters []string `json:"filters,omitempty"`

	// Jira is the mandatory tracking reference for the follow-up work that
	// retires the suppression, keeping every suppression self-liquidating.
	// Written by: Admin API PUT AlertSuppressionRule
	Jira string `json:"jira"`

	// Reason is the operator-supplied justification for the suppression.
	// Written by: Admin API PUT AlertSuppressionRule
	Reason string `json:"reason"`

	// Start is the beginning of the suppression window (UTC).
	// Written by: Admin API PUT AlertSuppressionRule
	Start metav1.Time `json:"start"`

	// End is the end of the suppression window (UTC). Azure enforces the
	// window through the rendered rule's own schedule, and the controller
	// removes rendered rules once the window elapses.
	// Written by: Admin API PUT AlertSuppressionRule
	End metav1.Time `json:"end"`
}

// AlertSuppressionRuleStatus contains the observed state of a suppression.
type AlertSuppressionRuleStatus struct {
	// Conditions tracks the reconciliation of the suppression into actual
	// state. Known condition types: "Rendered" — True while the controller
	// has rendered the in-window suppression into the suppression
	// mechanism.
	// Written by: AlertSuppressionController
	//
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
