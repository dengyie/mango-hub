//go:build linux

package netguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type cmdRunner interface {
	Run(ctx context.Context, stdin string, name string, args ...string) (stdout string, stderr string, err error)
}

type execCmdRunner struct{}

func (execCmdRunner) Run(ctx context.Context, stdin string, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

type linuxFirewall struct {
	backend       string
	nftBin        string
	iptablesBin   string
	ip6tablesBin  string
	hasPrivilege  bool
	runner        cmdRunner
	lastKernelErr string
}

func newDefaultFirewall() FirewallBackend {
	return detectLinuxFirewall(execCmdRunner{}, hasNetAdminCapability(), lookPathWithSystemDirs)
}

func detectLinuxFirewall(runner cmdRunner, privileged bool, finder func(string) string) *linuxFirewall {
	fw := &linuxFirewall{
		backend:      BackendNone,
		hasPrivilege: privileged,
		runner:       runner,
	}
	if !privileged {
		return fw
	}

	nftPath := finder("nft")
	if nftPath != "" {
		if _, _, err := runner.Run(context.Background(), "", nftPath, "list", "tables"); err == nil {
			fw.backend = BackendNft
			fw.nftBin = nftPath
			return fw
		}
	}

	iptPath := finder("iptables")
	if iptPath != "" {
		if _, _, err := runner.Run(context.Background(), "", iptPath, "-w", "2", "-L", "OUTPUT", "-n"); err == nil {
			fw.backend = BackendIptables
			fw.iptablesBin = iptPath
			ip6Path := finder("ip6tables")
			if ip6Path != "" {
				if _, _, err6 := runner.Run(context.Background(), "", ip6Path, "-w", "2", "-L", "OUTPUT", "-n"); err6 == nil {
					fw.ip6tablesBin = ip6Path
				}
			}
			return fw
		}
	}

	return fw
}

func lookPathWithSystemDirs(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		cand := filepath.Join(dir, name)
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

func hasNetAdminCapability() bool {
	if os.Geteuid() == 0 {
		return true
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	return parseCapEffHasNetAdmin(string(data))
}

// parseCapEffHasNetAdmin checks CAP_NET_ADMIN (bit 12, 0x1000) in /proc/self/status CapEff.
func parseCapEffHasNetAdmin(procStatus string) bool {
	const capNetAdminBit = uint64(1) << 12
	for _, line := range strings.Split(procStatus, "\n") {
		if !strings.HasPrefix(line, "CapEff:") {
			continue
		}
		hexVal := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
		mask, err := strconv.ParseUint(hexVal, 16, 64)
		if err != nil {
			return false
		}
		return (mask & capNetAdminBit) != 0
	}
	return false
}

func (f *linuxFirewall) Available() bool {
	return f.hasPrivilege && f.backend != BackendNone
}

func (f *linuxFirewall) Backend() string {
	return f.backend
}

func (f *linuxFirewall) ApplyQuarantine(ctx context.Context, spec QuarantineSpec) error {
	if !f.Available() {
		return errors.New("net_guard firewall backend is unavailable (requires Linux root/CAP_NET_ADMIN and nft/iptables)")
	}
	switch f.backend {
	case BackendNft:
		script := RenderNftQuarantineScript(spec)
		_, stderr, err := f.runner.Run(ctx, script, f.nftBin, "-f", "-")
		if err != nil {
			return fmt.Errorf("nft apply quarantine failed: %w (%s)", err, strings.TrimSpace(stderr))
		}
		return nil
	case BackendIptables:
		return f.applyIptables(ctx, spec, false)
	default:
		return errors.New("unsupported firewall backend")
	}
}

func (f *linuxFirewall) ApplyDropAll(ctx context.Context) error {
	if !f.Available() {
		return errors.New("net_guard firewall backend is unavailable (requires Linux root/CAP_NET_ADMIN and nft/iptables)")
	}
	switch f.backend {
	case BackendNft:
		script := RenderNftDropAllScript()
		_, stderr, err := f.runner.Run(ctx, script, f.nftBin, "-f", "-")
		if err != nil {
			return fmt.Errorf("nft apply drop_all failed: %w (%s)", err, strings.TrimSpace(stderr))
		}
		return nil
	case BackendIptables:
		return f.applyIptables(ctx, QuarantineSpec{}, true)
	default:
		return errors.New("unsupported firewall backend")
	}
}

func (f *linuxFirewall) applyIptables(ctx context.Context, spec QuarantineSpec, dropAll bool) error {
	if err := f.applyIptablesFamily(ctx, f.iptablesBin, spec, dropAll, false); err != nil {
		return err
	}
	if f.ip6tablesBin != "" {
		if err := f.applyIptablesFamily(ctx, f.ip6tablesBin, spec, dropAll, true); err != nil {
			return err
		}
	}
	return nil
}

func (f *linuxFirewall) applyIptablesFamily(ctx context.Context, bin string, spec QuarantineSpec, dropAll bool, ipv6 bool) error {
	_, _, dockerErr := f.runner.Run(ctx, "", bin, "-w", "5", "-L", "DOCKER-USER", "-n")
	hasDockerUser := dockerErr == nil
	plan := BuildIptablesPlan(spec, dropAll, hasDockerUser, ipv6)

	// Create chain if absent, then flush atomically before inserting rules.
	_, _, _ = f.runner.Run(ctx, "", bin, "-w", "5", "-N", plan.Chain)
	if _, stderr, err := f.runner.Run(ctx, "", bin, "-w", "5", "-F", plan.Chain); err != nil {
		return fmt.Errorf("%s flush %s failed: %w (%s)", bin, plan.Chain, err, strings.TrimSpace(stderr))
	}

	for _, rule := range plan.Rules {
		args := append([]string{"-w", "5"}, rule...)
		if _, stderr, err := f.runner.Run(ctx, "", bin, args...); err != nil {
			return fmt.Errorf("%s rule %v failed: %w (%s)", bin, rule, err, strings.TrimSpace(stderr))
		}
	}

	for _, jumpChain := range plan.JumpChains {
		for {
			_, _, checkErr := f.runner.Run(ctx, "", bin, "-w", "5", "-C", jumpChain, "-j", plan.Chain)
			if checkErr != nil {
				break
			}
			if _, _, delErr := f.runner.Run(ctx, "", bin, "-w", "5", "-D", jumpChain, "-j", plan.Chain); delErr != nil {
				break
			}
		}
		if _, stderr, err := f.runner.Run(ctx, "", bin, "-w", "5", "-I", jumpChain, "1", "-j", plan.Chain); err != nil {
			return fmt.Errorf("%s insert jump in %s failed: %w (%s)", bin, jumpChain, err, strings.TrimSpace(stderr))
		}
	}
	return nil
}

func (f *linuxFirewall) Release(ctx context.Context) error {
	if !f.Available() {
		return nil
	}
	switch f.backend {
	case BackendNft:
		if _, _, err := f.runner.Run(ctx, "", f.nftBin, "list", "table", "inet", nftTableName); err != nil {
			return nil
		}
		_, stderr, err := f.runner.Run(ctx, "", f.nftBin, "delete", "table", "inet", nftTableName)
		if err != nil {
			return fmt.Errorf("nft delete table failed: %w (%s)", err, strings.TrimSpace(stderr))
		}
		return nil
	case BackendIptables:
		var errs []string
		if err := f.releaseIptablesFamily(ctx, f.iptablesBin); err != nil {
			errs = append(errs, err.Error())
		}
		if f.ip6tablesBin != "" {
			if err := f.releaseIptablesFamily(ctx, f.ip6tablesBin); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if len(errs) > 0 {
			return errors.New(strings.Join(errs, "; "))
		}
		return nil
	default:
		return nil
	}
}

func (f *linuxFirewall) releaseIptablesFamily(ctx context.Context, bin string) error {
	for _, jumpChain := range []string{"OUTPUT", "FORWARD", "DOCKER-USER"} {
		for {
			_, _, checkErr := f.runner.Run(ctx, "", bin, "-w", "5", "-C", jumpChain, "-j", iptablesChain)
			if checkErr != nil {
				break
			}
			if _, stderr, delErr := f.runner.Run(ctx, "", bin, "-w", "5", "-D", jumpChain, "-j", iptablesChain); delErr != nil {
				return fmt.Errorf("%s delete jump from %s failed: %w (%s)", bin, jumpChain, delErr, strings.TrimSpace(stderr))
			}
		}
	}
	if _, _, err := f.runner.Run(ctx, "", bin, "-w", "5", "-L", iptablesChain, "-n"); err == nil {
		_, _, _ = f.runner.Run(ctx, "", bin, "-w", "5", "-F", iptablesChain)
		if _, stderr, err := f.runner.Run(ctx, "", bin, "-w", "5", "-X", iptablesChain); err != nil {
			return fmt.Errorf("%s delete chain %s failed: %w (%s)", bin, iptablesChain, err, strings.TrimSpace(stderr))
		}
	}
	return nil
}

func (f *linuxFirewall) ReadCounters(ctx context.Context) (uint64, uint64, error) {
	if !f.Available() {
		return 0, 0, nil
	}
	switch f.backend {
	case BackendNft:
		stdout, stderr, err := f.runner.Run(ctx, "", f.nftBin, "list", "counters", "table", "inet", nftTableName)
		if err != nil {
			return 0, 0, fmt.Errorf("nft list counters failed: %w (%s)", err, strings.TrimSpace(stderr))
		}
		p, b := ParseNftCounters(stdout)
		return p, b, nil
	case BackendIptables:
		var totalP, totalB uint64
		stdout, stderr, err := f.runner.Run(ctx, "", f.iptablesBin, "-w", "5", "-L", iptablesChain, "-v", "-n", "-x")
		if err != nil {
			return 0, 0, fmt.Errorf("iptables list counters failed: %w (%s)", err, strings.TrimSpace(stderr))
		}
		p4, b4 := ParseIptablesCounters(stdout)
		totalP += p4
		totalB += b4
		if f.ip6tablesBin != "" {
			if out6, _, err6 := f.runner.Run(ctx, "", f.ip6tablesBin, "-w", "5", "-L", iptablesChain, "-v", "-n", "-x"); err6 == nil {
				p6, b6 := ParseIptablesCounters(out6)
				totalP += p6
				totalB += b6
			}
		}
		return totalP, totalB, nil
	default:
		return 0, 0, nil
	}
}

func (f *linuxFirewall) IsActive(ctx context.Context) (bool, error) {
	if !f.Available() {
		return false, nil
	}
	switch f.backend {
	case BackendNft:
		_, _, err := f.runner.Run(ctx, "", f.nftBin, "list", "table", "inet", nftTableName)
		return err == nil, nil
	case BackendIptables:
		_, _, err := f.runner.Run(ctx, "", f.iptablesBin, "-w", "5", "-C", "OUTPUT", "-j", iptablesChain)
		return err == nil, nil
	default:
		return false, nil
	}
}
