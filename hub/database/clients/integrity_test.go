package clients

import (
	"path/filepath"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestVerifyClientCountsHealthy(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "clients.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.Exec("CREATE TABLE clients (uuid TEXT PRIMARY KEY, token TEXT UNIQUE NOT NULL)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, uuid := range []string{"uuid-1", "uuid-2"} {
		if err := db.Exec("INSERT INTO clients (uuid, token) VALUES (?, ?)", uuid, "token-"+uuid).Error; err != nil {
			t.Fatalf("insert row: %v", err)
		}
	}

	indexed, scanned, err := verifyClientCounts(db)
	if err != nil {
		t.Fatalf("verifyClientCounts: %v", err)
	}
	if indexed != 2 || scanned != 2 {
		t.Fatalf("expected indexed=scanned=2, got indexed=%d scanned=%d", indexed, scanned)
	}
}
