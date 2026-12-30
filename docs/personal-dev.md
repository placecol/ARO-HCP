# ARO HCP Personal DEV Environment

A personal DEV environment is a fully-fledged ARO HCP service stack that provides all major infrastructure and service components required to create hosted control planes in a region. Each ARO HCP team member creates their own personal DEV environment for development purposes.

These environments are hosted in the Red Hat Azure tenant, meaning that all [restrictions](environments.md#azure-tenants) of that tenant apply.

This document will describe how to create and manage a personal DEV environment and how to access them for development purposes.

## Prerequisites

Creating a personal DEV environment requires several prerequisites being met.

Ensure you have access to the RH Azure tenant:

- **RH account**: You need to have a Red Hat account to access the Red Hat Azure tenant (`redhat0.onmicrosoft.com`) where personal DEV environments are created
- **Subscription access**: You need access to the `ARO Hosted Control Planes (EA Subscription 1)` subscription in the Red Hat Azure tenant. Consult the [ARO HCP onboarding guide](https://docs.google.com/document/d/1KUZSLknIkSd6usFPe_OcEYWJyW6mFeotc2lIsLgE3JA/)
- `az` utility >= `2.68.0`
- `az bicep` at the latest version, use `az bicep install` to add this to your system
- `az login` with your Red Hat account:

```bash
az login --tenant 64dc69e4-d083-49fc-9569-ebece1dd1408 --use-device-code
az account set --subscription 1d3378d3-5a3f-4712-85a1-2485495dfc4b
```

> [!TIP]
> If you connect to more than one tenant in Azure regularly, use the `$AZURE_CONFIG_DIR` to segregate your logins.
> The `az` CLI will ask you to re-login when switching tenants normally, but passing different configuration directories
> allows for seamless switching without having to log in again.

The following additional tools are also required:

- GNU Make 4.x or newer - macOS's bundled GNU Make 3.81 fails with "multiple target patterns" at `test/Makefile:77`. Install with `brew install make` and use `gmake`, or put `$(brew --prefix make)/libexec/gnubin` first on `PATH`.
- `kubectl` at the latest version - use `az aks install-cli` to add this to your system
- Standalone `bicep` at the version pinned in [`dev-infrastructure/openshift-ci/versions.mk`](../dev-infrastructure/openshift-ci/versions.mk). Install the matching binary from the [Bicep releases](https://github.com/Azure/bicep/releases) on `PATH`, or pass `BICEP=/path/to/bicep` to Make. Infrastructure `fmt` and `lint` use this binary directly without Azure CLI authentication; `NPROC` controls their parallelism.

All other tools should be transparently installed by the `make` targets that require them - if you find any missing dependencies, please send a pull request to make sure that the next person to onboard doesn't hit any issues!

## Full Personal DEV Environment Setup

> [!IMPORTANT] Environment Cleanup
> A word of caution upfront: dev infrastructure is automatically deleted after 48h. Setting `PERSIST=true` extends retention to 15 days instead of permanent.
> Please consider the implication on cost if you decide to persist your infrastructure.

> [!CAUTION] Cleanup-sensitive naming patterns
> The following resource group naming patterns trigger special cleanup rules. Avoid them for custom `DEPLOY_ENV` values or ad-hoc resource groups. See [`resourcegroups.policy.yaml`](../tooling/cleanup-sweeper/resourcegroups.policy.yaml) for details.
>
> **Prefixes:** `hcp-underlay-pers-`, `hcp-underlay-prow-`, `hcp-underlay-ci`, `hcp-underlay-dev-`, `hcp-underlay-perf-`, `hcp-underlay-int-`, `hcp-underlay-stg-`, `hcp-underlay-prod-`
>
> **Suffixes:** `-shared-resources`

The creation process can take up to 20 minutes.

   ```bash
   make personal-dev-env
   ```

This command creates a personal DEV environment with a unique name that is derived from your username. It builds and pushes all in-repo service images (frontend, backend, admin, sessiongate) from your local checkout and deploys them along with all required infrastructure components.

> [!NOTE] Update Personal DEV Environment 
> This command can be used to update your personal DEV environment as well. It will apply the latest changes to the infrastructure and services. Steps are cached, so it's quick and safe to re-run the entire environment setup.
> If you only want to update individual aspects of the environment, follow the [partial setup](#partial-personal-dev-environment-setup) instructions.

> [!TIP] Make Options
> [Make Options](./make-options.md) describes how to customize the make build e.g. by defining the container engine to be used or limiting parallel jobs. This can be of help when experiencing problems with the build.

### Service Cluster Node Pools

New personal DEV service clusters run all workloads on one autoscaling system pool of three to five `Standard_D4ds_v5` nodes (`svc.aks.systemPoolOnly`), as the CI service clusters do. See [Service Cluster Consolidation](ci/system-pool-only.md) for the placement details. The management cluster is unchanged.

> [!IMPORTANT]
> A personal environment created before this change cannot be redeployed. Its system pool was created as `Standard_D2s_v3` with a 32 GB OS disk, and AKS does not allow either property to change on an existing pool, so the service-cluster deployment fails with `PropertyChangeNotAllowed`. Delete and recreate the environment to pick up this topology — personal environments are meant to be short-lived. If you need to keep an existing one running, set `svc.aks.systemPoolOnly` to `false` and remove the `systemAgentPool` override in the `pers` section of your local `config/config.yaml`.

Note also that redeploying would not consolidate such a cluster even if the system pool were compatible: ARM does not delete the user and infra pools once the Bicep stops emitting them.

### Local Cluster Service Development Setup

If you plan to run the Cluster Service locally (not deployed to Kubernetes) for development, use the following command instead:

   ```bash
   make local-pers-dev-env
   ```

This command performs all the steps of `personal-dev-env` plus:
- Grants your user permissions to access Key Vaults (service and management)
- Grants your user permissions to access OIDC storage
- Generates the local configuration files for cluster service: provision-shards, ocp-versions, azure-runtime, azure-operators-mi

After this, the config files are created in `cluster-service/local/`. This contains the configuration needed to run the Cluster Service locally against your personal dev environment.

## Partial Personal DEV Environment Setup

The process described in the previous section caches steps, but even the process of determining that a step should not run again will take a second or two. In case you want to install or update only a specific part of the environment for maximum speed, you can use the following commands.

> [!IMPORTANT]
> Please understand the ARO HCP [architecture](high-level-architecture.md) and the [service deployment concept](service-deployment-concept.md) before proceeding with the partial setup. Not every command can be run in isolation without it's prerequisites being met, e.g. before deploying services, you need to provision the cluster

### Partial Commands

The `make entrypoint/<name>` and `make pipeline/<name>` targets select entrypoints or pipelines from the [`topology.yaml`](./pipeline-topology.md) to run. Use tab completion in your editor to find the available options.

## Accessing the environment

Once the environment has been provisioned, you can inspect it in the Azure Portal. Look out for the following Resourcegroups:

- **hcp-underlay-$(regionShort)$(usernameShortPrefix)**: holds the regional resources like Eventgrid, DNS zones, ...
- **hcp-underlay-$(regionShort)$(usernameShortPrefix)-svc**: holds the service cluster and supporting infra for its components
- **hcp-underlay-$(regionShort)$(usernameShortPrefix)-mgmt-1**: holds the management cluster and supporting infra for its components

The `-svc` and `-mgmt-1` resource groups contain the service and management AKS clusters respectively. Access to these clusters has been granted as part of the provisioning process and you can find respective kubeconfigs in `~/.kube/` as files that are named after their Resourcegroups. You can also use the following helpers to setup the `KUBECONFIG` environment variable:

  ```bash
  export KUBECONFIG=$(make infra.svc.aks.kubeconfigfile)
  export KUBECONFIG=$(make infra.mgmt.aks.kubeconfigfile)
  ```

The cluster in personal DEV have no reachable ingress. To interact with the services you deploy use `kubectl port-forward`

  ```bash
  kubectl port-forward svc/aro-hcp-frontend 8443:8443 -n aro-hcp
  kubectl port-forward svc/clusters-service 8000:8000 -n clusters-service
  ```

To access the CS Azure Postgres DB run

  ```sh
  eval $(make -C dev-infrastructure cs-miwi-pg-connect)
  psql -d clusters-service
  ```

To access the Maestro Azure Postgres DB run

  ```sh
  eval $(make -C dev-infrastructure maestro-miwi-pg-connect)
  psql -d maestro
  ```

## Observability

By default, metrics from infra/management services are ingested into Azure Managed Prometheus (AMP).

### Personal dev Kusto cluster

By default, a personal DEV environment sends its service logs to the shared dev Kusto cluster (via the arobit forwarder) and its alert events go nowhere: the alert Event Hub is not deployed for personal environments because data connections on the shared cluster could not be cleaned up reliably (see [PR #4614](https://github.com/Azure/ARO-HCP/pull/4614)).

You can instead deploy a dedicated low-cost Kusto cluster into your environment's regional resource group and route the EventHub-carried streams — **alert events** (`MonitoringEvents.alertEvents`) and **AKS audit logs** (`ServiceLogs.rawAksEvents`) — to it. arobit service logs keep flowing to the shared cluster either way. Maestro MQTT diagnostics are not routed.

Because the personal dev environment then hosts the alert events table, the fleet alert suppression controller's **Kusto compensation** (ARO-30656) is enabled in `pers`: alerts suppressed by an alert processing rule are still ingested into `MonitoringEvents.alertEvents` (pulled from the Azure Monitor alerts API of each workspace, deduplicated against the table itself), so they keep showing up in Kusto instead of vanishing while a suppression is active.

To enable it, set the following in `config/config.yaml` before deploying (the flag is off by default and only affects `DEPLOY_ENV=pers`):

  ```yaml
  clouds:
    dev:
      environments:
        pers:
          defaults:
            kusto:
              personalDev:
                enabled: true
  ```

Then (re-)run `make personal-dev-env`. The cluster is deployed as `kusto-pers-<regionShort>` (e.g. `kusto-pers-usw3test`) into your regional resource group (`hcp-underlay-pers-<regionShort>`), using the `Dev(No SLA)_Standard_E2a_v4` SKU with automatic stop enabled. It is tagged `aroHCPPurpose: personal-dev-logs` so it can be told apart from shared clusters.

Cost and lifecycle notes:

- The cluster stops automatically after 5 days without any data ingestion or queries (Azure-fixed interval). Environments that keep emitting alerts stay warm, since alert ingestion counts as activity — stop the cluster manually for deterministic cost control.
- `make personal-dev-kusto-stop` stops the cluster (compute charges stop, data is kept) and `make personal-dev-kusto-start` starts it again (takes ~10 minutes). `make personal-dev-kusto-status` shows its state. All three resolve the cluster for the current user automatically.
- While the cluster is stopped, events keep accumulating on the environment's Event Hubs (7-day retention) and are ingested from the consumer-group checkpoints once it is started again.
- Everything (cluster, Event Hubs, data connections) lives in your regional resource group, so it is removed together with the rest of your environment during cleanup.

## Cleanup

Besides the automated cleanup for non-persistent environments, you can manually delete your personal DEV environment with the following command, choosing to wait for the deletion to complete or not:

  ```bash
  make cleanup-entrypoint/Region CLEANUP_DRY_RUN=false CLEANUP_WAIT=true
  ```

## Responsibilities

- **Lifecycle**: The personal DEV environments lifecycle is the responsibility of the individual team member. This includes creating, updating, and deleting the environment as well as keeping track of recent change and bugfixes and applying them.

  > [!TIP]
  > Delete personal DEV environments when they are no longer needed to free up resources and prevent unnecessary costs.
  > If you require only a temporary personal DEV environment, don't mark it with `PERSIST=true`.

- **Security**: Your AKS clusters will have access to the shared Service Key Vault which contains certificates and credentials for identities that can act in the Red Hat ARO HCP subscription. Keep this in mind when working with your infrastructure.
