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
	// AlertSuppressionControllerName is the single source of truth for the
	// controller's name: the name field, the workqueue name (which surfaces
	// as a Prometheus label), the controller-name context value, and the
	// logger's controller_name field.
	AlertSuppressionControllerName = "AlertSuppressionController"

	// defaultPollInterval reconciles at a cadence that keeps suppression
	// propagation (operator request to withheld notification) inside the
	// 5-15 minute target window and removes expired rules within 5 minutes.
	defaultPollInterval = 2 * time.Minute

	// syncQueueKey is the singleton workqueue key: the controller reconciles
	// the full regional desired state, so there is one unit of work per poll.
	syncQueueKey = "default"
)

// Config carries the alert suppression controller's deployment configuration.
type Config struct {
	// PollInterval is how often the controller reconciles desired state into
	// actual state. Defaults to defaultPollInterval when unset.
	PollInterval time.Duration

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

	// EHNamespace is the Event Hub namespace (name, not FQDN) that
	// receives alert events for kusto. Together with EHName it enables
	// the kusto compensation; when either is empty the controller runs
	// without compensation.
	EHNamespace string

	// EHName is the Event Hub that receives alert events for kusto.
	EHName string
}

// Controller periodically reconciles operator-declared alert suppression
// desired state into actual state. It is leader-elected (one replica owns
// the lease) and runs a single worker: every task converges the same
// regional state, so there is one unit of work per poll.
type Controller struct {
	name         string
	pollInterval time.Duration

	fleetDBClient fleetcosmosstorage.FleetDBClient

	// scopes is the sorted, immutable copy of Config.Scopes.
	scopes []scopeConfig

	promRuleGroupRG string
	aprRG           string
	subscription    string

	aprClient   *armAPRClient
	ruleGroups  ruleGroupLister
	argQuerier  argQuerier
	eventHub    eventHubProducer
	eventHubCfg eventHubConfig
	azureCred   azcore.TokenCredential
	azureOpts   *policy.ClientOptions

	dedup forwardedAlerts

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

// eventHubConfig carries the optional kusto compensation Event Hub target.
type eventHubConfig struct {
	namespace string
	hubName   string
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
	ruleGroups, err := newArmRuleGroupLister(subscription, credential, clientOptions)
	if err != nil {
		return nil, err
	}
	argQuerier, err := newArmARGQuerier(subscription, credential, clientOptions)
	if err != nil {
		return nil, err
	}

	pollInterval := config.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}

	return &Controller{
		name:            AlertSuppressionControllerName,
		pollInterval:    pollInterval,
		fleetDBClient:   fleetDBClient,
		scopes:          scopes,
		promRuleGroupRG: config.PromRuleGroupRG,
		aprRG:           config.AprRG,
		subscription:    subscription,
		aprClient:       apr,
		ruleGroups:      ruleGroups,
		argQuerier:      argQuerier,
		eventHubCfg:     eventHubConfig{namespace: config.EHNamespace, hubName: config.EHName},
		azureCred:       credential,
		azureOpts:       clientOptions,
		dedup:           newForwardedAlerts(),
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
		"promRuleGroupRG", c.promRuleGroupRG,
		"aprRG", c.aprRG,
		"scopes", len(c.scopes),
		"compensation", c.compensationConfigured(),
	)

	defer c.queue.ShutDown()

	go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	go wait.JitterUntilWithContext(ctx, func(ctx context.Context) { c.queue.Add(syncQueueKey) }, c.pollInterval, 0.1, true)

	logger.Info("Started workers")

	<-ctx.Done()
	logger.Info("Shutting down")
	if c.eventHub != nil {
		if err := c.eventHub.close(context.Background()); err != nil {
			logger.Error(err, "Failed to close event hub producer")
		}
	}
}

// enabled reports whether the controller was configured; an unconfigured
// controller is a run-time no-op so it can stay unconditionally registered.
func (c *Controller) enabled() bool {
	return c.queue != nil
}

func (c *Controller) compensationConfigured() bool {
	return c.eventHubCfg.namespace != "" && c.eventHubCfg.hubName != ""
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
	err := c.syncOnce(ctx)
	if err == nil {
		c.queue.Forget(key)
		return true
	}

	utilruntime.HandleErrorWithContext(ctx, err, "Error syncing; requeuing for later retry", "objectReference", key)
	c.queue.AddRateLimited(key)

	return true
}

// syncOnce runs one full reconcile: catalog, cleanup, render, and
// compensation. Tasks run independently — one failing does not stop the
// others — and their errors are joined so the workqueue retries with
// backoff.
func (c *Controller) syncOnce(ctx context.Context) error {
	logger := utils.LoggerFromContext(ctx)

	var errs []error

	// Catalog: discover alert rules from the region's rule groups and create
	// missing catalog entries.
	var desired map[string]alertRuleIdentity
	if err := c.runTask(taskCatalog, func() error {
		d, err := c.reconcileCatalog(ctx, logger)
		desired = d
		return err
	}); err != nil {
		errs = append(errs, fmt.Errorf("catalog: %w", err))
	}

	if desired == nil {
		// Discovery failed this cycle. Cleanup and render must not act on a
		// partial view of the region's alert rules: skipping the deletion
		// paths entirely is the fail-safe direction (a stale entry survives
		// one more cycle; nothing gets wrongly deleted).
		errs = append(errs, errors.New("skipping cleanup and render because alert rule discovery failed"))
	} else {
		if err := c.runTask(taskCleanup, func() error {
			return c.cleanupDisappeared(ctx, logger, desired)
		}); err != nil {
			errs = append(errs, fmt.Errorf("cleanup: %w", err))
		}
	}

	if err := c.runTask(taskRender, func() error {
		return c.reconcileSuppressions(ctx, logger)
	}); err != nil {
		errs = append(errs, fmt.Errorf("render: %w", err))
	}

	if err := c.runTask(taskCompensation, func() error {
		return c.compensate(ctx, logger)
	}); err != nil {
		errs = append(errs, fmt.Errorf("compensation: %w", err))
	}

	return errors.Join(errs...)
}

// runTask runs one reconcile task, recording its outcome, latency, and on
// failure the error class (see errorClass) so dashboards and alerts can
// distinguish failure modes without reading logs.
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
