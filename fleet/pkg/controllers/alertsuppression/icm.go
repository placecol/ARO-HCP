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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// ICM alert suppression rule (ASR) management API constants, per the
// "Working with Suppression Rule Management API" documentation for the
// v3suppressionrules surface.
const (
	// icmActionTypeSuppress is the only action type the controller renders.
	icmActionTypeSuppress = "alertsuppress"

	// icmSuppressionModeSuppress withholds the ICM page for a matching
	// alert. "DoNotSuppress" would override other rules; never rendered.
	icmSuppressionModeSuppress = "Suppress"

	// icmTriggerEventAlertIngest is the only trigger event the ICM ASR API
	// accepts today; suppression happens at alert ingestion.
	icmTriggerEventAlertIngest = "alert.Ingest"

	// icmRuleStatusActive is the status of a live rendered rule. The only
	// other status the API accepts on create is "Disabled"; "Deprecated"
	// is a read-only tombstone for deleted rules.
	icmRuleStatusActive = "Active"

	// ICM Owner IdTypes. The numeric service ID is preferred; the public
	// (GUID) service ID is accepted so either can be configured.
	icmOwnerIDTypeServiceID       = "icm.ServiceId"
	icmOwnerIDTypeServicePublicID = "icm.ServicePublicId"

	// Condition fields. RoutingId and CorrelationId are core ICM fields.
	icmConditionFieldRoutingID     = "incident.RoutingId"
	icmConditionFieldCorrelationID = "incident.CorrelationId"

	// icmRoutingIDTestValue is a hardcoded routing ID condition value
	// carried by every rule the controller renders, gating suppression to
	// alerts routed as ARO-HCP-DEV. This is a deliberate safety net while
	// the ICM ASR mechanism is under test: production alerts route with
	// different routing IDs and can never match a rendered rule.
	//
	// TODO(ARO-30656): remove (or make configurable) once suppression is
	// cleared for production.
	icmRoutingIDTestValue = "ARO-HCP-DEV"

	icmConditionOperatorEquals = "Equals"
	// icmConditionOperatorStartsWith matches correlation IDs that begin
	// with the filter value. The name follows the suppression rule
	// condition operator naming; confirm against the Rule Condition
	// Fields documentation if the API rejects it.
	icmConditionOperatorStartsWith = "StartsWith"
	icmConditionValueTypeRawString = "raw.String"
)

// SuppressionRule is the ICM suppression rule API model. JSON field names
// are PascalCase, per the ICM API. Times are RFC 3339 with a UTC offset
// (e.g. "2019-08-20T00:52:36.7944383+00:00").
type SuppressionRule struct {
	// ID is the numeric rule ID, ignored on create and populated on get.
	ID string `json:"Id,omitempty"`
	// MatchRaisingLocation is always false: ARO-HCP alerts carry no
	// meaningful ICM raising location.
	MatchRaisingLocation bool `json:"MatchRaisingLocation"`
	// StartTime is when the rule takes effect.
	StartTime time.Time `json:"StartTime"`
	// EndTime is when the rule stops taking effect (must be at least five
	// minutes after StartTime).
	EndTime time.Time `json:"EndTime"`
	// Name is a unique name for the rule.
	Name string `json:"Name"`
	// Description carries the rule's human description, prefixed with the
	// controller's ownership metadata (see ownershipDescription).
	Description string `json:"Description"`
	// Owner is the ICM service the rule belongs to.
	Owner Owner `json:"Owner"`
	// Status is "Active" or "Disabled" on write; "Deprecated" on a deleted
	// rule not yet purged.
	Status string `json:"Status"`
	// Priority orders rule evaluation (descending).
	Priority int `json:"Priority"`
	// TriggerEvents is always ["alert.Ingest"].
	TriggerEvents []string `json:"TriggerEvents"`
	// Conditions are the alert match criteria, ANDed together.
	Conditions []RuleCondition `json:"Conditions"`
	// ActionType is always "alertsuppress".
	ActionType string `json:"ActionType"`
	// Action configures the suppression mode.
	Action SuppressionAction `json:"Action"`
}

// Owner identifies the ICM service owning a rule.
type Owner struct {
	// IDType is "icm.ServiceId" (numeric) or "icm.ServicePublicId" (GUID).
	IDType string `json:"IdType"`
	// ID is the numeric or public service ID.
	ID string `json:"Id"`
}

