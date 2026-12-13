package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dengyie/mangohub/hub/database/auditlog"
	"github.com/dengyie/mangohub/hub/database/clients"
	"github.com/dengyie/mangohub/hub/database/models"
	messageevent "github.com/dengyie/mangohub/hub/database/models/messageEvent"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	"github.com/dengyie/mangohub/hub/internal/config"
	logger "github.com/dengyie/mangohub/hub/utils/log"
	"github.com/dengyie/mangohub/hub/utils/messageSender"
	"github.com/dengyie/mangohub/hub/utils/messageSender/outboundhttp"
	agent_runtime "github.com/dengyie/mangohub/hub/web/agent"
	v2 "github.com/dengyie/mangohub/protocol/v2"
	"gorm.io/gorm"
)

// TrafficGuardGlobalConfig holds fleet-wide default thresholds used when a node lacks a custom policy.
type TrafficGuardGlobalConfig struct {
	Enabled               bool    `json:"traffic_guard_enabled"`
	DefaultHourlyGiB      float64 `json:"traffic_guard_default_hourly_gib"`
	DefaultDailyGiB       float64 `json:"traffic_guard_default_daily_gib"`
	DefaultRateMiBs       float64 `json:"traffic_guard_default_rate_mibs"`
	CooldownMinutes       int     `json:"traffic_guard_cooldown_minutes"`
	LegacyTrafficLimitPct float64 `json:"traffic_limit_percentage"`
}

const (
	recoveryHysteresisRatio = 0.80
	recoverySustainDuration = 5 * time.Minute
	pendingCutoffGrace      = 60 * time.Second
	gibBytes                = float64(int64(1) << 30)
	mibBytes                = float64(int64(1) << 20)
)

var (
	defaultTrafficWindow = NewTrafficWindowTracker()

	tgStateMu           sync.Mutex
	checkTrafficGuardMu sync.Mutex
	cutoffStreaks       = make(map[string]int)
	cutoffPendingUntil  = make(map[string]time.Time)
	pendingIsolateAck   = make(map[string]time.Time)
	lastNotifiedIsoAt   = make(map[string]time.Time)
	belowRecoverySince  = make(map[string]time.Time)
	activeAnomalyKeys   = make(map[string]string)
	knownIsolatedState  = make(map[string]bool)
	failedIsolateAt     = make(map[string]time.Time)

	// Injectable dependencies for deterministic unit testing.
	sendNotificationFn = messageSender.SendNotification
	dispatchEventFn    = agent_runtime.DispatchV2Event
	isOnlineFn         = agent_runtime.IsAgentOnline
	getReportsFn       = agent_runtime.GetLatestReport
	getClientsFn       = clients.GetAllClientBasicInfo
	getClientFn        = clients.GetClientByUUID
	getGlobalConfigFn  = loadTrafficGuardGlobalConfig
	listPoliciesFn     = trafficguard.ListPolicies
	getPolicyFn        = trafficguard.GetPolicy
	updateRuntimeFn    = trafficguard.UpdatePolicyRuntimeState
	updateIsolationFn  = trafficguard.UpdatePolicyIsolation
	setQuotaBypassFn   = trafficguard.SetQuotaBypass
	recordTGEventFn    = trafficguard.RecordEvent
	nowFn              = func() time.Time { return time.Now().UTC() }
	dispatchControlFn  = DispatchNetGuardControl
	webhookHTTPClient  = outboundhttp.NewClient(15 * time.Second)
	ssrfWebhookClient  = outboundhttp.NewSSRFProtectedClient(15 * time.Second)
	ssrfProtectedFn    = isWebhookSSRFProtected
	postWebhookFn      = postCutoffWebhook
)

func InitTrafficGuard() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := defaultTrafficWindow.SeedFromMetricStore(ctx); err != nil {
		logger.Warnf("traffic-guard", "failed to seed rolling traffic window from metric store: %v", err)
	}
}

func GetTrafficWindowStats(uuid string) TrafficWindowStats {
	return defaultTrafficWindow.Stats(uuid, nowFn())
}

func DeleteTrafficTracker(uuid string) {
	defaultTrafficWindow.Delete(uuid)
	tgStateMu.Lock()
	delete(cutoffStreaks, uuid)
	delete(cutoffPendingUntil, uuid)
	delete(pendingIsolateAck, uuid)
	delete(lastNotifiedIsoAt, uuid)
	delete(belowRecoverySince, uuid)
	delete(activeAnomalyKeys, uuid)
	delete(knownIsolatedState, uuid)
	delete(failedIsolateAt, uuid)
	tgStateMu.Unlock()
}

// LoadTrafficGuardGlobalConfig returns the effective fleet-wide default Traffic Guard settings.
func LoadTrafficGuardGlobalConfig() TrafficGuardGlobalConfig {
	return loadTrafficGuardGlobalConfig()
}

// ComputeTrafficUsedByType computes billed traffic bytes according to direction (up/down/sum/min/max).
func ComputeTrafficUsedByType(direction string, up, down int64) int64 {
	return computeUsedByType(NormalizeTrafficDirection(direction), up, down)
}

// NormalizeTrafficDirection normalizes a traffic direction string (defaulting to "max").
func NormalizeTrafficDirection(raw string) string {
	return normalizeDirection(raw)
}

