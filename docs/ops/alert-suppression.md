# Alert Suppression

Operator-invoked, audited, time-bounded suppression of alert *notifications*
for ARO HCP. ICM tickets are withheld while the underlying alerts keep firing
and stay visible in Azure Monitor and Grafana. This is the ARO-HCP
equivalent of the suppression capability ARO Classic has via Geneva Monitor,
designed by the *alert-notification-suppression-via-geneva-actions*
enhancement (ARO-28932).

## Overview

An operator (SRE) declares *what* to suppress — which alert rule, an optional
filter on the alert context, for how long, and why — through Geneva Actions.
The regional Admin API validates the request against the alert rule catalog
and writes it as the `suppression` member of the alert rule's
`AlertRuleCatalogEntry` document in the regional CosmosDB. The alert
suppression controller in the fleet controller-manager reconciles that
desired state into actual state: Azure alert processing rules (APRs) that
use `RemoveAllActionGroups` for matching alerts, scoped to the region's
Azure Monitor Workspaces. The suppression window is carried as the APR's own
schedule, so Azure enforces expiry independently of the controller.

Components:

| Component | Role |
|---|---|
| Admin API routes (`/admin/v1/alertrules`) | read the alert rule catalog, write the suppression member of the catalog entry; hold no Azure or ICM suppression permission |
| CosmosDB (regional) | `AlertRuleCatalogEntry` documents: the catalog (controller-owned `status`) with the suppression desired state (Admin-API-owned `suppression` member) on the same document |
| fleet controller-manager | the alert suppression controller, in two reconcile modes: sync (every poll interval — catalog build and suppression rendering) and cleanup (every cleanup interval — retiring disappeared rules and auditing rendered rules) |
| Azure (dedicated APR resource group, `aprRG` config key) | rendered alert processing rules, tagged `aroHCPPurpose: alert-suppression-controller` |

## Usage

Suppressions are addressed by their scope (the Azure Monitor Workspace the
alert rule belongs to, e.g. `hcps`) and the fully qualified alert rule name
as Azure Monitor reports it (for example `kubernetes-apps/KubePodNotReady`;
names may contain any number of `/` separators); both are route segments.

```
# Declare (create or replace) a suppression for one alert rule, filtered to
# one cluster, for a 24h window tied to a Jira follow-up:
PUT /admin/v1/alertrules/hcps/kubernetes-apps/KubePodNotReady
{
  "suppression": {
    "filters": ["ocm-arohcpint-2tp8ergr17b7anmbk8c6csepetd3lidg"],
    "jira": "ARO-1234",
    "reason": "Noisy customer during known-issue investigation",
    "start": "2026-11-30T00:00:00Z",
    "end": "2026-12-01T00:00:00Z"
  }
}

# Whole-alert suppression (every instance of the alert rule) omits "filters".

# Clear a suppression before its window elapses (the catalog entry survives):
PUT /admin/v1/alertrules/hcps/kubernetes-apps/KubePodNotReady
{
  "suppression": null
}

GET /admin/v1/alertrules/{scope}                       # list the scope's entire catalog
GET /admin/v1/alertrules/{scope}/{alertRuleName...}    # inspect one rule (incl. render status)
```

Expect **5–15 minutes** of propagation between a successful PUT and
notifications actually being withheld: the request passes the Admin API, a
controller sync, and an Azure write. The write bumps the entry's
`generation`; the controller records the generation it has acted on
(`observedGeneration`) and reports the outcome in the `Rendered` condition,
which stays visible from the previous render until the next sync acts on
the new declaration.

## Safeguards

- **Scoped to a single alert rule.** Every PUT is validated against the alert
  rule catalog (maintained from the region's Prometheus rule groups); there is
  no way to suppress "all alerts" or an unknown rule.
- **Time-bounded.** `end` must be in the future, and the window may span at
  most 30 days. Extending a suppression requires re-declaring it, which
  re-anchors the follow-up.
- **Self-liquidating.** `jira` and `reason` are mandatory. Azure enforces the
  window through the APR schedule, and the controller deletes rendered rules
  once the window elapses.
- **Signal is preserved.** Suppressed alerts keep firing and stay visible in
  Azure Monitor and Grafana.
- **Self-cleaning.** When an alert rule disappears upstream, the cleanup
  mode deletes the rendered actual state first, then the catalog entry —
  which retires the suppression declared on it with it — so no orphaned
  suppression outlives its alert rule. Rendered rules of elapsed windows
  are removed within one cleanup interval (default 1 hour; Azure enforces
  the window through the rendered schedule independently, so the lag is
  inert).
- **Least privilege.** Only the fleet controller's workload identity holds
  suppression write access, and only on the resources it owns: Monitoring
  Contributor on the dedicated APR resource group and Monitoring Reader on
  the regional resource group (catalog source). The Admin API and the
  operator path hold none.

## Audit behavior

All suppression operations flow through the Geneva Actions → Admin API path,
which reuses the existing MISE authentication and audit-log middleware: every
GET/PUT/DELETE is attributed to the invoking client principal and recorded in
the audit pipeline (DGrep/Kusto). Rendered Azure resources carry the
declaration's Jira reference and reason as tags, and every ARM write is
visible in the ARM activity log.

## Metrics and alerts

The controller exposes (in addition to its workqueue and leader-election
metrics):

| Metric | Purpose |
|---|---|
| `alertsuppression_active` | suppressions currently in-window (labels: scope, alert_rule, owner) |
| `alertsuppression_actual_rules` | rendered rule resources present (tracked against the 1000-per-subscription APR cap) |
| `alertsuppression_stuck_rules` | rules persisting past their window that could not be deleted |
| `alertsuppression_catalog_rules` | alert rules discovered per workspace (catalog size) |
| `alertsuppression_reconcile_total` / `alertsuppression_reconcile_duration_seconds` | reconcile outcomes and latency per task (sync / cleanup); sync runs every poll interval, cleanup every cleanup interval |
| `alertsuppression_api_requests_total` | Azure API request attempts by HTTP status code — each retried attempt included; attempts that fail without an HTTP response are recorded as `no_response` (recorded automatically by a per-retry pipeline policy in the ARM clients, not by call-site telemetry) |

Alerts (in `fleet/alerts/fleet-prometheusRule.yaml`):
`AlertSuppressionControllerNotReconciling`, `AlertSuppressionReconcileErrors`,
`AlertSuppressionRuleStuckPastWindow` (critical — a stuck rule can silently
mask real alerts), `AlertSuppressionRuleCountNearCap`, and
`AlertSuppressionApiThrottled`.

## Removal / rollback

Suppressions are cleared early by a PUT with a null `"suppression"`
member, or retire automatically when their window elapses (Azure enforces
the schedule the controller renders) or when their alert rule disappears
upstream — the controller's cleanup sequence removes the catalog entry and
the suppression declared on it together. To disable the
feature per environment, empty the `fleet` chart's `alertSuppression.scopes`
(the controller becomes a no-op); rendered rules can then be deleted manually
by removing the `aroHCPPurpose: alert-suppression-controller`-tagged alert
processing rules in the dedicated APR resource group.
