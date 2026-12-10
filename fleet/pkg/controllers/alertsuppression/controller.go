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
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	fleetcontrollers "github.com/Azure/ARO-HCP/fleet/pkg/controllers/base"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	AlertSuppressionControllerName = "AlertSuppressionController"
	defaultPollInterval            = 30 * time.Second
	defaultRetireAfter             = 2 * time.Hour

	// reconcileKey is the single workqueue key: every reconcile is a full
	// pass, and the workqueue deduplicates the key while a pass is in
	// flight, so passes never overlap.
	reconcileKey = "reconcile"
)

type Config struct {
	// PollInterval is how often the controller reconciles. Defaults to
	// defaultPollInterval when unset.
	PollInterval time.Duration

	// RetireAfter is how long an alert rule must be missing upstream
	// before its catalog entry — and the suppression declared on it — is
	// retired. The grace period keeps a deployment that briefly removes a
	// rule (a rename, a move between groups) from destroying operator
	// suppressions. Defaults to defaultRetireAfter when unset.
	RetireAfter time.Duration

	// Scopes maps a scope name (e.g. "hcps", "services") to the Azure
	// Monitor Workspace resource ID whose alerts the scope covers. Alert
	// rules are cataloged per scope, and a rendered alert processing rule is
	// scoped to the workspace of its suppression's scope.
	Scopes map[string]string

	// PromRuleGroupRG is the regional resource group hosting the
	// Prometheus rule groups, the alert rule catalog's source. The
	// controller only reads from it (Monitoring Reader).
	PromRuleGroupRG string

	// AprRG is the dedicated resource group where the controller
	// renders alert processing rules (actual state). Keeping these resources
	// out of the shared regional resource group limits the blast radius of
	// the controller's write grant (Monitoring Contributor) to the
	// resources it owns.
	AprRG string
}

// Controller periodically reconciles operator-declared alert suppression
// desired state into actual state. It is leader-elected (one replica owns
// the lease) and runs a single worker.
type Controller struct {
	name         string
	pollInterval time.Duration
	retireAfter  time.Duration

	fleetDBClient fleetcosmosstorage.FleetDBClient

	// scopes is the sorted, immutable copy of Config.Scopes.
	scopes []scopeConfig

	promRuleGroupRG string
	aprRG           string
	subscription    string

	aprClient      *armAPRClient
	promRuleGroups promRuleGroupLister
	azureCred      azcore.TokenCredential
	azureOpts      *policy.ClientOptions

	clock clock.PassiveClock
	queue workqueue.TypedRateLimitingInterface[string]
}

// scopeConfig pairs one configured scope with its Azure Monitor Workspace.
type scopeConfig struct {
	name          string
	amwResourceID string
}

func (s scopeConfig) amwSubscription() string {
	parsed, err := azcorearm.ParseResourceID(s.amwResourceID)
	if err != nil {
		return ""
	}
	return parsed.SubscriptionID
}

