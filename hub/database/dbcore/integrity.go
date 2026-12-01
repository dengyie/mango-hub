package dbcore

import (
	"fmt"
	"strings"

	"github.com/dengyie/mangohub/hub/cmd/flags"
	logger "github.com/dengyie/mangohub/hub/utils/log"
	"gorm.io/gorm"
)

// IntegrityReport summarizes one SQLite integrity guard run.
type IntegrityReport struct {
	// OK reports whether the database passed integrity_check after any repair.
	OK bool
	// Repaired reports whether REINDEX restored a clean integrity_check.
	Repaired bool
	// Problems holds the integrity_check findings (capped), empty when OK.
	Problems []string
	// FKViolations counts foreign_key_check rows; informational only.
	FKViolations int
}

const maxIntegrityProblems = 20

// RepairMainDBIndexes rebuilds every index in the main SQLite database.
// Callers use it when a targeted consistency probe (e.g. the clients
// index-vs-scan count cross-check) disagrees even though integrity_check
// passed. Non-SQLite deployments are a no-op.
func RepairMainDBIndexes() error {
	if !flags.IsSQLite() {
		return nil
	}
	return GetDBInstance().Exec("REINDEX").Error
}

// pragmaIntegrityCheck runs PRAGMA integrity_check and returns its problem
// lines. SQLite returns a single "ok" row for a healthy database.
func pragmaIntegrityCheck(db *gorm.DB) ([]string, error) {
	rows, err := db.Raw("PRAGMA integrity_check").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(line), "ok") {
			continue
		}
		if len(problems) < maxIntegrityProblems {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return problems, nil
}

func pragmaForeignKeyViolations(db *gorm.DB) (int, error) {
	var count int
	err := db.Raw("SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&count).Error
	return count, err
}

// CheckMainDBIntegrity verifies the main SQLite database and attempts a
// REINDEX repair when integrity_check reports problems.
//
// Background: twice (2026-11-27 and 2026-12-01) the clients table indexes
// silently lost entries, leaving "ghost" rows that table scans returned but
// index scans could not see — deleted nodes kept reappearing in /api/nodes
// while every index-based query insisted they were gone. integrity_check
// detects exactly this class of damage ("row N missing from index ...") and
// REINDEX repairs the mild form; the severe form still needs a manual
// rebuild, which is why failures are reported loudly instead of swallowed.
//
// Non-SQLite deployments skip the check (PRAGMA is SQLite-only).
func CheckMainDBIntegrity() IntegrityReport {
	if !flags.IsSQLite() {
		return IntegrityReport{OK: true}
	}
	return checkSQLiteIntegrity(GetDBInstance())
}

func checkSQLiteIntegrity(db *gorm.DB) IntegrityReport {
	problems, err := pragmaIntegrityCheck(db)
	if err != nil {
		logger.Errorf("dbcore", "[integrity] integrity_check failed to run: %v", err)
		return IntegrityReport{OK: false, Problems: []string{fmt.Sprintf("integrity_check error: %v", err)}}
	}
	if len(problems) == 0 {
		report := IntegrityReport{OK: true}
		if fk, fkErr := pragmaForeignKeyViolations(db); fkErr == nil {
			report.FKViolations = fk
		}
		return report
	}

	logger.Errorf("dbcore", "[integrity] integrity_check found %d problem(s), first: %s", len(problems), problems[0])
	logger.Infof("dbcore", "[integrity] attempting REINDEX repair")
	if err := db.Exec("REINDEX").Error; err != nil {
		logger.Errorf("dbcore", "[integrity] REINDEX failed: %v", err)
		return IntegrityReport{OK: false, Problems: problems}
	}

	after, err := pragmaIntegrityCheck(db)
	if err != nil {
		logger.Errorf("dbcore", "[integrity] integrity_check after REINDEX failed to run: %v", err)
		return IntegrityReport{OK: false, Problems: problems}
	}
	if len(after) == 0 {
		logger.Infof("dbcore", "[integrity] REINDEX repaired the database; integrity_check is clean")
		report := IntegrityReport{OK: true, Repaired: true}
		if fk, fkErr := pragmaForeignKeyViolations(db); fkErr == nil {
			report.FKViolations = fk
		}
		return report
	}
	logger.Errorf("dbcore", "[integrity] database still corrupt after REINDEX (%d problem(s)); manual rebuild required", len(after))
	return IntegrityReport{OK: false, Problems: after}
}
