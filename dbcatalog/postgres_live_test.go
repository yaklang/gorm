package dbcatalog_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/yaklang/gorm/dbcatalog"
)

func TestInspectPostgresLiveIgnoresSequenceInTableScope(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("GORM_DBCATALOG_POSTGRES_DSN"))
	if dsn == "" && os.Getenv("GORM_DIALECT") == "postgres" {
		dsn = strings.TrimSpace(os.Getenv("GORM_DSN"))
	}
	if dsn == "" {
		t.Skip("set GORM_DBCATALOG_POSTGRES_DSN or use GORM_DIALECT=postgres with GORM_DSN")
	}

	connector, err := pq.NewConnector(dsn)
	if err != nil {
		t.Fatal("could not parse PostgreSQL fixture connection string")
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	namespace := "dbcatalog_fixture_" + hex.EncodeToString(suffix[:])
	quoted := pq.QuoteIdentifier(namespace)
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := db.ExecContext(cleanupCtx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})

	const orders, optional = "catalog_orders", "optional_legacy_orders"
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+quoted+"."+orders+" (id serial PRIMARY KEY)"); err != nil {
		t.Fatalf("create table with owned sequence: %v", err)
	}
	if _, err := db.ExecContext(ctx, "CREATE SEQUENCE "+quoted+"."+optional); err != nil {
		t.Fatalf("create standalone sequence: %v", err)
	}

	scope := []string{orders, optional}
	assertTables := func(snapshot *dbcatalog.Snapshot) {
		t.Helper()
		if len(snapshot.Tables) != 2 {
			t.Fatalf("expected two requested tables, got %d", len(snapshot.Tables))
		}
		observed, absent := snapshot.Tables[0], snapshot.Tables[1]
		if observed.Name != orders || !observed.Observed ||
			len(observed.Columns) != 1 || observed.Columns[0].Name != "id" {
			t.Fatalf("unexpected observed table: %+v", observed)
		}
		if absent.Name != optional || absent.Observed || absent.Kind != nil ||
			len(absent.Columns) != 0 || len(absent.Indexes) != 0 || len(absent.Constraints) != 0 {
			t.Fatalf("standalone sequence must remain unobserved: %+v", absent)
		}
	}

	snapshot, err := dbcatalog.Inspect(ctx, db, dbcatalog.Postgres, namespace, scope)
	if err != nil {
		t.Fatalf("inspect catalog: %v", err)
	}
	assertTables(snapshot)

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO "+quoted); err != nil {
		t.Fatal(err)
	}
	snapshot, err = dbcatalog.InspectPostgresTx(ctx, tx, namespace, scope)
	if err != nil {
		t.Fatalf("inspect catalog in transaction: %v", err)
	}
	assertTables(snapshot)
	details := snapshot.PostgresDetails
	if details == nil || len(details.Relations) != 1 || details.Relations[0].Table != orders || len(details.Sequences) != 1 {
		t.Fatalf("expected only the observed table and its owned sequence, got %+v", details)
	}
	seq := details.Sequences[0]
	if seq.Table != orders || seq.Column != "id" || seq.Name != "catalog_orders_id_seq" || seq.Dependency != "a" {
		t.Fatalf("unexpected owned sequence: %+v", seq)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
