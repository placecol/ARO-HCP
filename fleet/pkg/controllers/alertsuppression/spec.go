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
// operator-declared alert suppression desired state (the Suppression member
// of AlertRuleCatalogEntry documents in the regional CosmosDB, written by
// the Admin API) into actual state — ICM alert suppression rules that
// suppress matching alerts at ingestion, so ICM incidents are never
// created while the underlying alerts keep firing and stay visible in
// Azure Monitor.
//
// Every poll interval the controller runs one reconcile pass on a single
// worker. The pass lists three things — the region's Prometheus rule
// groups, each scope's alert rule catalog, and the rendered ICM
// suppression rules — and converges by comparing them in memory, writing
// only what changed: it catalogs newly listed alert rules, retires the
// entries of rules missing upstream for longer than the retirement grace
// period (deleting the rendered actual state first, then the entry with
// the suppression declared on it), renders every entry's declared
// suppression (re-rendering drifted rules, deleting those of cleared or
// ended suppressions), and deletes orphaned rendered rules. A steady-state
// pass therefore costs three listings and no per-item reads.
//
// A suppression is rendered as soon as it is declared, whether or not its
// window has opened: the rendered rules carry the window as their own
// effective time, so ICM enforces both bounds and window transitions need
// no reconcile.
//
// In environments where the ICM suppression rule API is unavailable (dev,
// int, personal), the controller runs against an in-process mock rule
// store (see icm.go); rule management is exercised identically, only the
// actual suppression of alerts is absent — which those environments do not
// produce anyway.
package alertsuppression

