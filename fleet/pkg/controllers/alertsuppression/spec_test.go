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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

func TestWindowEnded(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	require.False(t, WindowEnded(now, now.Add(time.Hour)), "an open or scheduled window has not ended")
	require.True(t, WindowEnded(now, now), "the end boundary is excluded from the window")
	require.True(t, WindowEnded(now, now.Add(-time.Hour)), "after end")
}

func TestShardFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		filters []string
		want    [][]string
	}{
		{
			name:    "empty filter list yields no shards",
			filters: nil,
			want:    nil,
		},
		{
			name:    "one filter per shard",
			filters: []string{"a", "b"},
			want:    [][]string{{"a"}, {"b"}},
		},
		{
			name:    "shards preserve order and content",
			filters: []string{"1", "2", "3"},
			want:    [][]string{{"1"}, {"2"}, {"3"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, ShardFilters(tt.filters))
		})
	}
}

func TestASRResourceName(t *testing.T) {
	t.Parallel()

	name := ASRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 0)

	// The prefix marks the rule as controller-owned (ICM has no tags), the
	// slug makes it recognizable, the hash disambiguates, and the scope and
	// shard index complete the identity.
	require.True(t, strings.HasPrefix(name, asrNamePrefix), "name %q should start with the ownership prefix", name)
	require.True(t, strings.Contains(name, "-kubepodnotready-"), "name %q should contain the alert slug", name)
	require.True(t, strings.HasSuffix(name, "-hcps-0"), "name %q should end with scope and shard", name)

	// Names are deterministic and differ per shard, scope, and rule.
	require.Equal(t, name, ASRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 0))
	require.NotEqual(t, name, ASRResourceName("hcps", "kubernetes-apps/KubePodNotReady", 1))
	require.NotEqual(t, name, ASRResourceName("services", "kubernetes-apps/KubePodNotReady", 0))
	require.NotEqual(t, name, ASRResourceName("hcps", "kubernetes-apps/KubeDeploymentNotReady", 0))

	// The same alert name in two rule groups must not collide.
	a := ASRResourceName("hcps", "group-one/ClusterDown", 0)
	b := ASRResourceName("hcps", "group-two/ClusterDown", 0)
	require.NotEqual(t, a, b, "same alert name in different groups must produce distinct rules")

	// Alert rule names with zero or multiple separators are supported; the
	// slug is the last segment, or the whole name when there is none.
	require.Contains(t, ASRResourceName("hcps", "ClusterDown", 0), "-clusterdown-",
		"a name without a separator uses the whole name as the slug")
	require.Contains(t, ASRResourceName("hcps", "group/one/ClusterDown", 0), "-clusterdown-",
		"a name with multiple separators uses the last segment as the slug")
	require.NotEqual(t,
		ASRResourceName("hcps", "group/one/ClusterDown", 0),
		ASRResourceName("hcps", "group/two/ClusterDown", 0),
		"the same last segment under different prefixes must produce distinct rules")

	// Very long alert names stay bounded.
	long := strings.Repeat("A", 300)
	require.LessOrEqual(t, len(ASRResourceName("services", "grp/"+long, 99)), maxASRNameLength)
}

const (
	testScopeName     = "hcps"
	testAlertRuleName = "kubernetes-apps/KubePodNotReady"
)

var testOwner = Owner{IDType: icmOwnerIDTypeServiceID, ID: "12345"}

func testSuppression() *fleetapi.AlertSuppressionSpec {
	return &fleetapi.AlertSuppressionSpec{
		Filters: []string{"ocm-cluster-one", "ocm-cluster-two"},
		Jira:    "ARO-1234",
		Reason:  "Noisy customer during known-issue investigation",
		Start:   metav1.Time{Time: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)},
		End:     metav1.Time{Time: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	}
}

