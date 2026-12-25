# Local development values for the fleet controller-manager, rendered from
# config/config.yaml by the templatize machinery (see ../setup-templatize-env.mk
# and the cluster-service Env.mk for the established pattern). Pipeline-
# injected values win: every variable is ?=.
#
# Run `make local-run` in this directory to consume these.

LOCATION ?= {{ .region }}
ARO_HCP_IMAGE_ACR ?= {{ .acr.svc.name }}
FLEET_IMAGE_REPOSITORY ?= {{ .fleet.image.repository }}

REGIONAL_RESOURCEGROUP ?= {{ .regionRG }}
COSMOS_ACCOUNT_NAME ?= {{ .frontend.cosmosDB.name }}
SVC_AMW_NAME ?= {{ .monitoring.svcWorkspaceName }}
HCP_AMW_NAME ?= {{ .monitoring.hcpWorkspaceName }}
FLEET_K8S_NAMESPACE ?= {{ .fleet.k8s.namespace }}
FLEET_NODEPOOL_PROFILE ?= {{ .fleet.nodePoolPlanning.profile }}
AZURE_CLOUD_ENVIRONMENT_NAME ?= {{ .cloudEnvironmentName }}
AZURE_REGION_AVAILABILITY_ZONE_COUNT ?= {{ .azureRegionAvailabilityZoneCount }}

# Alert suppression controller values, mirroring the deployment manifest.
# Alert suppression is enabled by local-run passing the scopes and the
# values below; ICM mode/service ID can be overridden on the command line
# (the rendered personal dev config defaults icmMode to "mock").
ALERT_SUPPRESSION_POLL_INTERVAL ?= {{ .fleet.alertSuppression.pollInterval }}
ALERT_SUPPRESSION_RETIRE_AFTER ?= {{ .fleet.alertSuppression.retireAfter }}
ALERT_SUPPRESSION_ICM_MODE ?= {{ .fleet.alertSuppression.icmMode }}
ALERT_SUPPRESSION_ICM_SERVICE_ID ?= {{ .fleet.alertSuppression.icmServiceId }}
ALERT_SUPPRESSION_ICM_BASE_URL ?= {{ .fleet.alertSuppression.icmBaseUrl }}
