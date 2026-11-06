package opencostengine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/pkg/cloud/provider"
)

// logged holds everything the engine logs. The logger is a global that goroutines
// from earlier tests keep reading, so it is replaced once, before any of them start.
var logged = &logBuffer{}

type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) lineWith(text string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for line := range strings.Lines(b.buf.String()) {
		if strings.Contains(line, text) {
			return line
		}
	}
	return ""
}

func TestMain(m *testing.M) {
	l := log.GetLogger().Output(io.MultiWriter(os.Stderr, logged))
	log.SetLogger(&l)
	os.Exit(m.Run())
}

// The database here is unreachable, so this is a real load failure end to end.
func TestFailedPricingLoadWarnsAndBuildKeepsDefaultPrices(t *testing.T) {
	const cluster = "cluster-pricing-down"
	startFakeShim(t, respondWith(http.StatusOK, healthyUpResponse))
	dropAccess(t, cluster)

	access, err := getOrCreateAccess(cluster)
	if err != nil {
		t.Fatalf("a pricing failure must not fail the build: %v", err)
	}
	defer releaseAccess(cluster)

	line := logged.lineWith("pricing load failed for cluster " + cluster)
	if line == "" {
		t.Fatalf("nothing logged the pricing failure for %s", cluster)
	}
	if !strings.Contains(line, `"level":"warn"`) {
		t.Errorf("pricing failure logged below warning: %s", line)
	}

	node, _, err := access.CloudProvider.NodePricing(&nudgebeeKey{})
	if err != nil {
		t.Fatal(err)
	}
	if want := provider.DefaultPricing(); node.VCPUCost != want.CPU || node.RAMCost != want.RAM {
		t.Errorf("node priced at %s/%s, want defaults %s/%s", node.VCPUCost, node.RAMCost, want.CPU, want.RAM)
	}
}

// scriptedTable is how one table answers: the query fails, or its rows come back
// followed by rowsErr.
type scriptedTable struct {
	queryErr error
	rows     [][]driver.Value
	rowsErr  error
}

// scriptedDB is a database/sql connector whose answers are keyed by table name.
type scriptedDB map[string]scriptedTable

func (db scriptedDB) Connect(context.Context) (driver.Conn, error) { return db, nil }
func (db scriptedDB) Driver() driver.Driver                        { return nil }
func (db scriptedDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.ErrUnsupported }
func (db scriptedDB) Begin() (driver.Tx, error)                    { return nil, errors.ErrUnsupported }
func (db scriptedDB) Close() error                                 { return nil }

func (db scriptedDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	for table, answer := range db {
		if !strings.Contains(query, table) {
			continue
		}
		if answer.queryErr != nil {
			return nil, answer.queryErr
		}
		columns := 0
		if len(answer.rows) > 0 {
			columns = len(answer.rows[0])
		}
		return &scriptedRows{columns: columns, rows: answer.rows, err: answer.rowsErr}, nil
	}
	return nil, fmt.Errorf("unscripted query: %s", query)
}

type scriptedRows struct {
	columns int
	rows    [][]driver.Value
	err     error
}

func (r *scriptedRows) Columns() []string { return make([]string, r.columns) }
func (r *scriptedRows) Close() error      { return nil }

func (r *scriptedRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

func TestDownloadPricingDataReportsFailuresAndKeepsDefaults(t *testing.T) {
	const loadedKey = "us-east-1,m5.large"
	boom := errors.New("connection reset")
	onAWS := scriptedTable{rows: [][]driver.Value{{"aws"}}}
	onK8s := scriptedTable{rows: [][]driver.Value{{"K8s"}}}
	priced := [][]driver.Value{{"m5.large", "us-east-1", 0.096, []byte(`{"cpu_virtual":2,"memory_gb":8}`), "ondemand", int64(0), nil}}

	cases := map[string]struct {
		db         scriptedDB
		wantErr    error
		wantLoaded bool
	}{
		"account lookup fails": {
			db:      scriptedDB{"cloud_accounts": {queryErr: boom}},
			wantErr: boom,
		},
		"account is not active": {
			db:      scriptedDB{"cloud_accounts": {}},
			wantErr: sql.ErrNoRows,
		},
		"node lookup fails": {
			db:      scriptedDB{"cloud_accounts": onK8s, "k8s_nodes": {queryErr: boom}},
			wantErr: boom,
		},
		"pricing query fails": {
			db:      scriptedDB{"cloud_accounts": onAWS, "cloud_resource_details": {queryErr: boom}},
			wantErr: boom,
		},
		"pricing rows fail part way": {
			db:         scriptedDB{"cloud_accounts": onAWS, "cloud_resource_details": {rows: priced, rowsErr: boom}},
			wantErr:    boom,
			wantLoaded: true,
		},
		"cluster has no active nodes": {
			db: scriptedDB{"cloud_accounts": onK8s, "k8s_nodes": {}},
		},
		"nodes name no known cloud": {
			db: scriptedDB{"cloud_accounts": onK8s, "k8s_nodes": {rows: [][]driver.Value{{[]byte(`{"kubernetes.io/os":"linux"}`)}}}},
		},
		"pricing loads": {
			db:         scriptedDB{"cloud_accounts": onAWS, "cloud_resource_details": {rows: priced}},
			wantLoaded: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			conn := sql.OpenDB(tc.db)
			defer func() { _ = conn.Close() }()
			np, err := NewNudgebeeProvider(&DB{conn: conn}, "cluster-1")
			if err != nil {
				t.Fatal(err)
			}

			err = np.DownloadPricingData()
			if tc.wantErr == nil && err != nil {
				t.Fatalf("not a load failure, got error: %v", err)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}

			if got := np.Pricing["default"]; got == nil || got.CPU != provider.DefaultPricing().CPU {
				t.Errorf("default pricing = %+v, want it in place", got)
			}
			if _, loaded := np.Pricing[loadedKey]; loaded != tc.wantLoaded {
				t.Errorf("%s loaded = %v, want %v", loadedKey, loaded, tc.wantLoaded)
			}
		})
	}
}