func TestRenderSuppressionRule(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	rule := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, suppression.Filters[:1], 0)

	require.Equal(t, ASRResourceName(testScopeName, testAlertRuleName, 0), rule.Name)
	require.Equal(t, testOwner, rule.Owner)
	require.Equal(t, icmRuleStatusActive, rule.Status)
	require.Equal(t, icmRulePriority, rule.Priority)
	require.False(t, rule.MatchRaisingLocation)
	require.Equal(t, []string{icmTriggerEventAlertIngest}, rule.TriggerEvents)
	require.Equal(t, icmActionTypeSuppress, rule.ActionType)
	require.Equal(t, icmSuppressionModeSuppress, rule.Action.SuppressionMode)

	// The description carries the ownership segment and the human text.
	require.Equal(t,
		ownershipDescription(testScopeName, testAlertRuleName, suppression.Jira, suppression.Reason),
		rule.Description)
	scope, alertRule, ok := parseOwnership(rule.Description)
	require.True(t, ok)
	require.Equal(t, testScopeName, scope)
	require.Equal(t, testAlertRuleName, alertRule)

	// Conditions: the routing ID gate, and the correlation ID match.
	require.Len(t, rule.Conditions, 2)
	require.Equal(t, icmConditionFieldRoutingID, rule.Conditions[0].Field)
	require.Equal(t, icmConditionOperatorEquals, rule.Conditions[0].Operator)
	require.Equal(t, icmConditionValueTypeRawString, rule.Conditions[0].ValueType)
	require.Equal(t, []string{icmRoutingIDTestValue}, rule.Conditions[0].Value,
		"every rule carries the hardcoded routing ID gate")
	require.Equal(t, icmConditionFieldCorrelationID, rule.Conditions[1].Field)
	require.Equal(t, icmConditionOperatorStartsWith, rule.Conditions[1].Operator)
	require.Equal(t, icmConditionValueTypeRawString, rule.Conditions[1].ValueType)
	require.Equal(t, []string{testAlertRuleName + "/ocm-cluster-one"}, rule.Conditions[1].Value,
		"the match value composes the alert rule name with the shard's single filter")

	// The window is carried as the rule's own effective time so ICM
	// enforces both bounds.
	require.True(t, rule.StartTime.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)))
	require.True(t, rule.EndTime.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
}

func TestRenderSuppressionRuleWholeAlert(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	suppression.Filters = nil

	rule := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, nil, 0)

	// Whole-alert suppression keeps both conditions; the correlation ID
	// match value is the bare alert rule name, matching every instance of
	// the rule.
	require.Len(t, rule.Conditions, 2)
	require.Equal(t, []string{testAlertRuleName}, rule.Conditions[1].Value)
}

func TestDesiredASRules(t *testing.T) {
	t.Parallel()

	t.Run("whole alert renders a single rule", func(t *testing.T) {
		t.Parallel()
		suppression := testSuppression()
		suppression.Filters = nil

		rules := DesiredASRules(testScopeName, testAlertRuleName, suppression, testOwner)
		require.Len(t, rules, 1)
	})

	t.Run("each filter renders its own rule", func(t *testing.T) {
		t.Parallel()
		suppression := testSuppression()
		suppression.Filters = []string{"c1", "c2", "c3", "c4", "c5", "c6"}

		rules := DesiredASRules(testScopeName, testAlertRuleName, suppression, testOwner)
		require.Len(t, rules, 6, "the ICM ASR API accepts one value per condition, so six filters shard across six rules")

		for i, filter := range suppression.Filters {
			rule := rules[ASRResourceName("hcps", "kubernetes-apps/KubePodNotReady", i)]
			require.NotNil(t, rule)
			require.Equal(t, []string{testAlertRuleName + "/" + filter}, rule.Conditions[1].Value)
		}
	})
}

