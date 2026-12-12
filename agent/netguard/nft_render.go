package netguard

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

const (
	nftTableName     = "mangohub_netguard"
	iptablesChain    = "MANGOHUB_NETGUARD"
	hubRateLimitNft  = "256 kbytes/second"
	allowRateNft     = "512 kbytes/second"
	dnsRateNft       = "10/second"
	hubLimitIpt      = "200/sec"
	allowLimitIpt    = "400/sec"
	dnsLimitIpt      = "10/sec"
	dhcpLimitNft     = "5/minute"
	ndpLimitNft      = "30/second"
	dhcpLimitIpt     = "5/min"
	ndpLimitIpt      = "30/sec"
	droppedOutMetric = "dropped_out"
	droppedFwdMetric = "dropped_fwd"
)

// RenderNftQuarantineScript 生成隔离（quarantine）模式原子 nftables 脚本：
// 同时挂载 priority -10 的 output 与 forward 链，保证容器（Docker/LXC）出站流量
// 一样被拦截，仅保留 lo、DHCP/NDP、已建连接回包形式的入向 SSH、限速 Hub 控制面、
// 限速 DNS 及显式白名单。
func RenderNftQuarantineScript(spec QuarantineSpec) string {
	var b strings.Builder
	b.WriteString("add table inet " + nftTableName + "\n")
	b.WriteString("flush table inet " + nftTableName + "\n")
	b.WriteString("table inet " + nftTableName + " {\n")
	b.WriteString("    counter " + droppedOutMetric + " {\n")
	b.WriteString("        comment \"mangohub netguard dropped output traffic\"\n")
	b.WriteString("    }\n")
	b.WriteString("    counter " + droppedFwdMetric + " {\n")
	b.WriteString("        comment \"mangohub netguard dropped forward traffic\"\n")
	b.WriteString("    }\n\n")

	b.WriteString("    chain output {\n")
	b.WriteString("        type filter hook output priority -10; policy accept;\n")
	b.WriteString("        oifname \"lo\" accept\n")
	b.WriteString("        udp sport 68 udp dport 67 limit rate " + dhcpLimitNft + " accept\n")
	b.WriteString("        icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } limit rate " + ndpLimitNft + " accept\n")

	if len(spec.SSHPorts) > 0 {
		ports := make([]string, 0, len(spec.SSHPorts))
		for _, p := range spec.SSHPorts {
			ports = append(ports, strconv.Itoa(p))
		}
		b.WriteString("        tcp sport { " + strings.Join(ports, ", ") + " } ct state established,related accept\n")
	}

	for _, ep := range spec.HubEndpoints {
		family := "ip"
		if ep.IP.Is6() {
			family = "ip6"
		}
		b.WriteString(fmt.Sprintf("        %s daddr %s %s dport %d limit rate %s accept\n",
			family, ep.IP.String(), ep.Proto, ep.Port, hubRateLimitNft))
	}

	for _, ns := range spec.DNSServers {
		ns = ns.Unmap()
		if !ns.IsValid() {
			continue
		}
		family := "ip"
		if ns.Is6() {
			family = "ip6"
		}
		b.WriteString(fmt.Sprintf("        %s daddr %s udp dport 53 limit rate %s accept\n", family, ns.String(), dnsRateNft))
		b.WriteString(fmt.Sprintf("        %s daddr %s tcp dport 53 limit rate %s accept\n", family, ns.String(), dnsRateNft))
	}

	for _, pfx := range spec.AllowPrefixes {
		addr := pfx.Addr().Unmap()
		if !addr.IsValid() {
			continue
		}
		family := "ip"
		if addr.Is6() {
			family = "ip6"
		}
		b.WriteString(fmt.Sprintf("        %s daddr %s limit rate %s accept\n", family, pfx.Masked().String(), allowRateNft))
	}

	for _, ep := range spec.AllowEndpoints {
		family := "ip"
		if ep.IP.Is6() {
			family = "ip6"
		}
		b.WriteString(fmt.Sprintf("        %s daddr %s %s dport %d limit rate %s accept\n",
			family, ep.IP.String(), ep.Proto, ep.Port, allowRateNft))
	}

	b.WriteString("        counter name " + droppedOutMetric + " drop\n")
	b.WriteString("    }\n\n")

	b.WriteString("    chain forward {\n")
	b.WriteString("        type filter hook forward priority -10; policy accept;\n")
	b.WriteString("        counter name " + droppedFwdMetric + " drop\n")
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String()
}

