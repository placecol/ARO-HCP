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
	"regexp"
	"strings"
	"time"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
	"github.com/Azure/azure-kusto-go/azkustoingest"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

// DefaultCompensationTable is the Kusto table the alert events Event Hub
// ingestion path materializes (MonitoringEvents.alertEvents); compensation
// writes its rows there so the two paths are interchangeable downstream.
const DefaultCompensationTable = "alertEvents"

// kustoIdentifierPattern matches the Kusto identifiers (database and table
// names) the controller embeds in queries. Everything else the controller
// puts in a query is a quoted string literal.
var kustoIdentifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

// alertEventsIngestionMapping maps the JSON rows the controller ingests to
// the alert events table columns. The columns mirror the table's own
// rawAlertEventsTransform, except that the alert resource's name is the
// alert rule identity ("<rule group>/<alert name>"), its context plays the
// role of alertContext, and suppressed marks the row as compensated.
const alertEventsIngestionMapping = `[
 {"Column":"alertId","Path":"$.alertId","DataType":"string"},
 {"Column":"alertRule","Path":"$.alertRule","DataType":"string"},
 {"Column":"severity","Path":"$.severity","DataType":"string"},
 {"Column":"monitorCondition","Path":"$.monitorCondition","DataType":"string"},
 {"Column":"signalType","Path":"$.signalType","DataType":"string"},
 {"Column":"monitoringService","Path":"$.monitoringService","DataType":"string"},
 {"Column":"firedDateTime","Path":"$.firedDateTime","DataType":"datetime"},
 {"Column":"resolvedDateTime","Path":"$.resolvedDateTime","DataType":"datetime"},
 {"Column":"targetResourceId","Path":"$.targetResourceId","DataType":"string"},
 {"Column":"targetResourceType","Path":"$.targetResourceType","DataType":"string"},
 {"Column":"alertContext","Path":"$.alertContext","DataType":"dynamic"},
 {"Column":"region","Path":"$.region","DataType":"string"},
 {"Column":"suppressed","Path":"$.suppressed","DataType":"bool"}
]`

// kustoAlertStore reads and writes the alert events table on the region's
// Kusto cluster. It is the compensating replacement for the Event Hub
// action group a suppression's alert processing rules remove: instead of
// pushing through the hub — whose namespace is locked down to trusted
// Azure services — the controller ingests directly, following the same
// pattern as the arobit forwarder (workload identity, database-scoped
// ingestor permissions).
type kustoAlertStore struct {
	client   *azkustodata.Client
	ingestor *azkustoingest.Ingestion
	database string
	table    string
}

var _ alertEventStore = &kustoAlertStore{}

// newKustoAlertStore connects to the alert events database. queryURI is
// the cluster's query endpoint and ingestionURI its data ingestion
// endpoint.
func newKustoAlertStore(queryURI, ingestionURI, database, table string, credential azcore.TokenCredential) (*kustoAlertStore, error) {
	for _, identifier := range []string{database, table} {
		if !kustoIdentifierPattern.MatchString(identifier) {
			return nil, fmt.Errorf("%q is not a valid kusto identifier", identifier)
		}
	}

	client, err := azkustodata.New(azkustodata.NewConnectionStringBuilder(queryURI).WithTokenCredential(credential))
	if err != nil {
		return nil, fmt.Errorf("creating kusto query client: %w", err)
	}
	ingestor, err := azkustoingest.New(
		azkustodata.NewConnectionStringBuilder(ingestionURI).WithTokenCredential(credential),
		azkustoingest.WithDefaultDatabase(database),
	)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("creating kusto ingestion client: %w", err)
	}
	return &kustoAlertStore{
		client:   client,
		ingestor: ingestor,
		database: database,
		table:    table,
	}, nil
}

func (s *kustoAlertStore) existingAlertIDs(ctx context.Context, alertIDs []string) (map[string]struct{}, error) {
	quoted := make([]string, 0, len(alertIDs))
	for _, id := range alertIDs {
		quoted = append(quoted, "'"+kustoEscapeString(id)+"'")
	}
	query := kql.New("").
		AddUnsafe(s.table).
		AddUnsafe(" | where alertId in (" + strings.Join(quoted, ",") + ") | project alertId")

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dataset, err := s.client.Query(ctx, s.database, query,
		azkustodata.NoTruncation(),
		azkustodata.ServerTimeout(2*time.Minute),
	)
	if err != nil {
		return nil, err
	}
	existing := make(map[string]struct{})
	for _, table := range dataset.Tables() {
		if !table.IsPrimaryResult() {
			continue
		}
		for _, row := range table.Rows() {
			alertID, err := row.StringByName("alertId")
			if err != nil {
				return nil, err
			}
			existing[alertID] = struct{}{}
		}
	}
	return existing, nil
}

func (s *kustoAlertStore) ingestAlert(ctx context.Context, alert alertRecord) error {
	row, err := json.Marshal(alert.alertEventRow())
	if err != nil {
		return fmt.Errorf("encoding alert %q: %w", alert.ID, err)
	}

	// Queued (managed) ingestion: Kusto persists the data even if the
	// controller restarts before the ingestion completes.
	if _, err := s.ingestor.FromReader(ctx, bytes.NewReader(row),
		azkustoingest.Database(s.database),
		azkustoingest.Table(s.table),
		azkustoingest.FileFormat(azkustoingest.MultiJSON),
		azkustoingest.IngestionMapping(alertEventsIngestionMapping, azkustoingest.MultiJSON),
	); err != nil {
		return err
	}
	return nil
}

func (s *kustoAlertStore) close() error {
	return errors.Join(s.ingestor.Close(), s.client.Close())
}

// alertEventRow is one ingested row of the alert events table. JSON tags
// match alertEventsIngestionMapping.
type alertEventRow struct {
	AlertID            string          `json:"alertId"`
	AlertRule          string          `json:"alertRule"`
	Severity           string          `json:"severity"`
	MonitorCondition   string          `json:"monitorCondition"`
	SignalType         string          `json:"signalType"`
	MonitoringService  string          `json:"monitoringService"`
	FiredDateTime      time.Time       `json:"firedDateTime"`
	ResolvedDateTime   *time.Time      `json:"resolvedDateTime"`
	TargetResourceID   string          `json:"targetResourceId"`
	TargetResourceType string          `json:"targetResourceType"`
	AlertContext       json.RawMessage `json:"alertContext"`
	Region             string          `json:"region"`
	Suppressed         bool            `json:"suppressed"`
}

func (a alertRecord) alertEventRow() alertEventRow {
	return alertEventRow{
		AlertID:            a.ID,
		AlertRule:          a.Name,
		Severity:           a.Properties.Essentials.Severity,
		MonitorCondition:   a.Properties.Essentials.MonitorCondition,
		SignalType:         a.Properties.Essentials.SignalType,
		MonitoringService:  a.Properties.Essentials.MonitorService,
		FiredDateTime:      a.Properties.Essentials.StartDateTime,
		ResolvedDateTime:   a.Properties.Essentials.MonitorConditionResolvedDateTime,
		TargetResourceID:   a.Properties.Essentials.TargetResource,
		TargetResourceType: a.Properties.Essentials.TargetResourceType,
		AlertContext:       a.Properties.Context,
		Region:             a.region(),
		Suppressed:         true,
	}
}

// kustoEscapeString escapes a Go string for safe embedding in a KQL string
// literal.
func kustoEscapeString(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}
