package netguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	v2 "github.com/dengyie/mangohub/protocol/v2"
)

// ErrUnsupportedPlatform indicates the OS lacks NetGuard kernel firewall support.
var ErrUnsupportedPlatform = errors.New("net_guard is only supported on Linux with root/CAP_NET_ADMIN")

// FirewallBackend abstracts kernel-level packet filtering (nftables / iptables).
type FirewallBackend interface {
	Available() bool
	Backend() string
	ApplyQuarantine(ctx context.Context, spec QuarantineSpec) error
	ApplyDropAll(ctx context.Context) error
	Release(ctx context.Context) error
	ReadCounters(ctx context.Context) (packets uint64, bytes uint64, err error)
	IsActive(ctx context.Context) (bool, error)
}

type Manager struct {
	mu              sync.Mutex
	enabled         bool
	stateFile       string
	endpointURL     string
	baseSSHPorts    []int
	baseCIDRs       []string
	baseEndpoints   []string
	localPolicy     *v2.NetGuardSyncParams
	policy          *v2.NetGuardSyncParams
	state           PersistedState
	fw              FirewallBackend
	window          TrafficWindow
	breachStreak    int
	lastDNSLookup   time.Time
	lastAppliedSpec *QuarantineSpec
	cachedHubEPs    []EndpointRule
	resolveHostFn   func(context.Context, string) ([]netip.Addr, error)
	readResolvFn    func() ([]netip.Addr, error)
	nowFn           func() time.Time
	onResult        func(v2.NetGuardResultParams)

	loopMu sync.Mutex
	stopCh chan struct{}
	doneCh chan struct{}
}

const (
	DefaultStateFile = "./netguard_state.json"
	tickInterval     = 15 * time.Second
	dnsRefreshEvery  = 60 * time.Second
	commandTimeout   = 15 * time.Second
)

var (
	defaultMu  sync.RWMutex
	defaultMgr *Manager
)

// NewManager constructs an isolated Manager (used both by package singleton and unit tests).
func NewManager(cfg InitConfig, fw FirewallBackend) (*Manager, error) {
	if fw == nil {
		fw = newDefaultFirewall()
	}
	sshPorts, err := SanitizeSSHPorts(cfg.SSHPorts, []int{22})
	if err != nil {
		return nil, err
	}
	if _, err := ValidateCIDRs(cfg.AllowCIDRs); err != nil {
		return nil, err
	}
	if _, err := ValidateEndpoints(cfg.AllowEndpoints); err != nil {
		return nil, err
	}
	stateFile := strings.TrimSpace(cfg.StateFile)
	if stateFile == "" {
		stateFile = DefaultStateFile
	}

	var initialLocalPolicy *v2.NetGuardSyncParams
	if cfg.LocalHourlyGiB > 0 || cfg.LocalDailyGiB > 0 {
		initialLocalPolicy = &v2.NetGuardSyncParams{
			Enabled:        true,
			LocalFailsafe:  true,
			Mode:           ModeQuarantine,
			Direction:      "up",
			Window1hBytes:  int64(cfg.LocalHourlyGiB * float64(int64(1)<<30)),
			Window24hBytes: int64(cfg.LocalDailyGiB * float64(int64(1)<<30)),
		}
	}

	nowFn := cfg.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	mgr := &Manager{
		enabled:       cfg.Enabled,
		stateFile:     stateFile,
		endpointURL:   strings.TrimSpace(cfg.EndpointURL),
		baseSSHPorts:  sshPorts,
		baseCIDRs:     append([]string(nil), cfg.AllowCIDRs...),
		baseEndpoints: append([]string(nil), cfg.AllowEndpoints...),
		localPolicy:   initialLocalPolicy,
		policy:        clonePolicy(initialLocalPolicy),
		fw:            fw,
		resolveHostFn: defaultLookupNetIP,
		readResolvFn:  readSystemDNSServers,
		nowFn:         nowFn,
	}
	if cfg.SkipReconcile {
		if err := mgr.loadStateOnly(); err != nil {
			log.Printf("[netguard] read-only state load warning: %v", err)
		}
	} else {
		if err := mgr.loadAndReconcile(); err != nil {
			log.Printf("[netguard] startup state load warning: %v", err)
		}
	}
	return mgr, nil
}

