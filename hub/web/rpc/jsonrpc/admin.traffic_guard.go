package jsonrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dengyie/mangohub/hub/database/auditlog"
	"github.com/dengyie/mangohub/hub/database/clients"
	"github.com/dengyie/mangohub/hub/database/models"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	"github.com/dengyie/mangohub/hub/internal/config"
	"github.com/dengyie/mangohub/hub/pkg/rpc"
	"github.com/dengyie/mangohub/hub/utils/messageSender/outboundhttp"
	"github.com/dengyie/mangohub/hub/utils/notifier"
	agent_runtime "github.com/dengyie/mangohub/hub/web/agent"
	v2 "github.com/dengyie/mangohub/protocol/v2"
)

func init() {
	RegisterWithGroupAndMeta("listTrafficGuard", rpc.RoleAdmin, adminListTrafficGuard, &rpc.MethodMeta{
		Name:    "admin:listTrafficGuard",
		Summary: "List all nodes with effective Traffic Guard policies and rolling window stats",
		Returns: "TrafficGuardNodeStatus[]",
	})
	RegisterWithGroupAndMeta("getTrafficGuard", rpc.RoleAdmin, adminGetTrafficGuard, &rpc.MethodMeta{
		Name:    "admin:getTrafficGuard",
		Summary: "Get Traffic Guard policy, runtime state, and rolling window stats for one client",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
		},
		Returns: "TrafficGuardNodeStatus",
	})
	RegisterWithGroupAndMeta("upsertTrafficGuardPolicy", rpc.RoleAdmin, adminUpsertTrafficGuardPolicy, &rpc.MethodMeta{
		Name:    "admin:upsertTrafficGuardPolicy",
		Summary: "Create or update a client's Traffic Guard policy and sync to the agent",
		Returns: "TrafficGuardNodeStatus",
	})
	RegisterWithGroupAndMeta("deleteTrafficGuardPolicy", rpc.RoleAdmin, adminDeleteTrafficGuardPolicy, &rpc.MethodMeta{
		Name:    "admin:deleteTrafficGuardPolicy",
		Summary: "Delete a client's custom Traffic Guard policy (revert to global defaults)",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
		},
		Returns: "null",
	})
	RegisterWithGroupAndMeta("isolateTrafficGuard", rpc.RoleAdmin, adminIsolateTrafficGuard, &rpc.MethodMeta{
		Name:    "admin:isolateTrafficGuard",
		Summary: "Immediately isolate a client's network via NetGuard kernel firewall",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "mode", Type: "string", Required: false, Description: "quarantine | drop_all"},
			{Name: "reason", Type: "string", Required: false, Description: "Reason for isolation"},
			{Name: "auto_release_seconds", Type: "number", Required: false, Description: "Optional auto-release duration in seconds"},
		},
		Returns: "{ dispatched: boolean }",
	})
	RegisterWithGroupAndMeta("releaseTrafficGuard", rpc.RoleAdmin, adminReleaseTrafficGuard, &rpc.MethodMeta{
		Name:    "admin:releaseTrafficGuard",
		Summary: "Release a client's NetGuard kernel firewall isolation",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "reason", Type: "string", Required: false, Description: "Reason for release"},
			{Name: "quota_bypass_hours", Type: "number", Required: false, Description: "Optional hours to bypass monthly quota cutoff after release"},
		},
		Returns: "{ dispatched: boolean, quota_bypass_until?: string }",
	})
	RegisterWithGroupAndMeta("listTrafficGuardEvents", rpc.RoleAdmin, adminListTrafficGuardEvents, &rpc.MethodMeta{
		Name:    "admin:listTrafficGuardEvents",
		Summary: "List Traffic Guard alert, isolation, and recovery events",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: false, Description: "Optional client UUID filter"},
			{Name: "severity", Type: "string", Required: false, Description: "Optional severity filter (info | warn | critical)"},
			{Name: "limit", Type: "number", Required: false, Description: "Max events to return (default 50, max 500)"},
		},
		Returns: "TrafficGuardEvent[]",
	})

	rpc.MarkSensitive("admin:isolateTrafficGuard")
	rpc.MarkSensitive("admin:releaseTrafficGuard")
}

