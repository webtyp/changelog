package tests

import (
	"testing"

	"webtyp.com/changelog"
	"webtyp.com/model"
	"webtyp.com/orm"
	"webtyp.com/storage/conformance"
)

// Trim forgets only the deletions older than the days kept; the upserts stay, and the floor survives a restart.
func TestTrimForgetsOnlyOldDeletions(t *testing.T) {
	txm, log, db := setupTestDBWithRaw(t)
	for _, id := range []string{"w1", "w2"} {
		if err := db.Create(&conformance.Widget{Id: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete(&conformance.Widget{}, orm.Eq("id", "w1")); err != nil {
		t.Fatal(err)
	}
	day100 := log.Head()
	if err := log.Trim(100, 2); err != nil {
		t.Fatal(err)
	}
	if log.Floor() != 0 || countOp(t, log, changelog.OpDelete) != 1 {
		t.Fatalf("day 100 keeps 2 days: nothing forgotten yet (floor %d)", log.Floor())
	}
	if err := db.Create(&conformance.Widget{Id: "w3", Name: "w3"}); err != nil {
		t.Fatal(err)
	}
	if err := log.Trim(102, 2); err != nil {
		t.Fatal(err)
	}
	if log.Floor() != day100 {
		t.Fatalf("floor %d, want the head of day 100 (%d)", log.Floor(), day100)
	}
	if countOp(t, log, changelog.OpDelete) != 0 || countOp(t, log, changelog.OpUpsert) != 2 {
		t.Fatal("the deletion of w1 must be gone; the upserts of w2 and w3 stay")
	}
	again, err := changelog.New(txm, func() model.Model { return &conformance.Widget{} })
	if err != nil {
		t.Fatal(err)
	}
	if again.Floor() != day100 {
		t.Fatalf("after a restart the floor is %d, want %d", again.Floor(), day100)
	}
}

func countOp(t *testing.T, log *changelog.Log, op changelog.Op) int {
	t.Helper()
	changes, err := log.Since(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range changes {
		if c.Op == string(op) {
			n++
		}
	}
	return n
}
