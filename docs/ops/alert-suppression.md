# Alert Suppression

Operator-invoked, audited, time-bounded suppression of alert *notifications*
for ARO HCP. ICM incidents are withheld (suppressed at ingestion) while the
underlying alerts keep firing and stay visible in Azure Monitor and Grafana.
This is the ARO-HCP equivalent of the suppression capability ARO Classic has
via Geneva Monitor, designed by the *alert-notification-suppression-via-geneva-actions*
enhancement (ARO-28932).

## Overview

An operator (SRE) declares *what* to suppress — which alert rule, an optional
list of correlation ID filters (e.g. cluster IDs), for how long, and why —
through Geneva Actions. The regional Admin API validates the request against
the alert rule catalog and writes it as the `suppression` member of the alert
rule's `AlertRuleCatalogEntry` document in the regional CosmosDB. The alert
suppression controller in the fleet controller-manager reconciles that
desired state into actual state: ICM alert suppression rules (ASRs) with
`alert.Ingest` trigger events that suppress matching alerts at ingestion, so
no ICM incident is created. The suppression window is carried as the rule's
own effective times, so ICM enforces expiry independently of the controller.

Components:

| Component | Role |
|---|---|
| Admin API routes (`/admin/v1/alertrules`) | read the alert rule catalog, write the suppression member of the catalog entry; hold no ICM suppression permission |
| CosmosDB (regional) | `AlertRuleCatalogEntry` documents: the catalog (controller-owned `status`) with the suppression desired state (Admin-API-owned `suppression` member) on the same document |
| fleet controller-manager | the alert suppression controller: one reconcile pass every poll interval (default 30s) that catalogs new alert rules, renders suppressions, corrects drift, retires entries of rules missing upstream past the grace period (`retireAfter`, default 2h), and deletes orphaned rules |
| ICM suppression rule API (`v3suppressionrules`) | rendered suppression rules, owned by the configured ARO-HCP ICM service and named with the `arohcp-fas-` prefix |

### Environments without ICM (dev, int, personal)

The ICM suppression rule API is not reachable from dev, int, or personal
environments. There, the controller runs in **mock mode**
(`fleet.alertSuppression.icmMode: mock`): the suppression actual state is an
in-process, in-memory rule store instead of the ICM API. Rule management —
creation, drift correction, orphan cleanup, retirement — is
exercised identically (and the e2e test asserts on it through the Admin API's
`Rendered` condition and `renderedRules` inventory), but no real alerts are
suppressed, which those environments do not page anyway. The mock store
empties when the controller pod restarts and is rebuilt from the catalog on
the next pass.

### Testing against the real ICM API with a user token (int)

Where ICM *is* reachable but managed-identity authentication is not
available (int), the controller accepts a static bearer token passed at
startup:

```
--alert-suppression-icm-auth-token=<token>
# or, equivalently:
ALERT_SUPPRESSION_ICM_AUTH_TOKEN=<token>
```

Use a user token acquired from the ICM UI (browser login). The token is
used verbatim as the `Authorization: Bearer` value on every ICM API call,
replacing the managed identity credential entirely. This plumbing exists
for running the fleet controller in a local container against the real
ICM suppression rule API — it is not wired into any deployment manifest,
and the token expires, so it is only suitable for interactive testing.
Pair it with `--alert-suppression-icm-mode=icm`, a service ID, and the
ICM base URL.

### Running the controller locally (personal dev)

`make -C fleet local-run` assembles the controller's flags from the
rendered personal dev config (`fleet/Env.mk` via the templatize
machinery) plus `az` CLI lookups for the CosmosDB document endpoint and
the Azure Monitor Workspace resource IDs — no hand-typed flags. It
authenticates to CosmosDB with your `az login` (the same pattern as the
local cluster service). Typical invocation on a VPN-attached machine:

```bash
az account set --subscription <personal dev subscription>
export ALERT_SUPPRESSION_ICM_AUTH_TOKEN=<ICM UI user token>
make -C fleet local-run ALERT_SUPPRESSION_ICM_MODE=icm
```

The ICM service ID (25741) comes from the rendered config; override it
with `ALERT_SUPPRESSION_ICM_SERVICE_ID=...` only if it changes.

Note: the local process runs with `--leader-election-disabled` (the
development escape hatch that skips the in-cluster kubeconfig requirement
and the lease), so it must be the only writer — scale down the deployed
controller-manager (`kubectl -n fleet scale deploy/fleet --replicas=0`)
while testing.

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
controller reconcile (every 30s by default), and an ICM write, after which
ICM takes up to five minutes to cache the rule for evaluation. The API
returns the entry's `generation`, which increases on each PUT. To check the
outcome of your PUT, poll GET until the `Rendered` condition's
`observedGeneration` matches the generation returned by the PUT. Until then,
the condition may still describe the previous declaration. A matching
condition reports success or failure for your generation. The response also
carries `missingSince` when the controller has observed the alert rule
missing upstream: the entry — and the suppression declared on it — is
retired once the rule has been missing for the retirement grace period, so
check it before relying on a declaration.

Suppressions are rendered as soon as they are declared, including ones whose
window has not opened yet: the rendered rules carry the window as their
effective times, so ICM starts and stops withholding notifications at the
window bounds without any controller action. Declaring a suppression ahead
of time therefore needs no propagation allowance at the window start.
`Rendered=True` means the rules exist, not that the window is open.

