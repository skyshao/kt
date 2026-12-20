package modules

import (
	"kt/internal/config"
)

// Finding represents one check item conclusion for a host and module.
type Finding struct {
	Module string `json:"module"`
	Host   string `json:"host"`
	Level  string `json:"level"` // ok | warn | fail | info
	Item   string `json:"item"`
	Detail string `json:"detail"`
}

// TimeInfo summarizes host NTP facts for the Markdown report overview table.
type TimeInfo struct {
	Timezone string
	Family   string
	Service  string
	Synced   string
	Offset   string
	Conf     string
}

// RuntimeInfo summarizes host container runtime facts for the Markdown report overview table.
type RuntimeInfo struct {
	cgroup         string
	Containerd     string
	ContainerdMaj  string
	SystemdCgroup  string
	CRIStyle       string
	Docker         string
	DockerCgroup   string
}

// PortsInfo summarizes host port/firewall facts for the Markdown report overview table.
type PortsInfo struct {
	Conflict  string
	Firewall  string
	FWPorts   string
	PortRange string
}

// LBInfo summarizes host LB runtime/VIP status facts.
type LBInfo struct {
	Runtime    string
	HAProxy    string
	Keepalived string
	VIPs       string
	Drain      string
}

// HostReport aggregates all check findings and summaries for a single host.
type HostReport struct {
	Name        string
	Addr        string
	Findings    []Finding
	TimeInfo    TimeInfo
	RuntimeInfo RuntimeInfo
	PortsInfo   PortsInfo
	LBInfo      LBInfo
	Sections    map[string]map[string]string
	Err         error
}

// ModuleMeta describes a built-in or custom check/apply module shown by ./kt list.
type ModuleMeta struct {
	Name    string
	Title   string
	Summary string
	Check   bool
	Apply   bool
	Default bool
	Risk    string
	Custom  bool
}

// BuiltinModules returns metadata for built-in check and apply modules.
func BuiltinModules() []ModuleMeta {
	return []ModuleMeta{
		{
			Name:    "time",
			Title:   "时区与时间同步",
			Summary: "校验时区、NTP 服务（chrony / ntpd / systemd-timesyncd）同步状态与偏移；支持按实现下发配置",
			Check:   true,
			Apply:   true,
			Default: true,
			Risk:    "low",
		},
		{
			Name:    "runtime",
			Title:   "容器运行时",
			Summary: "检查并按版本配置 containerd（1.x / 2.x 独立模板 + certs.d）与 docker（daemon.json 合并更新）",
			Check:   true,
			Apply:   true,
			Default: true,
			Risk:    "medium",
		},
		{
			Name:    "ports",
			Title:   "端口占用与冲突",
			Summary: "检查 K8s TCP/UDP 端口占用（带白名单与进程名）、NodePort 与本地端口范围冲突、防火墙状态",
			Check:   true,
			Apply:   false,
			Default: true,
			Risk:    "low",
		},
		{
			Name:    "lb",
			Title:   "高可用负载均衡",
			Summary: "检查并部署脱离 K8s 的容器化 HAProxy + Keepalived 单播 VRRP 高可用 LB（默认 16443，支持 L4/L7 与多 VIP）",
			Check:   true,
			Apply:   true,
			Default: false,
			Risk:    "medium",
		},
	}
}

// CustomProbeSpec lets custom/checks/*.yml inject probe commands into the single merged host check.
type CustomProbeSpec struct {
	Name       string
	Title      string
	MatchHost  func(h config.Host) bool
	ProbeCmd   string
	Evaluate   func(h config.Host, rawSection string, kv map[string]string) []Finding
}