func TestASRConfigHash(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	render := func(s *fleetapi.AlertSuppressionSpec, filters ...string) SuppressionRule {
		suppression := s.DeepCopy()
		suppression.Filters = filters
		shard := []string(nil)
		if len(filters) > 0 {
			shard = filters[:1]
		}
		return RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, shard, 0)
	}
	desired := render(suppression, suppression.Filters...)

	// mutated returns a copy of testSuppression with one field changed.
	mutated := func(f func(*fleetapi.AlertSuppressionSpec)) *fleetapi.AlertSuppressionSpec {
		s := testSuppression()
		f(s)
		return s
	}

	t.Run("a deterministic config hash can be calculated for a rendered rule", func(t *testing.T) {
		t.Parallel()
		desiredHash := ASRConfigHash(desired)
		require.NotEmpty(t, desiredHash)
		require.Equal(t, desiredHash, ASRConfigHash(desired))
	})

	t.Run("a server-populated ID does not change the hash", func(t *testing.T) {
		t.Parallel()
		actual := render(suppression, suppression.Filters...)
		actual.ID = "4242"
		require.Equal(t, ASRConfigHash(desired), ASRConfigHash(actual))
	})

	t.Run("reordered filter values change the hash", func(t *testing.T) {
		t.Parallel()
		reordered := render(suppression, "ocm-cluster-two", "ocm-cluster-one")
		require.NotEqual(t, ASRConfigHash(desired), ASRConfigHash(reordered))
	})

	t.Run("a changed window changes the hash", func(t *testing.T) {
		t.Parallel()
		changed := render(mutated(func(s *fleetapi.AlertSuppressionSpec) {
			s.End = metav1.Time{Time: s.End.Add(24 * time.Hour)}
		}), suppression.Filters...)
		require.NotEqual(t, ASRConfigHash(desired), ASRConfigHash(changed))
	})

	t.Run("changed filters change the hash", func(t *testing.T) {
		t.Parallel()
		changed := render(suppression, "ocm-cluster-two")
		require.NotEqual(t, ASRConfigHash(desired), ASRConfigHash(changed))
	})

	t.Run("a different owner changes the hash", func(t *testing.T) {
		t.Parallel()
		changed := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, Owner{IDType: icmOwnerIDTypeServiceID, ID: "99999"}, suppression.Filters[:1], 0)
		require.NotEqual(t, ASRConfigHash(desired), ASRConfigHash(changed))
	})

	t.Run("a changed jira or reason changes the hash", func(t *testing.T) {
		t.Parallel()
		changedJira := render(mutated(func(s *fleetapi.AlertSuppressionSpec) { s.Jira = "ARO-9999" }), suppression.Filters...)
		changedReason := render(mutated(func(s *fleetapi.AlertSuppressionSpec) { s.Reason = "different reason" }), suppression.Filters...)
		require.NotEqual(t, ASRConfigHash(desired), ASRConfigHash(changedJira))
		require.NotEqual(t, ASRConfigHash(desired), ASRConfigHash(changedReason))
	})
}

// TestASRConfigHashCoversEveryRenderedProperty ensures that every property
// that should impact the config hash does change the hash.
func TestASRConfigHashCoversEveryRenderedProperty(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()

	mutations := map[string]func(rule *SuppressionRule){
		"matchRaisingLocation": func(rule *SuppressionRule) { rule.MatchRaisingLocation = true },
		"startTime":            func(rule *SuppressionRule) { rule.StartTime = rule.StartTime.Add(time.Hour) },
		"endTime":              func(rule *SuppressionRule) { rule.EndTime = rule.EndTime.Add(time.Hour) },
		"name":                 func(rule *SuppressionRule) { rule.Name = "changed" },
		"description":          func(rule *SuppressionRule) { rule.Description = "changed" },
		"owner":                func(rule *SuppressionRule) { rule.Owner = Owner{IDType: icmOwnerIDTypeServiceID, ID: "99999"} },
		"status":               func(rule *SuppressionRule) { rule.Status = "Disabled" },
		"priority":             func(rule *SuppressionRule) { rule.Priority++ },
		"triggerEvents":        func(rule *SuppressionRule) { rule.TriggerEvents = nil },
		"condition field":      func(rule *SuppressionRule) { rule.Conditions[0].Field = "incident.Environment" },
		"condition operator":   func(rule *SuppressionRule) { rule.Conditions[0].Operator = "NotEquals" },
		"condition value":      func(rule *SuppressionRule) { rule.Conditions[0].Value = []string{"other-rule"} },
		"condition valueType":  func(rule *SuppressionRule) { rule.Conditions[0].ValueType = "raw.Number" },
		"condition removed":    func(rule *SuppressionRule) { rule.Conditions = rule.Conditions[1:] },
		"filter value": func(rule *SuppressionRule) {
			rule.Conditions[1].Value = []string{testAlertRuleName + "/ocm-cluster-nine"}
		},
		"filter operator": func(rule *SuppressionRule) { rule.Conditions[1].Operator = icmConditionOperatorEquals },
		"actionType":      func(rule *SuppressionRule) { rule.ActionType = "changed" },
		"suppressionMode": func(rule *SuppressionRule) { rule.Action.SuppressionMode = "DoNotSuppress" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, suppression.Filters[:1], 0)
			mutatedRule := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, suppression.Filters[:1], 0)
			mutate(&mutatedRule)
			require.NotEqual(t, ASRConfigHash(base), ASRConfigHash(mutatedRule),
				"mutating %q did not change the hash; ASRConfigHash is missing it", name)
		})
	}
}