func loadTrafficGuardGlobalConfig() TrafficGuardGlobalConfig {
	cfgMap, err := config.GetMany(map[string]any{
		config.TrafficGuardEnabledKey:          true,
		config.TrafficGuardDefaultHourlyGiBKey: 20.0,
		config.TrafficGuardDefaultDailyGiBKey:  150.0,
		config.TrafficGuardDefaultRateMiBsKey:  25.0,
		config.TrafficGuardCooldownMinutesKey:  30,
		config.TrafficLimitPercentageKey:       80.0,
	})
	if err != nil {
		logger.Warnf("traffic-guard", "failed to read global config, using safe defaults: %v", err)
		return TrafficGuardGlobalConfig{
			Enabled:               true,
			DefaultHourlyGiB:      20.0,
			DefaultDailyGiB:       150.0,
			DefaultRateMiBs:       25.0,
			CooldownMinutes:       30,
			LegacyTrafficLimitPct: 80.0,
		}
	}
	return TrafficGuardGlobalConfig{
		Enabled:               asBool(cfgMap[config.TrafficGuardEnabledKey], true),
		DefaultHourlyGiB:      asFloat(cfgMap[config.TrafficGuardDefaultHourlyGiBKey], 20.0),
		DefaultDailyGiB:       asFloat(cfgMap[config.TrafficGuardDefaultDailyGiBKey], 150.0),
		DefaultRateMiBs:       asFloat(cfgMap[config.TrafficGuardDefaultRateMiBsKey], 25.0),
		CooldownMinutes:       asInt(cfgMap[config.TrafficGuardCooldownMinutesKey], 30),
		LegacyTrafficLimitPct: asFloat(cfgMap[config.TrafficLimitPercentageKey], 80.0),
	}
}

// ResolveEffectivePolicy returns the node's saved policy normalized with fallback defaults,
// or an alert_only default policy driven by global settings when no custom policy exists
// (or while saved.UseGlobalDefaults is true, preserving persisted runtime state).
func ResolveEffectivePolicy(c models.Client, saved *models.TrafficGuardPolicy, global TrafficGuardGlobalConfig) (models.TrafficGuardPolicy, bool) {
	if saved != nil && !saved.UseGlobalDefaults {
		p := *saved
		if strings.TrimSpace(p.Direction) == "" {
			p.Direction = normalizeDirection(c.TrafficLimitType)
		} else {
			p.Direction = normalizeDirection(p.Direction)
		}
		if strings.TrimSpace(p.Mode) == "" {
			p.Mode = trafficguard.ModeAlertOnly
		}
		if p.CooldownMinutes <= 0 {
			p.CooldownMinutes = global.CooldownMinutes
			if p.CooldownMinutes <= 0 {
				p.CooldownMinutes = 30
			}
		}
		if p.SustainedMinutes <= 0 {
			p.SustainedMinutes = 5
		}
		if strings.TrimSpace(p.SSHPorts) == "" {
			p.SSHPorts = "[22]"
		}
		return p, true
	}

	warnPct := 70.0
	if global.LegacyTrafficLimitPct > 0 && global.LegacyTrafficLimitPct < warnPct {
		warnPct = global.LegacyTrafficLimitPct
	}
	cooldown := global.CooldownMinutes
	if cooldown <= 0 {
		cooldown = 30
	}
	eff := models.TrafficGuardPolicy{
		Client:              c.UUID,
		UseGlobalDefaults:   true,
		Enabled:             global.Enabled,
		Mode:                trafficguard.ModeAlertOnly,
		LocalFailsafe:       false,
		Direction:           normalizeDirection(c.TrafficLimitType),
		MonthlyWarnPct:      warnPct,
		MonthlyCriticalPct:  85.0,
		MonthlyCutoffPct:    95.0,
		ProjectionWarnRatio: 1.0,
		Window10mBytes:      0,
		Window1hBytes:       int64(math.Max(0, global.DefaultHourlyGiB) * gibBytes),
		Window24hBytes:      int64(math.Max(0, global.DefaultDailyGiB) * gibBytes),
		SustainedRateBps:    int64(math.Max(0, global.DefaultRateMiBs) * mibBytes),
		SustainedMinutes:    5,
		CooldownMinutes:     cooldown,
		SSHPorts:            "[22]",
	}
	if saved != nil {
		eff.Isolated = saved.Isolated
		eff.IsolatedMode = saved.IsolatedMode
		eff.IsolatedReason = saved.IsolatedReason
		eff.IsolatedAt = saved.IsolatedAt
		eff.AutoReleaseAt = saved.AutoReleaseAt
		eff.QuotaBypassUntil = saved.QuotaBypassUntil
		eff.LastMonthlyStep = saved.LastMonthlyStep
		eff.LastAlertAt = saved.LastAlertAt
		eff.LastAlertKey = saved.LastAlertKey
		eff.UpdatedAt = saved.UpdatedAt
	}
	return eff, false
}