// Init initializes the package-level NetGuard singleton and starts its background loop.
func Init(cfg InitConfig) error {
	mgr, err := NewManager(cfg, newDefaultFirewall())
	if err != nil {
		return err
	}
	defaultMu.Lock()
	old := defaultMgr
	defaultMgr = mgr
	defaultMu.Unlock()
	if old != nil {
		old.Stop()
	}
	mgr.Start()
	return nil
}

// Stop stops the package-level NetGuard singleton cleanly.
func Stop() {
	defaultMu.RLock()
	mgr := defaultMgr
	defaultMu.RUnlock()
	if mgr != nil {
		mgr.Stop()
	}
}

func currentManager() *Manager {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultMgr
}

func Available() bool {
	if mgr := currentManager(); mgr != nil {
		return mgr.Available()
	}
	return false
}

func Backend() string {
	if mgr := currentManager(); mgr != nil {
		return mgr.Backend()
	}
	return BackendNone
}

func ObserveTraffic(now time.Time, totalUp, totalDown, upSpeed, downSpeed uint64) {
	if mgr := currentManager(); mgr != nil {
		mgr.ObserveTraffic(now, totalUp, totalDown, upSpeed, downSpeed)
	}
}

func Snapshot() *v2.NetGuardReport {
	if mgr := currentManager(); mgr != nil {
		return mgr.SnapshotIfRelevant()
	}
	return nil
}

func HandleControl(params v2.NetGuardControlParams) v2.NetGuardResultParams {
	if mgr := currentManager(); mgr != nil {
		return mgr.HandleControl(params)
	}
	return v2.NetGuardResultParams{
		RequestID: params.RequestID,
		Action:    params.Action,
		Success:   false,
		Error:     "net_guard manager is not initialized",
		Timestamp: time.Now().UTC(),
	}
}

func HandleSync(params v2.NetGuardSyncParams) {
	if mgr := currentManager(); mgr != nil {
		mgr.HandleSync(params)
	}
}

func SetOnResultCallback(fn func(v2.NetGuardResultParams)) {
	if mgr := currentManager(); mgr != nil {
		mgr.SetOnResultCallback(fn)
	}
}

func (m *Manager) SetOnResultCallback(fn func(v2.NetGuardResultParams)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onResult = fn
}

func (m *Manager) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled && m.fw != nil && m.fw.Available()
}

func (m *Manager) Backend() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fw == nil {
		return BackendNone
	}
	return m.fw.Backend()
}

func (m *Manager) Start() {
	m.loopMu.Lock()
	defer m.loopMu.Unlock()
	if m.stopCh != nil {
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	m.stopCh = stopCh
	m.doneCh = doneCh

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				m.evaluateTick()
			case <-stopCh:
				return
			}
		}
	}()
}

func (m *Manager) Stop() {
	m.loopMu.Lock()
	stopCh := m.stopCh
	doneCh := m.doneCh
	m.stopCh = nil
	m.doneCh = nil
	m.loopMu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
}

func (m *Manager) ObserveTraffic(now time.Time, totalUp, totalDown, upSpeed, downSpeed uint64) {
	m.window.Observe(now, totalUp, totalDown, upSpeed, downSpeed)
}

func (m *Manager) SnapshotIfRelevant() *v2.NetGuardReport {
	snap := m.Snapshot()
	if !snap.Available && !snap.Isolated && snap.LastError == "" {
		return nil
	}
	return &snap
}

func (m *Manager) Snapshot() v2.NetGuardReport {
	m.mu.Lock()
	fw := m.fw
	available := m.enabled && fw != nil && fw.Available()
	backend := BackendNone
	if fw != nil {
		backend = fw.Backend()
	}
	state := m.state
	m.mu.Unlock()

	var packets, bytes uint64
	if state.Isolated && fw != nil && fw.Available() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		p, b, err := fw.ReadCounters(ctx)
		cancel()
		if err == nil {
			packets, bytes = p, b
		}
	}

	return v2.NetGuardReport{
		Available:      available,
		Backend:        backend,
		Isolated:       state.Isolated,
		Mode:           state.Mode,
		Reason:         state.Reason,
		TriggeredBy:    state.TriggeredBy,
		IsolatedAt:     cloneTimePtr(state.IsolatedAt),
		AutoReleaseAt:  cloneTimePtr(state.AutoReleaseAt),
		DroppedPackets: packets,
		DroppedBytes:   bytes,
		LastError:      state.LastError,
	}
}

