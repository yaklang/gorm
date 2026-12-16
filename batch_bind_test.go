package gorm

import "testing"

type batchBindMeta struct {
	Note string
}

type batchBindRow struct {
	ID     int
	hidden int
	Label  string         `gorm:"column:select"`
	Meta   *batchBindMeta `gorm:"embedded;embedded_prefix:meta_"`
	Kind   string         `gorm:"default:'fallback'"`
}

func (*batchBindRow) TableName() string { return "batch_bind_rows" }

func TestCreateInBatchesEmbeddedAndQuotedColumns(t *testing.T) {
	raw := setupBatchDB(t)
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TABLE batch_bind_rows (
 id INTEGER PRIMARY KEY, "select" TEXT, meta_note TEXT, kind TEXT DEFAULT 'fallback'
 )`); err != nil {
		t.Fatal(err)
	}
	db, err := Open("sqlite3", raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := []batchBindRow{
		{Label: "a", Meta: &batchBindMeta{Note: "one"}},
		{Label: "b"},
		{Label: "c", Meta: &batchBindMeta{Note: "three"}, Kind: "explicit"},
		{Label: "d", Meta: &batchBindMeta{Note: "four"}},
	}
	if r := db.CreateInBatches(&rows, 4); r.Error != nil || r.RowsAffected != 4 {
		t.Fatalf("insert: %v, rows: %d", r.Error, r.RowsAffected)
	}
	if rows[1].Meta == nil {
		t.Fatal("nil embedded pointer was not initialized")
	}
	for i, want := range []string{"a:one:fallback", "b::fallback", "c:three:explicit", "d:four:fallback"} {
		var got string
		if err := raw.QueryRow(`SELECT "select" || ':' || meta_note || ':' || kind FROM batch_bind_rows WHERE id=?`, rows[i].ID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("row %d = %q, want %q", i, got, want)
		}
	}
}
