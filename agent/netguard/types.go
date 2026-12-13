package netguard

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	v2 "github.com/dengyie/mangohub/protocol/v2"
)

const (
	ModeAlertOnly  = "alert_only"
	ModeQuarantine = "quarantine"
	ModeDropAll    = "drop_all"

	ActionIsolate = "isolate"
	ActionRelease = "release"
	ActionStatus  = "status"

	BackendNone     = "none"
	BackendNft      = "nft"
	BackendIptables = "iptables"

	TriggerHubAuto    = "hub_auto"
	TriggerHubManual  = "hub_manual"
	TriggerAgentLocal = "agent_local"
	TriggerAutoExpire = "auto_release"
	TriggerLocalCLI   = "local_cli"
)

// EndpointRule 描述一条经严格校验的放行目标（协议 + IP + 端口）。
type EndpointRule struct {
	Proto string
	IP    netip.Addr
	Port  uint16
}

// QuarantineSpec 为隔离态下发给内核防火墙渲染器的完全校验规约。
type QuarantineSpec struct {
	SSHPorts       []int
	HubEndpoints   []EndpointRule
	DNSServers     []netip.Addr
	AllowPrefixes  []netip.Prefix
	AllowEndpoints []EndpointRule
}

// InitConfig 为 Agent 启动阶段传入 NetGuard 的初始化配置。
type InitConfig struct {
	Enabled        bool
	SkipReconcile  bool
	StateFile      string
	EndpointURL    string
	SSHPorts       []int
	AllowCIDRs     []string
	AllowEndpoints []string
	LocalHourlyGiB float64
	LocalDailyGiB  float64
	NowFn          func() time.Time
}

// PersistedState 落盘保存当前隔离态与本地兜底策略，重启后可自动对齐内核防火墙。
type PersistedState struct {
	Isolated       bool                   `json:"isolated"`
	Mode           string                 `json:"mode,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
	TriggeredBy    string                 `json:"triggered_by,omitempty"`
	IsolatedAt     *time.Time             `json:"isolated_at,omitempty"`
	AutoReleaseAt  *time.Time             `json:"auto_release_at,omitempty"`
	SSHPorts       []int                  `json:"ssh_ports,omitempty"`
	AllowCIDRs     []string               `json:"allow_cidrs,omitempty"`
	AllowEndpoints []string               `json:"allow_endpoints,omitempty"`
	LastError      string                 `json:"last_error,omitempty"`
	Policy         *v2.NetGuardSyncParams `json:"policy,omitempty"`
}

// ParseSSHPorts 解析逗号分隔的 SSH 端口列表，去重并按升序返回；为空时默认 [22]。
func ParseSSHPorts(raw string) ([]int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []int{22}, nil
	}
	parts := strings.Split(trimmed, ",")
	ports := make([]int, 0, len(parts))
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s == "" {
			continue
		}
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 || v > 65535 {
			return nil, fmt.Errorf("invalid SSH port %q: must be 1..65535", s)
		}
		ports = append(ports, v)
	}
	if len(ports) == 0 {
		return []int{22}, nil
	}
	return dedupeSortedInts(ports), nil
}

// SanitizeSSHPorts 校验整型切片格式的 SSH 端口列表；为空时回退到 fallback。
func SanitizeSSHPorts(ports []int, fallback []int) ([]int, error) {
	if len(ports) == 0 {
		if len(fallback) == 0 {
			return []int{22}, nil
		}
		return dedupeSortedInts(append([]int(nil), fallback...)), nil
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid SSH port %d: must be 1..65535", p)
		}
	}
	return dedupeSortedInts(ports), nil
}

// ParseCSVList 将逗号分隔配置项拆分为去空白非空切片。
func ParseCSVList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// ValidateCIDRs 解析并规范化 CIDR 列表，拒绝任何非合法前缀（防止规则注入）。
func ValidateCIDRs(items []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(items))
	seen := make(map[netip.Prefix]struct{}, len(items))
	for _, item := range items {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
		}
		pfx = pfx.Masked()
		if _, ok := seen[pfx]; ok {
			continue
		}
		seen[pfx] = struct{}{}
		out = append(out, pfx)
	}
	return out, nil
}

// ParseEndpointRule 解析单条放行端点，支持 proto:ip:port、ip:port、proto:[ipv6]:port、[ipv6]:port。
func ParseEndpointRule(raw string) (EndpointRule, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return EndpointRule{}, fmt.Errorf("empty endpoint rule")
	}
	proto := "tcp"
	rest := s
	if strings.HasPrefix(strings.ToLower(s), "tcp:") {
		proto = "tcp"
		rest = s[4:]
	} else if strings.HasPrefix(strings.ToLower(s), "udp:") {
		proto = "udp"
		rest = s[4:]
	} else if strings.Contains(s, "://") {
		return EndpointRule{}, fmt.Errorf("invalid endpoint %q: scheme URL not supported", raw)
	}
	host, portStr, err := net.SplitHostPort(rest)
	if err != nil {
		return EndpointRule{}, fmt.Errorf("invalid endpoint %q: %w", raw, err)
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return EndpointRule{}, fmt.Errorf("invalid endpoint IP %q in %q: %w", host, raw, err)
	}
	ip = ip.Unmap()
	portVal, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || portVal < 1 || portVal > 65535 {
		return EndpointRule{}, fmt.Errorf("invalid endpoint port %q in %q", portStr, raw)
	}
	return EndpointRule{
		Proto: proto,
		IP:    ip,
		Port:  uint16(portVal),
	}, nil
}

// ValidateEndpoints 批量校验并去重端点放行规则。
func ValidateEndpoints(items []string) ([]EndpointRule, error) {
	out := make([]EndpointRule, 0, len(items))
	seen := make(map[EndpointRule]struct{}, len(items))
	for _, item := range items {
		if strings.TrimSpace(item) == "" {
			continue
		}
		rule, err := ParseEndpointRule(item)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[rule]; ok {
			continue
		}
		seen[rule] = struct{}{}
		out = append(out, rule)
	}
	return out, nil
}

func dedupeSortedInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(in))
	out := make([]int, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func mergeStringLists(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			s := strings.TrimSpace(item)
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}
