//go:build linux

package netguard

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

type recordedCall struct {
	stdin string
	name  string
	args  []string
}

type mockCmdRunner struct {
	calls   []recordedCall
	handler func(stdin, name string, args ...string) (string, string, error)
}

func (m *mockCmdRunner) Run(_ context.Context, stdin string, name string, args ...string) (string, string, error) {
	m.calls = append(m.calls, recordedCall{stdin: stdin, name: name, args: append([]string(nil), args...)})
	if m.handler != nil {
		return m.handler(stdin, name, args...)
	}
	return "", "", nil
}

func TestParseCapEffHasNetAdmin(t *testing.T) {
	if !parseCapEffHasNetAdmin("Name:\tmango\nCapEff:\t0000000000001000\n") {
		t.Fatal("expected bit 12 (0x1000) to satisfy CAP_NET_ADMIN")
	}
	if parseCapEffHasNetAdmin("Name:\tmango\nCapEff:\t0000000000000000\n") {
		t.Fatal("expected 0x0 not to satisfy CAP_NET_ADMIN")
	}
}

func TestLinuxFirewallNftLifecycle(t *testing.T) {
	runner := &mockCmdRunner{
		handler: func(stdin, name string, args ...string) (string, string, error) {
			if name == "/usr/sbin/nft" && len(args) >= 2 && args[0] == "list" && args[1] == "counters" {
				return "table inet mangohub_netguard {\n counter dropped_out {\n packets 7 bytes 1024\n }\n}", "", nil
			}
			return "", "", nil
		},
	}
	fw := detectLinuxFirewall(runner, true, func(bin string) string {
		if bin == "nft" {
			return "/usr/sbin/nft"
		}
		return ""
	})
	if !fw.Available() || fw.Backend() != BackendNft {
		t.Fatalf("expected nft backend available, got avail=%v backend=%s", fw.Available(), fw.Backend())
	}

	err := fw.ApplyQuarantine(context.Background(), QuarantineSpec{
		SSHPorts:     []int{22},
		HubEndpoints: []EndpointRule{{Proto: "tcp", IP: netip.MustParseAddr("1.2.3.4"), Port: 443}},
	})
	if err != nil {
		t.Fatalf("ApplyQuarantine failed: %v", err)
	}
	last := runner.calls[len(runner.calls)-1]
	if last.name != "/usr/sbin/nft" || strings.Join(last.args, " ") != "-f -" || !strings.Contains(last.stdin, "hook forward") {
		t.Fatalf("unexpected nft apply call: %+v", last)
	}

	p, b, err := fw.ReadCounters(context.Background())
	if err != nil || p != 7 || b != 1024 {
		t.Fatalf("ReadCounters got (%d, %d, %v), want (7, 1024, nil)", p, b, err)
	}

	if err := fw.Release(context.Background()); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	last = runner.calls[len(runner.calls)-1]
	if strings.Join(last.args, " ") != "delete table inet mangohub_netguard" {
		t.Fatalf("unexpected nft release call: %+v", last)
	}
}

func TestLinuxFirewallIptablesFallback(t *testing.T) {
	runner := &mockCmdRunner{
		handler: func(stdin, name string, args ...string) (string, string, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "-C ") {
				return "", "No chain/target/match", errors.New("not found")
			}
			return "", "", nil
		},
	}
	fw := detectLinuxFirewall(runner, true, func(bin string) string {
		if bin == "iptables" {
			return "/usr/sbin/iptables"
		}
		if bin == "ip6tables" {
			return "/usr/sbin/ip6tables"
		}
		return ""
	})
	if !fw.Available() || fw.Backend() != BackendIptables {
		t.Fatalf("expected iptables fallback, got avail=%v backend=%s", fw.Available(), fw.Backend())
	}
	if err := fw.ApplyQuarantine(context.Background(), QuarantineSpec{SSHPorts: []int{22}}); err != nil {
		t.Fatalf("ApplyQuarantine iptables failed: %v", err)
	}
	hasDockerJump := false
	for _, c := range runner.calls {
		if strings.Contains(strings.Join(c.args, " "), "-I DOCKER-USER 1 -j MANGOHUB_NETGUARD") {
			hasDockerJump = true
		}
	}
	if !hasDockerJump {
		t.Fatal("expected iptables backend to hook DOCKER-USER")
	}
}
