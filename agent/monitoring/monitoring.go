package monitoring

import (
	"encoding/json"
	"fmt"
	"log"
	"time"

	pkg_flags "github.com/dengyie/mangohub/agent/cmd/flags"
	unit "github.com/dengyie/mangohub/agent/monitoring/unit"
	"github.com/dengyie/mangohub/agent/netguard"
	v2 "github.com/dengyie/mangohub/protocol/v2"
)

var flags = pkg_flags.GlobalConfig

type report struct {
	CPU    cpuReport         `json:"cpu"`
	Ram    usageReport       `json:"ram"`
	Swap   usageReport       `json:"swap"`
	Load   loadReport        `json:"load"`
	Disk   usageReport       `json:"disk"`
	DiskIO []unit.DiskIOStat `json:"disk_io,omitempty"`
	Mining *unit.MinerStat   `json:"mining,omitempty"`
	// Governor 是 power_governor 自适应功率档位,刻意放在报告顶层而不是 mining 内:
	// pause 档会停掉矿工服务、mining 整体缺失,档位必须独立存活才能被面板看到。
	Governor    *unit.GovernorStat `json:"governor,omitempty"`
	NetGuard    *v2.NetGuardReport `json:"net_guard,omitempty"`
	Network     networkReport      `json:"network"`
	Connections connectionsReport  `json:"connections"`
	GPU         interface{}        `json:"gpu,omitempty"`
	Uptime      uint64             `json:"uptime"`
	Process     int                `json:"process"`
	Message     string             `json:"message"`
}

type cpuReport struct {
	Usage float64 `json:"usage"`
}

type usageReport struct {
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
}

type loadReport struct {
	Load1  float64 `json:"load1"`
	Load5  float64 `json:"load5"`
	Load15 float64 `json:"load15"`
}

type networkReport struct {
	Up        uint64 `json:"up"`
	Down      uint64 `json:"down"`
	TotalUp   uint64 `json:"totalUp"`
	TotalDown uint64 `json:"totalDown"`
}

type connectionsReport struct {
	TCP int `json:"tcp"`
	UDP int `json:"udp"`
}

type gpuModelsReport struct {
	Models []string `json:"models"`
}

type gpuReport struct {
	Count        int               `json:"count"`
	AverageUsage float64           `json:"average_usage"`
	DetailedInfo []gpuDeviceReport `json:"detailed_info"`
}

type gpuDeviceReport struct {
	Name        string  `json:"name"`
	MemoryTotal uint64  `json:"memory_total"`
	MemoryUsed  uint64  `json:"memory_used"`
	Utilization float64 `json:"utilization"`
	Temperature uint64  `json:"temperature"`
}

// StartGovernorCollector 启动独立的自适应功率档位采集(不依赖 --miner-api-url)。
// 由 agent 启动阶段调用;非 Windows 且未配置 AGENT_GOVERNOR_STATE 时为空操作。
func StartGovernorCollector() { unit.StartGovernorCollector() }

func GenerateReport() []byte {
	message := ""
	data := report{}

	cpu := unit.Cpu()
	cpuUsage := cpu.CPUUsage
	if cpuUsage <= 0.001 {
		cpuUsage = 0.001
	}
	data.CPU = cpuReport{Usage: cpuUsage}

	ram := unit.Ram()
	data.Ram = usageReport{Total: ram.Total, Used: ram.Used}

	swap := unit.Swap()
	data.Swap = usageReport{Total: swap.Total, Used: swap.Used}
	load := unit.Load()
	data.Load = loadReport{Load1: load.Load1, Load5: load.Load5, Load15: load.Load15}

	disk := unit.Disk()
	data.Disk = usageReport{Total: disk.Total, Used: disk.Used}

	data.DiskIO = unit.DiskIO()

	// 矿工状态：配置了 AGENT_MINER_API_URL 才采集（未配置时 Miner 返回 nil，不上报该字段）
	data.Mining = unit.Miner()
	// 挡位只依赖本机 state.json,与矿工 API 死活无关,单独上报(协议 Report.governor 顶层字段)
	data.Governor = unit.Governor()

	totalUp, totalDown, networkUp, networkDown, err := unit.NetworkSpeed()
	if err != nil {
		message += fmt.Sprintf("failed to get network speed: %v\n", err)
	}
	data.Network = networkReport{Up: networkUp, Down: networkDown, TotalUp: totalUp, TotalDown: totalDown}
	netguard.ObserveTraffic(time.Now().UTC(), totalUp, totalDown, networkUp, networkDown)
	data.NetGuard = netguard.Snapshot()

	tcpCount, udpCount, err := unit.ConnectionsCount()
	if err != nil {
		message += fmt.Sprintf("failed to get connections: %v\n", err)
	}
	data.Connections = connectionsReport{TCP: tcpCount, UDP: udpCount}

	uptime, err := unit.Uptime()
	if err != nil {
		message += fmt.Sprintf("failed to get uptime: %v\n", err)
	}
	data.Uptime = uptime

	data.Process = unit.ProcessCount()

	// GPU监控 - 根据标志决定详细程度
	if flags.EnableGPU {
		// 详细GPU监控模式
		gpuInfo, err := unit.GetDetailedGPUInfo()
		if err != nil {
			message += fmt.Sprintf("failed to get detailed GPU info: %v\n", err)
			// 降级到基础GPU信息
			gpuNames, nameErr := unit.GetDetailedGPUHost()
			if nameErr == nil && len(gpuNames) > 0 {
				data.GPU = gpuModelsReport{Models: gpuNames}
			}
		} else if len(gpuInfo) > 0 {
			// 成功获取详细信息
			gpuData := make([]gpuDeviceReport, len(gpuInfo))
			totalGPUUsage := 0.0

			for i, info := range gpuInfo {
				gpuData[i] = gpuDeviceReport{
					Name:        info.Name,
					MemoryTotal: info.MemoryTotal,
					MemoryUsed:  info.MemoryUsed,
					Utilization: info.Utilization,
					Temperature: info.Temperature,
				}
				totalGPUUsage += info.Utilization
			}

			avgGPUUsage := totalGPUUsage / float64(len(gpuInfo))
			data.GPU = gpuReport{Count: len(gpuInfo), AverageUsage: avgGPUUsage, DetailedInfo: gpuData}
		}
	}
	// 基础模式下，GPU信息已在basicInfo中处理

	data.Message = message

	s, err := json.Marshal(data)
	if err != nil {
		log.Println("Failed to marshal data:", err)
	}
	return s
}
