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

package fleetapihelpers

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
)

const alertDocumentNameSeparator = "~"

var (
	validAmwScopes = []string{"hcps", "services"}
)

// AlertDocumentName returns the name portion of the resourceID for both
// AlertRuleCatalogEntry and AlertSuppressionRule documents.
func AlertDocumentName(scope, alertRuleName string) (string, error) {
	if err := validateAlertScope(scope); err != nil {
		return "", err
	}
	if err := validateAlertRuleName(alertRuleName); err != nil {
		return "", err
	}
	return scope + alertDocumentNameSeparator + strings.ReplaceAll(alertRuleName, "/", alertDocumentNameSeparator), nil
}

// ToAlertRuleCatalogEntryResourceID constructs the resource ID for an alert
// rule catalog entry:
// /providers/Microsoft.RedHatOpenShift/alertRuleCatalogEntries/{scope~alertRuleName}
func ToAlertRuleCatalogEntryResourceID(scope, alertRuleName string) (*azcorearm.ResourceID, error) {
	resourceID, err := ToAlertRuleCatalogEntryResourceIDString(scope, alertRuleName)
	if err != nil {
		return nil, err
	}
	return azcorearm.ParseResourceID(resourceID)
}

// ToAlertRuleCatalogEntryResourceIDString returns the lowercased resource ID
// string for an alert rule catalog entry, or an error if the (scope,
// alertRuleName) pair is not a valid alert document identity.
func ToAlertRuleCatalogEntryResourceIDString(scope, alertRuleName string) (string, error) {
	return toAlertDocumentResourceIDString(fleetapi.AlertRuleCatalogEntryResourceType, scope, alertRuleName)
}

// ToAlertSuppressionRuleResourceID constructs the resource ID for an alert
// suppression rule:
// /providers/Microsoft.RedHatOpenShift/alertSuppressionRules/{scope~alert rule name}
func ToAlertSuppressionRuleResourceID(scope, alertRuleName string) (*azcorearm.ResourceID, error) {
	resourceID, err := ToAlertSuppressionRuleResourceIDString(scope, alertRuleName)
	if err != nil {
		return nil, err
	}
	return azcorearm.ParseResourceID(resourceID)
}

// ToAlertSuppressionRuleResourceIDString returns the lowercased resource ID
// string for an alert suppression rule, or an error if the (scope,
// alertRuleName) pair is not a valid alert document identity.
func ToAlertSuppressionRuleResourceIDString(scope, alertRuleName string) (string, error) {
	return toAlertDocumentResourceIDString(fleetapi.AlertSuppressionRuleResourceType, scope, alertRuleName)
}

func toAlertDocumentResourceIDString(resourceType azcorearm.ResourceType, scope, alertRuleName string) (string, error) {
	name, err := AlertDocumentName(scope, alertRuleName)
	if err != nil {
		return "", err
	}
	return strings.ToLower(path.Join(
		"/providers", resourceType.String(), name,
	)), nil
}

func parseAlertDocumentName(name string) (scope, alertRuleName string, err error) {
	scope, encoded, found := strings.Cut(name, alertDocumentNameSeparator)
	if !found || scope == "" || encoded == "" {
		return "", "", fmt.Errorf("invalid alert document name %q: expected <scope>%s<alert rule name>",
			name, alertDocumentNameSeparator)
	}
	if err := validateAlertScope(scope); err != nil {
		return "", "", err
	}
	alertRuleName = strings.ReplaceAll(encoded, alertDocumentNameSeparator, "/")
	if err := validateAlertRuleName(alertRuleName); err != nil {
		return "", "", err
	}
	return scope, alertRuleName, nil
}


func validateAlertScope(scope string) error {
	if scope == "" {
		return errors.New("scope must not be empty")
	}

	if !slices.Contains(validAmwScopes, scope) {
		return fmt.Errorf("scope %q must one of: %q", scope, strings.Join(validAmwScopes, ","))
	}
	return nil
}

func validateAlertRuleName(alertRuleName string) error {
	if alertRuleName == "" {
		return errors.New("alert rule name must not be empty")
	}
	if strings.Contains(alertRuleName, alertDocumentNameSeparator) {
		return fmt.Errorf("alert rule name %q must not contain %q", alertRuleName, alertDocumentNameSeparator)
	}
	return nil
}