func (m *Manager) HandleSync(params v2.NetGuardSyncParams) {
	nowUnix := m.nowFn().Unix()
	m.mu.Lock()
	p := params
	if len(p.SSHPorts) > 0 {
		if sanitized, err := SanitizeSSHPorts(p.SSHPorts, m.baseSSHPorts); err == nil {
			p.SSHPorts = sanitized
		}
	}
	if m.policy != nil && m.policy.QuotaBypassUntil > p.QuotaBypassUntil && m.policy.QuotaBypassUntil > nowUnix {
		p.QuotaBypassUntil = m.policy.QuotaBypassUntil
	}
	if !p.LocalFailsafe && m.localPolicy != nil {
		// Preserve CLI-configured autonomous local failsafe thresholds when Hub policy only runs in alert/hub mode.
		effective := clonePolicy(m.localPolicy)
		if len(p.SSHPorts) > 0 {
			effective.SSHPorts = append([]int(nil), p.SSHPorts...)
		}
		if len(p.AllowCIDRs) > 0 {
			effective.AllowCIDRs = append([]string(nil), p.AllowCIDRs...)
		}
		if len(p.AllowEndpoints) > 0 {
			effective.AllowEndpoints = append([]string(nil), p.AllowEndpoints...)
		}
		if p.Mode == ModeQuarantine || p.Mode == ModeDropAll {
			effective.Mode = p.Mode
		}
		if p.AutoReleaseSeconds > 0 {
			effective.AutoReleaseSeconds = p.AutoReleaseSeconds
		}
		p = *effective
	}
	m.policy = &p
	m.state.Policy = clonePolicy(&p)
	if !p.Enabled || !p.LocalFailsafe {
		m.breachStreak = 0
	}
	_ = m.saveStateLocked()
	m.mu.Unlock()
}

func (m *Manager) HandleControl(params v2.NetGuardControlParams) v2.NetGuardResultParams {
	now := m.nowFn()
	switch strings.ToLower(strings.TrimSpace(params.Action)) {
	case ActionStatus:
		return v2.NetGuardResultParams{
			RequestID: params.RequestID,
			Action:    ActionStatus,
			Success:   true,
			State:     m.Snapshot(),
			Timestamp: now,
		}
	case ActionIsolate:
		triggeredBy := strings.TrimSpace(params.TriggeredBy)
		if triggeredBy == "" {
			triggeredBy = TriggerHubManual
		}
		err := m.Isolate(params, triggeredBy)
		snap := m.Snapshot()
		res := v2.NetGuardResultParams{
			RequestID: params.RequestID,
			Action:    ActionIsolate,
			Success:   err == nil,
			State:     snap,
			Timestamp: now,
		}
		if err != nil {
			res.Error = err.Error()
		}
		return res
	case ActionRelease:
		err := m.Release(params.Reason)
		snap := m.Snapshot()
		res := v2.NetGuardResultParams{
			RequestID: params.RequestID,
			Action:    ActionRelease,
			Success:   err == nil,
			State:     snap,
			Timestamp: now,
		}
		if err != nil {
			res.Error = err.Error()
		}
		return res
	default:
		return v2.NetGuardResultParams{
			RequestID: params.RequestID,
			Action:    params.Action,
			Success:   false,
			Error:     fmt.Sprintf("unsupported net_guard action %q", params.Action),
			State:     m.Snapshot(),
			Timestamp: now,
		}
	}
}

