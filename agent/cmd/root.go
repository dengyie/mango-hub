package cmd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/dengyie/mangohub/agent/dnsresolver"
	"github.com/dengyie/mangohub/agent/monitoring/netstatic"
	monitoring "github.com/dengyie/mangohub/agent/monitoring/unit"
	"github.com/dengyie/mangohub/agent/netguard"
	"github.com/dengyie/mangohub/agent/server"
	"github.com/dengyie/mangohub/agent/sshauth"
	"github.com/dengyie/mangohub/agent/update"
	"github.com/spf13/cobra"

	pkg_flags "github.com/dengyie/mangohub/agent/cmd/flags"
)

var flags = pkg_flags.GlobalConfig

var warningPanelHost, warningRunAsUser string

var RootCmd = &cobra.Command{
	Use:   "mango-agent",
	Short: "mango-agent is the node telemetry and zero-trust management daemon for Mangohub",
	Long:  `mango-agent gathers high-frequency telemetry (CPU, RAM, disk IO, network, latency, miners) and executes zero-trust management commands.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Notification helpers must not load the service's config or credentials.
		if flags.ShowWarning {
			ShowToast()
			return nil
		}
		if err := loadConfiguration(cmd); err != nil {
			return err
		}
		if flags.PreferIPVersion != "" && flags.PreferIPVersion != "4" && flags.PreferIPVersion != "6" {
			return fmt.Errorf("invalid --prefer-ip-version value %q: expected 4 or 6", flags.PreferIPVersion)
		}
		// 捕获中止信号，优雅退出
		stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		stopWarning := startSecurityWarning(stopCtx)
		defer stopWarning()
		shutdown := newShutdownCoordinator(stopWarning, func() error {
			netguard.Stop()
			return netstatic.Stop()
		}, os.Exit)
		go func() {
			<-stopCtx.Done()
			log.Printf("shutting down gracefully...")
			shutdown.shutdown(0)
		}()

		if flags.NetStaticFile != "" {
			netstatic.SaveFilePath = flags.NetStaticFile
		}

		if err := initNetGuardFromFlags(); err != nil {
			log.Printf("[netguard] initialization warning: %v", err)
		}
		defer netguard.Stop()

		if flags.MonthRotate != 0 {
			err := netstatic.StartOrContinue()
			if err != nil {
				log.Println("Failed to start netstatic monitoring:", err)
			}
			nics, err := monitoring.InterfaceList()
			if err != nil {
				log.Println("Failed to get interface list for netstatic:", err)
			}
			err = netstatic.SetNewConfig(netstatic.NetStaticConfig{
				Nics: nics,
			})
			if err != nil {
				log.Println("Failed to set netstatic config:", err)
			}
		}

		log.Println("Mangohub Agent", update.CurrentVersion)
		log.Println("Github Repo:", update.Repo)
		if flags.PreferCgroupLimits {
			log.Println("Prefer cgroup limits: memory/CPU quotas over host /proc when finite")
			if runtime.GOOS == "linux" {
				if m := monitoring.ReadCgroupMemory(); m.OK {
					log.Printf("Cgroup memory limit: %d bytes usage=%d (path %s)", m.Limit, m.Usage, m.Path)
				} else {
					log.Printf("Cgroup memory: unlimited or unreadable (usage=%d path=%s)", m.Usage, m.Path)
				}
				if c := monitoring.ReadCgroupCPU(0); c.OK {
					log.Printf("Cgroup CPU quota: %.3f cores (path %s)", c.QuotaCores, c.Path)
				} else {
					log.Println("Cgroup CPU: unlimited or unreadable (fallback host/force)")
				}
			}
		}
		if flags.ForceMemoryTotal > 0 {
			log.Printf("Force memory total: %d bytes (%.1f MiB)", flags.ForceMemoryTotal, float64(flags.ForceMemoryTotal)/1024/1024)
		}
		if flags.ForceCPUQuotaCores > 0 {
			log.Printf("Force CPU quota: %.3f cores", flags.ForceCPUQuotaCores)
		}
		if flags.ForceDiskTotal > 0 {
			log.Printf("Force disk total: %d bytes (%.1f MiB)", flags.ForceDiskTotal, float64(flags.ForceDiskTotal)/1024/1024)
		}

		// 设置 DNS 解析行为
		if flags.CustomDNS != "" {
			dnsresolver.SetCustomDNSServer(flags.CustomDNS)
			log.Printf("Using custom DNS server: %s", flags.CustomDNS)
		} else {
			// 未设置则使用系统默认 DNS（不使用内置列表）
			log.Printf("Using system default DNS resolver")
		}

		// Auto discovery
		if flags.AutoDiscoveryKey != "" {
			err := handleAutoDiscovery()
			if err != nil {
				return fmt.Errorf("auto-discovery failed: %w", err)
			}
		}
		diskList, err := monitoring.DiskList()
		if err != nil {
			log.Println("Failed to get disk list:", err)
		}
		log.Println("Monitoring Mountpoints:", diskList)
		interfaceList, err := monitoring.InterfaceList()
		if err != nil {
			log.Println("Failed to get interface list:", err)
		}
		log.Println("Monitoring Interfaces:", interfaceList)

		// 忽略不安全的证书
		if flags.IgnoreUnsafeCert {
			http.DefaultTransport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
		// 自动更新
		if !flags.DisableAutoUpdate {
			err := update.CheckAndUpdate()
			if handleUpdateCheckResult(err, shutdown) {
				return nil
			}
			go update.DoUpdateWorks(func() {
				shutdown.shutdown(42)
			})
		}
		go server.DoUploadBasicInfoWorks()
		// 启动 SSH 租约自愈对账（扫描 authorized_keys 中可能残留的过期租约并重置未过期定时器）
		if pruned, err := sshauth.ReconcileLeases(""); err != nil {
			log.Println("[sshauth] Initial lease reconcile warning:", err)
		} else if pruned > 0 {
			log.Printf("[sshauth] Initial lease reconcile cleaned %d stale keys", pruned)
		}
		// 后台采集矿工状态（AGENT_MINER_API_URL 未配置时不启动）。独立 goroutine，
		// 与上报热路径解耦：Miner() 只非阻塞读缓存，矿工 API 慢/挂不影响其他指标上报。
		monitoring.StartMinerCollector(flags.MinerAPIUrl)
		// 自适应功率档位单独采集：它读本机 state.json，与矿工 API 是否配置/存活无关。
		// 若挂在矿工采集里，没配 miner-api-url 的机器就永远没有档位（静默无徽标）。
		monitoring.StartGovernorCollector()
		for {
			server.UpdateBasicInfo()
			server.EstablishWebSocketConnection()
		}
	},
}

func handleUpdateCheckResult(err error, shutdown *shutdownCoordinator) bool {
	if errors.Is(err, update.ErrRestartRequired) {
		shutdown.shutdown(42)
		return true
	}
	if err != nil {
		log.Println("[ERROR]", err)
	}
	return false
}

func Execute() {
	for i, arg := range os.Args {
		if arg == "-autoUpdate" || arg == "--autoUpdate" {
			log.Println("WARNING: The -autoUpdate flag is deprecated in version 0.0.9 and later. Use --disable-auto-update to configure auto-update behavior.")
			// 从参数列表中移除该参数，防止cobra解析错误
			os.Args = append(os.Args[:i], os.Args[i+1:]...)
			break
		}
		if arg == "-memory-mode-available" || arg == "--memory-mode-available" {
			//flags.MemoryIncludeCache = true
			log.Println("WARNING: The --memory-mode-available flag is deprecated in version 1.0.70 and later. Use --memory-include-cache to report memory usage including cache/buffer.")
			os.Args = append(os.Args[:i], os.Args[i+1:]...)
		}
	}

	if err := RootCmd.Execute(); err != nil {
		log.Println(err)
		os.Exit(1)
	}
}

func init() {
	RootCmd.PersistentFlags().StringVarP(&flags.Token, "token", "t", "", "API token")
	//RootCmd.MarkPersistentFlagRequired("token")
	RootCmd.PersistentFlags().StringVarP(&flags.Endpoint, "endpoint", "e", "", "API endpoint")
	//RootCmd.MarkPersistentFlagRequired("endpoint")
	RootCmd.PersistentFlags().StringVar(&flags.AutoDiscoveryKey, "auto-discovery", "", "Auto discovery key for the agent")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableAutoUpdate, "disable-auto-update", false, "Disable automatic updates")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableWebSsh, "disable-web-ssh", false, "Disable remote control(web ssh and rce)")
	//RootCmd.PersistentFlags().BoolVar(&flags.MemoryModeAvailable, "memory-mode-available", false, "[deprecated]Report memory as available instead of used.")
	RootCmd.PersistentFlags().Float64VarP(&flags.Interval, "interval", "i", 3.0, "Interval in seconds")
	RootCmd.PersistentFlags().BoolVarP(&flags.IgnoreUnsafeCert, "ignore-unsafe-cert", "u", false, "Ignore unsafe certificate errors")
	RootCmd.PersistentFlags().IntVarP(&flags.MaxRetries, "max-retries", "r", 3, "Maximum number of retries")
	RootCmd.PersistentFlags().IntVarP(&flags.ReconnectInterval, "reconnect-interval", "c", 5, "Reconnect interval in seconds")
	RootCmd.PersistentFlags().IntVar(&flags.InfoReportInterval, "info-report-interval", 5, "Interval in minutes for reporting basic info")
	RootCmd.PersistentFlags().StringVar(&flags.IncludeNics, "include-nics", "", "Comma-separated list of network interfaces to include")
	RootCmd.PersistentFlags().StringVar(&flags.ExcludeNics, "exclude-nics", "", "Comma-separated list of network interfaces to exclude")
	RootCmd.PersistentFlags().StringVar(&flags.IncludeMountpoints, "include-mountpoint", "", "Semicolon-separated list of mount points to include for disk statistics")
	RootCmd.PersistentFlags().IntVar(&flags.MonthRotate, "month-rotate", 0, "Month reset for network statistics (0 to disable)")
	RootCmd.PersistentFlags().BoolVar(&flags.MemoryIncludeCache, "memory-include-cache", false, "Include cache/buffer in memory usage")
	RootCmd.PersistentFlags().BoolVar(&flags.MemoryReportRawUsed, "memory-exclude-bcf", false, "Use \"raminfo.Used = v.Total - v.Free - v.Buffers - v.Cached\" calculation for memory usage")
	RootCmd.PersistentFlags().StringVar(&flags.CustomDNS, "custom-dns", "", "Custom DNS server to use (e.g. 8.8.8.8, 114.114.114.114). By default, the program uses the system DNS resolver.")
	RootCmd.PersistentFlags().BoolVar(&flags.EnableGPU, "gpu", false, "Enable detailed GPU monitoring (usage, memory, multi-GPU support)")
	RootCmd.PersistentFlags().BoolVar(&flags.ShowWarning, "show-warning", false, "Show security warning on Windows, run once as a subprocess")
	RootCmd.PersistentFlags().StringVar(&warningPanelHost, "warning-panel-host", "", "Panel host shown by the notification helper")
	RootCmd.PersistentFlags().StringVar(&warningRunAsUser, "warning-run-as-user", "", "Agent account shown by the notification helper")
	_ = RootCmd.PersistentFlags().MarkHidden("warning-panel-host")
	_ = RootCmd.PersistentFlags().MarkHidden("warning-run-as-user")
	RootCmd.PersistentFlags().StringVar(&flags.CustomIpv4, "custom-ipv4", "", "Custom IPv4 address to use")
	RootCmd.PersistentFlags().StringVar(&flags.CustomIpv6, "custom-ipv6", "", "Custom IPv6 address to use")
	RootCmd.PersistentFlags().BoolVar(&flags.GetIpAddrFromNic, "get-ip-addr-from-nic", false, "Get IP address from network interface")
	RootCmd.PersistentFlags().StringVar(&flags.ConfigFile, "config", "", "Path to the configuration file")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableCompression, "disable-compression", false, "Disable v2 gzip/permessage-deflate compression")
	RootCmd.PersistentFlags().StringVar(&flags.PreferIPVersion, "prefer-ip-version", "", "Prefer IP version for dashboard connections: 4 or 6")
	RootCmd.PersistentFlags().BoolVar(&flags.PreferCgroupLimits, "prefer-cgroup-limits", false, "Prefer Linux cgroup memory/CPU quotas (container/Pterodactyl) over host /proc")
	RootCmd.PersistentFlags().BoolVar(&flags.RawICMP, "raw-icmp", false, "Use privileged raw-socket ICMP on Linux (requires CAP_NET_RAW)")
	RootCmd.PersistentFlags().Uint64Var(&flags.ForceMemoryTotal, "force-memory-total", 0, "Override mem_total in bytes when cgroup is unlimited (panel quota)")
	RootCmd.PersistentFlags().Float64Var(&flags.ForceCPUQuotaCores, "force-cpu-quota-cores", 0, "Override cpu cores (fractional ok) when cgroup is unlimited (panel quota)")
	RootCmd.PersistentFlags().Uint64Var(&flags.ForceDiskTotal, "force-disk-total", 0, "Override disk total in bytes (panel quota)")
	RootCmd.PersistentFlags().StringVar(&flags.MinerAPIUrl, "miner-api-url", "", "Miner statistics API URL (SRBMiner /api/v2/status); empty disables mining reporting")
	RootCmd.PersistentFlags().StringVar(&flags.MinerControlCmd, "miner-control-cmd", "", "Miner start/stop command template; must contain {action}. Empty disables mining control")
	RootCmd.PersistentFlags().BoolVar(&flags.EnableNetGuard, "enable-net-guard", false, "Enable kernel-level NetGuard traffic kill-switch and local failsafe")
	RootCmd.PersistentFlags().StringVar(&flags.NetGuardSSHPorts, "net-guard-ssh-ports", "22", "Comma-separated SSH ports kept reachable during NetGuard quarantine")
	RootCmd.PersistentFlags().StringVar(&flags.NetGuardAllowCIDRs, "net-guard-allow-cidrs", "", "Comma-separated destination CIDRs kept reachable (rate-limited) during NetGuard quarantine")
	RootCmd.PersistentFlags().StringVar(&flags.NetGuardAllowEndpoints, "net-guard-allow-endpoints", "", "Comma-separated destination endpoints (proto:ip:port) kept reachable during NetGuard quarantine")
	RootCmd.PersistentFlags().StringVar(&flags.NetGuardStateFile, "net-guard-state-file", netguard.DefaultStateFile, "Path to persisted NetGuard isolation state file")
	RootCmd.PersistentFlags().Float64Var(&flags.NetGuardLocalHourlyGiB, "net-guard-local-hourly-gib", 0, "Optional local autonomous failsafe 1h threshold in GiB (0 disables)")
	RootCmd.PersistentFlags().Float64Var(&flags.NetGuardLocalDailyGiB, "net-guard-local-daily-gib", 0, "Optional local autonomous failsafe 24h threshold in GiB (0 disables)")
	RootCmd.PersistentFlags().StringVar(&flags.NetStaticFile, "netstatic-file", netstatic.SaveFilePath, "Path to net_static.json persistence file")
	RootCmd.PersistentFlags().ParseErrorsWhitelist.UnknownFlags = true
}

func initNetGuardFromFlags() error {
	sshPorts, err := netguard.ParseSSHPorts(flags.NetGuardSSHPorts)
	if err != nil {
		return err
	}
	allowCIDRs := netguard.ParseCSVList(flags.NetGuardAllowCIDRs)
	allowEndpoints := netguard.ParseCSVList(flags.NetGuardAllowEndpoints)
	return netguard.Init(netguard.InitConfig{
		Enabled:        flags.EnableNetGuard,
		StateFile:      flags.NetGuardStateFile,
		EndpointURL:    flags.Endpoint,
		SSHPorts:       sshPorts,
		AllowCIDRs:     allowCIDRs,
		AllowEndpoints: allowEndpoints,
		LocalHourlyGiB: flags.NetGuardLocalHourlyGiB,
		LocalDailyGiB:  flags.NetGuardLocalDailyGiB,
	})
}

func loadConfiguration(cmd *cobra.Command) error {
	configFile := flags.ConfigFile
	if !cmd.Flags().Changed("config") {
		if envConfigFile := os.Getenv("AGENT_CONFIG_FILE"); envConfigFile != "" {
			configFile = envConfigFile
		}
	}

	var fileConfig pkg_flags.Config
	if configFile != "" {
		bytes, err := os.ReadFile(configFile)
		if err != nil {
			return fmt.Errorf("failed to read config file: %w", err)
		}
		if err := json.Unmarshal(bytes, &fileConfig); err != nil {
			return fmt.Errorf("failed to parse config file: %w", err)
		}
	}

	applyPrecedence(cmd, &fileConfig)
	return nil
}

func applyPrecedence(cmd *cobra.Command, fileCfg *pkg_flags.Config) {
	valFlags := reflect.ValueOf(flags).Elem()
	valFile := reflect.ValueOf(fileCfg).Elem()
	typ := valFlags.Type()

	for i := 0; i < valFlags.NumField(); i++ {
		field := valFlags.Field(i)
		fileField := valFile.Field(i)
		fieldType := typ.Field(i)

		flagTag := fieldType.Tag.Get("flag")
		envTag := fieldType.Tag.Get("env")

		// 1. 命令行参数优先级最高：若显式传入，则绝对不被环境变量或配置文件覆盖
		if flagTag != "" && (cmd.Flags().Changed(flagTag) || cmd.PersistentFlags().Changed(flagTag)) {
			continue
		}

		// 2. 环境变量优先级次之：若定义了环境变量，则覆盖配置文件及默认值
		if envTag != "" {
			envVal := os.Getenv(envTag)
			if envVal != "" {
				setFieldFromString(field, envVal)
				continue
			}
		}

		// 3. 配置文件优先级再次：若配置文件中存在非零值，则载入
		if !fileField.IsZero() {
			field.Set(fileField)
		}

		// 4. 其余情况保留默认值
	}
}

func setFieldFromString(field reflect.Value, val string) {
	switch field.Kind() {
	case reflect.String:
		field.SetString(val)
	case reflect.Bool:
		if strings.EqualFold(val, "true") || val == "1" {
			field.SetBool(true)
		} else if strings.EqualFold(val, "false") || val == "0" {
			field.SetBool(false)
		}
	case reflect.Int:
		if intVal, err := strconv.Atoi(val); err == nil {
			field.SetInt(int64(intVal))
		}
	case reflect.Uint64:
		if uVal, err := strconv.ParseUint(val, 10, 64); err == nil {
			field.SetUint(uVal)
		}
	case reflect.Float64:
		if floatVal, err := strconv.ParseFloat(val, 64); err == nil {
			field.SetFloat(floatVal)
		}
	}
}
