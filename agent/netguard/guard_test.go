package netguard

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v2 "github.com/dengyie/mangohub/protocol/v2"
)

type fakeFirewall struct {
	mu           sync.Mutex
	available    bool
	backend      string
	isolated     bool
	dropAll      bool
	lastSpec     QuarantineSpec
	applyCount   int
	releaseCount int
	packets      uint64
	bytes        uint64
	applyErr     error
	releaseErr   error
}

func (f *fakeFirewall) Available() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available
}

func (f *fakeFirewall) Backend() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.backend
}

func (f *fakeFirewall) ApplyQuarantine(_ context.Context, spec QuarantineSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyErr != nil {
		return f.applyErr
	}
	f.isolated = true
	f.dropAll = false
	f.lastSpec = spec
	f.applyCount++
	return nil
}

func (f *fakeFirewall) ApplyDropAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyErr != nil {
		return f.applyErr
	}
	f.isolated = true
	f.dropAll = true
	f.applyCount++
	return nil
}

func (f *fakeFirewall) Release(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.releaseErr != nil {
		return f.releaseErr
	}
	f.isolated = false
	f.dropAll = false
	f.releaseCount++
	return nil
}

func (f *fakeFirewall) ReadCounters(_ context.Context) (uint64, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.packets, f.bytes, nil
}

func (f *fakeFirewall) IsActive(_ context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isolated, nil
}

func TestRenderNftQuarantineScript(t *testing.T) {
	spec := QuarantineSpec{
		SSHPorts: []int{22, 2222},
		HubEndpoints: []EndpointRule{
			{Proto: "tcp", IP: netip.MustParseAddr("104.208.65.233"), Port: 443},
			{Proto: "tcp", IP: netip.MustParseAddr("2606:4700::1"), Port: 443},
		},
		DNSServers: []netip.Addr{
			netip.MustParseAddr("8.8.8.8"),
			netip.MustParseAddr("2001:4860:4860::8888"),
		},
		AllowPrefixes: []netip.Prefix{
			netip.MustParsePrefix("10.144.144.0/24"),
		},
		AllowEndpoints: []EndpointRule{
			{Proto: "tcp", IP: netip.MustParseAddr("104.208.65.233"), Port: 11010},
		},
	}

	script := RenderNftQuarantineScript(spec)
	requiredSubstrings := []string{
		"table inet mangohub_netguard",
		"type filter hook output priority -10; policy accept;",
		"type filter hook forward priority -10; policy accept;",
		`oifname "lo" accept`,
		"udp sport 68 udp dport 67 limit rate 5/minute accept",
		"icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } limit rate 30/second accept",
		"tcp sport { 22, 2222 } ct state established,related accept",
		"ip daddr 104.208.65.233 tcp dport 443 limit rate 256 kbytes/second accept",
		"ip6 daddr 2606:4700::1 tcp dport 443 limit rate 256 kbytes/second accept",
		"ip daddr 8.8.8.8 udp dport 53 limit rate 10/second accept",
		"ip6 daddr 2001:4860:4860::8888 tcp dport 53 limit rate 10/second accept",
		"ip daddr 10.144.144.0/24 limit rate 512 kbytes/second accept",
		"ip daddr 104.208.65.233 tcp dport 11010 limit rate 512 kbytes/second accept",
		"counter name dropped_out drop",
		"counter name dropped_fwd drop",
	}
	for _, want := range requiredSubstrings {
		if !strings.Contains(script, want) {
			t.Fatalf("nft quarantine script missing %q\n---\n%s", want, script)
		}
	}

	// Critical security check: never emit a generic ct state established accept without tcp sport restriction.
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "ct state established") && !strings.Contains(line, "tcp sport {") {
			t.Fatalf("unsafe generic established rule detected: %q", line)
		}
	}
}

func TestRenderNftDropAllScript(t *testing.T) {
	script := RenderNftDropAllScript()
	if !strings.Contains(script, `oifname "lo" accept`) {
		t.Fatalf("drop_all must still accept lo")
	}
	if strings.Contains(script, "tcp sport") || strings.Contains(script, "dport 443") {
		t.Fatalf("drop_all must not include ssh/hub exceptions: %s", script)
	}
	if !strings.Contains(script, "counter name dropped_out drop") || !strings.Contains(script, "counter name dropped_fwd drop") {
		t.Fatalf("drop_all must drop both output and forward")
	}
}