// ObserveClientReport feeds incoming agent telemetry into the rolling 24h tracker
// and reconciles autonomous agent_local isolation transitions immediately.
func ObserveClientReport(report v2.Report) {
	if report.UUID == "" {
		return
	}
	ts := report.UpdatedAt
	if ts.IsZero() {
		ts = nowFn()
	}
	defaultTrafficWindow.Observe(
		report.UUID,
		ts,
		report.Network.TotalUp,
		report.Network.TotalDown,
		report.Network.Up,
		report.Network.Down,
	)

	if report.NetGuard == nil {
		return
	}

	ng := report.NetGuard
	now := nowFn()
	tgStateMu.Lock()
	prevKnown, hasKnown := knownIsolatedState[report.UUID]
	knownIsolatedState[report.UUID] = ng.Isolated
	pendingAckUntil := pendingIsolateAck[report.UUID]
	if !ng.Isolated {
		delete(cutoffPendingUntil, report.UUID)
		delete(pendingIsolateAck, report.UUID)
		delete(lastNotifiedIsoAt, report.UUID)
	}
	tgStateMu.Unlock()

	if !hasKnown || prevKnown != ng.Isolated {
		saved, err := getPolicyFn(report.UUID)
		if err == nil {
			dbIsolated := saved != nil && saved.Isolated
			if ng.Isolated != dbIsolated {
				if err := updateIsolationFn(report.UUID, ng.Isolated, ng.Mode, ng.Reason, ng.IsolatedAt, ng.AutoReleaseAt); err != nil {
					logger.Warnf("traffic-guard", "failed to reconcile isolation state for %s: %v", report.UUID, err)
				}
				// If Hub just dispatched an isolate command and the NetGuardResult RPC is still in flight,
				// reconcile DB silently here and let HandleNetGuardResult emit the single authoritative notification.
				hubAckPending := ng.TriggeredBy != "agent_local" && !pendingAckUntil.IsZero() && now.Before(pendingAckUntil)
				if ng.Isolated && !hubAckPending {
					isoStamp := now
					if ng.IsolatedAt != nil {
						isoStamp = ng.IsolatedAt.UTC()
					}
					tgStateMu.Lock()
					lastNotifiedIsoAt[report.UUID] = isoStamp
					tgStateMu.Unlock()

					clientObj := models.Client{UUID: report.UUID, Name: report.UUID}
					if c, err := getClientFn(report.UUID); err == nil {
						clientObj = c
					}
					evType := "isolate_succeeded"
					if ng.TriggeredBy == "agent_local" {
						evType = "local_isolated"
					}
					msg := fmt.Sprintf("🚨 [TRAFFIC KILL-SWITCH] %s network isolated (%s/%s): %s", clientDisplayName(clientObj), ng.Mode, ng.TriggeredBy, ng.Reason)
					_ = recordTGEventFn(&models.TrafficGuardEvent{
						Client:     report.UUID,
						ClientName: clientObj.Name,
						EventType:  evType,
						Severity:   "critical",
						Rule:       ng.TriggeredBy,
						Message:    msg,
						Details:    mustMarshalJSON(ng),
					})
					_ = sendNotificationFn(models.EventMessage{
						Event:   messageevent.TrafficIsolated,
						Clients: []models.Client{clientObj},
						Time:    now,
						Emoji:   "🚨",
						Message: msg,
					})
				}
			}
		}
	}
}

// HandleNetGuardResult records execution outcomes reported by an agent over v2 RPC.
func HandleNetGuardResult(uuid string, params v2.NetGuardResultParams) {
	if uuid == "" {
		return
	}
	now := nowFn()

	tgStateMu.Lock()
	knownIsolatedState[uuid] = params.State.Isolated
	delete(cutoffPendingUntil, uuid)
	delete(pendingIsolateAck, uuid)
	prevNotifiedAt := lastNotifiedIsoAt[uuid]
	if !params.State.Isolated {
		delete(lastNotifiedIsoAt, uuid)
	}
	tgStateMu.Unlock()

	clientObj := models.Client{UUID: uuid, Name: uuid}
	if c, err := getClientFn(uuid); err == nil {
		clientObj = c
	}

	if err := updateIsolationFn(uuid, params.State.Isolated, params.State.Mode, params.State.Reason, params.State.IsolatedAt, params.State.AutoReleaseAt); err != nil {
		logger.Warnf("traffic-guard", "failed to update isolation state for %s: %v", uuid, err)
	}
	if strings.EqualFold(strings.TrimSpace(params.Action), "release") && params.Success &&
		strings.Contains(strings.ToLower(params.State.Reason), "auto-release") {
		bypassUntil := now.Add(1 * time.Hour)
		if saved, err := getPolicyFn(uuid); err == nil && saved != nil && saved.QuotaBypassUntil != nil && saved.QuotaBypassUntil.After(bypassUntil) {
			bypassUntil = *saved.QuotaBypassUntil
		}
		_ = setQuotaBypassFn(uuid, &bypassUntil)
		tgStateMu.Lock()
		delete(cutoffStreaks, uuid)
		tgStateMu.Unlock()
	}

	evType := "netguard_status"
	severity := "info"
	msg := ""
	notifyEvent := ""
	emoji := "ℹ️"

	switch strings.ToLower(strings.TrimSpace(params.Action)) {
	case "isolate":
		if params.Success {
			evType = "isolate_succeeded"
			severity = "critical"
			notifyEvent = messageevent.TrafficIsolated
			emoji = "🚨"
			msg = fmt.Sprintf("🚨 [TRAFFIC KILL-SWITCH] %s network ISOLATED (%s/%s, backend=%s): %s",
				clientDisplayName(clientObj), params.State.Mode, params.State.TriggeredBy, params.State.Backend, params.State.Reason)
			sameIsolation := !prevNotifiedAt.IsZero() &&
				((params.State.IsolatedAt != nil && prevNotifiedAt.Equal(params.State.IsolatedAt.UTC())) ||
					now.Sub(prevNotifiedAt) < pendingCutoffGrace)
			if sameIsolation {
				msg = ""
				notifyEvent = ""
			} else {
				isoStamp := now
				if params.State.IsolatedAt != nil {
					isoStamp = params.State.IsolatedAt.UTC()
				}
				tgStateMu.Lock()
				lastNotifiedIsoAt[uuid] = isoStamp
				tgStateMu.Unlock()
			}
		} else {
			evType = "isolate_failed"
			severity = "critical"
			notifyEvent = messageevent.TrafficAnomaly
			emoji = "🚨"
			msg = fmt.Sprintf("🚨 [TRAFFIC KILL-SWITCH FAILED] %s failed to isolate network: %s",
				clientDisplayName(clientObj), params.Error)
		}
	case "release":
		if params.Success {
			evType = "release_succeeded"
			severity = "info"
			notifyEvent = messageevent.TrafficRecovered
			emoji = "✅"
			msg = fmt.Sprintf("✅ [TRAFFIC KILL-SWITCH RELEASED] %s network restored: %s",
				clientDisplayName(clientObj), params.State.Reason)
		} else {
			evType = "release_failed"
			severity = "critical"
			notifyEvent = messageevent.TrafficAnomaly
			emoji = "⚠️"
			msg = fmt.Sprintf("⚠️ [TRAFFIC RELEASE FAILED] %s failed to release isolation: %s",
				clientDisplayName(clientObj), params.Error)
		}
	}

	if msg != "" {
		_ = recordTGEventFn(&models.TrafficGuardEvent{
			Client:     uuid,
			ClientName: clientObj.Name,
			EventType:  evType,
			Severity:   severity,
			Rule:       params.Action,
			Message:    msg,
			Details:    mustMarshalJSON(params),
			CreatedAt:  now,
		})
		if notifyEvent != "" {
			_ = sendNotificationFn(models.EventMessage{
				Event:   notifyEvent,
				Clients: []models.Client{clientObj},
				Time:    now,
				Emoji:   emoji,
				Message: msg,
			})
		}
	}
}