// NewController creates the alert suppression controller. When config is
// empty (no scopes, no resource group) the controller is a no-op and Run
// returns immediately, which keeps the controller unconditionally
// registered.
func NewController(
	config Config,
	fleetDBClient fleetcosmosstorage.FleetDBClient,
	credential azcore.TokenCredential,
	clientOptions *policy.ClientOptions,
) (*Controller, error) {
	if len(config.Scopes) == 0 && config.PromRuleGroupRG == "" && config.AprRG == "" {
		return &Controller{
			name:          AlertSuppressionControllerName,
			fleetDBClient: fleetDBClient,
			clock:         clock.RealClock{},
		}, nil
	}

	if len(config.Scopes) == 0 {
		return nil, fmt.Errorf("alert suppression requires at least one scope=<azure monitor workspace resource ID>")
	}
	if config.PromRuleGroupRG == "" {
		return nil, fmt.Errorf("alert suppression requires a Prometheus rule groups resource group")
	}
	if config.AprRG == "" {
		return nil, fmt.Errorf("alert suppression requires a dedicated alert processing rules resource group")
	}
	if clientOptions == nil {
		clientOptions = &policy.ClientOptions{}
	}

	scopes, subscription, err := normalizeScopes(config.Scopes)
	if err != nil {
		return nil, err
	}

	apr, err := newArmAPRClient(subscription, credential, clientOptions)
	if err != nil {
		return nil, err
	}
	ruleGroups, err := newArmPromRuleGroupLister(subscription, credential, clientOptions)
	if err != nil {
		return nil, err
	}

	pollInterval := config.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	retireAfter := config.RetireAfter
	if retireAfter <= 0 {
		retireAfter = defaultRetireAfter
	}

	return &Controller{
		name:            AlertSuppressionControllerName,
		pollInterval:    pollInterval,
		retireAfter:     retireAfter,
		fleetDBClient:   fleetDBClient,
		scopes:          scopes,
		promRuleGroupRG: config.PromRuleGroupRG,
		aprRG:           config.AprRG,
		subscription:    subscription,
		aprClient:       apr,
		promRuleGroups:  ruleGroups,
		azureCred:       credential,
		azureOpts:       clientOptions,
		clock:           clock.RealClock{},
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{
				Name: AlertSuppressionControllerName,
			},
		),
	}, nil
}

// normalizeScopes validates the scope map, canonicalizes the workspace
// resource IDs, sorts the result by scope name for deterministic
// reconciliation, and derives the regional subscription from the workspace
// resource IDs (they must all live in one subscription).
func normalizeScopes(scopeMap map[string]string) ([]scopeConfig, string, error) {
	if len(scopeMap) == 0 {
		return nil, "", fmt.Errorf("at least one alert suppression scope is required")
	}
	scopes := make([]scopeConfig, 0, len(scopeMap))
	for name, amwResourceID := range scopeMap {
		parsed, err := azcorearm.ParseResourceID(amwResourceID)
		if err != nil {
			return nil, "", fmt.Errorf("alert suppression scope %q: %q is not a valid ARM resource ID: %w", name, amwResourceID, err)
		}
		if !strings.EqualFold(parsed.ResourceType.String(), "microsoft.monitor/accounts") {
			return nil, "", fmt.Errorf("alert suppression scope %q: %q is not an Azure Monitor Workspace resource ID", name, amwResourceID)
		}
		scopes = append(scopes, scopeConfig{name: name, amwResourceID: parsed.String()})
	}
	// Sort by scope name; the map iteration order is random.
	for i := range scopes {
		for j := i + 1; j < len(scopes); j++ {
			if scopes[i].name > scopes[j].name {
				scopes[i], scopes[j] = scopes[j], scopes[i]
			}
		}
	}
	subscription := scopes[0].amwSubscription()
	for _, s := range scopes[1:] {
		if s.amwSubscription() != subscription {
			return nil, "", fmt.Errorf("alert suppression scopes must share one subscription")
		}
	}
	return scopes, subscription, nil
}

// Run starts the controller. It blocks until the context is cancelled.
func (c *Controller) Run(ctx context.Context) {
	defer utilruntime.HandleCrash()

	ctx = utils.ContextWithControllerName(ctx, c.name)
	logger := utils.LoggerFromContext(ctx)
	logger = logger.WithValues(utils.LogValues{}.AddControllerName(c.name)...)
	ctx = utils.ContextWithLogger(ctx, logger)

	if !c.enabled() {
		logger.Info("Alert suppression is not configured, controller will not run")
		return
	}

	logger.Info("Starting",
		"pollInterval", c.pollInterval,
		"retireAfter", c.retireAfter,
		"promRuleGroupRG", c.promRuleGroupRG,
		"aprRG", c.aprRG,
		"scopes", len(c.scopes),
	)

	defer c.queue.ShutDown()

	go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	// The timer slides in an immediate first run (true), so a freshly
	// started controller reconciles once before settling into the
	// periodic cadence.
	go wait.JitterUntilWithContext(ctx, func(ctx context.Context) { c.queue.Add(reconcileKey) }, c.pollInterval, 0.1, true)

	logger.Info("Started workers")

	<-ctx.Done()
	logger.Info("Shutting down")
}