func TestBuildIptablesPlanIncludesDockerUser(t *testing.T) {
	spec := QuarantineSpec{
		SSHPorts: []int{22},
		HubEndpoints: []EndpointRule{
			{Proto: "tcp", IP: netip.MustParseAddr("52.192.36.79"), Port: 443},
			{Proto: "tcp", IP: netip.MustParseAddr("2606:4700::1"), Port: 443},
		},
		AllowPrefixes: []netip.Prefix{
			netip.MustParsePrefix("10.144.144.0/24"),
		},
	}

	v4 := BuildIptablesPlan(spec, false, true, false)
	if len(v4.JumpChains) != 3 || v4.JumpChains[2] != "DOCKER-USER" {
		t.Fatalf("expected OUTPUT, FORWARD, DOCKER-USER jump chains, got %v", v4.JumpChains)
	}
	joined := flattenRules(v4.Rules)
	if !strings.Contains(joined, "-d 52.192.36.79") || strings.Contains(joined, "2606:4700::1") {
		t.Fatalf("v4 plan mixed families unexpectedly: %s", joined)
	}
	if !strings.Contains(joined, "-p tcp --sport 22 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT") {
		t.Fatalf("v4 plan missing inbound SSH rule: %s", joined)
	}

	v6 := BuildIptablesPlan(spec, false, false, true)
	joined6 := flattenRules(v6.Rules)
	if !strings.Contains(joined6, "2606:4700::1") || strings.Contains(joined6, "52.192.36.79") {
		t.Fatalf("v6 plan mixed families unexpectedly: %s", joined6)
	}
}

func TestParseCountersAndResolvConf(t *testing.T) {
	nftOut := `table inet mangohub_netguard {
	counter dropped_out {
		packets 123 bytes 45678
	}
	counter dropped_fwd {
		packets 10 bytes 2000
	}
}`
	p, b := ParseNftCounters(nftOut)
	if p != 133 || b != 47678 {
		t.Fatalf("ParseNftCounters got (%d, %d), want (133, 47678)", p, b)
	}

	iptOut := `Chain MANGOHUB_NETGUARD (3 references)
 pkts bytes target     prot opt in     out     source               destination
   12   720 ACCEPT     all  --  *      lo      0.0.0.0/0            0.0.0.0/0
  900 1350000 DROP     all  --  *      *       0.0.0.0/0            0.0.0.0/0`
	p2, b2 := ParseIptablesCounters(iptOut)
	if p2 != 900 || b2 != 1350000 {
		t.Fatalf("ParseIptablesCounters got (%d, %d), want (900, 1350000)", p2, b2)
	}

	resolv := `# comment
nameserver 127.0.0.53
nameserver 8.8.8.8
nameserver fe80::1%eth0
nameserver not-an-ip
`
	ns := parseResolvConfNameservers(resolv)
	if len(ns) != 3 {
		t.Fatalf("expected 3 nameservers, got %v", ns)
	}
}

func TestInputValidationRejectsInjection(t *testing.T) {
	if _, err := ParseSSHPorts("22; rm -rf /"); err == nil {
		t.Fatal("expected invalid SSH port rejection")
	}
	if _, err := ParseSSHPorts("70000"); err == nil {
		t.Fatal("expected out-of-range port rejection")
	}
	if _, err := ValidateCIDRs([]string{"10.0.0.0/8\nadd rule"}); err == nil {
		t.Fatal("expected invalid CIDR rejection")
	}
	if _, err := ValidateEndpoints([]string{"tcp:example.com:443"}); err == nil {
		t.Fatal("expected hostname in allow endpoint rejection")
	}
	if _, err := ValidateEndpoints([]string{"icmp:1.2.3.4:80"}); err == nil {
		t.Fatal("expected unsupported protocol rejection")
	}
}

