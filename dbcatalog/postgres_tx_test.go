package dbcatalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"reflect"
	"strings"
	"testing"
)

func TestInspectPostgresTxReadsDetailsWithoutFinishingTransaction(t *testing.T) {
	const namespace = "MixedCase"
	steps := []queryStep{{match: "SELECT pg_catalog.current_schema()", columns: 1, values: [][]driver.Value{{namespace}}}}
	steps = append(steps, pgSteps(namespace)...)
	steps = append(steps,
		queryStep{match: "ORDER BY t.relname", columns: 5, values: [][]driver.Value{
			{"custom_events", "p", false, false, false}, {"custom_orders", "u", true, false, true},
		}},
		queryStep{match: "ORDER BY t.relname, a.attnum", columns: 4, values: [][]driver.Value{
			{"custom_orders", "name", "pg_catalog", "default"},
		}},
		queryStep{match: "ORDER BY t.relname, a.attnum, s.relname", columns: 12, values: [][]driver.Value{
			{"custom_orders", "id", "ids", "bigint", "a", "p", int64(1), int64(2), int64(100), int64(1), int64(2), false},
		}},
	)
	tx, state := beginCatalogTestTx(t, steps)
	snapshot, err := InspectPostgresTx(context.Background(), tx, namespace, sampleTables())
	if err != nil {
		t.Fatal(err)
	}
	checkRecording(t, state)
	if state.begins != 1 || state.commits != 0 || state.rollbacks != 0 || state.rowCloses != len(steps) {
		t.Fatalf("transaction ownership or row closure: begins=%d commits=%d rollbacks=%d row closes=%d",
			state.begins, state.commits, state.rollbacks, state.rowCloses)
	}
	if got := state.queries[4].query; !strings.Contains(got, "pg_catalog.pg_get_indexdef(i.indexrelid, 0, true)") {
		t.Fatalf("expected a relative index definition, query was %s", got)
	}
	for _, query := range state.queries[2:] {
		if !strings.Contains(query.query, "t.relkind IN ('r','p','v','m','f')") {
			t.Fatalf("missing relation kind filter in %s", query.query)
		}
	}
	orders := findTable(t, snapshot, "custom_orders")
	legacy := findTable(t, snapshot, "legacy_events")
	if !orders.Observed || legacy.Observed {
		t.Fatalf("unexpected table observations: orders=%+v legacy=%+v", orders, legacy)
	}

	want := &PostgresDetails{
		Relations: []PostgresRelation{
			{Table: "custom_events", Persistence: "p"},
			{Table: "custom_orders", Persistence: "u", Inherited: true, HasTriggers: true},
		},
		Collations: []PostgresCollation{{Table: "custom_orders", Column: "name", Schema: "pg_catalog", Collation: "default"}},
		Sequences: []PostgresSequence{{
			Table: "custom_orders", Column: "id", Name: "ids", Type: "bigint", Dependency: "a",
			Persistence: "p", Start: 1, Increment: 2, Max: 100, Min: 1, Cache: 2,
		}},
	}
	if !reflect.DeepEqual(snapshot.PostgresDetails, want) {
		t.Fatalf("details = %+v, want %+v", snapshot.PostgresDetails, want)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if state.commits != 1 || state.rollbacks != 0 {
		t.Fatalf("caller commit was not the only transaction completion: commits=%d rollbacks=%d", state.commits, state.rollbacks)
	}
}

func TestInspectPostgresTxRejectsDifferentActiveNamespace(t *testing.T) {
	tx, state := beginCatalogTestTx(t, []queryStep{{
		match: "SELECT pg_catalog.current_schema()", columns: 1, values: [][]driver.Value{{"mixedcase"}},
	}})
	snapshot, err := InspectPostgresTx(context.Background(), tx, "MixedCase", sampleTables())
	requireCode(t, err, NamespaceMismatch)
	if snapshot != nil {
		t.Fatalf("returned partial snapshot: %+v", snapshot)
	}
	checkRecording(t, state)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if state.begins != 1 || state.commits != 0 || state.rollbacks != 1 {
		t.Fatalf("caller rollback was not the only transaction completion: begins=%d commits=%d rollbacks=%d",
			state.begins, state.commits, state.rollbacks)
	}
}

func beginCatalogTestTx(t *testing.T, steps []queryStep) (*sql.Tx, *recording) {
	t.Helper()
	db, state := recordDB(t, steps)
	state.allowTransaction = true
	ctx, cancel := context.WithTimeout(context.Background(), inspectionTimeout)
	t.Cleanup(cancel)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx, state
}
