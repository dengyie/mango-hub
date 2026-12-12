package v2

import (
	"encoding/json"
	"time"
)

const (
	Version                    = "2.0"
	MethodAgentReport          = "agent.report"
	MethodAgentBasicInfo       = "agent.basicInfo"
	MethodAgentPingResult      = "agent.pingResult"
	MethodAgentTaskResult      = "agent.taskResult"
	MethodAgentExec            = "agent.exec"
	MethodAgentMiningControl   = "agent.mining.control"
	MethodAgentPing            = "agent.ping"
	MethodAgentMessage         = "agent.message"
	MethodAgentEvent           = "agent.event"
	MethodAgentTerminal        = "agent.terminal.request"
	MethodAgentPull            = "agent.pull"
	MethodAgentFile            = "agent.file"
	MethodAgentFileResult      = "agent.file.result"
	MethodAgentSSHAuthorize    = "agent.ssh.authorize"
	MethodAgentSSHRevoke       = "agent.ssh.revoke"
	MethodAgentSSHTicketResult = "agent.ssh.ticketResult"
	MethodAgentNetGuardControl = "agent.netguard.control"
	MethodAgentNetGuardSync    = "agent.netguard.sync"
	MethodAgentNetGuardResult  = "agent.netguard.result"
)

// NetGuardReport 描述节点当前网络熔断/隔离守护状态。
type NetGuardReport struct {
	Available      bool       `json:"available"`
	Backend        string     `json:"backend,omitempty"`
	Isolated       bool       `json:"isolated"`
	Mode           string     `json:"mode,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	TriggeredBy    string     `json:"triggered_by,omitempty"`
	IsolatedAt     *time.Time `json:"isolated_at,omitempty"`
	AutoReleaseAt  *time.Time `json:"auto_release_at,omitempty"`
	DroppedPackets uint64     `json:"dropped_packets,omitempty"`
	DroppedBytes   uint64     `json:"dropped_bytes,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
}

// NetGuardControlParams 为 Hub 下发给 Agent 的即时隔离/解除/状态控制参数。
type NetGuardControlParams struct {
	RequestID          string   `json:"request_id"`
	Action             string   `json:"action"` // "isolate" | "release" | "status"
	Mode               string   `json:"mode,omitempty"`
	Reason             string   `json:"reason,omitempty"`
	TriggeredBy        string   `json:"triggered_by,omitempty"` // "hub_auto" | "hub_manual"
	AutoReleaseSeconds int64    `json:"auto_release_seconds,omitempty"`
	SSHPorts           []int    `json:"ssh_ports,omitempty"`
	AllowCIDRs         []string `json:"allow_cidrs,omitempty"`
	AllowEndpoints     []string `json:"allow_endpoints,omitempty"`
}

// NetGuardSyncParams 为 Hub 下发给 Agent 的本地断网兜底策略快照。
type NetGuardSyncParams struct {
	Enabled            bool     `json:"enabled"`
	LocalFailsafe      bool     `json:"local_failsafe"`
	Mode               string   `json:"mode,omitempty"`
	Direction          string   `json:"direction,omitempty"`
	MonthlyLimitBytes  int64    `json:"monthly_limit_bytes,omitempty"`
	MonthlyCutoffPct   float64  `json:"monthly_cutoff_pct,omitempty"`
	QuotaBypassUntil   int64    `json:"quota_bypass_until,omitempty"`
	Window10mBytes     int64    `json:"window_10m_bytes,omitempty"`
	Window1hBytes      int64    `json:"window_1h_bytes,omitempty"`
	Window24hBytes     int64    `json:"window_24h_bytes,omitempty"`
	SustainedRateBps   int64    `json:"sustained_rate_bps,omitempty"`
	SustainedMinutes   int      `json:"sustained_minutes,omitempty"`
	AutoReleaseSeconds int64    `json:"auto_release_seconds,omitempty"`
	SSHPorts           []int    `json:"ssh_ports,omitempty"`
	AllowCIDRs         []string `json:"allow_cidrs,omitempty"`
	AllowEndpoints     []string `json:"allow_endpoints,omitempty"`
}

// NetGuardResultParams 为 Agent 向 Hub 上报的隔离/解除执行回执或本地自触发事件。
type NetGuardResultParams struct {
	RequestID string         `json:"request_id"`
	Action    string         `json:"action"`
	Success   bool           `json:"success"`
	Error     string         `json:"error,omitempty"`
	State     NetGuardReport `json:"state"`
	Timestamp time.Time      `json:"timestamp"`
}