func (c *Controller) enabled() bool {
	return c.queue != nil
}

func (c *Controller) runWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)

	fleetcontrollers.ReconcileTotal.WithLabelValues(c.name).Inc()
	err := c.syncOnce(ctx, key)
	if err == nil {
		c.queue.Forget(key)
		return true
	}

	utilruntime.HandleErrorWithContext(ctx, err, "Error syncing; requeuing for later retry", "objectReference", key)
	c.queue.AddRateLimited(key)

	return true
}

// syncOnce runs one full reconcile pass (see reconcile).
func (c *Controller) syncOnce(ctx context.Context, _ string) error {
	logger := utils.LoggerFromContext(ctx)
	return c.runTask(taskReconcile, func() error {
		return recoverPanic(ctx, func() error {
			return c.reconcile(ctx, logger)
		})
	})
}

var errRecoveredPanic = errors.New("recovered from panic")

// recoverPanic runs fn and converts a panic on this goroutine into an error,
// so a bug in this controller fails the pass (and is retried) instead of
// crashing the fleet controller-manager and every controller in it. The
// registered panic handlers still run, so the panic is logged and counted in
// panic_total (FleetControllerPanic).
func recoverPanic(ctx context.Context, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			for _, handler := range utilruntime.PanicHandlers {
				handler(ctx, r)
			}
			err = fmt.Errorf("%w: %v\n%s", errRecoveredPanic, r, debug.Stack())
		}
	}()
	return fn()
}

func (c *Controller) runTask(task string, fn func() error) error {
	start := c.clock.Now()
	err := fn()

	outcome := taskResultSuccess
	if err != nil {
		outcome = taskResultError
		reconcileErrors.WithLabelValues(task, errorClass(err)).Inc()
	}
	reconcileTotal.WithLabelValues(task, outcome).Inc()
	reconcileDuration.WithLabelValues(task).Observe(c.clock.Since(start).Seconds())

	return err
}

// passCounters accumulates a reconcile pass's gauge contributions.
type passCounters struct {
	// present tracks the names of the controller's alert processing rules
	// that exist in the resource group: seeded from the pass's listing and
	// kept current as rules are created and deleted. Its size is what the
	// per-subscription cap is measured against.
	present map[string]struct{}
	// stuck counts rendered rules that could not be deleted.
	stuck int
}

func (p *passCounters) created(name string) { p.present[name] = struct{}{} }
func (p *passCounters) deleted(name string) { delete(p.present, name) }

func (p *passCounters) publish(c *Controller) {
	actualRules.WithLabelValues(Mechanism, c.subscription).Set(float64(len(p.present)))
	stuckRules.WithLabelValues(Mechanism, c.subscription).Set(float64(p.stuck))
}

// upstreamRules is the alert rule set listed from the region's Prometheus
// rule groups for one scope, keyed by the lowercased alert rule name (the
// catalog entry identity is case-insensitive) with the canonical name as
// the value.
type upstreamRules map[string]string

// renderState is one pass's view of the controller's rendered alert
// processing rules: every owned rule listed from the resource group, and
// the names claimed by a surviving catalog entry so far (everything else
// is an orphan).
type renderState struct {
	actual  map[string]armalertprocessingrules.AlertProcessingRule
	claimed map[string]struct{}
}

func (s *renderState) claim(names ...string) {
	for _, name := range names {
		s.claimed[name] = struct{}{}
	}
}