// TrafficGuardNodeStatus combines client capability, effective policy, live rolling stats, and NetGuard state.
type TrafficGuardNodeStatus struct {
	UUID              string                      `json:"uuid"`
	Name              string                      `json:"name"`
	Online            bool                        `json:"online"`
	NetGuardAvailable bool                        `json:"net_guard_available"`
	NetGuardBackend   string                      `json:"net_guard_backend"`
	TrafficLimit      int64                       `json:"traffic_limit"`
	TrafficLimitType  string                      `json:"traffic_limit_type"`
	HasCustomPolicy   bool                        `json:"has_custom_policy"`
	Policy            models.TrafficGuardPolicy   `json:"policy"`
	Window            notifier.TrafficWindowStats `json:"window"`
	MonthlyUsed       int64                       `json:"monthly_used"`
	MonthlyPct        float64                     `json:"monthly_pct"`
	LiveNetGuard      *v2.NetGuardReport          `json:"live_net_guard,omitempty"`
}

func buildTrafficGuardNodeStatus(
	c models.Client,
	saved *models.TrafficGuardPolicy,
	global notifier.TrafficGuardGlobalConfig,
	rep *v2.Report,
	online bool,
) TrafficGuardNodeStatus {
	eff, hasCustom := notifier.ResolveEffectivePolicy(c, saved, global)
	win := notifier.GetTrafficWindowStats(c.UUID)
	var monthlyUsed int64
	var monthlyPct float64
	var liveNG *v2.NetGuardReport
	if rep != nil {
		monthlyUsed = notifier.ComputeTrafficUsedByType(eff.Direction, rep.Network.TotalUp, rep.Network.TotalDown)
		if c.TrafficLimit > 0 && monthlyUsed > 0 {
			monthlyPct = float64(monthlyUsed) / float64(c.TrafficLimit) * 100.0
		}
		if rep.NetGuard != nil {
			ngCopy := *rep.NetGuard
			liveNG = &ngCopy
		}
	}
	return TrafficGuardNodeStatus{
		UUID:              c.UUID,
		Name:              c.Name,
		Online:            online,
		NetGuardAvailable: c.NetGuardAvailable,
		NetGuardBackend:   c.NetGuardBackend,
		TrafficLimit:      c.TrafficLimit,
		TrafficLimitType:  c.TrafficLimitType,
		HasCustomPolicy:   hasCustom,
		Policy:            eff,
		Window:            win,
		MonthlyUsed:       monthlyUsed,
		MonthlyPct:        monthlyPct,
		LiveNetGuard:      liveNG,
	}
}

func adminListTrafficGuard(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	allClients, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list clients: "+err.Error(), nil)
	}
	policies, err := trafficguard.ListPolicies()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list traffic guard policies: "+err.Error(), nil)
	}
	policyMap := make(map[string]models.TrafficGuardPolicy, len(policies))
	for _, p := range policies {
		policyMap[p.Client] = p
	}
	reports := agent_runtime.GetLatestReport()
	onlineSet := make(map[string]bool)
	for _, id := range agent_runtime.GetAllOnlineUUIDs() {
		onlineSet[id] = true
	}
	global := notifier.LoadTrafficGuardGlobalConfig()

	out := make([]TrafficGuardNodeStatus, 0, len(allClients))
	for _, c := range allClients {
		var savedPtr *models.TrafficGuardPolicy
		if p, ok := policyMap[c.UUID]; ok {
			cp := p
			savedPtr = &cp
		}
		out = append(out, buildTrafficGuardNodeStatus(c, savedPtr, global, reports[c.UUID], onlineSet[c.UUID]))
	}
	return out, nil
}

func adminGetTrafficGuard(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	if err := req.BindParams(&params); err != nil || strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	c, err := clients.GetClientByUUID(params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Client not found: "+err.Error(), nil)
	}
	saved, err := trafficguard.GetPolicy(params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to load traffic guard policy: "+err.Error(), nil)
	}
	reports := agent_runtime.GetLatestReport()
	global := notifier.LoadTrafficGuardGlobalConfig()
	return buildTrafficGuardNodeStatus(c, saved, global, reports[c.UUID], agent_runtime.IsAgentOnline(c.UUID)), nil
}

