package trafficguard

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/dengyie/mangohub/hub/database/dbcore"
	"github.com/dengyie/mangohub/hub/database/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ModeAlertOnly  = "alert_only"
	ModeQuarantine = "quarantine"
	ModeDropAll    = "drop_all"
)

func DefaultPolicy(clientUUID string) models.TrafficGuardPolicy {
	return models.TrafficGuardPolicy{
		Client:              clientUUID,
		UseGlobalDefaults:   true,
		Enabled:             true,
		Mode:                ModeAlertOnly,
		MonthlyWarnPct:      70,
		MonthlyCriticalPct:  85,
		MonthlyCutoffPct:    95,
		ProjectionWarnRatio: 1.0,
		SustainedMinutes:    5,
		CooldownMinutes:     30,
		SSHPorts:            "[22]",
	}
}

func GetPolicy(clientUUID string) (*models.TrafficGuardPolicy, error) {
	return getPolicyDB(dbcore.GetDBInstance(), clientUUID)
}

func getPolicyDB(db *gorm.DB, clientUUID string) (*models.TrafficGuardPolicy, error) {
	var p models.TrafficGuardPolicy
	err := db.Where("client = ?", clientUUID).First(&p).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}

func ListPolicies() ([]models.TrafficGuardPolicy, error) {
	return listPoliciesDB(dbcore.GetDBInstance())
}

func listPoliciesDB(db *gorm.DB) ([]models.TrafficGuardPolicy, error) {
	var list []models.TrafficGuardPolicy
	if err := db.Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func UpsertPolicy(p *models.TrafficGuardPolicy) error {
	return upsertPolicyDB(dbcore.GetDBInstance(), p)
}

func upsertPolicyDB(db *gorm.DB, p *models.TrafficGuardPolicy) error {
	if p == nil || p.Client == "" {
		return errors.New("client UUID is required")
	}
	p.UseGlobalDefaults = false
	p.UpdatedAt = time.Now().UTC()
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "client"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"use_global_defaults",
			"enabled",
			"mode",
			"local_failsafe",
			"direction",
			"monthly_warn_pct",
			"monthly_critical_pct",
			"monthly_cutoff_pct",
			"projection_warn_ratio",
			"window_10m_bytes",
			"window_1h_bytes",
			"window_24h_bytes",
			"sustained_rate_bps",
			"sustained_minutes",
			"auto_release_seconds",
			"ssh_ports",
			"allow_cidrs",
			"allow_endpoints",
			"cutoff_webhook_url",
			"cooldown_minutes",
			"updated_at",
		}),
	}).Create(p).Error
}

func DeletePolicy(clientUUID string) error {
	return deletePolicyDB(dbcore.GetDBInstance(), clientUUID)
}

func deletePolicyDB(db *gorm.DB, clientUUID string) error {
	return db.Where("client = ?", clientUUID).Delete(&models.TrafficGuardPolicy{}).Error
}

func ensurePolicyDB(db *gorm.DB, clientUUID string) (*models.TrafficGuardPolicy, error) {
	existing, err := getPolicyDB(db, clientUUID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	def := DefaultPolicy(clientUUID)
	def.UpdatedAt = time.Now().UTC()
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "client"}},
		DoNothing: true,
	}).Create(&def).Error; err != nil {
		return nil, err
	}
	return getPolicyDB(db, clientUUID)
}

func UpdatePolicyRuntimeState(clientUUID string, lastMonthlyStep int, lastAlertAt *time.Time, lastAlertKey string) error {
	return updatePolicyRuntimeStateDB(dbcore.GetDBInstance(), clientUUID, lastMonthlyStep, lastAlertAt, lastAlertKey)
}

func updatePolicyRuntimeStateDB(db *gorm.DB, clientUUID string, lastMonthlyStep int, lastAlertAt *time.Time, lastAlertKey string) error {
	if _, err := ensurePolicyDB(db, clientUUID); err != nil {
		return err
	}
	updates := map[string]any{
		"last_monthly_step": lastMonthlyStep,
		"last_alert_key":    lastAlertKey,
		"updated_at":        time.Now().UTC(),
	}
	cols := []string{"last_monthly_step", "last_alert_key", "updated_at"}
	if lastAlertAt != nil {
		updates["last_alert_at"] = lastAlertAt.UTC()
		cols = append(cols, "last_alert_at")
	}
	return db.Model(&models.TrafficGuardPolicy{}).Where("client = ?", clientUUID).Select(cols).Updates(updates).Error
}