// reconcile is the controller's single reconcile pass. It lists the
// region's Prometheus rule groups, each scope's alert rule catalog, and the
// rendered alert processing rules, then converges by comparing them in
// memory, writing only what changed:
//
//   - catalog entries are created for newly listed alert rules,
//   - entries whose alert rule has been missing upstream for the
//     retirement grace period are retired (rendered rules deleted first,
//     then the entry with the suppression declared on it),
//   - every other entry is converged: its declared suppression is
//     rendered (or re-rendered when drifted, deleted when cleared or
//     ended),
//   - rendered rules no surviving entry claims are deleted as orphans.
//
// A failed rule group listing aborts the pass before anything is acted on.
func (c *Controller) reconcile(ctx context.Context, logger logr.Logger) error {
	now := c.clock.Now()

	groups, err := c.promRuleGroups.listByResourceGroup(ctx, c.promRuleGroupRG)
	if err != nil {
		return fmt.Errorf("listing prometheus rule groups: %w", err)
	}
	upstream, uncertainGroups := c.upstreamAlertRules(logger, groups)
	for _, scope := range c.scopes {
		catalogRules.WithLabelValues(scope.name).Set(float64(len(upstream[scope.name])))
	}

	var errs []error
	catalogs := make(map[string][]*fleetapi.AlertRuleCatalogEntry, len(c.scopes))
	for _, scope := range c.scopes {
		entries, err := c.catalogEntries(ctx, scope.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		catalogs[scope.name] = entries
		errs = append(errs, c.catalogNewRules(ctx, logger, scope.name, entries, upstream[scope.name])...)
	}

	aprs, err := c.aprClient.listByResourceGroup(ctx, c.aprRG)
	if err != nil {
		errs = append(errs, fmt.Errorf("listing alert processing rules: %w", err))
		return errors.Join(errs...)
	}
	state := &renderState{
		actual:  make(map[string]armalertprocessingrules.AlertProcessingRule),
		claimed: make(map[string]struct{}),
	}
	counters := &passCounters{present: make(map[string]struct{})}
	for _, rule := range aprs {
		if rule.Name != nil && IsOwnedAPR(rule) {
			state.actual[*rule.Name] = rule
			counters.created(*rule.Name)
		}
	}

	for _, scope := range c.scopes {
		entries, listed := catalogs[scope.name]
		if !listed {
			continue
		}
		rules := upstream[scope.name]
		// Empty-listing guard: a listing without a single alert rule for a
		// scope that has catalog entries is far more likely a bad listing
		// (RBAC change, misconfigured resource group) than every rule being
		// removed, so retirement is skipped for the scope this pass.
		canRetire := len(rules) > 0
		if !canRetire && len(entries) > 0 {
			logger.Info("No alert rules listed for the scope; skipping retirement this pass",
				"scope", scope.name, "catalogEntries", len(entries))
		}

		for _, entry := range entries {
			if err := validateCatalogEntry(scope.name, entry); err != nil {
				// Never act on a document whose identity does not hold up:
				// leave its rendered rules alone (their own schedule still
				// expires them) rather than treat them as orphans.
				logger.Error(err, "Skipping malformed catalog entry", "scope", scope.name, "resourceID", entry.ResourceID.String())
				state.claim(entry.Status.RenderedAPRs...)
				continue
			}
			_, present := rules[strings.ToLower(entry.Status.AlertRuleName)]
			if !present && isUncertain(entry.Status.AlertRuleName, uncertainGroups) {
				present = true // its group could not be attributed to a scope this pass
			}

			missingSince := entry.Status.MissingSince
			switch {
			case present:
				missingSince = nil
			case !canRetire:
				// Leave the absence record untouched until the listing is
				// trustworthy again.
			case missingSince == nil:
				missingSince = &metav1.Time{Time: now}
				logger.Info("Alert rule missing upstream, retiring after the grace period unless it returns",
					"scope", scope.name, "alertRuleName", entry.Status.AlertRuleName, "retireAfter", c.retireAfter)
			case now.Sub(missingSince.Time) >= c.retireAfter:
				if err := c.retireEntry(ctx, logger, entry, state, counters); err != nil {
					errs = append(errs, fmt.Errorf("retiring catalog entry %q: %w", entry.ResourceID.String(), err))
				}
				continue
			}

			state.claim(entry.Status.RenderedAPRs...)
			if err := c.convergeEntry(ctx, logger, entry, missingSince, state, counters); err != nil {
				errs = append(errs, fmt.Errorf("reconciling catalog entry %q: %w", entry.ResourceID.String(), err))
			}
		}
	}

	errs = append(errs, c.removeOrphanAPRs(ctx, logger, state, catalogs, counters)...)
	counters.publish(c)
	return errors.Join(errs...)
}

// upstreamAlertRules attributes the listed rule groups' alert rules to the
// configured scopes. Groups not scoped to a configured workspace are
// skipped. Groups whose scopes match several configured workspaces cannot
// be attributed; their names are returned as uncertain so the entries of
// their rules are treated as present rather than missing.
//
// Disabled groups and rules are explicitly included, so that suppressions
// are not removed for temporarily disabled rules.
func (c *Controller) upstreamAlertRules(logger logr.Logger, groups []armprometheusrulegroups.PrometheusRuleGroupResource) (map[string]upstreamRules, map[string]struct{}) {
	upstream := make(map[string]upstreamRules, len(c.scopes))
	uncertain := make(map[string]struct{})
	for i := range groups {
		group := &groups[i]
		if group.Name == nil || group.Properties == nil {
			continue
		}
		scope, err := c.scopeForRuleGroup(*group)
		if err != nil {
			logger.Error(err, "Skipping rule group whose scopes match multiple configured workspaces")
			uncertain[strings.ToLower(*group.Name)] = struct{}{}
			continue
		}
		if scope == "" {
			logger.V(1).Info("The group is not scoped to one of the configured workspaces, skipping", "ruleGroup", *group.Name)
			continue
		}
		if upstream[scope] == nil {
			upstream[scope] = upstreamRules{}
		}
		for _, rule := range group.Properties.Rules {
			if rule == nil || rule.Alert == nil || *rule.Alert == "" {
				continue // recording rule
			}
			alertRuleName := *group.Name + "/" + *rule.Alert
			upstream[scope][strings.ToLower(alertRuleName)] = alertRuleName
		}
	}
	return upstream, uncertain
}

// isUncertain reports whether the alert rule belongs to a rule group that
// could not be attributed to a scope this pass.
func isUncertain(alertRuleName string, uncertainGroups map[string]struct{}) bool {
	groupName, _, _ := strings.Cut(alertRuleName, "/")
	_, ok := uncertainGroups[strings.ToLower(groupName)]
	return ok
}

// validateCatalogEntry checks that a listed catalog entry's stored identity is
// consistent with the scope it was listed under and with its own resource ID.
// Every later step (storage calls keyed by Status.Scope, rendered rule names
// and conditions keyed by Status.AlertRuleName) relies on this.
func validateCatalogEntry(scope string, entry *fleetapi.AlertRuleCatalogEntry) error {
	if entry.Status.Scope != scope {
		return fmt.Errorf("catalog entry scope %q does not match the listed scope %q", entry.Status.Scope, scope)
	}
	want, err := fleetapihelpers.ToAlertRuleCatalogEntryResourceIDString(scope, entry.Status.AlertRuleName)
	if err != nil {
		return fmt.Errorf("catalog entry has an invalid identity: %w", err)
	}
	if !strings.EqualFold(want, entry.ResourceID.String()) {
		return fmt.Errorf("catalog entry identity %q does not match its resource ID", want)
	}
	return nil
}

// catalogNewRules creates the catalog entries of listed alert rules the
// scope's catalog does not hold yet. A conflict means the entry exists
// after all — another writer won a race, or a just-retired entry's
// soft-deleted document has not expired yet — and is retried next pass.
func (c *Controller) catalogNewRules(ctx context.Context, logger logr.Logger, scope string, entries []*fleetapi.AlertRuleCatalogEntry, rules upstreamRules) []error {
	cataloged := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		cataloged[strings.ToLower(entry.Status.AlertRuleName)] = struct{}{}
	}
	var errs []error
	for key, alertRuleName := range rules {
		if _, ok := cataloged[key]; ok {
			continue
		}
		entry, err := fleetcosmosstorage.NewAlertRuleCatalogEntry(scope, alertRuleName)
		if err != nil {
			// The name comes from upstream and cannot be encoded as a
			// catalog entry; it stays unsuppressible. This is not a
			// transient failure, so it does not fail the pass.
			logger.Error(err, "Skipping alert rule that cannot be cataloged", "scope", scope, "alertRuleName", alertRuleName)
			continue
		}
		_, err = c.fleetDBClient.AlertRuleCatalogEntries(scope).Create(ctx, entry, nil)
		switch {
		case err == nil:
			logger.Info("Cataloged alert rule", "scope", scope, "alertRuleName", alertRuleName)
		case cosmosstorageutils.IsConflictError(err):
			logger.V(1).Info("Catalog entry already exists, retrying next pass", "scope", scope, "alertRuleName", alertRuleName)
		default:
			errs = append(errs, fmt.Errorf("cataloging alert rule %q in scope %q: %w", alertRuleName, scope, utils.TrackError(err)))
		}
	}
	return errs
}