// SyncPolicyToAgent pushes the node's effective local failsafe parameters to the connected agent.
func SyncPolicyToAgent(uuid string) {
	if uuid == "" {
		return
	}
	c, err := getClientFn(uuid)
	if err != nil || !c.NetGuardAvailable {
		return
	}
	saved, err := getPolicyFn(uuid)
	if err != nil {
		return
	}
	global := getGlobalConfigFn()
	eff, _ := ResolveEffectivePolicy(c, saved, global)

	var bypassUnix int64
	if eff.QuotaBypassUntil != nil {
		bypassUnix = eff.QuotaBypassUntil.Unix()
	}

	syncParams := v2.NetGuardSyncParams{
		Enabled:            eff.Enabled,
		LocalFailsafe:      eff.Enabled && eff.LocalFailsafe,
		Mode:               eff.Mode,
		Direction:          eff.Direction,
		MonthlyLimitBytes:  c.TrafficLimit,
		MonthlyCutoffPct:   eff.MonthlyCutoffPct,
		QuotaBypassUntil:   bypassUnix,
		Window10mBytes:     eff.Window10mBytes,
		Window1hBytes:      eff.Window1hBytes,
		Window24hBytes:     eff.Window24hBytes,
		SustainedRateBps:   eff.SustainedRateBps,
		SustainedMinutes:   eff.SustainedMinutes,
		AutoReleaseSeconds: eff.AutoReleaseSeconds,
		SSHPorts:           trafficguard.ParseSSHPorts(eff.SSHPorts),
		AllowCIDRs:         trafficguard.ParseStringList(eff.AllowCIDRs),
		AllowEndpoints:     trafficguard.ParseStringList(eff.AllowEndpoints),
	}
	dispatchEventFn(uuid, v2.MethodAgentNetGuardSync, syncParams)
}

// SyncAllConnectedPolicies pushes effective NetGuard policies to all currently connected agents.
func SyncAllConnectedPolicies() {
	for uuid := range agent_runtime.GetConnectedClients() {
		SyncPolicyToAgent(uuid)
	}
}