func UpdatePolicyIsolation(clientUUID string, isolated bool, mode, reason string, isolatedAt, autoReleaseAt *time.Time) error {
	return updatePolicyIsolationDB(dbcore.GetDBInstance(), clientUUID, isolated, mode, reason, isolatedAt, autoReleaseAt)
}

func updatePolicyIsolationDB(db *gorm.DB, clientUUID string, isolated bool, mode, reason string, isolatedAt, autoReleaseAt *time.Time) error {
	if _, err := ensurePolicyDB(db, clientUUID); err != nil {
		return err
	}
	updates := map[string]any{
		"isolated":        isolated,
		"isolated_mode":   mode,
		"isolated_reason": reason,
		"isolated_at":     isolatedAt,
		"auto_release_at": autoReleaseAt,
		"updated_at":      time.Now().UTC(),
	}
	return db.Model(&models.TrafficGuardPolicy{}).
		Where("client = ?", clientUUID).
		Select("isolated", "isolated_mode", "isolated_reason", "isolated_at", "auto_release_at", "updated_at").
		Updates(updates).Error
}

func SetQuotaBypass(clientUUID string, until *time.Time) error {
	return setQuotaBypassDB(dbcore.GetDBInstance(), clientUUID, until)
}

func setQuotaBypassDB(db *gorm.DB, clientUUID string, until *time.Time) error {
	if _, err := ensurePolicyDB(db, clientUUID); err != nil {
		return err
	}
	return db.Model(&models.TrafficGuardPolicy{}).
		Where("client = ?", clientUUID).
		Select("quota_bypass_until", "updated_at").
		Updates(map[string]any{
			"quota_bypass_until": until,
			"updated_at":         time.Now().UTC(),
		}).Error
}

func RecordEvent(ev *models.TrafficGuardEvent) error {
	return recordEventDB(dbcore.GetDBInstance(), ev)
}

func recordEventDB(db *gorm.DB, ev *models.TrafficGuardEvent) error {
	if ev == nil {
		return nil
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	return db.Create(ev).Error
}

func ListEvents(clientUUID, severity string, limit int) ([]models.TrafficGuardEvent, error) {
	return listEventsDB(dbcore.GetDBInstance(), clientUUID, severity, limit)
}

func listEventsDB(db *gorm.DB, clientUUID, severity string, limit int) ([]models.TrafficGuardEvent, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	q := db.Model(&models.TrafficGuardEvent{})
	if clientUUID != "" {
		q = q.Where("client = ?", clientUUID)
	}
	if severity != "" {
		q = q.Where("severity = ?", severity)
	}
	var events []models.TrafficGuardEvent
	if err := q.Order("created_at DESC, id DESC").Limit(limit).Find(&events).Error; err != nil {
		return nil, err
	}
	return events, nil
}

func CleanupOldEvents(before time.Time) (int64, error) {
	return cleanupOldEventsDB(dbcore.GetDBInstance(), before)
}

func cleanupOldEventsDB(db *gorm.DB, before time.Time) (int64, error) {
	res := db.Where("created_at < ?", before.UTC()).Delete(&models.TrafficGuardEvent{})
	return res.RowsAffected, res.Error
}

func DeleteByClient(clientUUID string) error {
	return deleteByClientDB(dbcore.GetDBInstance(), clientUUID)
}

func deleteByClientDB(db *gorm.DB, clientUUID string) error {
	if err := db.Where("client = ?", clientUUID).Delete(&models.TrafficGuardPolicy{}).Error; err != nil {
		return err
	}
	return db.Where("client = ?", clientUUID).Delete(&models.TrafficGuardEvent{}).Error
}

// ParseSSHPorts parses either a JSON int slice ("[22,2222]") or CSV ("22,2222").
func ParseSSHPorts(raw string) []int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []int{22}
	}
	var ports []int
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &ports); err == nil && len(ports) > 0 {
			return ports
		}
	}
	for _, part := range strings.Split(trimmed, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if v, err := strconv.Atoi(s); err == nil && v >= 1 && v <= 65535 {
			ports = append(ports, v)
		}
	}
	if len(ports) == 0 {
		return []int{22}
	}
	return ports
}

// ParseStringList parses either a JSON string slice or CSV string.
func ParseStringList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []string
		if err := json.Unmarshal([]byte(trimmed), &list); err == nil {
			out := make([]string, 0, len(list))
			for _, s := range list {
				if v := strings.TrimSpace(s); v != "" {
					out = append(out, v)
				}
			}
			return out
		}
	}
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func EncodeSSHPorts(ports []int) string {
	if len(ports) == 0 {
		ports = []int{22}
	}
	b, _ := json.Marshal(ports)
	return string(b)
}

func EncodeStringList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(items)
	return string(b)
}
