FLEET_DIR := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))

-include ../setup-env.mk
-include ../setup-templatize-env.mk
-include ../.bingo/Variables.mk

ARO_HCP_REVISION ?= $(shell git rev-parse HEAD)
ARO_HCP_COMMIT_TIME ?= $(shell TZ=UTC git show -s --format=%cd --date=iso-strict-local ${ARO_HCP_REVISION})
ARO_HCP_IMAGE_REGISTRY ?= ${ARO_HCP_IMAGE_ACR}.azurecr.io
FLEET_IMAGE_TAG ?= $(or $(IMAGE_TAG),$(shell DETECT_DIRTY_GIT_WORKTREE=${DETECT_DIRTY_GIT_WORKTREE} DEPLOY_ENV=${DEPLOY_ENV} ../generate-tag.sh))
FLEET_GENERATED_IMAGE_REPOSITORY = $(shell DEPLOY_ENV=${DEPLOY_ENV} BASELINE_REPO=${FLEET_IMAGE_REPOSITORY} ../generate-repo.sh)
FLEET_TAGGED_IMAGE ?= $(ARO_HCP_IMAGE_REGISTRY)/$(FLEET_GENERATED_IMAGE_REPOSITORY):$(FLEET_IMAGE_TAG)

BINARY = fleet
LDFLAGS = -ldflags "\
	-X github.com/Azure/ARO-HCP/internal/version.CommitSHA=${ARO_HCP_REVISION}"
FLEET_SOURCES = $(shell find . -name '*.go' -o -name 'go.mod' -o -name 'go.sum')

.DEFAULT_GOAL := build

build: $(BINARY)
.PHONY: build

$(BINARY): $(FLEET_SOURCES) force-go-build
	go build $(LDFLAGS) -o $(BINARY) .

clean:
	rm -f $(BINARY)
.PHONY: clean

image:
	cd $(FLEET_DIR)/.. && \
	$(CONTAINER_ENGINE) build . --file fleet/Dockerfile \
		--build-arg PLATFORM=linux/amd64 \
		--build-arg ARO_HCP_REVISION=${ARO_HCP_REVISION} \
		--build-arg ARO_HCP_COMMIT_TIME=${ARO_HCP_COMMIT_TIME} \
		--tag ${FLEET_TAGGED_IMAGE}
.PHONY: image

build-and-push: image $(ORAS) $(YQ)
	$(acr-login)
	@LOCAL_DIGEST=$$($(CONTAINER_ENGINE) image inspect --format '{{.Id}}' ${FLEET_TAGGED_IMAGE} | sed 's/sha256://'); \
	REMOTE_DIGEST=$$($(ORAS) manifest fetch ${FLEET_TAGGED_IMAGE} 2>/dev/null | $(YQ) .config.digest | sed 's/sha256://'); \
	if [ "$$LOCAL_DIGEST" = "$$REMOTE_DIGEST" ]; then \
		echo "Image ${FLEET_TAGGED_IMAGE} already up to date in registry, skipping push"; \
	else \
		$(CONTAINER_ENGINE) push ${FLEET_TAGGED_IMAGE}; \
	fi
.PHONY: build-and-push

deploy: build-and-push record-override
	make -C .. pipeline/Fleet OVERRIDE_CONFIG_FILE=$(OVERRIDE_CONFIG_FILE)
.PHONY: deploy

MAKE_RUN_TS := $(shell date +%s)
OVERRIDE_CONFIG_FILE ?= /tmp/fleet-override-config-$(MAKE_RUN_TS).yaml

record-override: $(YQ) $(ORAS)
	@az acr login --name ${ARO_HCP_IMAGE_ACR} --expose-token --output tsv --query accessToken | \
		$(ORAS) login ${ARO_HCP_IMAGE_REGISTRY} \
			--username 00000000-0000-0000-0000-000000000000 \
			--password-stdin

	@DIGEST=$$($(ORAS) manifest fetch --descriptor ${FLEET_TAGGED_IMAGE} | $(YQ) .digest); \
	$(YQ) eval -n "\
		.clouds.dev.environments.$(DEPLOY_ENV).defaults.fleet.image.registry = \"$(ARO_HCP_IMAGE_REGISTRY)\" | \
		.clouds.dev.environments.$(DEPLOY_ENV).defaults.fleet.image.repository = \"$(FLEET_GENERATED_IMAGE_REPOSITORY)\" | \
		.clouds.dev.environments.$(DEPLOY_ENV).defaults.fleet.image.digest = \"$$DIGEST\" \
	" > $(OVERRIDE_CONFIG_FILE)
.PHONY: record-override

record-latest-override: $(YQ)
	@../hack/record-latest-image-override.sh \
		"$(ARO_HCP_IMAGE_ACR)" "$(ARO_HCP_IMAGE_REGISTRY)" \
		"$(FLEET_IMAGE_REPOSITORY)" "$(DEPLOY_ENV)" \
		"fleet" "$(OVERRIDE_CONFIG_FILE)" "$(YQ)"
