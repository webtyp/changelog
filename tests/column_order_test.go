package tests

import (
	"testing"

	"webtyp.com/changelog"
	"webtyp.com/model"
	"webtyp.com/sqlite"
	"webtyp.com/storage"
)

type reorderedItem struct {
	ID    string
	Count int64
	Title string
}

func (r *reorderedItem) ModelName() string { return "reordered_item" }
func (r *reorderedItem) Schema() []model.Field {
	return []model.Field{
		{Name: "id", Type: model.Text(), DB: &model.FieldDB{PK: true}},
		{Name: "count", Type: model.Int()},
		{Name: "title", Type: model.Text()},
	}
}
func (r *reorderedItem) Pointers() []any                  { return []any{&r.ID, &r.Count, &r.Title} }
func (r *reorderedItem) IsNil() bool                      { return r == nil }
func (r *reorderedItem) EncodeFields(w model.FieldWriter) {}
func (r *reorderedItem) DecodeFields(fr model.FieldReader) {}
func (r *reorderedItem) Validate(action byte) error       { return nil }

func TestLog_UpdateReadsColumnsByName(t *testing.T) {
	conn, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.(interface{ Close() error }).Close() }()

	if _, err := conn.Exec(`CREATE TABLE change_log (version INTEGER PRIMARY KEY, table_name TEXT, row_id TEXT, op TEXT, payload TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`CREATE TABLE change_log_mark (day TEXT PRIMARY KEY, head INTEGER)`); err != nil {
		t.Fatal(err)
	}
	// Physical column order differs from model Schema(): title (TEXT), id (TEXT), count (INTEGER).
	if _, err := conn.Exec(`CREATE TABLE reordered_item (title TEXT, id TEXT PRIMARY KEY, count INTEGER)`); err != nil {
		t.Fatal(err)
	}

	log, err := changelog.New(conn.(changelog.TxConn), func() model.Model { return &reorderedItem{} })
	if err != nil {
		t.Fatalf("changelog.New: %v", err)
	}

	createPlan, err := log.Compile(storage.Query{
		Action:  storage.ActionCreate,
		Table:   "reordered_item",
		Columns: []string{"id", "count", "title"},
		Values:  []any{"item-1", int64(7), "before"},
	}, &reorderedItem{ID: "item-1", Count: 7, Title: "before"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Exec(createPlan.Query, createPlan.Args...); err != nil {
		t.Fatalf("create: %v", err)
	}

	updatePlan, err := log.Compile(storage.Query{
		Action:     storage.ActionUpdate,
		Table:      "reordered_item",
		Columns:    []string{"title"},
		Values:     []any{"after"},
		Conditions: []storage.Condition{storage.Eq("id", "item-1")},
	}, &reorderedItem{Title: "after"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Exec(updatePlan.Query, updatePlan.Args...); err != nil {
		t.Fatalf("update failed on reordered columns: %v", err)
	}

	changes, err := log.Since(0, 10)
	if err != nil {
		t.Fatalf("Since: %v", err)
	}
	if len(changes) != 1 || changes[0].RowId != "item-1" || changes[0].Version != 2 {
		t.Fatalf("changes = %+v, want 1 coalesced change at Version 2 with RowId item-1", changes)
	}
	readPlan, err := log.Compile(storage.Query{
		Action:     storage.ActionReadOne,
		Table:      "reordered_item",
		Columns:    []string{"id", "count", "title"},
		Conditions: []storage.Condition{storage.Eq("id", "item-1")},
	}, &reorderedItem{})
	if err != nil {
		t.Fatal(err)
	}
	var got reorderedItem
	if err := log.QueryRow(readPlan.Query, readPlan.Args...).Scan(got.Pointers()...); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.ID != "item-1" || got.Count != 7 || got.Title != "after" {
		t.Fatalf("got = %+v, want {ID:item-1 Count:7 Title:after}", got)
	}
}