func TestManagerIsolateReleasePersistenceAndAutoRelease(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "netguard_state.json")
	now := time.Date(2026, 12, 13, 4, 0, 0, 0, time.UTC)

	fw := &fakeFirewall{available: true, backend: BackendNft, packets: 55, bytes: 99999}
	cfg := InitConfig{
		Enabled:        true,
		StateFile:      stateFile,
		EndpointURL:    "https://vps.mangoqwq.com",
		SSHPorts:       []int{22},
		AllowCIDRs:     []string{"10.144.144.0/24"},
		AllowEndpoints: []string{"tcp:104.208.65.233:11010"},
		NowFn:          func() time.Time { return now },
	}

	mgr, err := NewManager(cfg, fw)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	mgr.resolveHostFn = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("104.208.65.233")}, nil
	}
	mgr.readResolvFn = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}

	res := mgr.HandleControl(v2.NetGuardControlParams{
		RequestID:          "req-1",
		Action:             ActionIsolate,
		Mode:               ModeQuarantine,
		Reason:             "1h burst 25GiB",
		TriggeredBy:        TriggerHubAuto,
		AutoReleaseSeconds: 600,
		SSHPorts:           []int{2222},
	})
	if !res.Success || !res.State.Isolated || res.State.DroppedPackets != 55 {
		t.Fatalf("unexpected isolate result: %+v", res)
	}
	if len(fw.lastSpec.SSHPorts) != 2 || len(fw.lastSpec.HubEndpoints) != 1 || len(fw.lastSpec.AllowEndpoints) != 1 {
		t.Fatalf("unexpected firewall spec: %+v", fw.lastSpec)
	}

	// Simulate restart: new Manager loads persisted state and re-applies kernel firewall.
	fw2 := &fakeFirewall{available: true, backend: BackendNft}
	now = now.Add(5 * time.Minute)
	mgr2, err := NewManager(cfg, fw2)
	if err != nil {
		t.Fatalf("NewManager restart failed: %v", err)
	}
	if !fw2.isolated || fw2.applyCount != 1 {
		t.Fatalf("expected restart reconcile to re-apply isolation, got isolated=%v applyCount=%d", fw2.isolated, fw2.applyCount)
	}

	// Advance past auto-release timer and verify auto-release callback + firewall teardown.
	var results []v2.NetGuardResultParams
	mgr2.SetOnResultCallback(func(p v2.NetGuardResultParams) {
		results = append(results, p)
	})
	now = now.Add(6 * time.Minute)
	mgr2.evaluateTick()

	if fw2.isolated || fw2.releaseCount != 1 {
		t.Fatalf("expected auto-release to clear firewall, isolated=%v releaseCount=%d", fw2.isolated, fw2.releaseCount)
	}
	if len(results) != 1 || results[0].Action != ActionRelease || !results[0].Success {
		t.Fatalf("expected release callback, got %+v", results)
	}
}

func TestManagerLocalFailsafeDebounceGlitchAndBypass(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC)
	fw := &fakeFirewall{available: true, backend: BackendNft}
	mgr, err := NewManager(InitConfig{
		Enabled:   true,
		StateFile: filepath.Join(dir, "state.json"),
	}, fw)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.nowFn = func() time.Time { return now }

	var tripped []v2.NetGuardResultParams
	mgr.SetOnResultCallback(func(p v2.NetGuardResultParams) {
		tripped = append(tripped, p)
	})

	// Policy: monthly 100 GiB cutoff at 90% + 1h burst 20 GiB.
	// QuotaBypassUntil is active far in the future so monthly quota will NOT fire initially.
	mgr.HandleSync(v2.NetGuardSyncParams{
		Enabled:           true,
		LocalFailsafe:     true,
		Mode:              ModeQuarantine,
		Direction:         "up",
		MonthlyLimitBytes: 100 << 30,
		MonthlyCutoffPct:  90,
		QuotaBypassUntil:  now.Add(24 * time.Hour).Unix(),
		Window1hBytes:     20 << 30,
	})

	// Baseline: already 95 GiB monthly (over 90% quota, but bypassed!).
	mgr.ObserveTraffic(now, 95<<30, 1<<30, 0, 0)
	mgr.evaluateTick()
	now = now.Add(15 * time.Second)
	mgr.ObserveTraffic(now, 95<<30, 1<<30, 0, 0)
	mgr.evaluateTick()
	if fw.isolated {
		t.Fatal("QuotaBypassUntil should suppress monthly cutoff trip")
	}

	// Inject an impossible 1-second 500 GiB counter glitch -> must be rejected by sanity cap!
	now = now.Add(2 * time.Second)
	mgr.ObserveTraffic(now, (95+500)<<30, 1<<30, 0, 0)
	mgr.evaluateTick()
	now = now.Add(15 * time.Second)
	mgr.evaluateTick()
	if fw.isolated {
		t.Fatal("impossible single-sample counter jump should be ignored")
	}

	// Now simulate real 25 GiB upload over 30 minutes (well within 2 GiB/s physical sanity limit):
	// First breach tick must NOT isolate (2-tick confirmation).
	baseUp := uint64((95 + 500) << 30)
	for i := 1; i <= 5; i++ {
		now = now.Add(5 * time.Minute)
		mgr.ObserveTraffic(now, baseUp+uint64(i*5)<<30, 1<<30, 20<<20, 0)
	}
	mgr.evaluateTick()
	if fw.isolated {
		t.Fatal("1st breach tick should debounce and not isolate immediately")
	}

	// Second consecutive breach tick MUST isolate even though monthly quota is bypassed!
	now = now.Add(15 * time.Second)
	mgr.ObserveTraffic(now, baseUp+uint64(26)<<30, 1<<30, 20<<20, 0)
	mgr.evaluateTick()
	if !fw.isolated {
		t.Fatal("2nd consecutive 1h burst tick should isolate despite monthly quota bypass")
	}
	if len(tripped) != 1 || tripped[0].Action != ActionIsolate || tripped[0].State.TriggeredBy != TriggerAgentLocal {
		t.Fatalf("unexpected local failsafe callback: %+v", tripped)
	}
}