type SSHAuthorizeParams struct {
	TicketID   string    `json:"ticket_id"`
	PublicKey  string    `json:"public_key"`
	TargetUser string    `json:"target_user,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	SourceUUID string    `json:"source_uuid,omitempty"`
}

type SSHRevokeParams struct {
	TicketID string `json:"ticket_id"`
}

type SSHTicketResultParams struct {
	TicketID string `json:"ticket_id"`
	Success  bool   `json:"success"`
	Error    string `json:"error,omitempty"`
}

type Request struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
	ID      any    `json:"id,omitempty"`
}

type Response struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *RPCError `json:"error,omitempty"`
}

type Event struct {
	ID        string    `json:"id"`
	Method    string    `json:"method"`
	Params    any       `json:"params,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type ReportParams struct {
	Report      Report   `json:"report"`
	AckEventIDs []string `json:"ack_event_ids,omitempty"`
}

type Message struct {
	Type      string `json:"type"`
	Content   string `json:"content"`
	Sender    string `json:"sender"`
	Timestamp int64  `json:"timestamp"`
}

type IPAddress struct {
	Ipv4 string `json:"ipv4"`
	Ipv6 string `json:"ipv6"`
}

type Report struct {
	UUID        string            `json:"uuid,omitempty"`
	CPU         CPUReport         `json:"cpu"`
	Ram         RamReport         `json:"ram"`
	Swap        RamReport         `json:"swap"`
	Load        LoadReport        `json:"load"`
	Disk        DiskReport        `json:"disk"`
	Network     NetworkReport     `json:"network"`
	Connections ConnectionsReport `json:"connections"`
	GPU         *GPUDetailReport  `json:"gpu,omitempty"`
	Mining      *MiningReport     `json:"mining,omitempty"`
	// Governor 是 power_governor 自适应功率档位。刻意独立于 Mining:调节器进
	// pause 档会停掉矿工服务,mining 整体缺失,若档位嵌在 mining 里就会在
	// 最该显示「暂停(让卡)」的时刻从面板消失。
	Governor  *GovernorReport `json:"governor,omitempty"`
	NetGuard  *NetGuardReport `json:"net_guard,omitempty"`
	DiskIO    []DiskIOReport  `json:"disk_io,omitempty"`
	Uptime    int64           `json:"uptime"`
	Process   int             `json:"process"`
	Message   string          `json:"message"`
	Method    string          `json:"method,omitempty"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type CPUReport struct {
	Name  string  `json:"name,omitempty"`
	Cores int     `json:"cores,omitempty"`
	Arch  string  `json:"arch,omitempty"`
	Usage float64 `json:"usage,omitempty"`
}

type GPUDetailReport struct {
	Count        int             `json:"count"`
	AverageUsage float64         `json:"average_usage"`
	DetailedInfo []GPUDeviceInfo `json:"detailed_info"`
}

type GPUDeviceInfo struct {
	Name        string  `json:"name"`
	MemoryTotal int64   `json:"memory_total"`
	MemoryUsed  int64   `json:"memory_used"`
	Utilization float64 `json:"utilization"`
	Temperature int     `json:"temperature"`
}

type RamReport struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
}

type LoadReport struct {
	Load1  float64 `json:"load1"`
	Load5  float64 `json:"load5"`
	Load15 float64 `json:"load15"`
}

type DiskReport struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
}

type NetworkReport struct {
	Up        int64 `json:"up"`
	Down      int64 `json:"down"`
	TotalUp   int64 `json:"totalUp"`
	TotalDown int64 `json:"totalDown"`
}

type ConnectionsReport struct {
	TCP int `json:"tcp"`
	UDP int `json:"udp"`
}

// MiningReport 矿工状态快照（SRBMiner /api/v2/status 归一化）。
// 各 hashrate 单位 H/s，power 单位 W。缺失时整个对象省略。
type MiningReport struct {
	Algorithm     string  `json:"algorithm"`
	Pool          string  `json:"pool"`
	Wallet        string  `json:"wallet"`
	Hashrate1Min  float64 `json:"hashrate_1min"`
	Hashrate1Hr   float64 `json:"hashrate_1hr"`
	PowerW        float64 `json:"power_w"`
	Temperature   float64 `json:"temperature"`
	FanPercent    float64 `json:"fan_percent"`
	SharesTotal   int64   `json:"shares_total"`
	SharesValid   int64   `json:"shares_valid"`
	SharesStale   int64   `json:"shares_stale"`
	SharesInvalid int64   `json:"shares_invalid"`
	HwErrors      int64   `json:"hw_errors"`
	PoolLatency   int64   `json:"pool_latency"`
	// Governor 是**过渡期兼容路径**:2026-11-27 起 agent 把档位提升到 Report 顶层
	// (pause 档停矿工时 mining 缺失会连档位一起丢掉)。这里保留解析只为滚动升级
	// 期间旧 agent 仍能被识别;两端都升到新版本后可删除。
	Governor *GovernorReport `json:"governor,omitempty"`
}

// GovernorReport 自适应功率档位快照(与 agent monitoring.GovernorStat 同构)。
type GovernorReport struct {
	Tier        string  `json:"tier"` // full | eco | pause
	IdleSec     int64   `json:"idle_sec"`
	GpuPct      float64 `json:"gpu_pct"`
	PausedByGov bool    `json:"paused_by_gov"`
}

// DiskIOReport 单块磁盘的 IO 速率（字节/秒、次/秒）
type DiskIOReport struct {
	Device     string  `json:"device"`
	Mountpoint string  `json:"mountpoint"`
	ReadBytes  float64 `json:"read_bytes"`
	WriteBytes float64 `json:"write_bytes"`
	ReadIOPS   float64 `json:"read_iops"`
	WriteIOPS  float64 `json:"write_iops"`
}

type BasicInfoParams struct {
	Info map[string]interface{} `json:"info"`
}

type PingResultParams struct {
	TaskID     uint      `json:"task_id"`
	PingType   string    `json:"ping_type"`
	Value      int       `json:"value"`
	FinishedAt time.Time `json:"finished_at"`
}

type TaskResultParams struct {
	TaskID     string    `json:"task_id"`
	Result     string    `json:"result"`
	ExitCode   int       `json:"exit_code"`
	FinishedAt time.Time `json:"finished_at"`
}

type PullParams struct {
	Capabilities []string `json:"capabilities,omitempty"`
	AckEventIDs  []string `json:"ack_event_ids,omitempty"`
	LastEventID  string   `json:"last_event_id,omitempty"`
}

type ExecParams struct {
	TaskID  string `json:"task_id"`
	Command string `json:"command"`
}

type MiningControlParams struct {
	TaskID string `json:"task_id"`
	Action string `json:"action"` // "start" | "stop"
}

type PingParams struct {
	TaskID uint   `json:"ping_task_id"`
	Type   string `json:"ping_type"`
	Target string `json:"ping_target"`
}

type MessageParams struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type EventParams struct {
	Type string `json:"type"`
	Data any    `json:"data,omitempty"`
}

type TerminalRequestParams struct {
	RequestID string `json:"request_id"`
}

// FileOperation is metadata-only. File contents travel through the dedicated
// HTTP transfer endpoint rather than through JSON-RPC.
type FileOperation struct {
	UUID      string         `json:"uuid"`
	RequestID string         `json:"request_id"`
	Op        string         `json:"op"`
	Args      map[string]any `json:"args,omitempty"`
}

type FileResult struct {
	UUID      string          `json:"uuid"`
	RequestID string          `json:"request_id"`
	OK        bool            `json:"ok"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
}

