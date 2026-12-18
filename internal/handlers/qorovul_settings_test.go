package handlers

import (
	"database/sql"
	"testing"

	"github.com/farzandim/backend/internal/services"
)

func TestResolveQorovulTypeID(t *testing.T) {
	org913Types := []services.QorovulType{
		{ID: 746, Name: "Xodimlar", ShortName: "employees"},
		{ID: 747, Name: "O'qituvchilar", ShortName: "teachers"},
		{ID: 748, Name: "O'quvchilar", ShortName: "students"},
	}

	// Switching org should ignore old org's 669/668 and auto-detect 748/747.
	gotStudent := resolveQorovulTypeID(nil, sql.NullInt64{Int64: 669, Valid: true}, true, org913Types, "students", []string{"quvchi"})
	if gotStudent == nil || *gotStudent != 748 {
		t.Fatalf("orgChanged student type = %v, want 748", gotStudent)
	}

	gotTeacher := resolveQorovulTypeID(nil, sql.NullInt64{Int64: 668, Valid: true}, true, org913Types, "teachers", []string{"qituvchi"})
	if gotTeacher == nil || *gotTeacher != 747 {
		t.Fatalf("orgChanged teacher type = %v, want 747", gotTeacher)
	}

	// Even when orgChanged is false, a stale type ID not present in org's types must be re-detected.
	gotStale := resolveQorovulTypeID(nil, sql.NullInt64{Int64: 669, Valid: true}, false, org913Types, "students", []string{"quvchi"})
	if gotStale == nil || *gotStale != 748 {
		t.Fatalf("stale student type = %v, want 748", gotStale)
	}

	// Valid existing type ID is preserved when org did not change.
	gotPreserved := resolveQorovulTypeID(nil, sql.NullInt64{Int64: 746, Valid: true}, false, org913Types, "students", []string{"quvchi"})
	if gotPreserved == nil || *gotPreserved != 746 {
		t.Fatalf("preserved type = %v, want 746", gotPreserved)
	}

	// Explicit valid requested type ID wins.
	reqID := 746
	gotExplicit := resolveQorovulTypeID(&reqID, sql.NullInt64{Int64: 748, Valid: true}, false, org913Types, "students", []string{"quvchi"})
	if gotExplicit == nil || *gotExplicit != 746 {
		t.Fatalf("explicit type = %v, want 746", gotExplicit)
	}
}
