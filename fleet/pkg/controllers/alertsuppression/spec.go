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

// Package alertsuppression implements the alert suppression controller: a
// leader-elected controller in the fleet controller-manager that renders
// operator-declared alert suppression desired state (AlertSuppressionRule
// documents in the regional CosmosDB, written by the Admin API) into actual
// state — Azure alert processing rules that remove action groups for
// matching alerts, so ICM notifications are withheld while the underlying
// alerts keep firing and stay visible in Azure Monitor.
//
// The controller has four responsibilities:
//
//   - Catalog: poll the Prometheus rule groups deployed to the region's
//     Azure Monitor Workspaces and maintain the alert rule catalog in
//     CosmosDB. The catalog is the source of truth the Admin API validates
//     suppressions against.
//   - Render: reconcile each AlertSuppressionRule into alert processing
//     rules in the dedicated APR resource group. Rules exist only while a
//     suppression is in-window; Azure enforces the window through the rule's
//     own schedule.
//   - Cleanup: when an alert rule disappears upstream, delete the rendered
//     actual state, then the desired state that references it, then the
//     catalog entry — desired state is never removed before the actual state
//     it owns, so no orphaned suppression rule is left behind.
//   - Compensate: removing all action groups also removes the Event Hub
//     action group that feeds kusto, so fired alerts that fall under an
//     active suppression are read from Azure Resource Graph and pushed to
//     the Event Hub, keeping the downstream kusto record intact.
package alertsuppression