// catalogEntries lists the catalog entries of one scope. The whole catalog
// (bounded by the region's alert rule count) is read before any entry is
// acted on, so no query stays open across the per-entry Azure calls.
func (c *Controller) catalogEntries(ctx context.Context, scope string) ([]*fleetapi.AlertRuleCatalogEntry, error) {
	iterator, err := c.fleetDBClient.AlertRuleCatalogEntries(scope).List(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("listing catalog entries for scope %q: %w", scope, utils.TrackError(err))
	}
	var entries []*fleetapi.AlertRuleCatalogEntry
	for _, entry := range iterator.Items(ctx) {
		if entry != nil && entry.ResourceID != nil {
			entries = append(entries, entry)
		}
	}
	if err := iterator.GetError(); err != nil {
		return nil, fmt.Errorf("listing catalog entries for scope %q: %w", scope, utils.TrackError(err))
	}
	return entries, nil
}

// retireEntry runs the retirement sequence for one alert rule missing
// upstream past the grace period: the rendered actual state is deleted
// first, then the catalog entry — which retires the suppression declared
// on it with it. Each step is idempotent so partial retirements converge
// on subsequent passes.
func (c *Controller) retireEntry(ctx context.Context, logger logr.Logger, entry *fleetapi.AlertRuleCatalogEntry, state *renderState, counters *passCounters) error {
	logger.Info("Alert rule missing upstream past the grace period, retiring catalog entry",
		"scope", entry.Status.Scope, "alertRuleName", entry.Status.AlertRuleName)

	// 1. Delete the rendered actual state first. Use the Azure listing of
	// owned rules: a partial render or failed status write can leave shards
	// that were never recorded in Cosmos. Claim them so orphan cleanup does
	// not also try to delete them in this pass.
	var names []string
	for name, rule := range state.actual {
		if strings.EqualFold(deref(rule.Tags[scopeTagKey]), entry.Status.Scope) &&
			strings.EqualFold(deref(rule.Tags[alertRuleTagKey]), entry.Status.AlertRuleName) {
			names = append(names, name)
		}
	}
	state.claim(names...)
	if err := c.deleteAPRs(ctx, names, counters); err != nil {
		return fmt.Errorf("deleting rendered rules: %w", err)
	}
	// 2. Delete the catalog entry (and with it the suppression declared
	// on it).
	if err := c.fleetDBClient.AlertRuleCatalogEntries(entry.Status.Scope).Delete(ctx, entry.ResourceID.Name); err != nil {
		return fmt.Errorf("deleting catalog entry: %w", utils.TrackError(err))
	}
	// 3. Remove the retired suppression's series.
	publishSuppressionMetrics(entry.Status.Scope, entry.Status.AlertRuleName, nil, c.clock.Now())
	return nil
}