// RuleCondition matches one alert field. Conditions of one rule are ANDed;
// values within a condition are OR'd.
type RuleCondition struct {
	// Field is the ICM alert field to match (e.g. incident.CorrelationId).
	Field string `json:"Field"`
	// Operator is "Equals" for the fields the controller matches on.
	Operator string `json:"Operator"`
	// Value holds the OR'd match values.
	Value []string `json:"Value"`
	// ValueType is "raw.String" for the fields the controller matches on.
	ValueType string `json:"ValueType"`
}

// SuppressionAction configures what a triggered rule does to the alert.
type SuppressionAction struct {
	// SuppressionMode is "Suppress" or "DoNotSuppress".
	SuppressionMode string `json:"SuppressionMode"`
}

// ParseOwnerID derives the ICM Owner (IdType + ID) from a configured
// service ID, accepting either the numeric service ID or the public (GUID)
// service ID.
func ParseOwnerID(serviceID string) (Owner, error) {
	trimmed := strings.TrimSpace(serviceID)
	if trimmed == "" {
		return Owner{}, errors.New("ICM service ID is empty")
	}
	if _, err := strconv.Atoi(trimmed); err == nil {
		return Owner{IDType: icmOwnerIDTypeServiceID, ID: trimmed}, nil
	}
	if isGUID(trimmed) {
		return Owner{IDType: icmOwnerIDTypeServicePublicID, ID: trimmed}, nil
	}
	return Owner{}, fmt.Errorf("%q is neither a numeric ICM service ID nor a public (GUID) service ID", serviceID)
}

func isGUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}
	return true
}

// suppressionRuleClient is the suppression actual-state API the controller
// converges into. The production implementation talks to the ICM
// v3suppressionrules API; the mock implementation is an in-process,
// in-memory store used where ICM is unavailable (dev, int, and personal
// environments). Rule management — not actual alert suppression — is what
// these environments exercise.
type suppressionRuleClient interface {
	// listByService returns every suppression rule owned by the configured
	// ICM service.
	listByService(ctx context.Context) ([]SuppressionRule, error)
	// create creates a new rule and returns it with its server-assigned
	// ID. Rule names must be unique; a name collision is an error.
	create(ctx context.Context, rule SuppressionRule) (SuppressionRule, error)
	// delete removes the rule with the given ID. Deleting an absent rule
	// is success (an absent rule is the desired state).
	delete(ctx context.Context, ruleID string) error
}

// ICM ASR modes.
const (
	// ICMModeICM renders suppressions into the real ICM suppression rule
	// API (production).
	ICMModeICM = "icm"
	// ICMModeMock renders suppressions into the controller's in-memory
	// rule store (dev, int, personal environments where ICM ASR is not
	// reachable). Rules are managed exactly like real ones — created,
	// listed, drifted, and deleted on the same schedule — but vanish when
	// the controller pod restarts, which is fine: the rendered state is
	// rebuilt from the catalog on startup, and no real alerts are
	// suppressed in these environments anyway.
	ICMModeMock = "mock"
)