func TestIsOwnedASR(t *testing.T) {
	t.Parallel()

	suppression := testSuppression()
	owned := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, nil, 0)
	require.True(t, IsOwnedASR(owned))

	require.False(t, IsOwnedASR(SuppressionRule{Name: "someone-elses-rule"}), "rules without the controller's name prefix are not adopted")
	require.False(t, IsOwnedASR(SuppressionRule{}), "empty rules are not adopted")
}

func TestParseOwnership(t *testing.T) {
	t.Parallel()

	t.Run("a rendered description round-trips", func(t *testing.T) {
		t.Parallel()
		suppression := testSuppression()
		rule := RenderSuppressionRule(testScopeName, testAlertRuleName, suppression, testOwner, nil, 0)
		scope, alertRule, ok := parseOwnership(rule.Description)
		require.True(t, ok)
		require.Equal(t, testScopeName, scope)
		require.Equal(t, testAlertRuleName, alertRule)
	})

	t.Run("foreign descriptions are rejected", func(t *testing.T) {
		t.Parallel()
		for _, description := range []string{
			"",
			"someone else's rule",
			ownershipPrefix,
			ownershipPrefix + "hcps",
			ownershipPrefix + "hcps:alertRule=",
		} {
			_, _, ok := parseOwnership(description)
			require.False(t, ok, "description %q must not parse as owned", description)
		}
	})
}

func TestValidateSuppressionWindow(t *testing.T) {
	t.Parallel()

	spec := &fleetapi.AlertSuppressionSpec{
		Start: metav1.Time{Time: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)},
		End:   metav1.Time{Time: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)},
	}
	require.False(t, ValidateSuppressionWindow(spec), "a zero-length window is shorter than the ICM minimum")

	spec.End = metav1.Time{Time: spec.Start.Add(minSuppressionWindow)}
	require.True(t, ValidateSuppressionWindow(spec), "a five-minute window satisfies the ICM minimum")

	spec.End = metav1.Time{Time: spec.Start.Add(minSuppressionWindow - time.Second)}
	require.False(t, ValidateSuppressionWindow(spec), "just under five minutes is rejected")
}

func TestDocumentNameHash(t *testing.T) {
	t.Parallel()

	// The hash is over the lowercased identity, so case differences in the
	// alert rule name do not produce different rules for the same document.
	require.Equal(t,
		documentNameHash("hcps", "kubernetes-apps/KubePodNotReady"),
		documentNameHash("HCPS", "kubernetes-apps/kubepodnotready"))
	require.NotEqual(t,
		documentNameHash("hcps", "kubernetes-apps/KubePodNotReady"),
		documentNameHash("services", "kubernetes-apps/KubePodNotReady"))
	require.Len(t, documentNameHash("hcps", "kubernetes-apps/KubePodNotReady"), 8)
}
