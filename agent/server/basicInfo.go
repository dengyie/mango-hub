package server

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/dengyie/mangohub/agent/dnsresolver"
	monitoring "github.com/dengyie/mangohub/agent/monitoring/unit"
	"github.com/dengyie/mangohub/agent/netguard"
	"github.com/dengyie/mangohub/agent/protocol/transport"
	"github.com/dengyie/mangohub/agent/update"
	v2 "github.com/dengyie/mangohub/protocol/v2"

	pkg_flags "github.com/dengyie/mangohub/agent/cmd/flags"
)

var flags = pkg_flags.GlobalConfig

func DoUploadBasicInfoWorks() {
	interval := time.Duration(flags.InfoReportInterval) * time.Minute
	if interval <= 0 {
		// A zero/negative config would panic time.NewTicker and take the whole
		// agent down at startup; fall back to the 5-minute default.
		log.Printf("info-report-interval %d is invalid, falling back to 5 minutes", flags.InfoReportInterval)
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	for range ticker.C {
		err := uploadBasicInfo()
		if err != nil {
			log.Println("Error uploading basic info:", err)
		}
	}
}
func UpdateBasicInfo() {
	err := uploadBasicInfo()
	if err != nil {
		log.Println("Error uploading basic info:", err)
	} else {
		log.Println("Basic info uploaded successfully")
	}
}
func uploadBasicInfo() error {
	cpu := monitoring.CpuStaticInfo()

	osname := monitoring.OSName()
	kernelVersion := monitoring.KernelVersion()
	ipv4, ipv6, _ := monitoring.GetIPAddress()

	data := map[string]interface{}{
		"cpu_name":            cpu.CPUName,
		"cpu_cores":           cpu.CPUCores,
		"cpu_physical_cores":  cpu.CPUPhysicalCores,
		"arch":                cpu.CPUArchitecture,
		"os":                  osname,
		"kernel_version":      kernelVersion,
		"ipv4":                ipv4,
		"ipv6":                ipv6,
		"mem_total":           monitoring.Ram().Total,
		"swap_total":          monitoring.Swap().Total,
		"disk_total":          monitoring.Disk().Total,
		"gpu_name":            monitoring.GpuName(),
		"virtualization":      monitoring.Virtualized(),
		"version":             update.CurrentVersion,
		"miner_configured":    MinerConfigured(),
		"miner_controllable":  MinerControllable(),
		"net_guard_available": netguard.Available(),
		"net_guard_backend":   netguard.Backend(),
	}

	return tryUploadData(data)
}

func tryUploadData(data map[string]interface{}) error {
	return tryUploadDataWithProtocol(data)
}

func tryUploadDataWithProtocol(data map[string]interface{}) error {
	endpoint := strings.TrimSuffix(flags.Endpoint, "/") + "/api/clients/v2/rpc?token=" + flags.Token
	payload := v2.BuildBasicInfoPayload(data)
	body := payload
	compressed := false
	if !flags.DisableCompression {
		if gz, err := transport.GzipBytes(payload); err == nil {
			body = gz
			compressed = true
		}
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return redactTokenErr(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}

	client := dnsresolver.GetHTTPClientWithPreference(30*time.Second, flags.PreferIPVersion)

	resp, err := client.Do(req)
	if err != nil {
		return redactTokenErr(err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	message := string(respBody)

	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: message}
	}
	if len(bytes.TrimSpace(respBody)) > 0 {
		if _, err := parseV2Response(respBody); err != nil {
			return err
		}
	}

	return nil
}