// convergeEntry renders one entry's current suppression declaration into
// actual state — creating or re-rendering the desired alert processing
// rules (drift is detected against the pass's rule listing, without
// per-rule reads), deleting rendered rules that are no longer desired
// (cleared suppression, ended window, shrank filter list) — then stamps
// the entry's observed generation, rendered inventory, render condition,
// and upstream absence record. The stamp is the commit point: an entry
// whose converge failed keeps its observed generation behind and is
// retried on the next pass. Writes are change-guarded, so a converged
// entry costs nothing.
//
// A suppression is rendered as soon as it is declared, even when its
// window has not opened yet: the rendered rules carry the window as their
// own schedule, so Azure enforces both window bounds and no window
// transition needs the controller. Rules of ended windows are deleted as
// hygiene (they are already inert).
func (c *Controller) convergeEntry(ctx context.Context, logger logr.Logger, entry *fleetapi.AlertRuleCatalogEntry, missingSince *metav1.Time, state *renderState, counters *passCounters) error {
	updated := entry.DeepCopy()
	updated.Status.MissingSince = missingSince
	scope, alertRuleName := entry.Status.Scope, entry.Status.AlertRuleName
	suppression := entry.Suppression

	publishSuppressionMetrics(scope, alertRuleName, suppression, c.clock.Now())

	switch {
	case suppression == nil:
		// Cleared: remove any rendered rules.
		if err := c.deleteAPRs(ctx, updated.Status.RenderedAPRs, counters); err != nil {
			return fmt.Errorf("deleting rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = nil
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionFalse, "NotDeclared",
			"No suppression is declared for the alert rule.")

	case WindowEnded(c.clock.Now(), suppression.End.Time):
		// The window ended: rendered rules must not exist. (Azure
		// enforces the window through the rendered schedule
		// independently; deleting is hygiene.)
		if err := c.deleteAPRs(ctx, updated.Status.RenderedAPRs, counters); err != nil {
			return fmt.Errorf("deleting rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = nil
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionFalse, "WindowEnded",
			"Suppression window has ended; no alert processing rules are rendered.")

	default:
		amwResourceID := c.amwForScope(scope)
		if amwResourceID == "" {
			// The scope was deconfigured after the suppression was
			// written. Only configured scopes are listed, so this is
			// defensive; leave the entry dirty.
			logger.Info("Suppressing scope is no longer configured, skipping entry",
				"scope", scope, "alertRuleName", alertRuleName)
			return nil
		}
		desired := DesiredAPRRules(scope, alertRuleName, suppression, amwResourceID)
		for name := range desired {
			state.claim(name)
		}
		rendered, converged, err := c.renderAPRs(ctx, desired, state, counters)
		if err != nil || !converged {
			// Report the failure on the condition without advancing the
			// observed generation: the entry stays dirty and is retried.
			failed := entry.DeepCopy()
			failed.Status.MissingSince = missingSince
			setRenderedCondition(failed, c.clock.Now(), metav1.ConditionFalse, "RenderFailed",
				"Rendering the suppression into alert processing rules failed; see controller logs.")
			if persistErr := c.persistEntry(ctx, logger, entry, failed); persistErr != nil {
				logger.Error(persistErr, "Failed to report render failure on the catalog entry",
					"scope", scope, "alertRuleName", alertRuleName)
			}
			if err != nil {
				return fmt.Errorf("rendering alert processing rules: %w", err)
			}
			return errors.New("rendered alert processing rules do not match the desired state")
		}
		// Delete rendered rules that are no longer desired (a filter list
		// that shrank leaves shards behind).
		var stale []string
		for _, name := range updated.Status.RenderedAPRs {
			if _, ok := desired[name]; !ok {
				stale = append(stale, name)
			}
		}
		if err := c.deleteAPRs(ctx, stale, counters); err != nil {
			return fmt.Errorf("deleting stale rendered rules: %w", err)
		}
		updated.Status.RenderedAPRs = rendered
		setRenderedCondition(updated, c.clock.Now(), metav1.ConditionTrue, "Rendered",
			"Suppression is rendered into alert processing rules, which enforce its window.")
	}

	updated.Status.ObservedGeneration = entry.Generation
	return c.persistEntry(ctx, logger, entry, updated)
}

// renderAPRs creates or updates the desired alert processing rules,
// skipping ones whose listed actual form already matches (drift is
// corrected by re-rendering). It returns the sorted names of the desired
// rules and whether they all converged.
func (c *Controller) renderAPRs(ctx context.Context, desired map[string]armalertprocessingrules.AlertProcessingRule, state *renderState, counters *passCounters) (names []string, converged bool, err error) {
	names = make([]string, 0, len(desired))
	converged = true
	var errs []error
	for name, want := range desired {
		names = append(names, name)
		if actual, ok := state.actual[name]; ok && APRMatchesDesired(actual, want) {
			continue
		}
		created, createErr := c.aprClient.createOrUpdate(ctx, c.aprRG, want)
		if createErr != nil {
			errs = append(errs, fmt.Errorf("rendering alert processing rule %q: %w", name, createErr))
			converged = false
			continue
		}
		counters.created(name)
		if !APRMatchesDesired(created, want) {
			converged = false
		}
	}
	sort.Strings(names)
	return names, converged, errors.Join(errs...)
}

// deleteAPRs deletes the named rendered alert processing rules; absent
// rules are success, so the operation is idempotent.
func (c *Controller) deleteAPRs(ctx context.Context, names []string, counters *passCounters) error {
	var errs []error
	for _, name := range names {
		err := c.aprClient.delete(ctx, c.aprRG, name)
		if err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("deleting alert processing rule %q: %w", name, err))
			continue
		}
		counters.deleted(name)
	}
	return errors.Join(errs...)
}

