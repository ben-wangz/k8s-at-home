package app

import (
	"database/sql"
	"os"
	"registry-hub/internal/storage/dbstate"
	"testing"
)

func TestInventoryAssemblyCoalescesOuterCheckpointPostgres(t *testing.T) {
	verifyInventoryAssemblyPostgres(t, false)
}

func TestInventoryAssemblyShortBatchRetainsCheckpointCadencePostgres(t *testing.T) {
	verifyInventoryAssemblyPostgres(t, true)
}

func verifyInventoryAssemblyPostgres(t *testing.T, short bool) {
	t.Helper()
	// Each invocation seeds its own state and requires a fresh test database.
	dsn := os.Getenv("REGISTRY_HUB_TEST_INVENTORY_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires a dedicated PostgreSQL database with pg_stat_statements")
	}
	db, err := dbstate.Open(t.Context(), "postgres", dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	stats, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stats.Close() })
	s, store, leader, state := seedInventoryAssemblyWithStore(t, db)
	before := inventoryAssemblyStatements(t, stats)
	verifyInventoryAssembly(t, s, store, leader, &state, short, func() {
		after := inventoryAssemblyStatements(t, stats)
		t.Logf("PostgreSQL top-level SELECT=%d INSERT=%d UPDATE=%d DELETE=%d DML=%d",
			after[0]-before[0], after[1]-before[1], after[2]-before[2], after[3]-before[3],
			after[1]+after[2]+after[3]-before[1]-before[2]-before[3])
	})
}

func inventoryAssemblyStatements(t *testing.T, db *sql.DB) [4]int64 {
	t.Helper()
	var counts [4]int64
	err := db.QueryRowContext(t.Context(), `/* inventory_assembly_counts */ SELECT
		COALESCE(sum(calls) FILTER (WHERE query ~* '^[[:space:]]*SELECT[[:space:]]'), 0),
		COALESCE(sum(calls) FILTER (WHERE query ~* '^[[:space:]]*INSERT[[:space:]]'), 0),
		COALESCE(sum(calls) FILTER (WHERE query ~* '^[[:space:]]*UPDATE[[:space:]]'), 0),
		COALESCE(sum(calls) FILTER (WHERE query ~* '^[[:space:]]*DELETE[[:space:]]'), 0)
		FROM pg_stat_statements WHERE toplevel
		AND dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND userid = (SELECT oid FROM pg_roles WHERE rolname = current_user)
		AND query NOT LIKE '/* inventory_assembly_counts */%'`).Scan(&counts[0], &counts[1], &counts[2], &counts[3])
	if err != nil {
		t.Fatal(err)
	}
	return counts
}