.PHONY: record-latest-override

# Always consult Go's build cache, including for dependency-only changes.
.PHONY: force-go-build
force-go-build:

# Run the fleet controller-manager as a local process against the
# personal dev environment (DEPLOY_ENV defaults to "pers"). Flag values
# come from the rendered config (Env.mk) plus a few az CLI lookups for
# values that only exist as deployment-time placeholders (the CosmosDB
# document endpoint and the Azure Monitor Workspace resource IDs).
#
# Requirements:
#   - az CLI logged in to the personal dev subscription (the CosmosDB
#     account and AMWs are resolved with az; CosmosDB authenticates via
#     DefaultAzureCredential, i.e. your az login, and the account has
#     public network access in dev environments).
#   - Your user needs the Cosmos data-plane role, granted to the current
#     user by `make infra.cosmos.access` during personal-dev-env setup.
#   - Scale down the deployed controller-manager while testing
#     (kubectl -n fleet scale deploy/fleet --replicas=0): leader election
#     is disabled for the local instance, so two writers would conflict.
#
# Overrides (all optional):
#   ALERT_SUPPRESSION_ICM_AUTH_TOKEN   ICM bearer token (env var; read
#                                      directly by the controller, e.g. a
#                                      user token from the ICM UI)
#   ALERT_SUPPRESSION_ICM_MODE=icm     render into the real ICM API
#                                      instead of the rendered default
#                                      (mock in personal dev)
#   ALERT_SUPPRESSION_ICM_SERVICE_ID   ICM service owning the rules
#                                      (defaults to the configured
#                                      service ID, 25741)
#   CLUSTERS_SERVICE_URL               the local process cannot reach the
#                                      in-cluster service, so it defaults
#                                      to an unreachable address; the
#                                      controllers that need it log errors
#                                      but alert suppression does not
#                                      depend on it.
local-run: build
	@if [ "$(ALERT_SUPPRESSION_ICM_MODE)" = "icm" ] && [ -z "$${ALERT_SUPPRESSION_ICM_AUTH_TOKEN:-}" ]; then \
		echo "WARNING: ALERT_SUPPRESSION_ICM_AUTH_TOKEN is not set; ICM calls will authenticate via the Azure credential chain."; \
	fi; \
	set -euo pipefail; \
	COSMOS_URL=$$(az cosmosdb show --name "$(COSMOS_ACCOUNT_NAME)" --resource-group "$(REGIONAL_RESOURCEGROUP)" --query documentEndpoint --output tsv); \
	SVC_AMW_ID=$$(az resource show --name "$(SVC_AMW_NAME)" --resource-group "$(REGIONAL_RESOURCEGROUP)" --resource-type "Microsoft.Monitor/accounts" --query id --output tsv); \
	HCP_AMW_ID=$$(az resource show --name "$(HCP_AMW_NAME)" --resource-group "$(REGIONAL_RESOURCEGROUP)" --resource-type "Microsoft.Monitor/accounts" --query id --output tsv); \
	echo "cosmos: $$COSMOS_URL"; \
	echo "scopes: services=$$SVC_AMW_ID"; \
	echo "        hcps=$$HCP_AMW_ID"; \
	./$(BINARY) controller \
		--cloud-environment "$(AZURE_CLOUD_ENVIRONMENT_NAME)" \
		--region "$(LOCATION)" \
		--cosmos-url "$$COSMOS_URL" \
		--cosmos-name "$(COSMOS_ACCOUNT_NAME)" \
		--clusters-service-url "$(CLUSTERS_SERVICE_URL)" \
		--kube-namespace "$(FLEET_K8S_NAMESPACE)" \
		--leader-election-id "fleet-controller-local" \
		--leader-election-disabled \
		--alert-suppression-scope "services=$$SVC_AMW_ID" \
		--alert-suppression-scope "hcps=$$HCP_AMW_ID" \
		--alert-suppression-poll-interval "$(ALERT_SUPPRESSION_POLL_INTERVAL)" \
		--alert-suppression-retire-after "$(ALERT_SUPPRESSION_RETIRE_AFTER)" \
		--alert-suppression-rule-groups-resource-group "$(REGIONAL_RESOURCEGROUP)" \
		--alert-suppression-icm-mode "$(ALERT_SUPPRESSION_ICM_MODE)" \
		--alert-suppression-icm-service-id "$(ALERT_SUPPRESSION_ICM_SERVICE_ID)" \
		--alert-suppression-icm-base-url "$(ALERT_SUPPRESSION_ICM_BASE_URL)" \
		--nodepool-profile "$(FLEET_NODEPOOL_PROFILE)" \
		--azure-region-availability-zone-count "$(AZURE_REGION_AVAILABILITY_ZONE_COUNT)"
.PHONY: local-run

# The local process cannot reach the in-cluster clusters-service DNS name.
# The lifecycle controllers that call it will log errors; alert suppression
# does not depend on it. Override with CLUSTERS_SERVICE_URL=... if needed.
CLUSTERS_SERVICE_URL ?= http://127.0.0.1:9

