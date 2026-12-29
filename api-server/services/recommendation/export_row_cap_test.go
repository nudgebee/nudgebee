package recommendation

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// exportTestDB points the metastore at a sqlmock for one test.
func exportTestDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })
	return mock
}

func exportTestContext() *security.RequestContext {
	return security.NewRequestContext(context.Background(), &security.SecurityContext{}, slog.Default(), nil, nil)
}

// spotRows returns n spot recommendation rows. badRows of them carry an
// estimated_savings the exporter cannot scan, so it skips them.
func spotRows(n, badRows int) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"recommendation", "estimated_savings", "status", "updated_at", "namespace", "account_name"})
	at := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		var savings any = 12.5
		if i < badRows {
			savings = "not-a-number"
		}
		rows.AddRow([]byte(`{"controller_name":"api","type":"Deployment"}`), savings, "Open", at, "default", "prod-cluster")
	}
	return rows
}

var spotFilters = ExportFilters{AccountID: "acc-1", Category: "K8sSpotRecommendation"}

func TestExportOfExactlyTheRowCapSucceeds(t *testing.T) {
	mock := exportTestDB(t)
	mock.ExpectQuery(`LIMIT 50001`).WillReturnRows(spotRows(MaxExportRows, 0))

	result, err := GenerateRecommendationExport(exportTestContext(), spotFilters, "csv")
	require.NoError(t, err)
	assert.Equal(t, MaxExportRows, result.RecordCount)
	require.NoError(t, mock.ExpectationsWereMet())
}

// One row past the cap is refused before any file is built. The same 50,001
// rows make a CSV of about 2.8 MB, which the 10 MB check alone would have let
// through.
func TestExportOverTheRowCapIsRefusedBeforeTheFileIsBuilt(t *testing.T) {
	for _, format := range []string{"csv", "xlsx"} {
		t.Run(format, func(t *testing.T) {
			mock := exportTestDB(t)
			mock.ExpectQuery(`LIMIT 50001`).WillReturnRows(spotRows(MaxExportRows+1, 0))

			result, err := GenerateRecommendationExport(exportTestContext(), spotFilters, format)
			assert.Nil(t, result)
			require.ErrorIs(t, err, ErrExportTooManyRows)
			assert.Equal(t, ErrExportTooManyRows.Error(), err.Error(), "the refusal is the user-facing message, not wrapped")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Rows the exporter skips still count: a LIMIT that was hit is never taken for
// a complete answer, even when fewer rows than the cap made it into the file.
func TestExportCountsDatabaseRowsTheExporterSkips(t *testing.T) {
	mock := exportTestDB(t)
	mock.ExpectQuery(`LIMIT 50001`).WillReturnRows(spotRows(MaxExportRows+1, 1))

	_, err := GenerateRecommendationExport(exportTestContext(), spotFilters, "csv")
	assert.ErrorIs(t, err, ErrExportTooManyRows)
}

// Pod right sizing writes one export row per container, so a database answer
// under the cap can still be an export over it.
func TestExportCountsRowsAnExporterExpands(t *testing.T) {
	mock := exportTestDB(t)
	rows := sqlmock.NewRows([]string{"recommendation", "estimated_savings", "status", "updated_at",
		"account_object_id", "account_name", "workload_name", "namespace", "kind"})
	rec := []byte(`{"app":[{"resource":"cpu","allocated":{"request":1},"recommended":{"request":0.5}}],` +
		`"sidecar":[{"resource":"cpu","allocated":{"request":0.2},"recommended":{"request":0.1}}]}`)
	at := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for i := 0; i < MaxExportRows/2+1; i++ {
		rows.AddRow(rec, 4.0, "Open", at, nil, "prod-cluster", "api", "default", "Deployment")
	}
	mock.ExpectQuery(`LIMIT 50001`).WillReturnRows(rows)

	filters := ExportFilters{AccountID: "acc-1", Category: "RightSizing", RuleName: "pod_right_sizing"}
	result, err := GenerateRecommendationExport(exportTestContext(), filters, "xlsx")
	assert.Nil(t, result)
	assert.ErrorIs(t, err, ErrExportTooManyRows)
}

func TestGenerateGenericExcelWritesHeaderRowsAndWidths(t *testing.T) {
	columns := []ColumnDefinition{{Name: "Workload", Width: 30}, {Name: "Namespace", Width: 18}}
	rows := []ExportRow{stringExportRow{"api", "default"}, stringExportRow{"worker", "jobs"}}

	out, err := generateGenericExcel(rows, columns)
	require.NoError(t, err)

	f, err := excelize.OpenReader(bytes.NewReader(out))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	got, err := f.GetRows("Recommendations")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"Workload", "Namespace"}, {"api", "default"}, {"worker", "jobs"}}, got)
	assert.Equal(t, "Recommendations", f.GetSheetName(f.GetActiveSheetIndex()))

	for col, want := range map[string]float64{"A": 30, "B": 18} {
		width, err := f.GetColWidth("Recommendations", col)
		require.NoError(t, err)
		assert.InDelta(t, want, width, 0.01, "column %s width", col)
	}

	styleID, err := f.GetCellStyle("Recommendations", "A1")
	require.NoError(t, err)
	style, err := f.GetStyle(styleID)
	require.NoError(t, err)
	require.NotNil(t, style.Font)
	assert.True(t, style.Font.Bold, "header is bold")

	dataStyleID, err := f.GetCellStyle("Recommendations", "A2")
	require.NoError(t, err)
	assert.NotEqual(t, styleID, dataStyleID, "data rows are not bold")
}

// The CSV path is unchanged; this pins the base64 result the handler returns
// for a small export, so the cap does not touch the normal case.
func TestExportUnderTheCapReturnsTheFile(t *testing.T) {
	mock := exportTestDB(t)
	mock.ExpectQuery(`LIMIT 50001`).WillReturnRows(spotRows(2, 0))

	result, err := GenerateRecommendationExport(exportTestContext(), spotFilters, "csv")
	require.NoError(t, err)
	assert.Equal(t, 2, result.RecordCount)
	csvBytes, err := base64.StdEncoding.DecodeString(result.FileData)
	require.NoError(t, err)
	assert.Equal(t, 3, bytes.Count(csvBytes, []byte("\n")), "header plus two rows")
}

type stringExportRow []string

func (r stringExportRow) ToStringSlice() []string { return r }
