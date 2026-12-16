package gorm

import (
	"database/sql/driver"
	"reflect"
	"testing"
	"time"
)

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

type batchHookRow struct {
	ID        int
	Name      string
	Scope     *Scope `gorm:"-"`
	NameField *Field `gorm:"-"`
}

func (*batchHookRow) TableName() string { return "batch_users" }

func (r *batchHookRow) BeforeCreate(s *Scope) {
	r.Scope = s
	r.NameField, _ = s.FieldByName("Name")
}

func TestBatchHookScopesStayBoundToTheirRows(t *testing.T) {
	raw := setupBatchDB(t)
	defer raw.Close()
	db, err := Open("sqlite3", raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := []batchHookRow{{Name: "one"}, {Name: "two"}}
	if err := db.CreateInBatches(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		r := &rows[i]
		if r.Scope == nil || r.Scope.Value != r || r.NameField == nil || r.NameField.Field.String() != r.Name {
			t.Fatalf("hook scope or field was rebound for row %d", i)
		}
		if r.ID != i+1 || r.Scope.PrimaryField().IsBlank {
			t.Fatalf("row %d did not observe its generated primary key", i)
		}
	}
}

type batchCustomInt int64

func (v batchCustomInt) Value() (driver.Value, error) {
	return int64(v) + 100, nil
}

func TestBatchFieldValuePreservesTypes(t *testing.T) {
	for _, v := range []interface{}{false, true, int(-3), int64(-7), uint(2), uint64(1 << 63), batchCustomInt(42), "text"} {
		// Addressable fields must still produce an independent snapshot.
		field := reflect.New(reflect.TypeOf(v)).Elem()
		field.Set(reflect.ValueOf(v))
		got := (&batchCreateState{}).fieldValue(field)
		field.SetZero()
		if got != v {
			t.Fatalf("got %T(%v), want %T(%v)", got, got, v, v)
		}
	}
}

type batchExprRow struct {
	ID   int
	Name interface{}
	Age  int `gorm:"default:18"`
}

func (*batchExprRow) TableName() string { return "batch_users" }

func TestBatchExpressionsDoNotOverwriteFollowingRows(t *testing.T) {
	raw := setupBatchDB(t)
	defer raw.Close()
	db, err := Open("sqlite3", raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := []*batchExprRow{
		{Name: Expr("? || ?", "ab", "cd"), Age: 1},
		nil,
		{Name: "plain", Age: 2},
		{Name: Expr("'literal'")},
		{Name: Expr("upper(?)", "end"), Age: 4},
	}
	if r := db.CreateInBatches(rows); r.Error != nil || r.RowsAffected != 4 {
		t.Fatalf("insert: %v, rows: %d", r.Error, r.RowsAffected)
	}
	for i, want := range []string{"abcd:1", "plain:2", "literal:0", "END:4"} {
		var got string
		if err := raw.QueryRow("SELECT name || ':' || coalesce(age, 0) FROM batch_users WHERE id=?", i+1).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("row %d = %q, want %q", i, got, want)
		}
	}
}

func TestBatchTimestampsRetainLocations(t *testing.T) {
	raw := setupBatchDB(t)
	defer raw.Close()
	db, err := Open("sqlite3", raw)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 123456789).UTC()
	db.SetNowFuncOverride(func() time.Time { return now })
	zone := time.FixedZone("east", 8*3600)
	explicit := now.In(zone)
	// A zero instant with a non-nil location was never a blank field.
	zeroInZone := time.Time{}.In(zone)
	rows := []BatchUser{{Name: "implicit"}, {Name: "explicit", CreatedAt: explicit}, {Name: "zero", CreatedAt: zeroInZone}}
	if err := db.CreateInBatches(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for i, want := range []time.Time{now, explicit, zeroInZone} {
		if rows[i].CreatedAt != want || rows[i].UpdatedAt != now {
			t.Fatalf("row %d: created=%v updated=%v", i, rows[i].CreatedAt, rows[i].UpdatedAt)
		}
		var got time.Time
		if err := raw.QueryRow("SELECT created_at FROM batch_users WHERE id=?", rows[i].ID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got.Format(time.RFC3339Nano) != want.Format(time.RFC3339Nano) {
			t.Fatalf("row %d: got %v, want %v", i, got, want)
		}
	}
}