// DispatchNetGuardControl dispatches an isolate/release command to an agent, records audit/event logs,
// and optionally posts to the node's configured CutoffWebhookURL.
func DispatchNetGuardControl(uuid string, params v2.NetGuardControlParams, actor string) (bool, error) {
	if uuid == "" {
		return false, fmt.Errorf("client uuid is required")
	}
	if params.RequestID == "" {
		params.RequestID = fmt.Sprintf("ng-%d", nowFn().UnixNano())
	}
	c, err := getClientFn(uuid)
	if err != nil {
		return false, err
	}
	saved, _ := getPolicyFn(uuid)
	global := getGlobalConfigFn()
	eff, _ := ResolveEffectivePolicy(c, saved, global)

	if params.Action == "isolate" {
		if params.Mode == "" {
			params.Mode = eff.Mode
		}
		if len(params.SSHPorts) == 0 {
			params.SSHPorts = trafficguard.ParseSSHPorts(eff.SSHPorts)
		}
		if len(params.AllowCIDRs) == 0 {
			params.AllowCIDRs = trafficguard.ParseStringList(eff.AllowCIDRs)
		}
		if len(params.AllowEndpoints) == 0 {
			params.AllowEndpoints = trafficguard.ParseStringList(eff.AllowEndpoints)
		}
	}

	dispatched := dispatchEventFn(uuid, v2.MethodAgentNetGuardControl, params)
	if dispatched && params.Action == "isolate" {
		tgStateMu.Lock()
		pendingIsolateAck[uuid] = nowFn().Add(pendingCutoffGrace)
		tgStateMu.Unlock()
	}
	evType := "isolate_requested"
	sev := "critical"
	if params.Action == "release" {
		evType = "release_requested"
		sev = "info"
	}
	if !dispatched {
		evType = params.Action + "_failed"
		sev = "critical"
	}
	msg := fmt.Sprintf("[%s] %s requested (%s/%s): %s", actor, params.Action, params.Mode, params.TriggeredBy, params.Reason)
	_ = recordTGEventFn(&models.TrafficGuardEvent{
		Client:     uuid,
		ClientName: c.Name,
		EventType:  evType,
		Severity:   sev,
		Rule:       params.TriggeredBy,
		Message:    msg,
		Details:    mustMarshalJSON(params),
	})
	auditlog.Log("", actor, fmt.Sprintf("netguard %s client=%s mode=%s dispatched=%v reason=%s", params.Action, uuid, params.Mode, dispatched, params.Reason), sev)

	if dispatched && params.Action == "isolate" && strings.TrimSpace(eff.CutoffWebhookURL) != "" {
		webhookURL := strings.TrimSpace(eff.CutoffWebhookURL)
		payload := map[string]any{
			"event":        "traffic_guard_isolate",
			"client":       uuid,
			"client_name":  c.Name,
			"ipv4":         c.IPv4,
			"ipv6":         c.IPv6,
			"mode":         params.Mode,
			"reason":       params.Reason,
			"triggered_by": params.TriggeredBy,
			"request_id":   params.RequestID,
			"timestamp":    nowFn().Format(time.RFC3339),
		}
		go postWebhookFn(webhookURL, payload)
	}
	if !dispatched {
		return false, fmt.Errorf("agent %s is offline or does not support v2 events", uuid)
	}
	return true, nil
}

func isWebhookSSRFProtected() bool {
	enabled, err := config.GetAs[bool](config.SSRFProtectionEnabledKey)
	if err == nil {
		return enabled
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false
	}
	// Fail closed on unexpected database errors.
	return true
}