// removeOrphanAPRs deletes the controller's rendered alert processing
// rules that no surviving catalog entry claims — entries deleted
// out-of-band, or leftovers from crashed or older renders. Rules tagged
// with a configured scope whose catalog could not be listed this pass are
// left alone: their owners are unknown.
func (c *Controller) removeOrphanAPRs(ctx context.Context, logger logr.Logger, state *renderState, catalogs map[string][]*fleetapi.AlertRuleCatalogEntry, counters *passCounters) []error {
	unlisted := make(map[string]struct{})
	for _, scope := range c.scopes {
		if _, ok := catalogs[scope.name]; !ok {
			unlisted[strings.ToLower(scope.name)] = struct{}{}
		}
	}

	var errs []error
	for name, rule := range state.actual {
		if _, ok := state.claimed[name]; ok {
			continue
		}
		if _, ok := unlisted[strings.ToLower(deref(rule.Tags[scopeTagKey]))]; ok {
			continue
		}
		if err := c.aprClient.delete(ctx, c.aprRG, name); err != nil {
			counters.stuck++
			errs = append(errs, fmt.Errorf("deleting orphaned alert processing rule %q: %w", name, err))
			continue
		}
		counters.deleted(name)
		logger.Info("Deleted orphaned alert processing rule", "rule", name)
	}
	return errs
}

func (c *Controller) scopeForRuleGroup(group armprometheusrulegroups.PrometheusRuleGroupResource) (string, error) {
	var matched string
	for _, scopeID := range group.Properties.Scopes {
		if scopeID == nil {
			continue
		}
		for _, scope := range c.scopes {
			if strings.EqualFold(scope.amwResourceID, *scopeID) {
				if matched != "" && matched != scope.name {
					return "", fmt.Errorf("rule group %q is scoped to workspaces of both %q and %q",
						deref(group.Name), matched, scope.name)
				}
				matched = scope.name
			}
		}
	}
	return matched, nil
}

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
		ObservedGeneration: entry.Generation,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(now),
	})
}

// persistEntry writes the updated entry back, change-guarded so a steady
// state produces no Cosmos traffic. A conflict (the Admin API rewrote the
// suppression between the catalog read and this write) skips the entry for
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