type trafficGuardPolicyInput struct {
	UUID                string   `json:"uuid"`
	Client              string   `json:"client"`
	Enabled             *bool    `json:"enabled"`
	Mode                string   `json:"mode"`
	LocalFailsafe       *bool    `json:"local_failsafe"`
	Direction           string   `json:"direction"`
	MonthlyWarnPct      *float64 `json:"monthly_warn_pct"`
	MonthlyCriticalPct  *float64 `json:"monthly_critical_pct"`
	MonthlyCutoffPct    *float64 `json:"monthly_cutoff_pct"`
	ProjectionWarnRatio *float64 `json:"projection_warn_ratio"`
	Window10mBytes      *int64   `json:"window_10m_bytes"`
	Window1hBytes       *int64   `json:"window_1h_bytes"`
	Window24hBytes      *int64   `json:"window_24h_bytes"`
	SustainedRateBps    *int64   `json:"sustained_rate_bps"`
	SustainedMinutes    *int     `json:"sustained_minutes"`
	AutoReleaseSeconds  *int64   `json:"auto_release_seconds"`
	SSHPorts            any      `json:"ssh_ports"`
	AllowCIDRs          any      `json:"allow_cidrs"`
	AllowEndpoints      any      `json:"allow_endpoints"`
	CutoffWebhookURL    *string  `json:"cutoff_webhook_url"`
	CooldownMinutes     *int     `json:"cooldown_minutes"`
}

