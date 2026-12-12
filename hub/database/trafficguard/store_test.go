package trafficguard

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dengyie/mangohub/hub/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}, &models.TrafficGuardPolicy{}, &models.TrafficGuardEvent{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestPolicyCRUDAndRuntimeUpdates(t *testing.T) {
	db := openTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)

	p := &models.TrafficGuardPolicy{
		Client:              "node-1",
		Enabled:             true,
		Mode:                ModeQuarantine,
		LocalFailsafe:       true,
		Direction:           "up",
		MonthlyWarnPct:      70,
		MonthlyCriticalPct:  85,
		MonthlyCutoffPct:    95,
		ProjectionWarnRatio: 1.0,
		Window10mBytes:      5 << 30,
		Window1hBytes:       20 << 30,
		Window24hBytes:      150 << 30,
		SustainedRateBps:    25 << 20,
		SustainedMinutes:    5,
		AutoReleaseSeconds:  1800,
		SSHPorts:            "[22,2222]",
		AllowCIDRs:          `["10.144.144.0/24"]`,
		AllowEndpoints:      `["tcp:104.208.65.233:11010"]`,
		CooldownMinutes:     15,
	}
	if err := upsertPolicyDB(db, p); err != nil {
		t.Fatalf("upsertPolicyDB: %v", err)
	}

	got, err := getPolicyDB(db, "node-1")
	if err != nil || got == nil {
		t.Fatalf("getPolicyDB: got=%v err=%v", got, err)
	}
	if !got.LocalFailsafe || got.Mode != ModeQuarantine || got.Window1hBytes != 20<<30 {
		t.Fatalf("policy mismatch: %+v", got)
	}

	// Simulate isolation and confirm upsert does NOT wipe runtime state.
	autoRel := now.Add(time.Hour)
	if err := updatePolicyIsolationDB(db, "node-1", true, ModeQuarantine, "burst", &now, &autoRel); err != nil {
		t.Fatalf("updatePolicyIsolationDB: %v", err)
	}
	if err := updatePolicyRuntimeStateDB(db, "node-1", 95, &now, "1h"); err != nil {
		t.Fatalf("updatePolicyRuntimeStateDB: %v", err)
	}
	p.Window1hBytes = 30 << 30
	if err := upsertPolicyDB(db, p); err != nil {
		t.Fatalf("re-upsertPolicyDB: %v", err)
	}
	got, _ = getPolicyDB(db, "node-1")
	if !got.Isolated || got.LastMonthlyStep != 95 || got.Window1hBytes != 30<<30 {
		t.Fatalf("expected runtime state preserved across policy edit, got: %+v", got)
	}

	// Verify false isolation flag clears cleanly (not skipped by GORM).
	if err := updatePolicyIsolationDB(db, "node-1", false, "", "manual release", nil, nil); err != nil {
		t.Fatalf("clear isolation: %v", err)
	}
	got, _ = getPolicyDB(db, "node-1")
	if got.Isolated || got.IsolatedAt != nil {
		t.Fatalf("expected isolated=false, got %+v", got)
	}

	// Quota bypass persistence
	bypass := now.Add(48 * time.Hour)
	if err := setQuotaBypassDB(db, "node-1", &bypass); err != nil {
		t.Fatalf("setQuotaBypassDB: %v", err)
	}
	got, _ = getPolicyDB(db, "node-1")
	if got.QuotaBypassUntil == nil || !got.QuotaBypassUntil.Equal(bypass) {
		t.Fatalf("expected quota bypass %v, got %v", bypass, got.QuotaBypassUntil)
	}

	// Events
	if err := recordEventDB(db, &models.TrafficGuardEvent{
		Client: "node-1", ClientName: "Tokyo", EventType: "isolate_succeeded",
		Severity: "critical", Rule: "1h", Message: "isolated", CreatedAt: now.Add(-100 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("record old event: %v", err)
	}
	if err := recordEventDB(db, &models.TrafficGuardEvent{
		Client: "node-1", ClientName: "Tokyo", EventType: "recovered",
		Severity: "info", Rule: "recovered", Message: "back to normal", CreatedAt: now,
	}); err != nil {
		t.Fatalf("record new event: %v", err)
	}
	evs, err := listEventsDB(db, "node-1", "", 10)
	if err != nil || len(evs) != 2 {
		t.Fatalf("listEventsDB got len=%d err=%v", len(evs), err)
	}
	deleted, err := cleanupOldEventsDB(db, now.Add(-90*24*time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("cleanupOldEventsDB deleted=%d err=%v", deleted, err)
	}
	if err := deleteByClientDB(db, "node-1"); err != nil {
		t.Fatalf("deleteByClientDB: %v", err)
	}
	if list, _ := listEventsDB(db, "node-1", "", 10); len(list) != 0 {
		t.Fatalf("expected events deleted for node-1, got %d", len(list))
	}
}