// newSuppressionRuleClient builds the suppression actual-state client for
// the configured mode.
func newSuppressionRuleClient(mode, baseURL, serviceID, authToken string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (suppressionRuleClient, error) {
	switch strings.ToLower(mode) {
	case ICMModeMock:
		// No ICM access needed; the mock accepts the (possibly empty)
		// service ID so dev environments need no ICM configuration.
		return newMockASRClient(), nil
	case ICMModeICM:
		return newICMASRClient(baseURL, serviceID, authToken, credential, clientOptions)
	default:
		return nil, fmt.Errorf("alert suppression ICM mode %q must be %q or %q", mode, ICMModeICM, ICMModeMock)
	}
}

// icmASRClient implements suppressionRuleClient against the ICM
// v3suppressionrules REST API. Authentication is either a static bearer
// token (--alert-suppression-icm-auth-token, for manual testing in
// restrictive environments where a user token acquired from the ICM UI is
// the only option) or an AAD token obtained from the fleet managed
// identity (which carries the ICM suppression rule management role).
type icmASRClient struct {
	endpoint   *url.URL
	owner      Owner
	credential azcore.TokenCredential
	authToken  string
	aadScope   string
	httpClient *http.Client
}

var _ suppressionRuleClient = &icmASRClient{}

func newICMASRClient(baseURL, serviceID, authToken string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*icmASRClient, error) {
	if authToken == "" && credential == nil {
		return nil, fmt.Errorf("alert suppression requires an Azure credential to authenticate to ICM")
	}
	endpoint, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil || !endpoint.IsAbs() || endpoint.Host == "" {
		return nil, fmt.Errorf("alert suppression ICM base URL %q is not a valid absolute URL", baseURL)
	}
	owner, err := ParseOwnerID(serviceID)
	if err != nil {
		return nil, fmt.Errorf("alert suppression ICM service ID: %w", err)
	}

	transport := policy.Transporter(roundTripperTransporter{rt: http.DefaultTransport})
	if clientOptions != nil && clientOptions.Transport != nil {
		transport = clientOptions.Transport
	}

	// ICM accepts AAD tokens for its API's resource; the scope is the API
	// root with the .default suffix.
	aadScope := fmt.Sprintf("%s://%s/.default", endpoint.Scheme, endpoint.Host)

	return &icmASRClient{
		endpoint:   endpoint,
		owner:      owner,
		credential: credential,
		authToken:  authToken,
		aadScope:   aadScope,
		httpClient: &http.Client{
			Transport: &icmAuthTransport{
				next:       transport,
				credential: credential,
				authToken:  authToken,
				scope:      aadScope,
			},
		},
	}, nil
}

// icmAuthTransport injects the bearer token into every request — either
// the configured static token or one acquired from the credential — and
// records each attempt on the controller's API request metric.
type icmAuthTransport struct {
	next       policy.Transporter
	credential azcore.TokenCredential
	authToken  string
	scope      string
}

// RoundTrip implements http.RoundTripper.
func (t *icmAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token := t.authToken
	if token == "" {
		acquired, err := t.credential.GetToken(req.Context(), policy.TokenRequestOptions{Scopes: []string{t.scope}})
		if err != nil {
			return nil, fmt.Errorf("acquiring ICM access token: %w", err)
		}
		token = acquired.Token
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := t.next.Do(req)
	recordAPIRequest(req, resp)
	return resp, err
}

// roundTripperTransporter adapts an http.RoundTripper to azcore's
// Transporter interface.
type roundTripperTransporter struct {
	rt http.RoundTripper
}

func (r roundTripperTransporter) Do(req *http.Request) (*http.Response, error) {
	return r.rt.RoundTrip(req)
}

func (c *icmASRClient) listByService(ctx context.Context) ([]SuppressionRule, error) {
	// The API exposes one route per owner ID type.
	path := fmt.Sprintf("/v3suppressionrules/service/%s", c.owner.ID)
	if c.owner.IDType == icmOwnerIDTypeServicePublicID {
		path = fmt.Sprintf("/v3suppressionrules/service/publicId/%s", c.owner.ID)
	}

	var rules []SuppressionRule
	if err := c.do(ctx, http.MethodGet, path, nil, &rules); err != nil {
		return nil, fmt.Errorf("listing ICM suppression rules: %w", err)
	}
	return rules, nil
}

func (c *icmASRClient) create(ctx context.Context, rule SuppressionRule) (SuppressionRule, error) {
	var created SuppressionRule
	if err := c.do(ctx, http.MethodPost, "/v3suppressionrules", rule, &created); err != nil {
		return SuppressionRule{}, fmt.Errorf("creating ICM suppression rule %q: %w", rule.Name, err)
	}
	return created, nil
}

func (c *icmASRClient) delete(ctx context.Context, ruleID string) error {
	err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/v3suppressionrules/%s", ruleID), nil, nil)
	if isHTTPNotFound(err) {
		// An absent rule is the desired state; treat as success.
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting ICM suppression rule %q: %w", ruleID, err)
	}
	return nil
}

// do issues one request against the ICM API, marshalling the request body
// and (for 2xx responses) unmarshalling the response into out. Error
// responses are returned as *icmAPIError carrying the status and body.
func (c *icmASRClient) do(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.endpoint.JoinPath(path).String(), payload)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxICMResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &icmAPIError{statusCode: resp.StatusCode, body: string(responseBody)}
	}
	if out == nil {
		return nil
	}
	return decodeSuppressionRules(responseBody, out)
}