func adminUpsertTrafficGuardPolicy(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var in trafficGuardPolicyInput
	if err := req.BindParams(&in); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid params: "+err.Error(), nil)
	}
	uuid := strings.TrimSpace(in.UUID)
	if uuid == "" {
		uuid = strings.TrimSpace(in.Client)
	}
	if uuid == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	c, err := clients.GetClientByUUID(uuid)
	if err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Client not found: "+err.Error(), nil)
	}

	existing, err := trafficguard.GetPolicy(uuid)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to query policy: "+err.Error(), nil)
	}
	global := notifier.LoadTrafficGuardGlobalConfig()
	base, _ := notifier.ResolveEffectivePolicy(c, existing, global)
	base.Client = uuid
	base.UseGlobalDefaults = false

	if in.Enabled != nil {
		base.Enabled = *in.Enabled
	}
	if strings.TrimSpace(in.Mode) != "" {
		mode := strings.ToLower(strings.TrimSpace(in.Mode))
		switch mode {
		case trafficguard.ModeAlertOnly, trafficguard.ModeQuarantine, trafficguard.ModeDropAll:
			base.Mode = mode
		default:
			return nil, rpc.MakeError(rpc.InvalidParams, "invalid mode: expected alert_only, quarantine, or drop_all", mode)
		}
	}
	if in.LocalFailsafe != nil {
		base.LocalFailsafe = *in.LocalFailsafe
	}
	if in.Direction != "" {
		dir := strings.ToLower(strings.TrimSpace(in.Direction))
		switch dir {
		case "up", "down", "sum", "min", "max":
			base.Direction = dir
		default:
			return nil, rpc.MakeError(rpc.InvalidParams, "invalid direction: expected up, down, sum, min, or max", dir)
		}
	}
	if in.MonthlyWarnPct != nil {
		if *in.MonthlyWarnPct < 0 || *in.MonthlyWarnPct > 1000 {
			return nil, rpc.MakeError(rpc.InvalidParams, "monthly_warn_pct must be between 0 and 1000", nil)
		}
		base.MonthlyWarnPct = *in.MonthlyWarnPct
	}
	if in.MonthlyCriticalPct != nil {
		if *in.MonthlyCriticalPct < 0 || *in.MonthlyCriticalPct > 1000 {
			return nil, rpc.MakeError(rpc.InvalidParams, "monthly_critical_pct must be between 0 and 1000", nil)
		}
		base.MonthlyCriticalPct = *in.MonthlyCriticalPct
	}
	if in.MonthlyCutoffPct != nil {
		if *in.MonthlyCutoffPct < 0 || *in.MonthlyCutoffPct > 1000 {
			return nil, rpc.MakeError(rpc.InvalidParams, "monthly_cutoff_pct must be between 0 and 1000", nil)
		}
		base.MonthlyCutoffPct = *in.MonthlyCutoffPct
	}
	if in.ProjectionWarnRatio != nil {
		if *in.ProjectionWarnRatio < 0 || *in.ProjectionWarnRatio > 100 {
			return nil, rpc.MakeError(rpc.InvalidParams, "projection_warn_ratio must be between 0 and 100", nil)
		}
		base.ProjectionWarnRatio = *in.ProjectionWarnRatio
	}
	if in.Window10mBytes != nil {
		if *in.Window10mBytes < 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "window_10m_bytes must be non-negative", nil)
		}
		base.Window10mBytes = *in.Window10mBytes
	}
	if in.Window1hBytes != nil {
		if *in.Window1hBytes < 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "window_1h_bytes must be non-negative", nil)
		}
		base.Window1hBytes = *in.Window1hBytes
	}
	if in.Window24hBytes != nil {
		if *in.Window24hBytes < 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "window_24h_bytes must be non-negative", nil)
		}
		base.Window24hBytes = *in.Window24hBytes
	}
	if in.SustainedRateBps != nil {
		if *in.SustainedRateBps < 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "sustained_rate_bps must be non-negative", nil)
		}
		base.SustainedRateBps = *in.SustainedRateBps
	}
	if in.SustainedMinutes != nil {
		if *in.SustainedMinutes < 1 || *in.SustainedMinutes > 1440 {
			return nil, rpc.MakeError(rpc.InvalidParams, "sustained_minutes must be between 1 and 1440", nil)
		}
		base.SustainedMinutes = *in.SustainedMinutes
	}
	if in.AutoReleaseSeconds != nil {
		if *in.AutoReleaseSeconds < 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "auto_release_seconds must be non-negative", nil)
		}
		base.AutoReleaseSeconds = *in.AutoReleaseSeconds
	}
	if in.CooldownMinutes != nil {
		if *in.CooldownMinutes < 1 || *in.CooldownMinutes > 10080 {
			return nil, rpc.MakeError(rpc.InvalidParams, "cooldown_minutes must be between 1 and 10080", nil)
		}
		base.CooldownMinutes = *in.CooldownMinutes
	}
	if in.SSHPorts != nil {
		ports, err := parseAndValidateSSHPortsAny(in.SSHPorts)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
		}
		base.SSHPorts = trafficguard.EncodeSSHPorts(ports)
	}
	if in.AllowCIDRs != nil {
		cidrs, err := parseAndValidateCIDRsAny(in.AllowCIDRs)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
		}
		base.AllowCIDRs = trafficguard.EncodeStringList(cidrs)
	}
	if in.AllowEndpoints != nil {
		eps, err := parseAndValidateEndpointsAny(in.AllowEndpoints)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
		}
		base.AllowEndpoints = trafficguard.EncodeStringList(eps)
	}
	if in.CutoffWebhookURL != nil {
		uStr := strings.TrimSpace(*in.CutoffWebhookURL)
		if uStr != "" {
			u, err := url.Parse(uStr)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
				return nil, rpc.MakeError(rpc.InvalidParams, "cutoff_webhook_url must be a valid http/https URL without userinfo", nil)
			}
			if ssrfOn, err := config.GetAs[bool](config.SSRFProtectionEnabledKey, false); err == nil && ssrfOn {
				if err := outboundhttp.ValidatePublicHTTPURL(uStr); err != nil {
					return nil, rpc.MakeError(rpc.InvalidParams, "cutoff_webhook_url blocked by SSRF policy: "+err.Error(), nil)
				}
			}
		}
		base.CutoffWebhookURL = uStr
	}

	if err := trafficguard.UpsertPolicy(&base); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to save traffic guard policy: "+err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, fmt.Sprintf("upsert traffic_guard policy client=%s mode=%s local_failsafe=%v", uuid, base.Mode, base.LocalFailsafe), "info")
	go notifier.SyncPolicyToAgent(uuid)

	saved, _ := trafficguard.GetPolicy(uuid)
	reports := agent_runtime.GetLatestReport()
	return buildTrafficGuardNodeStatus(c, saved, global, reports[uuid], agent_runtime.IsAgentOnline(uuid)), nil
}

