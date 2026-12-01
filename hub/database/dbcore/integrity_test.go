package dbcore

import (
	"path/filepath"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openIntegrityTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "integrity.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.Exec("CREATE TABLE clients (uuid TEXT PRIMARY KEY, token TEXT UNIQUE NOT NULL, name TEXT)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, row := range [][3]string{
		{"uuid-1", "token-1", "one"},
		{"uuid-2", "token-2", "two"},
		{"uuid-3", "token-3", "three"},
	} {
		if err := db.Exec("INSERT INTO clients (uuid, token, name) VALUES (?, ?, ?)", row[0], row[1], row[2]).Error; err != nil {
			t.Fatalf("insert row: %v", err)
		}
	}
	return db
}

func TestCheckSQLiteIntegrityHealthy(t *testing.T) {
	db := openIntegrityTestDB(t)
	report := checkSQLiteIntegrity(db)
	if !report.OK {
		t.Fatalf("healthy db reported not ok: %+v", report)
	}
	if report.Repaired {
		t.Fatalf("healthy db reported repaired: %+v", report)
	}
}

func TestCheckSQLiteIntegrityRepairsBrokenIndex(t *testing.T) {
	db := openIntegrityTestDB(t)

	// Simulate the production failure class: an index whose b-tree no longer
	// matches the table. Pointing the token index at a bogus root page makes
	// integrity_check fail while the table itself stays readable.
	if err := db.Exec("PRAGMA writable_schema=ON").Error; err != nil {
		t.Skipf("writable_schema unavailable: %v", err)
	}
	if err := db.Exec("UPDATE sqlite_master SET rootpage = rootpage + 1000 WHERE type = 'index' AND name = 'sqlite_autoindex_clients_2'").Error; err != nil {
		t.Skipf("cannot corrupt index rootpage: %v", err)
	}
	if err := db.Exec("PRAGMA writable_schema=OFF").Error; err != nil {
		t.Skipf("cannot restore writable_schema: %v", err)
	}

	problems, err := pragmaIntegrityCheck(db)
	if err != nil {
		t.Skipf("integrity_check errored instead of reporting problems: %v", err)
	}
	if len(problems) == 0 {
		t.Skip("corruption did not reproduce on this driver")
	}

	report := checkSQLiteIntegrity(db)
	if !report.OK {
		t.Fatalf("expected REINDEX repair to restore integrity, got %+v", report)
	}
	if !report.Repaired {
		t.Fatalf("expected report to mark repair, got %+v", report)
	}
}