import (
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

const (
	// Mechanism identifies the suppression mechanism the controller renders
	// into. The mechanism is an implementation detail hidden from operators;
	// Azure alert processing rules ("apr") is the chosen mechanism.
	Mechanism = "apr"

	// MaxFilterValuesPerCondition is the Azure alert processing rule limit on
	// the number of OR'd values in a single condition. The desired state's
	// filter list is unbounded; the controller shards it across multiple
	// rules (this many filters per rule) so operators are not constrained by
	// the per-rule limit.
	MaxFilterValuesPerCondition = 5

	// monitorConditionFired restricts suppression to firing alerts so
	// resolution notifications still flow (allowing ICM tickets to
	// auto-mitigate).
	monitorConditionFired = "Fired"

	// alertProcessingRuleLocation is the location of alert processing rules,
	// which are global ARM resources.
	alertProcessingRuleLocation = "Global"

	// maxAPRNameLength bounds the generated alert processing rule names.
	// Azure caps them at 128 characters; the generated form is
	// "<alert slug>-<hash>-<scope>-<shard>".
	maxAPRNameLength = 128

	// scheduleTimeFormat is the ISO-8601 date-time format (no timezone
	// suffix) the alert processing rule schedule accepts. Times are UTC.
	scheduleTimeFormat = "2006-01-02T15:04:05"
)

// Tags carried by every alert processing rule the controller renders. They
// both identify the rule for operators in the Azure portal and let the
// controller find its own rules among everything else in the regional
// resource group (drift correction and cleanup only ever touch tagged rules).
const (
	// purposeTagKey/purposeTagValue mark rules rendered by this controller.
	// The value deliberately differs from the legacy
	// "alert-processing-rule" value used by the direct-ARM Admin API route,
	// so this controller never adopts or deletes those resources.
	purposeTagKey   = "aroHCPPurpose"
	purposeTagValue = "alert-suppression-controller"

	scopeTagKey     = "scope"
	alertRuleTagKey = "alertRuleName"
	jiraTagKey      = "jira"
)

// IsInWindow reports whether now falls within the half-open suppression
// window [start, end).
func IsInWindow(now, start, end time.Time) bool {
	return !now.Before(start) && now.Before(end)
}

// ShardFilters shards values into groups of at most size elements. A nil or
// empty input yields no shards: callers decide what "no filters" renders to
// (a single rule without an AlertContext condition).
func ShardFilters(filters []string, size int) [][]string {
	if size <= 0 {
		panic("size must be positive")
	}
	if len(filters) == 0 {
		return nil
	}
	shards := make([][]string, 0, (len(filters)+size-1)/size)
	for len(filters) > 0 {
		n := min(len(filters), size)
		shard := make([]string, n)
		copy(shard, filters[:n])
		shards = append(shards, shard)
		filters = filters[n:]
	}
	return shards
}

// APRResourceName computes the deterministic name of the shard'th alert
// processing rule rendered for a (scope, alertRuleName) pair:
//
//	<kubepodnotready>-<a1b2c3d4>-<hcps>-<0>
//
// The slug makes the rule recognizable in the Azure portal; the hash of the
// document name disambiguates alert rules whose names collide (for example
// the same alert name under different rule groups); the scope and shard index
// complete the identity. The name is stable across reconciles, which makes
// rendering idempotent.
func APRResourceName(scope, alertRuleName string, shard int) string {
	// The slug is the last "/"-separated segment of the alert rule name, or
	// the whole name when it contains no separator.
	alert := alertRuleName[strings.LastIndex(alertRuleName, "/")+1:]
	slug := truncate(strings.ToLower(alert), maxAPRNameLength-32)
	return fmt.Sprintf("%s-%s-%s-%d", slug, documentNameHash(scope, alertRuleName), truncate(strings.ToLower(scope), 12), shard)
}

// documentNameHash returns the first 8 hex characters of the FNV-1a hash of
// the encoded document name for the (scope, alertRuleName) pair.
func documentNameHash(scope, alertRuleName string) string {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s~%s", strings.ToLower(scope), strings.ToLower(alertRuleName))
	return fmt.Sprintf("%08x", h.Sum32())
}

// FormatScheduleTime renders t in the ISO-8601 format (UTC, no timezone
// suffix) the alert processing rule schedule accepts.
func FormatScheduleTime(t time.Time) string {
	return t.UTC().Format(scheduleTimeFormat)
}

// DesiredAPRRules computes the complete set of alert processing rules the
// controller renders for an in-window suppression: one rule per filter shard,
// or a single rule without an AlertContext condition when the suppression has
// no filters (whole-alert suppression). The returned map is keyed by rule
// name.
func DesiredAPRRules(suppression *fleetapi.AlertSuppressionRule, amwResourceID string) map[string]armalertprocessingrules.AlertProcessingRule {
	shards := ShardFilters(suppression.Spec.Filters, MaxFilterValuesPerCondition)
	if len(shards) == 0 {
		shards = [][]string{nil}
	}

	rules := make(map[string]armalertprocessingrules.AlertProcessingRule, len(shards))
	for i, shardFilters := range shards {
		rule := RenderAlertProcessingRule(suppression, amwResourceID, shardFilters, i)
		rules[*rule.Name] = rule
	}
	return rules
}

// RenderAlertProcessingRule renders one shard of a suppression into an alert
// processing rule that removes all action groups for matching alerts. The
// suppression window is carried as the rule's own schedule, so Azure enforces
// expiry independently of the controller.
func RenderAlertProcessingRule(suppression *fleetapi.AlertSuppressionRule, amwResourceID string, shardFilters []string, shard int) armalertprocessingrules.AlertProcessingRule {
	spec := suppression.Spec

	conditions := []*armalertprocessingrules.Condition{
		{
			Field:    to.Ptr(armalertprocessingrules.FieldAlertRuleName),
			Operator: to.Ptr(armalertprocessingrules.OperatorEquals),
			Values:   []*string{to.Ptr(spec.AlertRuleName)},
		},
		{
			Field:    to.Ptr(armalertprocessingrules.FieldMonitorCondition),
			Operator: to.Ptr(armalertprocessingrules.OperatorEquals),
			Values:   []*string{to.Ptr(monitorConditionFired)},
		},
	}
	if len(shardFilters) > 0 {
		conditions = append(conditions, &armalertprocessingrules.Condition{
			Field:    to.Ptr(armalertprocessingrules.FieldAlertContext),
			Operator: to.Ptr(armalertprocessingrules.OperatorContains),
			Values:   to.SliceOfPtrs(shardFilters...),
		})
	}

	rule := armalertprocessingrules.AlertProcessingRule{
		Name:     to.Ptr(APRResourceName(spec.Scope, spec.AlertRuleName, shard)),
		Location: to.Ptr(alertProcessingRuleLocation),
		Tags: map[string]*string{
			purposeTagKey:   to.Ptr(purposeTagValue),
			scopeTagKey:     to.Ptr(spec.Scope),
			alertRuleTagKey: to.Ptr(spec.AlertRuleName),
			jiraTagKey:      to.Ptr(spec.Jira),
		},
		Properties: &armalertprocessingrules.AlertProcessingRuleProperties{
			Enabled:     to.Ptr(true),
			Description: to.Ptr(fmt.Sprintf("ARO HCP alert suppression (jira: %s): %s", spec.Jira, spec.Reason)),
			Scopes:      []*string{to.Ptr(amwResourceID)},
			Conditions:  conditions,
			Actions: []armalertprocessingrules.ActionClassification{
				&armalertprocessingrules.RemoveAllActionGroups{},
			},
			Schedule: &armalertprocessingrules.Schedule{
				EffectiveFrom:  to.Ptr(FormatScheduleTime(spec.Start.Time)),
				EffectiveUntil: to.Ptr(FormatScheduleTime(spec.End.Time)),
			},
		},
	}
	return rule
}

// APRMatchesDesired reports whether the actual rule read from Azure is
// semantically equivalent to the desired rendering. Comparison ignores
// server-populated fields (ID, SystemData, Type) and any tags the controller
// does not own; a difference in any rendered field means the rule has drifted
// and must be re-rendered.
func APRMatchesDesired(actual, desired armalertprocessingrules.AlertProcessingRule) bool {
	if !strings.EqualFold(deref(actual.Location), deref(desired.Location)) {
		return false
	}
	for key, want := range desired.Tags {
		if got, ok := actual.Tags[key]; !ok || deref(got) != deref(want) {
			return false
		}
	}

	ap, dp := actual.Properties, desired.Properties
	if ap == nil || dp == nil {
		return ap == dp
	}
	if derefBool(ap.Enabled) != derefBool(dp.Enabled) ||
		deref(ap.Description) != deref(dp.Description) ||
		!equalStringSets(ap.Scopes, dp.Scopes) ||
		!equalConditions(ap.Conditions, dp.Conditions) ||
		!hasRemoveAllActionGroups(ap.Actions) ||
		len(ap.Actions) != len(dp.Actions) ||
		deref(scheduleFrom(ap.Schedule).EffectiveFrom) != deref(scheduleFrom(dp.Schedule).EffectiveFrom) ||
		deref(scheduleFrom(ap.Schedule).EffectiveUntil) != deref(scheduleFrom(dp.Schedule).EffectiveUntil) {
		return false
	}
	return true
}

// IsOwnedAPR reports whether the rule was rendered by this controller (as
// opposed to any other alert processing rule that may live in the regional
// resource group).
func IsOwnedAPR(rule armalertprocessingrules.AlertProcessingRule) bool {
	return rule.Tags != nil && strings.EqualFold(deref(rule.Tags[purposeTagKey]), purposeTagValue)
}

// equalConditions compares condition lists order-insensitively: conditions
// are AND-ed, so only the set matters. Values within a condition are OR-ed
// and therefore also compared order-insensitively.
func equalConditions(actual, desired []*armalertprocessingrules.Condition) bool {
	if len(actual) != len(desired) {
		return false
	}
	key := func(c *armalertprocessingrules.Condition) string {
		if c == nil {
			return ""
		}
		values := make([]string, 0, len(c.Values))
		for _, v := range c.Values {
			values = append(values, deref(v))
		}
		sortStrings(values)
		return fmt.Sprintf("%s|%s|%s", deref((*string)(c.Field)), deref((*string)(c.Operator)), strings.Join(values, ","))
	}
	actualKeys := make([]string, 0, len(actual))
	desiredKeys := make([]string, 0, len(desired))
	for _, c := range actual {
		actualKeys = append(actualKeys, key(c))
	}
	for _, c := range desired {
		desiredKeys = append(desiredKeys, key(c))
	}
	sortStrings(actualKeys)
	sortStrings(desiredKeys)
	return strings.Join(actualKeys, ";") == strings.Join(desiredKeys, ";")
}

func hasRemoveAllActionGroups(actions []armalertprocessingrules.ActionClassification) bool {
	for _, action := range actions {
		if _, ok := action.(*armalertprocessingrules.RemoveAllActionGroups); ok {
			return true
		}
	}
	return false
}

func equalStringSets(actual, desired []*string) bool {
	if len(actual) != len(desired) {
		return false
	}
	a := make([]string, 0, len(actual))
	d := make([]string, 0, len(desired))
	for _, v := range actual {
		a = append(a, deref(v))
	}
	for _, v := range desired {
		d = append(d, deref(v))
	}
	sortStrings(a)
	sortStrings(d)
	for i := range a {
		if a[i] != d[i] {
			return false
		}
	}
	return true
}

func scheduleFrom(s *armalertprocessingrules.Schedule) *armalertprocessingrules.Schedule {
	if s == nil {
		return &armalertprocessingrules.Schedule{}
	}
	return s
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefBool(b *bool) bool {
	if b == nil {
		return false
	}
	return *b
}