func adminDeleteTrafficGuardPolicy(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	if err := req.BindParams(&params); err != nil || strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	if existing, err := trafficguard.GetPolicy(params.UUID); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to query traffic guard policy: "+err.Error(), nil)
	} else if existing != nil && existing.Isolated {
		return nil, rpc.MakeError(rpc.InvalidParams, "cannot delete policy while node is isolated; release isolation first", nil)
	}
	if err := trafficguard.DeletePolicy(params.UUID); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to delete traffic guard policy: "+err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, "delete traffic_guard policy client="+params.UUID, "info")
	go notifier.SyncPolicyToAgent(params.UUID)
	return nil, nil
}

func adminIsolateTrafficGuard(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID               string `json:"uuid"`
		Mode               string `json:"mode"`
		Reason             string `json:"reason"`
		AutoReleaseSeconds int64  `json:"auto_release_seconds"`
	}
	if err := req.BindParams(&params); err != nil || strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	c, err := clients.GetClientByUUID(params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Client not found: "+err.Error(), nil)
	}
	saved, _ := trafficguard.GetPolicy(params.UUID)
	global := notifier.LoadTrafficGuardGlobalConfig()
	eff, _ := notifier.ResolveEffectivePolicy(c, saved, global)

	mode := strings.ToLower(strings.TrimSpace(params.Mode))
	if mode == "" {
		mode = eff.Mode
	}
	if mode == "" || mode == trafficguard.ModeAlertOnly {
		mode = trafficguard.ModeQuarantine
	}
	if mode != trafficguard.ModeQuarantine && mode != trafficguard.ModeDropAll {
		return nil, rpc.MakeError(rpc.InvalidParams, "mode must be quarantine or drop_all", mode)
	}
	reason := strings.TrimSpace(params.Reason)
	if reason == "" {
		reason = "manual admin isolate"
	}
	autoRelease := params.AutoReleaseSeconds
	if autoRelease <= 0 {
		autoRelease = eff.AutoReleaseSeconds
	}
	actor, _ := auditActor(ctx)
	if actor == "" {
		actor = "hub_manual"
	}
	ctrl := v2.NetGuardControlParams{
		Action:             "isolate",
		Mode:               mode,
		Reason:             reason,
		TriggeredBy:        "hub_manual",
		AutoReleaseSeconds: autoRelease,
		SSHPorts:           trafficguard.ParseSSHPorts(eff.SSHPorts),
		AllowCIDRs:         trafficguard.ParseStringList(eff.AllowCIDRs),
		AllowEndpoints:     trafficguard.ParseStringList(eff.AllowEndpoints),
	}
	dispatched, err := notifier.DispatchNetGuardControl(params.UUID, ctrl, actor)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return map[string]any{"dispatched": dispatched, "mode": mode}, nil
}

func adminReleaseTrafficGuard(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID             string  `json:"uuid"`
		Reason           string  `json:"reason"`
		QuotaBypassHours float64 `json:"quota_bypass_hours"`
	}
	if err := req.BindParams(&params); err != nil || strings.TrimSpace(params.UUID) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "uuid is required", nil)
	}
	if params.QuotaBypassHours < 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "quota_bypass_hours must be non-negative", nil)
	}
	if _, err := clients.GetClientByUUID(params.UUID); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Client not found: "+err.Error(), nil)
	}

	var bypassUntil *time.Time
	if params.QuotaBypassHours > 0 {
		t := time.Now().UTC().Add(time.Duration(params.QuotaBypassHours * float64(time.Hour)))
		bypassUntil = &t
		if err := trafficguard.SetQuotaBypass(params.UUID, bypassUntil); err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to update quota bypass: "+err.Error(), nil)
		}
		go notifier.SyncPolicyToAgent(params.UUID)
	}

	reason := strings.TrimSpace(params.Reason)
	if reason == "" {
		reason = "manual admin release"
	}
	actor, _ := auditActor(ctx)
	if actor == "" {
		actor = "hub_manual"
	}
	dispatched, err := notifier.DispatchNetGuardControl(params.UUID, v2.NetGuardControlParams{
		Action:      "release",
		Reason:      reason,
		TriggeredBy: "hub_manual",
	}, actor)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	resp := map[string]any{"dispatched": dispatched}
	if bypassUntil != nil {
		resp["quota_bypass_until"] = bypassUntil.Format(time.RFC3339)
	}
	return resp, nil
}