// RenderNftDropAllScript 生成全断网（drop_all）模式原子 nftables 脚本：
// 仅保留 lo 回环，其余宿主出站与容器转发流量全部丢弃。
func RenderNftDropAllScript() string {
	var b strings.Builder
	b.WriteString("add table inet " + nftTableName + "\n")
	b.WriteString("flush table inet " + nftTableName + "\n")
	b.WriteString("table inet " + nftTableName + " {\n")
	b.WriteString("    counter " + droppedOutMetric + " {\n")
	b.WriteString("        comment \"mangohub netguard dropped output traffic\"\n")
	b.WriteString("    }\n")
	b.WriteString("    counter " + droppedFwdMetric + " {\n")
	b.WriteString("        comment \"mangohub netguard dropped forward traffic\"\n")
	b.WriteString("    }\n\n")
	b.WriteString("    chain output {\n")
	b.WriteString("        type filter hook output priority -10; policy accept;\n")
	b.WriteString("        oifname \"lo\" accept\n")
	b.WriteString("        counter name " + droppedOutMetric + " drop\n")
	b.WriteString("    }\n\n")
	b.WriteString("    chain forward {\n")
	b.WriteString("        type filter hook forward priority -10; policy accept;\n")
	b.WriteString("        counter name " + droppedFwdMetric + " drop\n")
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String()
}

// ParseNftCounters 解析 `nft list counters table inet mangohub_netguard` 输出，
// 汇总 dropped_out 与 dropped_fwd 的包数与字节数。
func ParseNftCounters(output string) (packets uint64, bytes uint64) {
	lines := strings.Split(output, "\n")
	inTarget := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "counter ") {
			inTarget = strings.Contains(line, droppedOutMetric) || strings.Contains(line, droppedFwdMetric)
			continue
		}
		if line == "}" {
			inTarget = false
			continue
		}
		if !inTarget {
			continue
		}
		if strings.Contains(line, "packets") && strings.Contains(line, "bytes") {
			fields := strings.Fields(line)
			for i := 0; i+1 < len(fields); i++ {
				switch fields[i] {
				case "packets":
					if v, err := strconv.ParseUint(fields[i+1], 10, 64); err == nil {
						packets += v
					}
				case "bytes":
					if v, err := strconv.ParseUint(fields[i+1], 10, 64); err == nil {
						bytes += v
					}
				}
			}
		}
	}
	return packets, bytes
}

// IptablesPlan 为 iptables/ip6tables 回退路径生成结构化命令序列。
type IptablesPlan struct {
	Chain      string
	JumpChains []string
	Rules      [][]string
}