func postCutoffWebhook(targetURL string, payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	client := webhookHTTPClient
	if ssrfProtectedFn() {
		if err := outboundhttp.ValidatePublicHTTPURL(targetURL); err != nil {
			logger.Warnf("traffic-guard", "cutoff webhook blocked by SSRF policy: %v", err)
			return
		}
		client = ssrfWebhookClient
	}
	req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		logger.Warnf("traffic-guard", "invalid cutoff webhook URL %q: %v", targetURL, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		logger.Warnf("traffic-guard", "cutoff webhook POST failed: %v", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		logger.Warnf("traffic-guard", "cutoff webhook returned HTTP %d", resp.StatusCode)
	}
}

// CheckTrafficGuard evaluates monthly quotas, rolling 10m/1h/24h traffic anomalies,
// sustained egress/ingress rates, month-end projections, and automatic kernel cutoffs.
func CheckTrafficGuard() {
	if !checkTrafficGuardMu.TryLock() {
		return
	}
	defer checkTrafficGuardMu.Unlock()

	now := nowFn()
	reports := getReportsFn()
	if len(reports) == 0 {
		return
	}
	allClients, err := getClientsFn()
	if err != nil {
		logger.Warnf("traffic-guard", "failed to load clients: %v", err)
		return
	}
	policiesList, err := listPoliciesFn()
	if err != nil {
		logger.Warnf("traffic-guard", "failed to load traffic guard policies: %v", err)
		policiesList = nil
	}
	policyMap := make(map[string]models.TrafficGuardPolicy, len(policiesList))
	for _, p := range policiesList {
		policyMap[p.Client] = p
	}
	global := getGlobalConfigFn()

	for _, c := range allClients {
		r, ok := reports[c.UUID]
		if !ok || r == nil {
			continue
		}
		// Keep rolling window synced even if ingestReport hook wasn't exercised (e.g. tests).
		defaultTrafficWindow.Observe(c.UUID, r.UpdatedAt, r.Network.TotalUp, r.Network.TotalDown, r.Network.Up, r.Network.Down)

		var savedPtr *models.TrafficGuardPolicy
		if p, exists := policyMap[c.UUID]; exists {
			cp := p
			savedPtr = &cp
		}
		policy, _ := ResolveEffectivePolicy(c, savedPtr, global)
		if !policy.Enabled {
			continue
		}

		evaluateClientTrafficGuard(now, c, r, policy)
	}
}

func evaluateClientTrafficGuard(now time.Time, c models.Client, r *v2.Report, policy models.TrafficGuardPolicy) {
	dir := normalizeDirection(policy.Direction)
	stats := defaultTrafficWindow.Stats(c.UUID, now)

	// 1. Monthly quota evaluation (when TrafficLimit > 0)
	var monthlyUsed int64
	var monthlyPct float64
	quotaCutoffBreached := false
	if c.TrafficLimit > 0 {
		monthlyUsed = computeUsedByType(dir, r.Network.TotalUp, r.Network.TotalDown)
		if monthlyUsed > 0 {
			monthlyPct = float64(monthlyUsed) / float64(c.TrafficLimit) * 100.0
		}
		warnPct := policy.MonthlyWarnPct
		if warnPct <= 0 {
			warnPct = 70
		}
		if monthlyPct < warnPct && policy.LastMonthlyStep > 0 {
			_ = updateRuntimeFn(c.UUID, 0, policy.LastAlertAt, policy.LastAlertKey)
			policy.LastMonthlyStep = 0
		}
		if monthlyPct >= warnPct {
			curStep := computeMonthlyMilestoneStep(monthlyPct, warnPct, policy.MonthlyCutoffPct)
			if curStep > policy.LastMonthlyStep {
				_ = updateRuntimeFn(c.UUID, curStep, policy.LastAlertAt, policy.LastAlertKey)
				policy.LastMonthlyStep = curStep
				evName := messageevent.Traffic
				emoji := "⚠️"
				sev := "warn"
				if policy.MonthlyCriticalPct > 0 && monthlyPct >= policy.MonthlyCriticalPct {
					evName = messageevent.TrafficAnomaly
					emoji = "🚨"
					sev = "critical"
				}
				msg := fmt.Sprintf("%s %s monthly quota reached %.1f%% (%s / %s, dir=%s)",
					emoji, clientDisplayName(c), monthlyPct, humanBytes(monthlyUsed), humanBytes(c.TrafficLimit), dir)
				_ = recordTGEventFn(&models.TrafficGuardEvent{
					Client:     c.UUID,
					ClientName: c.Name,
					EventType:  "quota_milestone",
					Severity:   sev,
					Rule:       fmt.Sprintf("quota_%d", curStep),
					Message:    msg,
				})
				_ = sendNotificationFn(models.EventMessage{
					Event:   evName,
					Clients: []models.Client{c},
					Time:    now,
					Emoji:   emoji,
					Message: msg,
				})
			}
		}

		if policy.MonthlyCutoffPct > 0 && monthlyPct >= policy.MonthlyCutoffPct {
			if policy.QuotaBypassUntil == nil || !now.Before(*policy.QuotaBypassUntil) {
				quotaCutoffBreached = true
			}
		}
	}

	// 2. Rolling 10m / 1h / 24h & sustained rate anomalies (work even when TrafficLimit == 0!)
	used10m := computeUsedByType(dir, stats.Up10m, stats.Down10m)
	used1h := computeUsedByType(dir, stats.Up1h, stats.Down1h)
	used24h := computeUsedByType(dir, stats.Up24h, stats.Down24h)
	curRate := computeUsedByType(dir, stats.CurrentUpRate, stats.CurrentDownRate)

	var breachRules []string
	var breachDetails []string
	highestRank := 0

	if policy.Window10mBytes > 0 && used10m >= policy.Window10mBytes {
		breachRules = append(breachRules, "10m")
		breachDetails = append(breachDetails, fmt.Sprintf("10m=%s>=%s", humanBytes(used10m), humanBytes(policy.Window10mBytes)))
		if highestRank < 2 {
			highestRank = 2
		}
	}
	if policy.Window1hBytes > 0 && used1h >= policy.Window1hBytes {
		breachRules = append(breachRules, "1h")
		breachDetails = append(breachDetails, fmt.Sprintf("1h=%s>=%s", humanBytes(used1h), humanBytes(policy.Window1hBytes)))
		if highestRank < 3 {
			highestRank = 3
		}
	}
	if policy.Window24hBytes > 0 && used24h >= policy.Window24hBytes {
		breachRules = append(breachRules, "24h")
		breachDetails = append(breachDetails, fmt.Sprintf("24h=%s>=%s", humanBytes(used24h), humanBytes(policy.Window24hBytes)))
		if highestRank < 3 {
			highestRank = 3
		}
	}
	if policy.SustainedRateBps > 0 && policy.SustainedMinutes > 0 {
		if ok, avgRate := defaultTrafficWindow.SustainedExceeds(c.UUID, now, dir, policy.SustainedRateBps, policy.SustainedMinutes); ok {
			breachRules = append(breachRules, "sustained")
			breachDetails = append(breachDetails, fmt.Sprintf("rate_%dm=%s/s>=%s/s", policy.SustainedMinutes, humanBytes(avgRate), humanBytes(policy.SustainedRateBps)))
			if highestRank < 2 {
				highestRank = 2
			}
		}
	}

	var cutoffReasons []string
	cutoffReasons = append(cutoffReasons, breachDetails...)
	if quotaCutoffBreached {
		breachRules = append(breachRules, "monthly_cutoff")
		qMsg := fmt.Sprintf("monthly=%.1f%% (%s/%s)>=%.1f%%", monthlyPct, humanBytes(monthlyUsed), humanBytes(c.TrafficLimit), policy.MonthlyCutoffPct)
		breachDetails = append(breachDetails, qMsg)
		cutoffReasons = append(cutoffReasons, qMsg)
		if highestRank < 4 {
			highestRank = 4
		}
	}

	// 3. Month-end linear projection warning
	projBreached := false
	projDetail := ""
	if c.TrafficLimit > 0 && policy.ProjectionWarnRatio > 0 && !quotaCutoffBreached && len(breachRules) == 0 {
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		nextMonth := monthStart.AddDate(0, 1, 0)
		elapsed := now.Sub(monthStart)
		if elapsed >= 24*time.Hour || used24h >= (10<<30) {
			if elapsed < 24*time.Hour {
				elapsed = 24 * time.Hour
			}
			projected := float64(monthlyUsed) * (nextMonth.Sub(monthStart).Seconds() / elapsed.Seconds())
			if projected >= float64(c.TrafficLimit)*policy.ProjectionWarnRatio {
				projBreached = true
				projDetail = fmt.Sprintf("projected=%s/mo (limit=%s)", humanBytes(int64(projected)), humanBytes(c.TrafficLimit))
				breachRules = append(breachRules, "projection")
				breachDetails = append(breachDetails, projDetail)
				if highestRank < 1 {
					highestRank = 1
				}
			}
		}
	}

	// 4. Anomaly Alerting & Recovery
	if len(breachRules) > 0 {
		sort.Strings(breachRules)
		alertKey := strings.Join(breachRules, "+")
		prevRank := rankForAlertKey(policy.LastAlertKey)
		cooldown := time.Duration(policy.CooldownMinutes) * time.Minute
		inCooldown := policy.LastAlertAt != nil && now.Sub(*policy.LastAlertAt) < cooldown

		tgStateMu.Lock()
		delete(belowRecoverySince, c.UUID)
		activeAnomalyKeys[c.UUID] = alertKey
		tgStateMu.Unlock()

		shouldNotify := !inCooldown || alertKey != policy.LastAlertKey || highestRank > prevRank
		if shouldNotify {
			_ = updateRuntimeFn(c.UUID, policy.LastMonthlyStep, &now, alertKey)
			sev := "warn"
			emoji := "⚠️"
			evType := "projection_warn"
			prefix := "⚠️ [TRAFFIC PROJECTION]"
			if highestRank >= 2 {
				sev = "critical"
				emoji = "🔥"
				evType = "anomaly_warn"
				prefix = "🔥 [TRAFFIC ANOMALY]"
			}
			msg := fmt.Sprintf("%s %s (%s): %s | cur_rate=%s/s | mode=%s",
				prefix, clientDisplayName(c), dir, strings.Join(breachDetails, ", "), humanBytes(curRate), policy.Mode)
			_ = recordTGEventFn(&models.TrafficGuardEvent{
				Client:     c.UUID,
				ClientName: c.Name,
				EventType:  evType,
				Severity:   sev,
				Rule:       alertKey,
				Message:    msg,
				CreatedAt:  now,
			})
			_ = sendNotificationFn(models.EventMessage{
				Event:   messageevent.TrafficAnomaly,
				Clients: []models.Client{c},
				Time:    now,
				Emoji:   emoji,
				Message: msg,
			})
		}
	} else {
		// No active breach: reset cutoff streak and check recovery hysteresis (< 80% of thresholds for 5 min)
		tgStateMu.Lock()
		delete(cutoffStreaks, c.UUID)
		activeKey := activeAnomalyKeys[c.UUID]
		if activeKey == "" {
			activeKey = policy.LastAlertKey
		}
		tgStateMu.Unlock()

		if activeKey != "" {
			belowHysteresis := isBelowRecoveryHysteresis(used10m, used1h, used24h, curRate, policy)
			tgStateMu.Lock()
			if !belowHysteresis {
				delete(belowRecoverySince, c.UUID)
				tgStateMu.Unlock()
			} else {
				since, exists := belowRecoverySince[c.UUID]
				if !exists {
					belowRecoverySince[c.UUID] = now
					tgStateMu.Unlock()
				} else if now.Sub(since) >= recoverySustainDuration {
					delete(belowRecoverySince, c.UUID)
					delete(activeAnomalyKeys, c.UUID)
					tgStateMu.Unlock()

					_ = updateRuntimeFn(c.UUID, policy.LastMonthlyStep, policy.LastAlertAt, "")
					msg := fmt.Sprintf("✅ [TRAFFIC RECOVERED] %s returned to normal (1h=%s, rate=%s/s)",
						clientDisplayName(c), humanBytes(used1h), humanBytes(curRate))
					_ = recordTGEventFn(&models.TrafficGuardEvent{
						Client:     c.UUID,
						ClientName: c.Name,
						EventType:  "recovered",
						Severity:   "info",
						Rule:       "recovered",
						Message:    msg,
						CreatedAt:  now,
					})
					_ = sendNotificationFn(models.EventMessage{
						Event:   messageevent.TrafficRecovered,
						Clients: []models.Client{c},
						Time:    now,
						Emoji:   "✅",
						Message: msg,
					})
				} else {
					tgStateMu.Unlock()
				}
			}
		}
	}

	// 5. Auto-cutoff kill-switch (requires 2 consecutive ticks confirmation)
	if len(cutoffReasons) == 0 || policy.Isolated || (policy.Mode != trafficguard.ModeQuarantine && policy.Mode != trafficguard.ModeDropAll) {
		return
	}
	_ = projBreached

	tgStateMu.Lock()
	cutoffStreaks[c.UUID]++
	streak := cutoffStreaks[c.UUID]
	pendingUntil := cutoffPendingUntil[c.UUID]
	lastFailAt := failedIsolateAt[c.UUID]
	tgStateMu.Unlock()

	if streak < 2 || (!pendingUntil.IsZero() && now.Before(pendingUntil)) {
		return
	}

	if !c.NetGuardAvailable || !isOnlineFn(c.UUID) {
		cooldown := time.Duration(policy.CooldownMinutes) * time.Minute
		if lastFailAt.IsZero() || now.Sub(lastFailAt) >= cooldown {
			reason := "agent is offline"
			if isOnlineFn(c.UUID) && !c.NetGuardAvailable {
				reason = "agent NetGuard unavailable (start agent with --enable-net-guard and root/CAP_NET_ADMIN)"
			}
			tgStateMu.Lock()
			failedIsolateAt[c.UUID] = now
			cutoffStreaks[c.UUID] = 0
			tgStateMu.Unlock()

			msg := fmt.Sprintf("🚨 [TRAFFIC KILL-SWITCH FAILED] %s exceeded cutoff (%s), cannot auto-isolate: %s",
				clientDisplayName(c), strings.Join(cutoffReasons, "; "), reason)
			_ = recordTGEventFn(&models.TrafficGuardEvent{
				Client:     c.UUID,
				ClientName: c.Name,
				EventType:  "isolate_failed",
				Severity:   "critical",
				Rule:       "hub_auto",
				Message:    msg,
				CreatedAt:  now,
			})
			_ = sendNotificationFn(models.EventMessage{
				Event:   messageevent.TrafficAnomaly,
				Clients: []models.Client{c},
				Time:    now,
				Emoji:   "🚨",
				Message: msg,
			})
		}
		return
	}

	tgStateMu.Lock()
	cutoffStreaks[c.UUID] = 0
	cutoffPendingUntil[c.UUID] = now.Add(pendingCutoffGrace)
	tgStateMu.Unlock()

	ctrl := v2.NetGuardControlParams{
		RequestID:          fmt.Sprintf("auto-%d", now.UnixNano()),
		Action:             "isolate",
		Mode:               policy.Mode,
		Reason:             strings.Join(cutoffReasons, "; "),
		TriggeredBy:        "hub_auto",
		AutoReleaseSeconds: policy.AutoReleaseSeconds,
		SSHPorts:           trafficguard.ParseSSHPorts(policy.SSHPorts),
		AllowCIDRs:         trafficguard.ParseStringList(policy.AllowCIDRs),
		AllowEndpoints:     trafficguard.ParseStringList(policy.AllowEndpoints),
	}
	if _, err := dispatchControlFn(c.UUID, ctrl, "hub_auto"); err != nil {
		msg := fmt.Sprintf("🚨 [TRAFFIC KILL-SWITCH FAILED] %s dispatch failed: %v", clientDisplayName(c), err)
		_ = sendNotificationFn(models.EventMessage{
			Event:   messageevent.TrafficAnomaly,
			Clients: []models.Client{c},
			Time:    now,
			Emoji:   "🚨",
			Message: msg,
		})
	}
}

func computeMonthlyMilestoneStep(pct, warnPct, cutoffPct float64) int {
	baseStep := int(math.Ceil(warnPct/5.0) * 5.0)
	curStep := int(math.Floor(pct/5.0) * 5.0)
	if curStep < baseStep {
		curStep = baseStep
	}
	if cutoffPct > 0 && pct >= cutoffPct {
		cutStep := int(math.Ceil(cutoffPct))
		if cutStep > curStep {
			curStep = cutStep
		}
	}
	if pct >= 100 && curStep < 100 {
		curStep = 100
	}
	return curStep
}

func rankForAlertKey(key string) int {
	if key == "" {
		return 0
	}
	rank := 0
	for _, part := range strings.Split(key, "+") {
		switch part {
		case "projection":
			if rank < 1 {
				rank = 1
			}
		case "10m", "sustained":
			if rank < 2 {
				rank = 2
			}
		case "1h", "24h":
			if rank < 3 {
				rank = 3
			}
		case "monthly_cutoff":
			if rank < 4 {
				rank = 4
			}
		}
	}
	return rank
}

func isBelowRecoveryHysteresis(used10m, used1h, used24h, curRate int64, p models.TrafficGuardPolicy) bool {
	if p.Window10mBytes > 0 && float64(used10m) >= float64(p.Window10mBytes)*recoveryHysteresisRatio {
		return false
	}
	if p.Window1hBytes > 0 && float64(used1h) >= float64(p.Window1hBytes)*recoveryHysteresisRatio {
		return false
	}
	if p.Window24hBytes > 0 && float64(used24h) >= float64(p.Window24hBytes)*recoveryHysteresisRatio {
		return false
	}
	if p.SustainedRateBps > 0 && float64(curRate) >= float64(p.SustainedRateBps)*recoveryHysteresisRatio {
		return false
	}
	return true
}

func normalizeDirection(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "up", "down", "sum", "min", "max":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "max"
	}
}

func clientDisplayName(c models.Client) string {
	if strings.TrimSpace(c.Name) != "" {
		return c.Name
	}
	return c.UUID
}

func mustMarshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func asBool(v any, def bool) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

func asFloat(v any, def float64) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	default:
		return def
	}
}

func asInt(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return def
	}
}