// Isolate applies kernel isolation according to params and persists the state atomically.
func (m *Manager) Isolate(params v2.NetGuardControlParams, triggeredBy string) error {
	mode := strings.ToLower(strings.TrimSpace(params.Mode))
	if mode == "" {
		mode = ModeQuarantine
	}
	if mode != ModeQuarantine && mode != ModeDropAll {
		return fmt.Errorf("invalid isolation mode %q: expected quarantine or drop_all", mode)
	}

	m.mu.Lock()
	if !m.enabled {
		m.mu.Unlock()
		return errors.New("net_guard is disabled on this agent (set --enable-net-guard or AGENT_NET_GUARD=true)")
	}
	if m.fw == nil || !m.fw.Available() {
		m.mu.Unlock()
		return errors.New("net_guard firewall backend is unavailable (requires Linux root/CAP_NET_ADMIN and nft/iptables)")
	}

	sshPorts, err := SanitizeSSHPorts(append(append([]int(nil), m.baseSSHPorts...), params.SSHPorts...), m.baseSSHPorts)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	allowCIDRs := mergeStringLists(m.baseCIDRs, params.AllowCIDRs)
	allowEndpoints := mergeStringLists(m.baseEndpoints, params.AllowEndpoints)
	if m.policy != nil {
		if len(m.policy.SSHPorts) > 0 {
			if merged, err2 := SanitizeSSHPorts(append(sshPorts, m.policy.SSHPorts...), m.baseSSHPorts); err2 == nil {
				sshPorts = merged
			}
		}
		allowCIDRs = mergeStringLists(allowCIDRs, m.policy.AllowCIDRs)
		allowEndpoints = mergeStringLists(allowEndpoints, m.policy.AllowEndpoints)
	}

	prefixes, err := ValidateCIDRs(allowCIDRs)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	epRules, err := ValidateEndpoints(allowEndpoints)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	fw := m.fw
	endpointURL := m.endpointURL
	m.mu.Unlock()

	var spec QuarantineSpec
	if mode == ModeQuarantine {
		hubEPs := m.resolveHubEndpoints(endpointURL)
		dnsServers := m.safeReadDNSServers()
		spec = QuarantineSpec{
			SSHPorts:       sshPorts,
			HubEndpoints:   hubEPs,
			DNSServers:     dnsServers,
			AllowPrefixes:  prefixes,
			AllowEndpoints: epRules,
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var applyErr error
	if mode == ModeDropAll {
		applyErr = fw.ApplyDropAll(ctx)
	} else {
		applyErr = fw.ApplyQuarantine(ctx, spec)
	}

	now := m.nowFn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if applyErr != nil {
		m.state.LastError = applyErr.Error()
		_ = m.saveStateLocked()
		return applyErr
	}

	var autoReleaseAt *time.Time
	if params.AutoReleaseSeconds > 0 {
		t := now.Add(time.Duration(params.AutoReleaseSeconds) * time.Second)
		autoReleaseAt = &t
	}
	m.state.Isolated = true
	m.state.Mode = mode
	m.state.Reason = strings.TrimSpace(params.Reason)
	m.state.TriggeredBy = triggeredBy
	if m.state.IsolatedAt == nil {
		t := now
		m.state.IsolatedAt = &t
	}
	m.state.AutoReleaseAt = autoReleaseAt
	m.state.SSHPorts = sshPorts
	m.state.AllowCIDRs = allowCIDRs
	m.state.AllowEndpoints = allowEndpoints
	m.state.LastError = ""
	m.lastDNSLookup = now
	if mode == ModeQuarantine {
		m.lastAppliedSpec = cloneQuarantineSpec(&spec)
	} else {
		m.lastAppliedSpec = nil
	}
	m.breachStreak = 0
	if err := m.saveStateLocked(); err != nil {
		log.Printf("[netguard] warning: failed to save state after isolate: %v", err)
	}
	log.Printf("[netguard] ISOLATED mode=%s triggered_by=%s reason=%q", mode, triggeredBy, m.state.Reason)
	return nil
}

// Release tears down any active NetGuard firewall rules and clears isolation state.
func (m *Manager) Release(reason string) error {
	m.mu.Lock()
	fw := m.fw
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var relErr error
	if fw != nil && fw.Available() {
		relErr = fw.Release(ctx)
	}

	now := m.nowFn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if relErr != nil {
		m.state.LastError = relErr.Error()
		_ = m.saveStateLocked()
		return relErr
	}

	if err := m.clearIsolationLocked(reason); err != nil {
		log.Printf("[netguard] warning: failed to save state after release: %v", err)
	}
	log.Printf("[netguard] RELEASED reason=%q", m.state.Reason)
	_ = now
	return nil
}

func (m *Manager) clearIsolationLocked(reason string) error {
	m.state.Isolated = false
	m.state.Mode = ""
	m.state.Reason = strings.TrimSpace(reason)
	m.state.TriggeredBy = ""
	m.state.IsolatedAt = nil
	m.state.AutoReleaseAt = nil
	m.state.LastError = ""
	m.lastAppliedSpec = nil
	m.breachStreak = 0
	return m.saveStateLocked()
}

func (m *Manager) reconcileExternalRelease(observedIsoAt *time.Time) bool {
	diskReason := ""
	if data, err := os.ReadFile(m.stateFile); err == nil && len(data) > 0 {
		var diskState PersistedState
		if json.Unmarshal(data, &diskState) == nil && !diskState.Isolated {
			diskReason = strings.TrimSpace(diskState.Reason)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.state.Isolated {
		return false
	}
	if observedIsoAt != nil && m.state.IsolatedAt != nil && !m.state.IsolatedAt.Equal(*observedIsoAt) {
		return false
	}

	reason := "released externally (firewall rules removed)"
	if diskReason != "" {
		reason = diskReason
	}
	if err := m.clearIsolationLocked(reason); err != nil {
		log.Printf("[netguard] warning: failed to save state after external release reconcile: %v", err)
	}
	log.Printf("[netguard] reconciled external firewall release reason=%q", m.state.Reason)
	return true
}

// evaluateTick runs on each 15s tick (and can be called directly in tests).
func (m *Manager) evaluateTick() {
	now := m.nowFn()
	m.mu.Lock()
	state := m.state
	policy := clonePolicy(m.policy)
	enabled := m.enabled
	fw := m.fw
	needDNSRefresh := state.Isolated && state.Mode == ModeQuarantine && now.Sub(m.lastDNSLookup) >= dnsRefreshEvery
	onResult := m.onResult
	m.mu.Unlock()

	if state.Isolated && state.AutoReleaseAt != nil && !now.Before(*state.AutoReleaseAt) {
		// Prevent immediate local monthly-quota re-trip after timed auto-release while keeping burst guard active.
		m.suppressLocalMonthlyQuotaFor(now.Add(1 * time.Hour))
		err := m.Release("auto-release timer expired")
		snap := m.Snapshot()
		res := v2.NetGuardResultParams{
			RequestID: fmt.Sprintf("auto-release-%d", now.UnixNano()),
			Action:    ActionRelease,
			Success:   err == nil,
			State:     snap,
			Timestamp: now,
		}
		if err != nil {
			res.Error = err.Error()
		}
		if onResult != nil {
			onResult(res)
		}
		return
	}

	if state.Isolated && fw != nil && fw.Available() {
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		active, err := fw.IsActive(ctx)
		cancel()
		if err == nil && !active {
			if m.reconcileExternalRelease(state.IsolatedAt) {
				if onResult != nil {
					onResult(v2.NetGuardResultParams{
						RequestID: fmt.Sprintf("external-release-%d", now.UnixNano()),
						Action:    ActionRelease,
						Success:   true,
						State:     m.Snapshot(),
						Timestamp: now,
					})
				}
				return
			}
		}
	}

	if needDNSRefresh && fw != nil && fw.Available() {
		_ = m.refreshQuarantineRules()
		return
	}

	if !enabled || fw == nil || !fw.Available() || state.Isolated {
		return
	}
	if policy == nil || !policy.Enabled || !policy.LocalFailsafe {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(policy.Mode))
	if mode != ModeQuarantine && mode != ModeDropAll {
		return
	}

	reason := m.checkLocalFailsafeBreach(now, policy)
	m.mu.Lock()
	if reason == "" {
		m.breachStreak = 0
		m.mu.Unlock()
		return
	}
	m.breachStreak++
	streak := m.breachStreak
	m.mu.Unlock()

	// Require 2 consecutive ticks (30s) before tripping autonomous kernel isolation.
	if streak < 2 {
		return
	}

	ctrl := v2.NetGuardControlParams{
		RequestID:          fmt.Sprintf("local-%d", now.UnixNano()),
		Action:             ActionIsolate,
		Mode:               mode,
		Reason:             reason,
		TriggeredBy:        TriggerAgentLocal,
		AutoReleaseSeconds: policy.AutoReleaseSeconds,
		SSHPorts:           policy.SSHPorts,
		AllowCIDRs:         policy.AllowCIDRs,
		AllowEndpoints:     policy.AllowEndpoints,
	}
	err := m.Isolate(ctrl, TriggerAgentLocal)
	snap := m.Snapshot()
	res := v2.NetGuardResultParams{
		RequestID: ctrl.RequestID,
		Action:    ActionIsolate,
		Success:   err == nil,
		State:     snap,
		Timestamp: now,
	}
	if err != nil {
		res.Error = err.Error()
	}
	if onResult != nil {
		onResult(res)
	}
}

func (m *Manager) suppressLocalMonthlyQuotaFor(until time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.policy != nil && until.Unix() > m.policy.QuotaBypassUntil {
		m.policy.QuotaBypassUntil = until.Unix()
		m.state.Policy = clonePolicy(m.policy)
		_ = m.saveStateLocked()
	}
}

func (m *Manager) checkLocalFailsafeBreach(now time.Time, policy *v2.NetGuardSyncParams) string {
	snap := m.window.Snapshot(now)
	if !snap.Initialized {
		return ""
	}
	dir := policy.Direction
	if dir == "" {
		dir = "max"
	}

	if policy.Window10mBytes > 0 {
		used := metricByDirection(dir, snap.Up10m, snap.Down10m)
		if used >= uint64(policy.Window10mBytes) {
			return fmt.Sprintf("agent_local 10m %s=%dB >= %dB", dir, used, policy.Window10mBytes)
		}
	}
	if policy.Window1hBytes > 0 {
		used := metricByDirection(dir, snap.Up1h, snap.Down1h)
		if used >= uint64(policy.Window1hBytes) {
			return fmt.Sprintf("agent_local 1h %s=%dB >= %dB", dir, used, policy.Window1hBytes)
		}
	}
	if policy.Window24hBytes > 0 {
		used := metricByDirection(dir, snap.Up24h, snap.Down24h)
		if used >= uint64(policy.Window24hBytes) {
			return fmt.Sprintf("agent_local 24h %s=%dB >= %dB", dir, used, policy.Window24hBytes)
		}
	}
	if policy.SustainedRateBps > 0 && policy.SustainedMinutes > 0 {
		if ok, avgRate := m.window.SustainedExceeds(now, dir, uint64(policy.SustainedRateBps), policy.SustainedMinutes); ok {
			return fmt.Sprintf("agent_local sustained %dm %s=%dB/s >= %dB/s", policy.SustainedMinutes, dir, avgRate, policy.SustainedRateBps)
		}
	}
	if policy.MonthlyLimitBytes > 0 && policy.MonthlyCutoffPct > 0 {
		if policy.QuotaBypassUntil <= 0 || now.Unix() >= policy.QuotaBypassUntil {
			monthlyUsed := metricByDirection(dir, snap.TotalUp, snap.TotalDown)
			threshold := float64(policy.MonthlyLimitBytes) * policy.MonthlyCutoffPct / 100.0
			if float64(monthlyUsed) >= threshold {
				return fmt.Sprintf("agent_local monthly %s=%dB >= %.1f%% of %dB", dir, monthlyUsed, policy.MonthlyCutoffPct, policy.MonthlyLimitBytes)
			}
		}
	}
	return ""
}

func (m *Manager) refreshQuarantineRules() error {
	m.mu.Lock()
	if !m.state.Isolated || m.state.Mode != ModeQuarantine || !m.enabled || m.fw == nil || !m.fw.Available() {
		m.mu.Unlock()
		return nil
	}
	sshPorts := append([]int(nil), m.state.SSHPorts...)
	allowCIDRs := append([]string(nil), m.state.AllowCIDRs...)
	allowEndpoints := append([]string(nil), m.state.AllowEndpoints...)
	endpointURL := m.endpointURL
	fw := m.fw
	prevSpec := cloneQuarantineSpec(m.lastAppliedSpec)
	m.mu.Unlock()

	prefixes, err := ValidateCIDRs(allowCIDRs)
	if err != nil {
		return err
	}
	epRules, err := ValidateEndpoints(allowEndpoints)
	if err != nil {
		return err
	}
	spec := QuarantineSpec{
		SSHPorts:       sshPorts,
		HubEndpoints:   m.resolveHubEndpoints(endpointURL),
		DNSServers:     m.safeReadDNSServers(),
		AllowPrefixes:  prefixes,
		AllowEndpoints: epRules,
	}
	if prevSpec != nil && quarantineSpecsEqual(*prevSpec, spec) {
		m.mu.Lock()
		m.lastDNSLookup = m.nowFn()
		m.mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	if err := fw.ApplyQuarantine(ctx, spec); err != nil {
		return err
	}

	m.mu.Lock()
	m.lastDNSLookup = m.nowFn()
	m.lastAppliedSpec = cloneQuarantineSpec(&spec)
	m.mu.Unlock()
	return nil
}

func cloneQuarantineSpec(s *QuarantineSpec) *QuarantineSpec {
	if s == nil {
		return nil
	}
	return &QuarantineSpec{
		SSHPorts:       append([]int(nil), s.SSHPorts...),
		HubEndpoints:   append([]EndpointRule(nil), s.HubEndpoints...),
		DNSServers:     append([]netip.Addr(nil), s.DNSServers...),
		AllowPrefixes:  append([]netip.Prefix(nil), s.AllowPrefixes...),
		AllowEndpoints: append([]EndpointRule(nil), s.AllowEndpoints...),
	}
}

func quarantineSpecsEqual(a, b QuarantineSpec) bool {
	return intsEqualSorted(a.SSHPorts, b.SSHPorts) &&
		endpointRulesEqualSorted(a.HubEndpoints, b.HubEndpoints) &&
		addrsEqualSorted(a.DNSServers, b.DNSServers) &&
		prefixesEqualSorted(a.AllowPrefixes, b.AllowPrefixes) &&
		endpointRulesEqualSorted(a.AllowEndpoints, b.AllowEndpoints)
}

func intsEqualSorted(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	sa := append([]int(nil), a...)
	sb := append([]int(nil), b...)
	sort.Ints(sa)
	sort.Ints(sb)
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func endpointRulesEqualSorted(a, b []EndpointRule) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(r EndpointRule) string {
		return r.Proto + "|" + r.IP.Unmap().String() + "|" + strconv.Itoa(int(r.Port))
	}
	sa := make([]string, len(a))
	sb := make([]string, len(b))
	for i := range a {
		sa[i] = key(a[i])
		sb[i] = key(b[i])
	}
	sort.Strings(sa)
	sort.Strings(sb)
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func addrsEqualSorted(a, b []netip.Addr) bool {
	if len(a) != len(b) {
		return false
	}
	sa := make([]string, len(a))
	sb := make([]string, len(b))
	for i := range a {
		sa[i] = a[i].Unmap().String()
		sb[i] = b[i].Unmap().String()
	}
	sort.Strings(sa)
	sort.Strings(sb)
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func prefixesEqualSorted(a, b []netip.Prefix) bool {
	if len(a) != len(b) {
		return false
	}
	sa := make([]string, len(a))
	sb := make([]string, len(b))
	for i := range a {
		sa[i] = a[i].Masked().String()
		sb[i] = b[i].Masked().String()
	}
	sort.Strings(sa)
	sort.Strings(sb)
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func (m *Manager) loadStateOnly() error {
	data, err := os.ReadFile(m.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(data) == 0 {
		return nil
	}
	var loaded PersistedState
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	m.mu.Lock()
	m.state = loaded
	if loaded.Policy != nil {
		m.policy = clonePolicy(loaded.Policy)
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) loadAndReconcile() error {
	data, err := os.ReadFile(m.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(data) == 0 {
		return nil
	}
	var loaded PersistedState
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}

	now := m.nowFn()
	m.mu.Lock()
	m.state = loaded
	if loaded.Policy != nil {
		m.policy = clonePolicy(loaded.Policy)
	}
	m.mu.Unlock()

	if !loaded.Isolated {
		return nil
	}
	if loaded.AutoReleaseAt != nil && !now.Before(*loaded.AutoReleaseAt) {
		return m.Release("auto-release expired while agent was stopped")
	}
	if !m.enabled || m.fw == nil || !m.fw.Available() {
		return nil
	}
	var autoReleaseSec int64
	if loaded.AutoReleaseAt != nil {
		autoReleaseSec = int64(loaded.AutoReleaseAt.Sub(now).Seconds())
		if autoReleaseSec < 1 {
			autoReleaseSec = 1
		}
	}
	return m.Isolate(v2.NetGuardControlParams{
		Action:             ActionIsolate,
		Mode:               loaded.Mode,
		Reason:             loaded.Reason,
		TriggeredBy:        loaded.TriggeredBy,
		AutoReleaseSeconds: autoReleaseSec,
		SSHPorts:           loaded.SSHPorts,
		AllowCIDRs:         loaded.AllowCIDRs,
		AllowEndpoints:     loaded.AllowEndpoints,
	}, loaded.TriggeredBy)
}

func (m *Manager) saveStateLocked() error {
	dir := filepath.Dir(m.stateFile)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	payload, err := json.MarshalIndent(m.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.stateFile + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.stateFile)
}

func (m *Manager) resolveHubEndpoints(endpointURL string) []EndpointRule {
	if endpointURL == "" {
		return nil
	}
	u, err := url.Parse(endpointURL)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	host := u.Hostname()
	portStr := u.Port()
	var port uint16 = 443
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err == nil && p >= 1 && p <= 65535 {
			port = uint16(p)
		}
	} else if u.Scheme == "http" || u.Scheme == "ws" {
		port = 80
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		return []EndpointRule{{Proto: "tcp", IP: ip.Unmap(), Port: port}}
	}

	m.mu.Lock()
	resolveFn := m.resolveHostFn
	cached := append([]EndpointRule(nil), m.cachedHubEPs...)
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, err := resolveFn(ctx, host)
	if err != nil || len(addrs) == 0 {
		return cached
	}

	rules := make([]EndpointRule, 0, len(addrs))
	seen := make(map[netip.Addr]struct{}, len(addrs))
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.IsValid() {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		rules = append(rules, EndpointRule{Proto: "tcp", IP: addr, Port: port})
	}
	if len(rules) > 0 {
		m.mu.Lock()
		m.cachedHubEPs = append([]EndpointRule(nil), rules...)
		m.mu.Unlock()
		return rules
	}
	return cached
}

func (m *Manager) safeReadDNSServers() []netip.Addr {
	m.mu.Lock()
	fn := m.readResolvFn
	m.mu.Unlock()
	if fn == nil {
		return nil
	}
	addrs, err := fn()
	if err != nil {
		return nil
	}
	return addrs
}

func defaultLookupNetIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func readSystemDNSServers() ([]netip.Addr, error) {
	var out []netip.Addr
	seen := make(map[netip.Addr]struct{})
	var lastErr error
	for _, path := range []string{"/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"} {
		data, err := os.ReadFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		for _, ip := range parseResolvConfNameservers(string(data)) {
			if _, ok := seen[ip]; ok {
				continue
			}
			seen[ip] = struct{}{}
			out = append(out, ip)
		}
	}
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func clonePolicy(p *v2.NetGuardSyncParams) *v2.NetGuardSyncParams {
	if p == nil {
		return nil
	}
	cp := *p
	cp.SSHPorts = append([]int(nil), p.SSHPorts...)
	cp.AllowCIDRs = append([]string(nil), p.AllowCIDRs...)
	cp.AllowEndpoints = append([]string(nil), p.AllowEndpoints...)
	return &cp
}
