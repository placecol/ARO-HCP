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
	"strings"
	"time"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	fleetcontrollers "github.com/Azure/ARO-HCP/fleet/pkg/controllers/base"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	AlertSuppressionControllerName = "AlertSuppressionController"
	defaultPollInterval            = 2 * time.Minute
	defaultCleanupInterval         = time.Hour
)

// Reconcile mode keys. The workqueue deduplicates a key while its
// reconcile is in flight, so each mode naturally rate-limits itself.
const (
	// syncReconcileKey reconciles declared desired state: catalog build
	// and suppression rendering.
	syncReconcileKey = "sync"
	// cleanupReconcileKey reconciles the catalog against upstream reality
	// and audits actual state.
	cleanupReconcileKey = "cleanup"
)

type Config struct {
	// PollInterval is how often the sync mode reconciles desired state
	// into actual state. Defaults to defaultPollInterval when unset.
	PollInterval time.Duration

	// CleanupInterval is how often the cleanup mode reconciles the catalog
	// against upstream reality (retiring disappeared alert rules) and
	// audits actual state. Defaults to defaultCleanupInterval when unset.
	CleanupInterval time.Duration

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
// the lease) and runs a single worker, so the two reconcile modes — the
// frequent sync and the infrequent cleanup — serialize against each other.
type Controller struct {
	name            string
	pollInterval    time.Duration
	cleanupInterval time.Duration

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
	cleanupInterval := config.CleanupInterval
	if cleanupInterval <= 0 {
		cleanupInterval = defaultCleanupInterval
	}

	return &Controller{
		name:            AlertSuppressionControllerName,
		pollInterval:    pollInterval,
		cleanupInterval: cleanupInterval,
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
		"cleanupInterval", c.cleanupInterval,
		"promRuleGroupRG", c.promRuleGroupRG,
		"aprRG", c.aprRG,
		"scopes", len(c.scopes),
	)

	defer c.queue.ShutDown()

	go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	// Both timers slide in an immediate first run (true), so a freshly
	// started controller builds its catalog, renders declared
	// suppressions, and audits upstream existence once before settling
	// into the periodic cadence.
	go wait.JitterUntilWithContext(ctx, func(ctx context.Context) { c.queue.Add(syncReconcileKey) }, c.pollInterval, 0.1, true)
	go wait.JitterUntilWithContext(ctx, func(ctx context.Context) { c.queue.Add(cleanupReconcileKey) }, c.cleanupInterval, 0.1, true)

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

// syncOnce runs one reconcile of the mode the queue key selects:
//
//   - sync (frequent): converge the declared desired state — build the
//     catalog from the region's Prometheus rule groups and render every
//     actionable suppression declaration into actual state,
//   - cleanup (infrequent): converge the catalog against upstream reality
//     — retire disappeared alert rules — and audit actual state.
//
// Both modes stream: each holds at most one page of documents in memory.
func (c *Controller) syncOnce(ctx context.Context, key string) error {
	logger := utils.LoggerFromContext(ctx)

	if key == cleanupReconcileKey {
		if err := c.runTask(taskCleanup, func() error {
			return c.reconcileCleanup(ctx, logger)
		}); err != nil {
			return fmt.Errorf("cleanup: %w", err)
		}
		return nil
	}

	if err := c.runTask(taskSync, func() error {
		return c.reconcileSync(ctx, logger)
	}); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	return nil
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
