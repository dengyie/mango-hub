package metric

import (
	"context"
	"strings"
)

const maxQuickCheckProblems = 20

// QuickCheck runs PRAGMA quick_check on SQLite-backed stores and returns the
// problem lines (empty when healthy). Non-SQLite stores return no problems:
// PRAGMA is SQLite-only and other backends run their own consistency
// machinery. quick_check is used instead of integrity_check because the
// metric store can hold hundreds of MB of rollups; it still catches b-tree
// and index-structure damage, which is the failure class that matters here.
func (s *Store) QuickCheck(ctx context.Context) ([]string, error) {
	if s.cfg.Driver != DriverSQLite {
		return nil, nil
	}
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "PRAGMA quick_check")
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
		if len(problems) < maxQuickCheckProblems {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return problems, nil
}