func Success(id any, result any) Response {
	return Response{JSONRPC: Version, ID: id, Result: result}
}

func Error(id any, code int, message string, data any) Response {
	return Response{JSONRPC: Version, ID: id, Error: &RPCError{Code: code, Message: message, Data: data}}
}

type EventResult struct {
	Status string  `json:"status,omitempty"`
	Events []Event `json:"events,omitempty"`
}

func NewNotification(method string, params interface{}) []byte {
	payload, _ := json.Marshal(Request{JSONRPC: Version, Method: method, Params: params})
	return payload
}

func NewRequest(id interface{}, method string, params interface{}) []byte {
	payload, _ := json.Marshal(Request{JSONRPC: Version, Method: method, Params: params, ID: id})
	return payload
}

func BuildReportPayload(report []byte) []byte {
	return NewNotification(MethodAgentReport, reportParams{Report: json.RawMessage(report)})
}

func BuildReportRequest(id interface{}, report []byte, ackEventIDs []string) []byte {
	return NewRequest(id, MethodAgentReport, reportParams{Report: json.RawMessage(report), AckEventIDs: ackEventIDs})
}

func BuildBasicInfoPayload(info map[string]interface{}) []byte {
	return NewNotification(MethodAgentBasicInfo, map[string]interface{}{"info": info})
}

type reportParams struct {
	Report      json.RawMessage `json:"report"`
	AckEventIDs []string        `json:"ack_event_ids,omitempty"`
}

func BuildPingResultPayload(taskID uint, pingType string, value int, finishedAt time.Time) interface{} {
	return Request{
		JSONRPC: Version,
		Method:  MethodAgentPingResult,
		Params: map[string]interface{}{
			"task_id":     taskID,
			"ping_type":   pingType,
			"value":       value,
			"finished_at": finishedAt.Format(time.RFC3339Nano),
		},
	}
}

func BindParams(raw interface{}, target interface{}) error {
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, target)
}

func BindResult(raw interface{}, target interface{}) error {
	return BindParams(raw, target)
}
