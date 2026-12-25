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

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/fleet/pkg/compute"
)

func TestValidate(t *testing.T) {
	validOptions := func() *RawControllerOptions {
		return &RawControllerOptions{
			CloudEnvironment:     "AzurePublicCloud",
			Region:               "westus3",
			CosmosURL:            "https://cosmos.example.com",
			CosmosName:           "fleet-db",
			ClustersServiceURL:   "https://cs.example.com",
			KubeNamespace:        "fleet-system",
			HealthzListenAddress: ":8080",
			MetricsListenAddress: ":8081",
			LeaderElectionID:     "fleet-controller",
			AlertSupPollInterval: time.Minute,
			AlertSupRetireAfter:  time.Hour,
			AlertSupScopeAMWs: []string{
				"hcps=/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Monitor/accounts/hcps-test",
				"services=/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Monitor/accounts/services-test",
			},
			AlertSupPromRuleGroupRG: "rules-rg",
			AlertSupICMMode:         "icm",
			AlertSupICMServiceID:    "12345",
			AlertSupICMBaseURL:      "https://icm.example.com",
		}
	}

	clearAlertSup := func(opts *RawControllerOptions) {
		opts.AlertSupScopeAMWs = nil
		opts.AlertSupPromRuleGroupRG = ""
		opts.AlertSupICMMode = ""
		opts.AlertSupICMServiceID = ""
		opts.AlertSupICMBaseURL = ""
		opts.AlertSupPollInterval = 0
		opts.AlertSupRetireAfter = 0
	}

	tests := []struct {
		name        string
		modify      func(opts *RawControllerOptions)
		wantErr     bool
		errContains string
	}{
		{
			name:   "all fields set",
			modify: func(opts *RawControllerOptions) {},
		},
		{
			name:    "missing cosmos-url",
			modify:  func(opts *RawControllerOptions) { opts.CosmosURL = "" },
			wantErr: true,
		},
		{
			name:    "missing cosmos-name",
			modify:  func(opts *RawControllerOptions) { opts.CosmosName = "" },
			wantErr: true,
		},
		{
			name:    "missing region",
			modify:  func(opts *RawControllerOptions) { opts.Region = "" },
			wantErr: true,
		},
		{
			name:    "missing clusters-service-url",
			modify:  func(opts *RawControllerOptions) { opts.ClustersServiceURL = "" },
			wantErr: true,
		},
		{
			name:    "missing kube-namespace",
			modify:  func(opts *RawControllerOptions) { opts.KubeNamespace = "" },
			wantErr: true,
		},
		{
			name:    "invalid cloud-environment",
			modify:  func(opts *RawControllerOptions) { opts.CloudEnvironment = "InvalidCloud" },
			wantErr: true,
		},
		{
			name: "alert suppression scopes require the ICM service ID in icm mode",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupICMServiceID = ""
			},
			wantErr:     true,
			errContains: "--alert-suppression-icm-service-id is required",
		},
		{
			name: "alert suppression scopes require the ICM base URL in icm mode",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupICMBaseURL = ""
			},
			wantErr:     true,
			errContains: "--alert-suppression-icm-base-url is required",
		},
		{
			name: "mock mode needs no ICM configuration",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupICMMode = "mock"
				opts.AlertSupICMServiceID = ""
				opts.AlertSupICMBaseURL = ""
			},
		},
		{
			// The auth token counts as alert suppression configuration: it
			// must not silently enable a half-configured controller.
			name: "alert suppression ICM auth token alone is rejected",
			modify: func(opts *RawControllerOptions) {
				clearAlertSup(opts)
				opts.AlertSupICMAuthToken = "some-user-token"
			},
			wantErr:     true,
			errContains: "--alert-suppression-scope is required",
		},
		{
			name: "the ICM auth token is accepted alongside full icm configuration",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupICMAuthToken = "some-user-token"
			},
		},
		{
			name: "leader election can be disabled for local development",
			modify: func(opts *RawControllerOptions) {
				opts.LeaderElectionDisabled = true
			},
		},
		{
			name: "an invalid ICM mode is rejected",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupICMMode = "carrier-pigeon"
			},
			wantErr:     true,
			errContains: "--alert-suppression-icm-mode must be",
		},
		{
			name: "an invalid ICM service ID is rejected",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupICMServiceID = "not-a-service-id"
			},
			wantErr:     true,
			errContains: "--alert-suppression-icm-service-id",
		},
		{
			name:   "alert suppression is disabled when no flag is set",
			modify: clearAlertSup,
		},
		{
			// Without the all-or-nothing gate this reaches NewController,
			// which rejects the missing scope and fails instantiation of
			// every fleet controllers.
			name: "alert suppression ICM configuration alone is rejected",
			modify: func(opts *RawControllerOptions) {
				clearAlertSup(opts)
				opts.AlertSupICMMode = "mock"
			},
			wantErr:     true,
			errContains: "--alert-suppression-scope is required",
		},
		{
			name: "alert suppression rule groups resource group alone is rejected",
			modify: func(opts *RawControllerOptions) {
				clearAlertSup(opts)
				opts.AlertSupPromRuleGroupRG = "rules-rg"
			},
			wantErr:     true,
			errContains: "--alert-suppression-scope is required",
		},
		{
			name: "alert suppression scopes require a positive poll interval",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupPollInterval = 0
			},
			wantErr:     true,
			errContains: "--alert-suppression-poll-interval must be positive",
		},
		{
			name: "alert suppression scope values must be scope=id pairs",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupScopeAMWs = []string{"not-a-pair"}
			},
			wantErr: true,
		},
		{
			name: "alert suppression scopes must be Azure Monitor Workspaces",
			modify: func(opts *RawControllerOptions) {
				opts.AlertSupScopeAMWs = []string{
					"hcps=/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm",
				}
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := validOptions()
			tt.modify(opts)

			_, err := opts.Validate(context.Background())
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if len(tt.errContains) > 0 && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("expected error to contain %q, got: %v", tt.errContains, err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

// TestValidateICMAuthTokenEnvFallback verifies the ICM auth token falls
// back to the ALERT_SUPPRESSION_ICM_AUTH_TOKEN environment variable when
// the flag is unset.
func TestValidateICMAuthTokenEnvFallback(t *testing.T) {
	t.Setenv("ALERT_SUPPRESSION_ICM_AUTH_TOKEN", "env-token")

	base := func() *RawControllerOptions {
		return &RawControllerOptions{
			CloudEnvironment:     "AzurePublicCloud",
			Region:               "westus3",
			CosmosURL:            "https://cosmos.example.com",
			CosmosName:           "fleet-db",
			ClustersServiceURL:   "https://cs.example.com",
			KubeNamespace:        "fleet-system",
			LeaderElectionID:     "fleet-controller",
			AlertSupPollInterval: time.Minute,
			AlertSupRetireAfter:  time.Hour,
			AlertSupScopeAMWs: []string{
				"hcps=/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Monitor/accounts/hcps-test",
			},
			AlertSupPromRuleGroupRG: "rules-rg",
			AlertSupICMMode:         "mock",
		}
	}

	// The env token alone is alert suppression configuration and must be
	// rejected like any other partial configuration.
	opts := base()
	opts.AlertSupScopeAMWs = nil
	opts.AlertSupPromRuleGroupRG = ""
	opts.AlertSupICMMode = ""
	_, err := opts.Validate(context.Background())
	require.ErrorContains(t, err, "--alert-suppression-scope is required")

	// Alongside the rest of the configuration it validates fine.
	_, err = base().Validate(context.Background())
	require.NoError(t, err)
}

func TestResolveNodePoolProfile(t *testing.T) {
	tests := []struct {
		name        string
		profile     string
		zoneCount   int
		wantZones   []string
		wantErr     bool
		errContains string
	}{
		{
			name:      "valid profile derives every zone of the region",
			profile:   compute.ProfileProduction,
			zoneCount: 4,
			wantZones: []string{"1", "2", "3", "4"},
		},
		{
			name:        "zero zone count is rejected",
			profile:     compute.ProfileProduction,
			zoneCount:   0,
			wantErr:     true,
			errContains: "region has 0 availability zones, fewer than the 3 required",
		},
		{
			name:        "invalid profile name",
			profile:     "not-a-real-profile",
			wantErr:     true,
			errContains: "not-a-real-profile",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := &RawControllerOptions{
				NodePoolProfile:                  tt.profile,
				AzureRegionAvailabilityZoneCount: tt.zoneCount,
			}

			profile, zones, err := resolveNodePoolProfile(opts)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if len(tt.errContains) > 0 && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("expected error to contain %q, got: %v", tt.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if profile == nil {
				t.Fatal("expected non-nil profile")
			}
			if !slices.Equal(zones, tt.wantZones) {
				t.Fatalf("zones = %v, want %v", zones, tt.wantZones)
			}
		})
	}
}