// BuildIptablesPlan 构建单协议族（IPv4 或 IPv6）的防火墙规则与挂载链列表。
func BuildIptablesPlan(spec QuarantineSpec, dropAll bool, hasDockerUser bool, ipv6 bool) IptablesPlan {
	jumpChains := []string{"OUTPUT", "FORWARD"}
	if hasDockerUser {
		jumpChains = append(jumpChains, "DOCKER-USER")
	}

	rules := [][]string{
		{"-A", iptablesChain, "-o", "lo", "-j", "ACCEPT"},
	}

	if !dropAll {
		if !ipv6 {
			rules = append(rules, []string{
				"-A", iptablesChain, "-p", "udp", "--sport", "68", "--dport", "67",
				"-m", "limit", "--limit", dhcpLimitIpt, "-j", "ACCEPT",
			})
		} else {
			for _, t := range []string{"router-solicitation", "neighbour-solicitation", "neighbour-advertisement"} {
				rules = append(rules, []string{
					"-A", iptablesChain, "-p", "icmpv6", "--icmpv6-type", t,
					"-m", "limit", "--limit", ndpLimitIpt, "-j", "ACCEPT",
				})
			}
		}

		for _, port := range spec.SSHPorts {
			rules = append(rules, []string{
				"-A", iptablesChain, "-p", "tcp", "--sport", strconv.Itoa(port),
				"-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT",
			})
		}

		for _, ep := range spec.HubEndpoints {
			if ep.IP.Is6() != ipv6 {
				continue
			}
			rules = append(rules, []string{
				"-A", iptablesChain, "-d", ep.IP.String(), "-p", ep.Proto,
				"--dport", strconv.Itoa(int(ep.Port)), "-m", "limit", "--limit", hubLimitIpt, "-j", "ACCEPT",
			})
		}

		for _, ns := range spec.DNSServers {
			ns = ns.Unmap()
			if !ns.IsValid() || ns.Is6() != ipv6 {
				continue
			}
			rules = append(rules,
				[]string{"-A", iptablesChain, "-d", ns.String(), "-p", "udp", "--dport", "53", "-m", "limit", "--limit", dnsLimitIpt, "-j", "ACCEPT"},
				[]string{"-A", iptablesChain, "-d", ns.String(), "-p", "tcp", "--dport", "53", "-m", "limit", "--limit", dnsLimitIpt, "-j", "ACCEPT"},
			)
		}

		for _, pfx := range spec.AllowPrefixes {
			if pfx.Addr().Unmap().Is6() != ipv6 {
				continue
			}
			rules = append(rules, []string{
				"-A", iptablesChain, "-d", pfx.Masked().String(), "-m", "limit", "--limit", allowLimitIpt, "-j", "ACCEPT",
			})
		}

		for _, ep := range spec.AllowEndpoints {
			if ep.IP.Is6() != ipv6 {
				continue
			}
			rules = append(rules, []string{
				"-A", iptablesChain, "-d", ep.IP.String(), "-p", ep.Proto,
				"--dport", strconv.Itoa(int(ep.Port)), "-m", "limit", "--limit", allowLimitIpt, "-j", "ACCEPT",
			})
		}
	}

	rules = append(rules, []string{"-A", iptablesChain, "-j", "DROP"})

	return IptablesPlan{
		Chain:      iptablesChain,
		JumpChains: jumpChains,
		Rules:      rules,
	}
}

// ParseIptablesCounters 解析 `iptables -L MANGOHUB_NETGUARD -v -n -x` 输出中的 DROP 规则计数。
func ParseIptablesCounters(output string) (packets uint64, bytes uint64) {
	for _, raw := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(raw))
		if len(fields) < 3 {
			continue
		}
		if fields[2] != "DROP" {
			continue
		}
		p, err1 := strconv.ParseUint(fields[0], 10, 64)
		b, err2 := strconv.ParseUint(fields[1], 10, 64)
		if err1 == nil && err2 == nil {
			packets += p
			bytes += b
		}
	}
	return packets, bytes
}

// parseResolvConfNameservers 从 resolv.conf 文本解析合法 DNS nameserver IP。
func parseResolvConfNameservers(content string) []netip.Addr {
	var out []netip.Addr
	seen := make(map[netip.Addr]struct{})
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addrStr := strings.SplitN(fields[1], "%", 2)[0]
		ip, err := netip.ParseAddr(addrStr)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if _, ok := seen[ip]; ok {
			continue
		}
		seen[ip] = struct{}{}
		out = append(out, ip)
	}
	return out
}