func flattenRules(rules [][]string) string {
	lines := make([]string, len(rules))
	for i, r := range rules {
		lines[i] = strings.Join(r, " ")
	}
	return strings.Join(lines, "\n")
}

func TestHandleSyncPreservesLocalPolicyAndSustainedMinuteBoundary(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	fw := &fakeFirewall{available: true, backend: BackendNft}

	mgr, err := NewManager(InitConfig{
		Enabled:        true,
		StateFile:      filepath.Join(dir, "state.json"),
		SSHPorts:       []int{22},
		LocalHourlyGiB: 20,
		LocalDailyGiB:  150,
	}, fw)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.nowFn = func() time.Time { return now }

	// Hub sends global default policy with LocalFailsafe=false -> CLI local failsafe must survive!
	mgr.HandleSync(v2.NetGuardSyncParams{
		Enabled:       true,
		LocalFailsafe: false,
		Mode:          ModeAlertOnly,
		SSHPorts:      []int{2222},
	})
	mgr.mu.Lock()
	pol := mgr.policy
	mgr.mu.Unlock()
	if pol == nil || !pol.LocalFailsafe || pol.Window1hBytes != 20<<30 {
		t.Fatalf("expected CLI local failsafe preserved, got %+v", pol)
	}

	// Verify SustainedExceeds detects 5 completed minutes even at :02 of the 6th minute.
	var win TrafficWindow
	for m := 0; m < 5; m++ {
		t0 := now.Add(time.Duration(m) * time.Minute)
		win.Observe(t0, uint64(m*30)<<20*60, 0, 0, 0)
		win.Observe(t0.Add(50*time.Second), uint64(m*30+30)<<20*60, 0, 0, 0)
	}
	ok, rate := win.SustainedExceeds(now.Add(5*time.Minute+2*time.Second), "up", 25<<20, 5)
	if !ok || rate < 25<<20 {
		t.Fatalf("expected agent SustainedExceeds=true at :02 boundary, got ok=%v rate=%d", ok, rate)
	}
}

func TestRefreshQuarantineRulesSkipsUnchangedAndReappliesOnChange(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 7, 0, 0, 0, time.UTC)
	fw := &fakeFirewall{available: true, backend: BackendNft}

	curHubIP := netip.MustParseAddr("104.208.65.233")
	mgr, err := NewManager(InitConfig{
		Enabled:     true,
		StateFile:   filepath.Join(dir, "state.json"),
		EndpointURL: "https://vps.mangoqwq.com",
		SSHPorts:    []int{22},
	}, fw)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.nowFn = func() time.Time { return now }
	mgr.resolveHostFn = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{curHubIP}, nil
	}
	mgr.readResolvFn = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}

	if err := mgr.Isolate(v2.NetGuardControlParams{
		Action: ActionIsolate,
		Mode:   ModeQuarantine,
		Reason: "burst",
	}, TriggerHubManual); err != nil {
		t.Fatalf("Isolate: %v", err)
	}
	if fw.applyCount != 1 {
		t.Fatalf("expected initial applyCount=1, got %d", fw.applyCount)
	}

	// Advance past dnsRefreshEvery (60s) with identical resolved IP and DNS: must NOT reload firewall!
	now = now.Add(65 * time.Second)
	mgr.evaluateTick()
	if fw.applyCount != 1 {
		t.Fatalf("expected unchanged quarantine spec to skip firewall reload, got applyCount=%d", fw.applyCount)
	}

	// Now Hub CDN IP changes: next refresh must re-apply quarantine rules.
	curHubIP = netip.MustParseAddr("104.208.65.234")
	now = now.Add(65 * time.Second)
	mgr.evaluateTick()
	if fw.applyCount != 2 {
		t.Fatalf("expected changed Hub IP to trigger quarantine reload, got applyCount=%d", fw.applyCount)
	}
}

