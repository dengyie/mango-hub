package models

import "time"

// TrafficGuardPolicy 定义单个节点的异常流量检测与自动断网策略，并持久化告警与隔离运行时状态。
type TrafficGuardPolicy struct {
	Client              string     `json:"client" gorm:"column:client;type:varchar(36);primaryKey;not null;constraint:OnDelete:CASCADE,OnUpdate:CASCADE;foreignKey:client;references:UUID"`
	UseGlobalDefaults   bool       `json:"use_global_defaults" gorm:"column:use_global_defaults;default:false"`
	Enabled             bool       `json:"enabled" gorm:"column:enabled;default:true"`
	Mode                string     `json:"mode" gorm:"column:mode;type:varchar(20);default:'alert_only'"` // alert_only | quarantine | drop_all
	LocalFailsafe       bool       `json:"local_failsafe" gorm:"column:local_failsafe;default:false"`
	Direction           string     `json:"direction" gorm:"column:direction;type:varchar(10);default:''"` // 空串=继承 Client.TrafficLimitType
	MonthlyWarnPct      float64    `json:"monthly_warn_pct" gorm:"column:monthly_warn_pct;default:70"`
	MonthlyCriticalPct  float64    `json:"monthly_critical_pct" gorm:"column:monthly_critical_pct;default:85"`
	MonthlyCutoffPct    float64    `json:"monthly_cutoff_pct" gorm:"column:monthly_cutoff_pct;default:95"`
	ProjectionWarnRatio float64    `json:"projection_warn_ratio" gorm:"column:projection_warn_ratio;default:1.0"`
	Window10mBytes      int64      `json:"window_10m_bytes" gorm:"column:window_10m_bytes;type:bigint;default:0"`
	Window1hBytes       int64      `json:"window_1h_bytes" gorm:"column:window_1h_bytes;type:bigint;default:0"`
	Window24hBytes      int64      `json:"window_24h_bytes" gorm:"column:window_24h_bytes;type:bigint;default:0"`
	SustainedRateBps    int64      `json:"sustained_rate_bps" gorm:"column:sustained_rate_bps;type:bigint;default:0"`
	SustainedMinutes    int        `json:"sustained_minutes" gorm:"column:sustained_minutes;default:5"`
	AutoReleaseSeconds  int64      `json:"auto_release_seconds" gorm:"column:auto_release_seconds;type:bigint;default:0"`
	SSHPorts            string     `json:"ssh_ports" gorm:"column:ssh_ports;type:text"`
	AllowCIDRs          string     `json:"allow_cidrs" gorm:"column:allow_cidrs;type:text"`
	AllowEndpoints      string     `json:"allow_endpoints" gorm:"column:allow_endpoints;type:text"`
	CutoffWebhookURL    string     `json:"cutoff_webhook_url" gorm:"column:cutoff_webhook_url;type:text"`
	CooldownMinutes     int        `json:"cooldown_minutes" gorm:"column:cooldown_minutes;default:30"`
	Isolated            bool       `json:"isolated" gorm:"column:isolated;default:false"`
	IsolatedMode        string     `json:"isolated_mode" gorm:"column:isolated_mode;type:varchar(20)"`
	IsolatedReason      string     `json:"isolated_reason" gorm:"column:isolated_reason;type:text"`
	IsolatedAt          *time.Time `json:"isolated_at" gorm:"column:isolated_at"`
	AutoReleaseAt       *time.Time `json:"auto_release_at" gorm:"column:auto_release_at"`
	QuotaBypassUntil    *time.Time `json:"quota_bypass_until" gorm:"column:quota_bypass_until"`
	LastMonthlyStep     int        `json:"last_monthly_step" gorm:"column:last_monthly_step;default:0"`
	LastAlertAt         *time.Time `json:"last_alert_at" gorm:"column:last_alert_at"`
	LastAlertKey        string     `json:"last_alert_key" gorm:"column:last_alert_key;type:varchar(255)"`
	UpdatedAt           time.Time  `json:"updated_at" gorm:"column:updated_at"`
}

// TrafficGuardEvent 记录流量异常告警、断网熔断执行、解除与恢复事件。
type TrafficGuardEvent struct {
	ID         uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	Client     string    `json:"client" gorm:"type:varchar(36);index;not null"`
	ClientName string    `json:"client_name" gorm:"type:varchar(100)"`
	EventType  string    `json:"event_type" gorm:"type:varchar(40);index;not null"`
	Severity   string    `json:"severity" gorm:"type:varchar(16);index;not null"` // info | warn | critical
	Rule       string    `json:"rule" gorm:"type:varchar(64)"`
	Message    string    `json:"message" gorm:"type:text"`
	Details    string    `json:"details" gorm:"type:longtext"`
	CreatedAt  time.Time `json:"created_at" gorm:"index"`
}