const maxICMResponseBytes = 16 << 20 // 16 MiB

// icmAPIError is a non-2xx ICM API response.
type icmAPIError struct {
	statusCode int
	body       string
}

func (e *icmAPIError) Error() string {
	body := e.body
	if len(body) > 512 {
		body = body[:512]
	}
	return fmt.Sprintf("ICM API returned status %d: %s", e.statusCode, body)
}

func isHTTPNotFound(err error) bool {
	var apiErr *icmAPIError
	return errors.As(err, &apiErr) && apiErr.statusCode == http.StatusNotFound
}

// decodeSuppressionRules decodes an ICM API response body into out. The
// documented query routes return the rule set, but the exact envelope is
// not specified; both a bare JSON array and {"value": [...]}-style
// envelopes are accepted. Single-object responses decode into a
// *SuppressionRule target directly.
func decodeSuppressionRules(body []byte, out any) error {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil
	}

	if target, ok := out.(*SuppressionRule); ok {
		if strings.HasPrefix(trimmed, "[") {
			return fmt.Errorf("expected a single ICM suppression rule, got an array")
		}
		return json.Unmarshal(body, target)
	}

	if strings.HasPrefix(trimmed, "[") {
		return json.Unmarshal(body, out)
	}

	// Envelope variants: {"value": [...]} / {"Value": [...]}.
	for _, key := range []string{"value", "Value"} {
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(body, &envelope); err != nil {
			return err
		}
		if raw, ok := envelope[key]; ok {
			return json.Unmarshal(raw, out)
		}
	}
	return fmt.Errorf("ICM API response is neither a rule array nor a wrapped array: %.200s", trimmed)
}

// mockASRClient is the in-memory suppressionRuleClient used in dev, int,
// and personal environments. It mimics the ICM API's contract: unique rule
// names, server-assigned numeric IDs, and idempotent deletes.
//
// Unlike the real client (whose transport records every request attempt),
// the mock never issues an HTTP request — so it records its operations on
// the same apiRequestsTotal metric itself, keeping dashboards and alerts
// that watch alertsuppression_api_requests_total meaningful in mock-mode
// environments. Each operation is recorded as a successful request with
// the HTTP method the equivalent ICM API call would use.
type mockASRClient struct {
	mu     sync.Mutex
	rules  map[string]SuppressionRule // keyed by rule ID
	nextID int
}

func newMockASRClient() *mockASRClient {
	return &mockASRClient{rules: make(map[string]SuppressionRule)}
}

func recordMockAPIRequest(operation, statusCode string) {
	apiRequestsTotal.WithLabelValues("v3suppressionrules", operation, statusCode).Inc()
}

var _ suppressionRuleClient = &mockASRClient{}

func (m *mockASRClient) listByService(_ context.Context) ([]SuppressionRule, error) {
	recordMockAPIRequest(http.MethodGet, "200")
	m.mu.Lock()
	defer m.mu.Unlock()
	rules := make([]SuppressionRule, 0, len(m.rules))
	for _, rule := range m.rules {
		rules = append(rules, rule)
	}
	// Deterministic order (by ID) keeps tests stable.
	sort.Slice(rules, func(i, j int) bool {
		a, _ := strconv.Atoi(rules[i].ID)
		b, _ := strconv.Atoi(rules[j].ID)
		return a < b
	})
	return rules, nil
}

func (m *mockASRClient) create(_ context.Context, rule SuppressionRule) (SuppressionRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.rules {
		if strings.EqualFold(existing.Name, rule.Name) {
			recordMockAPIRequest(http.MethodPost, "409")
			return SuppressionRule{}, fmt.Errorf("a suppression rule named %q already exists", rule.Name)
		}
	}
	recordMockAPIRequest(http.MethodPost, "200")
	m.nextID++
	created := rule
	created.ID = strconv.Itoa(m.nextID)
	m.rules[created.ID] = created
	return created, nil
}

func (m *mockASRClient) delete(_ context.Context, ruleID string) error {
	recordMockAPIRequest(http.MethodDelete, "200")
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rules, ruleID)
	return nil
}