func TestEvaluateTickReconcilesExternalRelease(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	fw := &fakeFirewall{available: true, backend: BackendNft}
	stateFile := filepath.Join(dir, "state.json")

	mgr, err := NewManager(InitConfig{
		Enabled:     true,
		StateFile:   stateFile,
		EndpointURL: "https://vps.mangoqwq.com",
		SSHPorts:    []int{22},
	}, fw)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.nowFn = func() time.Time { return now }
	mgr.resolveHostFn = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("104.208.65.233")}, nil
	}
	mgr.readResolvFn = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}

	var resMu sync.Mutex
	var results []v2.NetGuardResultParams
	mgr.SetOnResultCallback(func(res v2.NetGuardResultParams) {
		resMu.Lock()
		results = append(results, res)
		resMu.Unlock()
	})

	// Case 1: External CLI release removes firewall rules and writes Reason to stateFile.
	if err := mgr.Isolate(v2.NetGuardControlParams{
		Action: ActionIsolate,
		Mode:   ModeQuarantine,
		Reason: "burst",
	}, TriggerHubManual); err != nil {
		t.Fatalf("Isolate 1: %v", err)
	}
	fw.mu.Lock()
	fw.isolated = false
	fw.mu.Unlock()
	diskRaw, err := json.Marshal(PersistedState{
		Isolated: false,
		Reason:   "manual local CLI release",
	})
	if err != nil {
		t.Fatalf("Marshal disk state: %v", err)
	}
	if err := os.WriteFile(stateFile, diskRaw, 0o600); err != nil {
		t.Fatalf("WriteFile stateFile: %v", err)
	}

	now = now.Add(65 * time.Second) // also past dnsRefreshEvery; reconcile must run before DNS refresh
	mgr.evaluateTick()

	snap := mgr.Snapshot()
	if snap.Isolated || snap.Reason != "manual local CLI release" {
		t.Fatalf("expected reconciled CLI release in memory, got %+v", snap)
	}
	if fw.applyCount != 1 {
		t.Fatalf("expected no quarantine re-apply on DNS refresh after external release, got applyCount=%d", fw.applyCount)
	}
	resMu.Lock()
	if len(results) != 1 || results[0].Action != ActionRelease || !results[0].Success {
		resMu.Unlock()
		t.Fatalf("expected 1 ActionRelease callback, got %+v", results)
	}
	resMu.Unlock()

	// Case 2: Raw firewall removal (e.g., nft delete table) without touching stateFile.
	if err := mgr.Isolate(v2.NetGuardControlParams{
		Action: ActionIsolate,
		Mode:   ModeQuarantine,
		Reason: "quota",
	}, TriggerHubAuto); err != nil {
		t.Fatalf("Isolate 2: %v", err)
	}
	fw.mu.Lock()
	fw.isolated = false
	fw.mu.Unlock()

	now = now.Add(65 * time.Second)
	mgr.evaluateTick()

	snap = mgr.Snapshot()
	if snap.Isolated || snap.Reason != "released externally (firewall rules removed)" {
		t.Fatalf("expected reconciled raw firewall release, got %+v", snap)
	}
	if fw.applyCount != 2 {
		t.Fatalf("expected no quarantine re-apply after raw release, got applyCount=%d", fw.applyCount)
	}
	resMu.Lock()
	if len(results) != 2 || results[1].Action != ActionRelease || !results[1].Success {
		resMu.Unlock()
		t.Fatalf("expected 2nd ActionRelease callback, got %+v", results)
	}
	resMu.Unlock()
}