func adminListTrafficGuardEvents(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID     string `json:"uuid"`
		Severity string `json:"severity"`
		Limit    any    `json:"limit"`
	}
	if req.Params != nil {
		if err := req.BindParams(&params); err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "Invalid params: "+err.Error(), nil)
		}
	}
	limit := 0
	if params.Limit != nil {
		parsedLimit, err := parseOptionalPositiveInt(params.Limit)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "invalid limit: "+err.Error(), nil)
		}
		limit = parsedLimit
	}
	events, err := trafficguard.ListEvents(strings.TrimSpace(params.UUID), strings.TrimSpace(params.Severity), limit)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list traffic guard events: "+err.Error(), nil)
	}
	return events, nil
}

func parseOptionalPositiveInt(raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		if v != float64(int(v)) {
			return 0, fmt.Errorf("expected integer")
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		return int(n), err
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, nil
		}
		return strconv.Atoi(s)
	default:
		return 0, fmt.Errorf("unexpected type %T", raw)
	}
}

func parseAndValidateSSHPortsAny(raw any) ([]int, error) {
	var ports []int
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return []int{22}, nil
		}
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal([]byte(trimmed), &ports); err != nil {
				return nil, fmt.Errorf("invalid ssh_ports JSON: %w", err)
			}
		} else {
			for _, part := range strings.Split(trimmed, ",") {
				s := strings.TrimSpace(part)
				if s == "" {
					continue
				}
				p, err := strconv.Atoi(s)
				if err != nil {
					return nil, fmt.Errorf("invalid SSH port %q", s)
				}
				ports = append(ports, p)
			}
		}
	case []any:
		for _, item := range v {
			b, _ := json.Marshal(item)
			p, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				return nil, fmt.Errorf("invalid SSH port %v", item)
			}
			ports = append(ports, p)
		}
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("invalid ssh_ports")
		}
		if err := json.Unmarshal(b, &ports); err != nil {
			return nil, fmt.Errorf("invalid ssh_ports: %w", err)
		}
	}
	if len(ports) == 0 {
		return []int{22}, nil
	}
	seen := make(map[int]struct{}, len(ports))
	out := make([]int, 0, len(ports))
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("SSH port %d out of range (1..65535)", p)
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out, nil
}

func parseStringSliceAny(raw any) ([]string, error) {
	switch v := raw.(type) {
	case string:
		return trafficguard.ParseStringList(v), nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected string item, got %T", item)
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var out []string
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
}

func parseAndValidateCIDRsAny(raw any) ([]string, error) {
	items, err := parseStringSliceAny(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid allow_cidrs: %w", err)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		pfx, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", item, err)
		}
		out = append(out, pfx.Masked().String())
	}
	return out, nil
}

func parseAndValidateEndpointsAny(raw any) ([]string, error) {
	items, err := parseStringSliceAny(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid allow_endpoints: %w", err)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		proto := "tcp"
		rest := s
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "tcp:") {
			proto = "tcp"
			rest = s[4:]
		} else if strings.HasPrefix(lower, "udp:") {
			proto = "udp"
			rest = s[4:]
		}
		host, portStr, err := net.SplitHostPort(rest)
		if err != nil {
			return nil, fmt.Errorf("invalid allow_endpoint %q: %w", item, err)
		}
		ip, err := netip.ParseAddr(strings.TrimSpace(host))
		if err != nil {
			return nil, fmt.Errorf("invalid IP in allow_endpoint %q: %w", item, err)
		}
		p, err := strconv.Atoi(strings.TrimSpace(portStr))
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid port in allow_endpoint %q", item)
		}
		out = append(out, fmt.Sprintf("%s:%s", proto, net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(p))))
	}
	return out, nil
}