import (
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

const (
	// Mechanism identifies the suppression mechanism the controller renders
	// into. The mechanism is an implementation detail hidden from operators;
	// the ICM alert suppression rule API ("icm-asr") is the chosen
	// mechanism.
	Mechanism = "icm-asr"

	// icmRulePriority orders rule evaluation. Rules are evaluated in
	// descending priority; ARO-HCP suppressions must win over any default
	// rules teams manage on the service.
	icmRulePriority = 500

	// asrNamePrefix marks every rule the controller renders. ICM has no
	// resource tags, so the prefix is the controller's ownership marker;
	// the description carries the full per-entry ownership metadata.
	asrNamePrefix = "arohcp-fas-"

	// maxASRNameLength bounds the generated rule names defensively; the
	// ICM API does not document a limit.
	maxASRNameLength = 128

	// maxFilterValuesPerCondition is the number of OR'd values a single
	// ICM rule condition accepts. The ICM ASR API supports only one value
	// per condition, so the controller shards a suppression's filter list
	// across multiple rules — one rule per filter value.
	maxFilterValuesPerCondition = 1

	// ownershipPrefix prefixes the machine-readable ownership segment of
	// every rendered rule's description:
	//
	//	arohcp:alertsuppression:scope=<scope>:alertRule=<alertRuleName> | <human text>
	//
	// Prometheus alert and rule group names cannot contain "|" or
	// newlines, so the first " | " separator reliably terminates the
	// segment.
	ownershipPrefix = "arohcp:alertsuppression:scope="

	// minSuppressionWindow is the ICM API's minimum rule duration: the end
	// time must be at least five minutes after the start time.
	minSuppressionWindow = 5 * time.Minute
)

// WindowEnded reports whether the suppression window has elapsed.
func WindowEnded(now, end time.Time) bool {
	return !now.Before(end)
}

// ASRResourceName computes the deterministic name of the shard'th ICM
// suppression rule rendered for a (scope, alertRuleName) pair:
//
//	arohcp-fas-<kubepodnotready>-<a1b2c3d4>-<hcps>-<0>
func ASRResourceName(scope, alertRuleName string, shard int) string {
	// The slug is the last "/"-separated segment of the alert rule name, or
	// the whole name when it contains no separator.
	alert := alertRuleName[strings.LastIndex(alertRuleName, "/")+1:]
	slug := truncate(strings.ToLower(alert), maxASRNameLength-32-len(asrNamePrefix))
	return fmt.Sprintf("%s%s-%s-%s-%d", asrNamePrefix, slug, documentNameHash(scope, alertRuleName), truncate(strings.ToLower(scope), 12), shard)
}

// ShardFilters shards values into groups of at most
// maxFilterValuesPerCondition elements (one value per ICM condition).
func ShardFilters(filters []string) [][]string {
	if len(filters) == 0 {
		return nil
	}
	size := maxFilterValuesPerCondition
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

func documentNameHash(scope, alertRuleName string) string {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s~%s", strings.ToLower(scope), strings.ToLower(alertRuleName))
	return fmt.Sprintf("%08x", h.Sum32())
}

// ownershipDescription renders the rule description: a machine-readable
// ownership segment followed by the human text. The ownership segment is
// what maps a listed rule back to the catalog entry that owns it (ICM has
// no tags).
func ownershipDescription(scope, alertRuleName, jira, reason string) string {
	return fmt.Sprintf("%s%s:alertRule=%s | ARO HCP alert suppression (jira: %s): %s",
		ownershipPrefix, scope, alertRuleName, jira, reason)
}

// parseOwnership extracts the owning (scope, alertRuleName) from a listed
// rule's description. ok is false for rules the controller did not render.
func parseOwnership(description string) (scope, alertRuleName string, ok bool) {
	segment, _, _ := strings.Cut(description, " | ")
	rest, found := strings.CutPrefix(segment, ownershipPrefix)
	if !found {
		return "", "", false
	}
	var scopeFound bool
	scope, rest, scopeFound = strings.Cut(rest, ":alertRule=")
	if !scopeFound || scope == "" || rest == "" {
		return "", "", false
	}
	return scope, rest, true
}

// DesiredASRules computes the complete set of ICM suppression rules the
// controller renders for a suppression. The ICM ASR API accepts only one
// value per condition, so the suppression's filter list is sharded across
// multiple rules — one rule per filter value. A suppression without
// filters renders a single whole-alert rule.
func DesiredASRules(scope, alertRuleName string, spec *fleetapi.AlertSuppressionSpec, owner Owner) map[string]SuppressionRule {
	shards := ShardFilters(spec.Filters)
	if len(shards) == 0 {
		shards = [][]string{nil}
	}

	rules := make(map[string]SuppressionRule, len(shards))
	for i, shardFilters := range shards {
		rule := RenderSuppressionRule(scope, alertRuleName, spec, owner, shardFilters, i)
		rules[rule.Name] = rule
	}
	return rules
}

// RenderSuppressionRule renders one shard of a suppression into an ICM
// alert suppression rule that suppresses matching alerts at ingestion.
//
// Conditions (ANDed):
//   - the ICM routing ID equals icmRoutingIDTestValue (ARO-HCP-DEV), the
//     hardcoded safety gate that keeps rendered rules from ever matching
//     production alerts while the suppression mechanism is under test, and
//   - the ICM correlation ID starts with the composed match value: the
//     alert rule name itself (whole-alert suppression, matching every
//     instance of the rule) or the alert rule name prepended to the
//     shard's single filter value (e.g. a cluster ID):
//     <alertRuleName>/<filter>.
func RenderSuppressionRule(scope, alertRuleName string, spec *fleetapi.AlertSuppressionSpec, owner Owner, shardFilters []string, shard int) SuppressionRule {
	correlationID := alertRuleName
	if len(shardFilters) > 0 {
		correlationID += "/" + shardFilters[0]
	}

	conditions := []RuleCondition{
		{
			Field:     icmConditionFieldRoutingID,
			Operator:  icmConditionOperatorEquals,
			Value:     []string{icmRoutingIDTestValue},
			ValueType: icmConditionValueTypeRawString,
		},
		{
			Field:     icmConditionFieldCorrelationID,
			Operator:  icmConditionOperatorStartsWith,
			Value:     []string{correlationID},
			ValueType: icmConditionValueTypeRawString,
		},
	}

	return SuppressionRule{
		MatchRaisingLocation: false,
		StartTime:            spec.Start.Time.UTC(),
		EndTime:              spec.End.Time.UTC(),
		Name:                 ASRResourceName(scope, alertRuleName, shard),
		Description:          ownershipDescription(scope, alertRuleName, spec.Jira, spec.Reason),
		Owner:                owner,
		Status:               icmRuleStatusActive,
		Priority:             icmRulePriority,
		TriggerEvents:        []string{icmTriggerEventAlertIngest},
		Conditions:           conditions,
		ActionType:           icmActionTypeSuppress,
		Action:               SuppressionAction{SuppressionMode: icmSuppressionModeSuppress},
	}
}

// ASRConfigHash returns a stable fingerprint of a rule's functional
// configuration, excluding server-populated fields (ID).
//
// Be sure to update TestASRConfigHashCoversEveryRenderedProperty
// if this ever changes!
func ASRConfigHash(rule SuppressionRule) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "matchRaisingLocation=%t\x00", rule.MatchRaisingLocation)
	fmt.Fprintf(h, "startTime=%d\x00", rule.StartTime.UTC().UnixNano())
	fmt.Fprintf(h, "endTime=%d\x00", rule.EndTime.UTC().UnixNano())
	fmt.Fprintf(h, "name=%s\x00", rule.Name)
	fmt.Fprintf(h, "description=%s\x00", rule.Description)
	fmt.Fprintf(h, "owner=%s|%s\x00", rule.Owner.IDType, rule.Owner.ID)
	fmt.Fprintf(h, "status=%s\x00", rule.Status)
	fmt.Fprintf(h, "priority=%d\x00", rule.Priority)
	for _, e := range rule.TriggerEvents {
		fmt.Fprintf(h, "triggerEvent=%s\x00", e)
	}
	for _, c := range rule.Conditions {
		fmt.Fprintf(h, "condition=%s|%s|%s", c.Field, c.Operator, c.ValueType)
		for _, v := range c.Value {
			fmt.Fprintf(h, "|%s", v)
		}
		h.Write([]byte{0})
	}
	fmt.Fprintf(h, "actionType=%s\x00", rule.ActionType)
	fmt.Fprintf(h, "suppressionMode=%s\x00", rule.Action.SuppressionMode)
	return fmt.Sprintf("%016x", h.Sum64())
}

// IsOwnedASR reports whether the rule was rendered by this controller.
func IsOwnedASR(rule SuppressionRule) bool {
	return strings.HasPrefix(rule.Name, asrNamePrefix)
}

// ValidateSuppressionWindow reports whether the declared window satisfies
// the ICM API's minimum rule duration.
func ValidateSuppressionWindow(spec *fleetapi.AlertSuppressionSpec) bool {
	return spec.End.Time.Sub(spec.Start.Time) >= minSuppressionWindow
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