Any alert that fires when a suppression window is open will not page, even
after the window ends or the suppression is cleared by an operator, until it
resolves and fires again.

## Safeguards

- **Scoped to a single alert rule.** Every PUT is validated against the alert
  rule catalog (maintained from the region's Prometheus rule groups); there
  is no way to suppress "all alerts" or an unknown rule. Every rendered rule
  matches the ICM correlation ID with a starts-with value that begins with
  the fully qualified alert rule name (`<group>/<alert>`), composed with the
  operator-supplied filter (e.g. a cluster ID):
  `<group>/<alert>/<filter>`. A suppression therefore never leaks into
  other rules. The ICM ASR API accepts only one value per condition, so a
  multi-filter suppression shards across one rule per filter value.
  Filters are trimmed and must be at least 3 characters — a blank or
  one-character filter would suppress every instance; whole-alert
  suppression (matching every instance of the rule) is expressed by
  omitting `filters`, which renders the bare `<group>/<alert>` value.
- **Gated to the dev routing ID.** Every rendered rule carries a hardcoded
  `incident.RoutingId Equals ARO-HCP-DEV` condition while the suppression
  mechanism is under test, so production alerts — which route with
  different routing IDs — can never be suppressed by a rendered rule. This
  gate must be removed or made configurable before production rollout.
- **Time-bounded.** `end` must be in the future, the window may span at most
  30 days, must be at least 5 minutes (an ICM API requirement), and `start`
  may be at most 30 days in the future (scheduled suppressions hold ICM rule
  capacity from declaration). Extending a suppression requires re-declaring
  it, which re-anchors the follow-up.
- **Self-liquidating.** `jira` and `reason` are mandatory. ICM enforces the
  window through the rule's effective times, and the controller deletes
  rendered rules once the window elapses.
- **Signal is preserved.** Suppressed alerts keep firing and stay visible in
  Azure Monitor and Grafana.
- **Self-cleaning.** When an alert rule has been missing upstream for the
  retirement grace period (`retireAfter`, default 2 hours), the controller
  deletes the rendered actual state first, then the catalog entry — which
  retires the suppression declared on it with it — so no orphaned
  suppression outlives its alert rule. The grace period keeps a deployment
  that briefly removes a rule (a rename, a move between groups) from
  destroying its suppression; the entry's `status.missingSince` records
  when the absence was first observed, and is cleared if the rule returns.
  A rule group listing that holds no alert rule at all for a scope (more
  likely an RBAC or configuration problem than every rule being removed)
  skips retirement for that scope entirely. An upstream case-only rename of
  an alert rule (e.g. `group/MyAlert` to `group/MYAlert`) is refreshed on
  the catalog entry and re-rendered in place, since ICM matches the alert
  rule name condition case-sensitively. Rendered rules of ended windows are
  removed, and rules that drifted from their declared form are re-rendered
  (delete and re-create — the ICM API cannot update a rule's effective
  times), within one poll interval.
- **Least privilege.** Only the fleet controller's managed identity holds
  suppression write access, granted as the ICM suppression rule management
  role on the ARO-HCP ICM service (`icmServiceId` config key); it also holds
  Monitoring Reader on the regional resource group (catalog source). The
  Admin API and the operator path hold none.

## Audit behavior

All suppression operations flow through the Geneva Actions → Admin API path,
which reuses the existing MISE authentication and audit-log middleware: every
GET/PUT is attributed to the invoking client principal and recorded in
the audit pipeline (DGrep/Kusto). Every rendered rule carries the
declaration's Jira reference and reason in its description, and every ICM
rule write is attributable to the fleet managed identity.

## Metrics and alerts

The controller exposes (in addition to its workqueue and leader-election
metrics):

| Metric | Purpose |
|---|---|
| `alertsuppression_window_start_timestamp_seconds` / `alertsuppression_window_end_timestamp_seconds` | window bounds (Unix seconds) of each declared suppression whose window has not ended (labels: scope, alert_rule). Derive state at query time: active is `start <= time() < end`, scheduled is `start > time()`; series are removed by the next reconcile after the window ends, so filter on `end > time()` |
| `alertsuppression_actual_rules` | controller-owned suppression rules present in ICM (or the mock store); rules the controller does not own are not counted |
| `alertsuppression_stuck_rules` | rules persisting past their window that could not be deleted |
| `alertsuppression_catalog_rules` | alert rules discovered per workspace (catalog size) |
| `alertsuppression_reconcile_total` / `alertsuppression_reconcile_duration_seconds` | reconcile outcomes and latency; one pass (`task="reconcile"`) runs every poll interval |
| `alertsuppression_api_requests_total` | suppression API request attempts by HTTP status code — each attempt included; attempts that fail without an HTTP response are recorded as `no_response` (recorded automatically by the request pipeline, not by call-site telemetry) |

Alerts (in `fleet/alerts/fleet-prometheusRule.yaml`):
`AlertSuppressionRuleCountHigh` (warning — fires when the rendered rule count
is abnormally high, which makes new suppressions more likely to fail and
usually means an operator declared far more than intended).

## Removal / rollback

Suppressions are cleared early by a PUT with a null `"suppression"` member,
or retire automatically when their window elapses (ICM enforces the effective
times the controller renders) or when their alert rule disappears upstream
for the retirement grace period — the controller's retirement sequence
removes the catalog entry and the suppression declared on it together after
deleting their rendered rules.
