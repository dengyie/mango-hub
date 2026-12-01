package clients

import (
	"github.com/dengyie/mangohub/hub/cmd/flags"
	"github.com/dengyie/mangohub/hub/database/dbcore"
	"gorm.io/gorm"
)

// VerifyClientCounts cross-checks the clients row count through the indexes
// against a full table scan. The two disagree exactly when the clients
// indexes have lost entries (the 2026-11-27 / 2026-12-01 ghost-row
// incidents): index scans then undercount while table scans — including the
// GORM Find behind /api/nodes — still return the "deleted" rows.
//
// Non-SQLite deployments return equal counts (NOT INDEXED is SQLite syntax);
// dbcore's integrity_check remains the guard there.
func VerifyClientCounts() (indexed int64, scanned int64, err error) {
	if !flags.IsSQLite() {
		return 0, 0, nil
	}
	return verifyClientCounts(dbcore.GetDBInstance())
}

func verifyClientCounts(db *gorm.DB) (indexed int64, scanned int64, err error) {
	if err := db.Raw("SELECT COUNT(*) FROM clients").Scan(&indexed).Error; err != nil {
		return 0, 0, err
	}
	if err := db.Raw("SELECT COUNT(*) FROM clients NOT INDEXED").Scan(&scanned).Error; err != nil {
		return 0, 0, err
	}
	return indexed, scanned, nil
}
