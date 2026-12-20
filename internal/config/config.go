package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// RegistryEntry mirrors runtime_registries items in 20-runtime.yml.
type RegistryEntry struct {
	Host       string `yaml:"host"`
	Scheme     string `yaml:"scheme"`
	SkipVerify bool   `yaml:"skip_verify"`
	TLSMode    string `yaml:"tls_mode"`
	CAFile     string `yaml:"ca_file"`
	ClientCert string `yaml:"client_cert"`
	ClientKey  string `yaml:"client_key"`
	Username   string `yaml:"username"`
	Password   string `yaml:"password"`
	UseVault   *bool  `yaml:"use_vault"`
}

// PortRule mirrors ports_required / ports_extra entries in 30-ports.yml.
type PortRule struct {
	Port  any    `yaml:"port"`
	Proto string `yaml:"proto"`
	Scope string `yaml:"scope"`
	Comp  string `yaml:"comp"`
}

// LBVIPConfig describes one virtual IP entry in lb_vips.
type LBVIPConfig struct {
	Name         string `yaml:"name"`
	Address      string `yaml:"address"`
	Prefix       int    `yaml:"prefix"`
	Interface    string `yaml:"interface"`
	VRID         int    `yaml:"vrid"`
	AuthPass     string `yaml:"auth_pass"`
	TrackHAProxy *bool  `yaml:"track_haproxy"`
}

// EffectiveLBVIP is a normalized VIP definition resolved from lb_vip and lb_vips.
type EffectiveLBVIP struct {
	Name         string
	Address      string
	Prefix       int
	Interface    string
	VRID         int
	AuthPass     string
	TrackHAProxy bool
}

// LBL4Service describes one Layer-4 TCP load-balancing service.
type LBL4Service struct {
	Name          string   `yaml:"name"`
	VIP           string   `yaml:"vip"`
	ListenPort    int      `yaml:"listen_port"`
	Balance       string   `yaml:"balance"`
	Backends      []string `yaml:"backends"`
	BackendsGroup string   `yaml:"backends_group"`
	BackendPort   int      `yaml:"backend_port"`
	Check         string   `yaml:"check"`
	CheckPath     string   `yaml:"check_path"`
	ProxyProtocol bool     `yaml:"proxy_protocol"`
	TimeoutClient string   `yaml:"timeout_client"`
	TimeoutServer string   `yaml:"timeout_server"`
}

// LBL7TLSConfig configures TLS termination certificates for an L7 HTTPS frontend.
type LBL7TLSConfig struct {
	PEMFile  string `yaml:"pem_file"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// LBL7Route describes one host/path routing rule inside an L7 HTTP/HTTPS service.
type LBL7Route struct {
	Name          string   `yaml:"name"`
	Host          string   `yaml:"host"`
	PathPrefix    string   `yaml:"path_prefix"`
	Default       bool     `yaml:"default"`
	Balance       string   `yaml:"balance"`
	Backends      []string `yaml:"backends"`
	BackendsGroup string   `yaml:"backends_group"`
	BackendPort   int      `yaml:"backend_port"`
	CheckPath     string   `yaml:"check_path"`
}

// LBL7Service describes one Layer-7 HTTP/HTTPS load-balancing service.
type LBL7Service struct {
	Name          string         `yaml:"name"`
	VIP           string         `yaml:"vip"`
	ListenPort    int            `yaml:"listen_port"`
	HTTPS         bool           `yaml:"https"`
	RedirectHTTPS bool           `yaml:"redirect_https"`
	TLS           *LBL7TLSConfig `yaml:"tls"`
	Routes        []LBL7Route    `yaml:"routes"`
	TimeoutClient string         `yaml:"timeout_client"`
	TimeoutServer string         `yaml:"timeout_server"`
}

// Config unifies all group_vars/all/*.yml files with typed fields and Raw map access.
type Config struct {
	// 00-connection.yml
	PrepMode       string `yaml:"prep_mode"`
	PrepStrict     bool   `yaml:"prep_strict"`
	PrepBackupRoot string `yaml:"prep_backup_root"`
	PrepReportDir  string `yaml:"prep_report_dir"`
	ReportTitle    string `yaml:"report_title"`

	// 10-time.yml
	Timezone              string   `yaml:"timezone"`
	TimeNTPMode           string   `yaml:"time_ntp_mode"`
	TimeNTPUpstreams      []string `yaml:"time_ntp_upstreams"`
	TimeSyncImpl          string   `yaml:"time_sync_impl"`
	TimeNTPFallbackPublic bool     `yaml:"time_ntp_fallback_public"`
	TimeNTPAllowCIDR      string   `yaml:"time_ntp_allow_cidr"`
	TimeMaxOffsetWarnSec  float64  `yaml:"time_max_offset_warn_sec"`
	TimeMaxOffsetSec      float64  `yaml:"time_max_offset_sec"`

	// 20-runtime.yml
	RuntimeType                   string            `yaml:"runtime_type"`
	RuntimeExpectedCgroupDriver   string            `yaml:"runtime_expected_cgroup_driver"`
	RuntimeContainerdConf         string            `yaml:"runtime_containerd_conf"`
	RuntimeContainerdRoot         string            `yaml:"runtime_containerd_root"`
	RuntimeContainerdState        string            `yaml:"runtime_containerd_state"`
	RuntimeCertsDir               string            `yaml:"runtime_certs_dir"`
	RuntimeSandboxImage           string            `yaml:"runtime_sandbox_image"`
	RuntimeMinVersionContainerd   string            `yaml:"runtime_min_version_containerd"`
	RuntimeContainerdTemplates    map[string]string `yaml:"runtime_containerd_templates"`
	RuntimeRegistries             []RegistryEntry   `yaml:"runtime_registries"`
	RuntimeRegistryHost           string            `yaml:"runtime_registry_host"`
	RuntimeRegistryPlainHTTP      bool              `yaml:"runtime_registry_plain_http"`
	RuntimeApplyCertsD            any               `yaml:"runtime_apply_certs_d"`
	RuntimeContainerdEnsureConfig bool              `yaml:"runtime_containerd_ensure_config_path"`
	RuntimeApplyContainerdConfig  bool              `yaml:"runtime_apply_containerd_config"`
	RuntimeApplyDockerConfig      bool              `yaml:"runtime_apply_docker_config"`
	RuntimeDockerDaemonJSON       string            `yaml:"runtime_docker_daemon_json"`
	RuntimeDockerInsecure         []string          `yaml:"runtime_docker_insecure_registries"`
	RuntimeDockerMirrors          []string          `yaml:"runtime_docker_registry_mirrors"`
	RuntimeDockerDataRoot         string            `yaml:"runtime_docker_data_root"`
	RuntimeDockerLogMaxSize       string            `yaml:"runtime_docker_log_max_size"`
	RuntimeDockerLogMaxFile       string            `yaml:"runtime_docker_log_max_file"`

	// 30-ports.yml
	PortsNodeportRange  []int      `yaml:"ports_nodeport_range"`
	PortsCheckFirewall  bool       `yaml:"ports_check_firewall"`
	PortsAllowListening []any      `yaml:"ports_allow_listening"`
	PortsRequired       []PortRule `yaml:"ports_required"`
	PortsExtra          []PortRule `yaml:"ports_extra"`

	// 40-images.yml
	ImagesInsecure            bool   `yaml:"images_insecure"`
	ImagesDefaultOS           string `yaml:"images_default_os"`
	ImagesContainerdNamespace string `yaml:"images_containerd_namespace"`
	ImagesRemoteTmpDir        string `yaml:"images_remote_tmp_dir"`
	ImagesCopyAll             bool   `yaml:"images_copy_all"`
	ImagesCopyConcurrency     int    `yaml:"images_copy_concurrency"`
	ImagesLoadMode            string `yaml:"images_load_mode"`
	ImagesRegistryListen      string `yaml:"images_registry_listen"`
	ImagesRegistryPortRange   string `yaml:"images_registry_port_range"`

	// 50-sync.yml
	SyncTransport       string   `yaml:"sync_transport"`
	SyncEngine          string   `yaml:"sync_engine"`
	SyncForks           int      `yaml:"sync_forks"`
	SyncRetries         int      `yaml:"sync_retries"`
	SyncBwlimit         string   `yaml:"sync_bwlimit"`
	SyncTempDir         string   `yaml:"sync_temp_dir"`
	SyncKeepTemp        bool     `yaml:"sync_keep_temp"`
	SyncCompress        bool     `yaml:"sync_compress"`
	SyncDelete          bool     `yaml:"sync_delete"`
	SyncBackup          bool     `yaml:"sync_backup"`
	SyncSpaceMarginPct  int      `yaml:"sync_space_margin_pct"`
	SyncProbeTimeoutSec int      `yaml:"sync_probe_timeout_sec"`
	SyncExcludes        []string `yaml:"sync_excludes"`

	// 60-disk.yml
	DiskMountDir            string   `yaml:"disk_mount_dir"`
	DiskFS                  string   `yaml:"disk_fs"`
	DiskMountOpts           string   `yaml:"disk_mount_opts"`
	DiskAllowNonempty       bool     `yaml:"disk_allow_nonempty"`
	DiskProtectedMountDirs  []string `yaml:"disk_protected_mount_dirs"`

	// 70-exec.yml
	ExecDefaultForks        int      `yaml:"exec_default_forks"`
	ExecTimeoutSec          int      `yaml:"exec_timeout_sec"`
	ExecExtraDangerPatterns []string `yaml:"exec_extra_danger_patterns"`
	CpDefaultMode           string   `yaml:"cp_default_mode"`
	CpBackup                bool     `yaml:"cp_backup"`
	FetchFlat               bool     `yaml:"fetch_flat"`

	// 80-lb.yml
	LBEnabled          bool          `yaml:"lb_enabled"`
	LBGroup            string        `yaml:"lb_group"`
	LBRuntime          string        `yaml:"lb_runtime"`
	LBContainerdNS     string        `yaml:"lb_containerd_namespace"`
	LBDataDir          string        `yaml:"lb_data_dir"`
	LBHAProxyImage     string        `yaml:"lb_haproxy_image"`
	LBKeepalivedImage  string        `yaml:"lb_keepalived_image"`
	LBVIP              string        `yaml:"lb_vip"`
	LBVIPPrefix        int           `yaml:"lb_vip_prefix"`
	LBInterface        string        `yaml:"lb_interface"`
	LBVRID             int           `yaml:"lb_vrid"`
	LBAuthPass         string        `yaml:"lb_auth_pass"`
	LBVIPs             []LBVIPConfig `yaml:"lb_vips"`
	LBStatsBind        string        `yaml:"lb_stats_bind"`
	LBStatsPort        int           `yaml:"lb_stats_port"`
	LBBasePriority     int           `yaml:"lb_base_priority"`
	LBPriorityStep     int           `yaml:"lb_priority_step"`
	LBCheckWeight      int           `yaml:"lb_check_weight"`
	LBCheckIntervalSec int           `yaml:"lb_check_interval_sec"`
	LBCheckFall        int           `yaml:"lb_check_fall"`
	LBCheckRise        int           `yaml:"lb_check_rise"`
	LBMaxConn          int           `yaml:"lb_maxconn"`
	LBPreempt          bool          `yaml:"lb_preempt"`
	LBAllowK8sPorts    bool          `yaml:"lb_allow_k8s_ports"`
	LBL4Services       []LBL4Service `yaml:"lb_l4_services"`
	LBL7Services       []LBL7Service `yaml:"lb_l7_services"`

	LoadedFiles []string       `yaml:"-"`
	Raw         map[string]any `yaml:"-"`
}

// DefaultConfig returns built-in defaults matching group_vars/all/*.yml.
func DefaultConfig() *Config {
	return &Config{
		PrepMode:                      "check",
		ReportTitle:                   "K8s 安装前置检查报告",
		Timezone:                      "Asia/Shanghai",
		TimeNTPMode:                   "external",
		TimeSyncImpl:                  "auto",
		TimeMaxOffsetWarnSec:          1,
		TimeMaxOffsetSec:              5,
		RuntimeType:                   "auto",
		RuntimeExpectedCgroupDriver:   "systemd",
		RuntimeContainerdConf:         "/etc/containerd/config.toml",
		RuntimeContainerdRoot:         "/var/lib/containerd",
		RuntimeContainerdState:        "/run/containerd",
		RuntimeCertsDir:               "/etc/containerd/certs.d",
		RuntimeMinVersionContainerd:   "1.6",
		RuntimeContainerdTemplates: map[string]string{
			"1": "containerd-v1.toml.j2",
			"2": "containerd-v2.toml.j2",
		},
		RuntimeRegistryPlainHTTP:      true,
		RuntimeApplyCertsD:            "auto",
		RuntimeContainerdEnsureConfig: true,
		RuntimeDockerDaemonJSON:       "/etc/docker/daemon.json",
		RuntimeDockerLogMaxSize:       "100m",
		RuntimeDockerLogMaxFile:       "3",
		PortsNodeportRange:            []int{30000, 32767},
		PortsCheckFirewall:            true,
		ImagesInsecure:                true,
		ImagesDefaultOS:               "linux",
		ImagesContainerdNamespace:     "k8s.io",
		ImagesRemoteTmpDir:            "/tmp/kt-images",
		ImagesCopyAll:                 true,
		ImagesCopyConcurrency:         4,
		ImagesLoadMode:                "auto",
		ImagesRegistryPortRange:       "18500-18599",
		SyncTransport:                 "auto",
		SyncEngine:                    "auto",
		SyncForks:                     3,
		SyncRetries:                   3,
		SyncSpaceMarginPct:            5,
		SyncProbeTimeoutSec:           2,
		DiskMountDir:                  "/data",
		DiskFS:                        "xfs",
		DiskMountOpts:                 "defaults,nofail",
		DiskProtectedMountDirs:        []string{"/", "/bin", "/boot", "/boot/efi", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/run", "/sbin", "/sys", "/tmp", "/usr", "/var"},
		ExecDefaultForks:              50,
		ExecTimeoutSec:                30,
		LBGroup:                       "k8s_master",
		LBRuntime:                     "auto",
		LBContainerdNS:                "kt-lb",
		LBDataDir:                     "/etc/kt-lb",
		LBHAProxyImage:                "docker.io/library/haproxy:2.9-alpine",
		LBKeepalivedImage:             "docker.io/osixia/keepalived:2.0.20",
		LBVRID:                        51,
		LBAuthPass:                    "ktlb2026",
		LBStatsBind:                   "127.0.0.1",
		LBStatsPort:                   8404,
		LBBasePriority:                120,
		LBPriorityStep:                10,
		LBCheckWeight:                 0,
		LBCheckIntervalSec:            2,
		LBCheckFall:                   2,
		LBCheckRise:                   2,
		LBMaxConn:                     4096,
		Raw:                           make(map[string]any),
	}
}

// LoadConfig reads group_vars/all/*.yml in lexicographical order and validates values.
func LoadConfig(rootDir string) (*Config, error) {
	cfg := DefaultConfig()
	gvDir := filepath.Join(rootDir, "group_vars", "all")
	entries, err := os.ReadDir(gvDir)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read %s: %w", gvDir, err)
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "vault.yml" || strings.HasSuffix(name, ".example") || strings.HasSuffix(name, ".bak") {
			continue
		}
		if strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml") {
			files = append(files, name)
		}
	}
	sort.Strings(files)

	for _, name := range files {
		full := filepath.Join(gvDir, name)
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", full, err)
		}
		var rawMap map[string]any
		if err := yaml.Unmarshal(data, &rawMap); err != nil {
			return nil, fmt.Errorf("parse %s: %w", full, err)
		}
		for k, v := range rawMap {
			cfg.Raw[k] = v
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("decode %s: %w", full, err)
		}
		cfg.LoadedFiles = append(cfg.LoadedFiles, name)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks schema enums and numeric constraints across all loaded YAML files.
func (c *Config) Validate() error {
	if !oneOf(c.TimeNTPMode, "external", "local") {
		return fmt.Errorf("10-time.yml: time_ntp_mode=%q 无效（仅支持 external / local）", c.TimeNTPMode)
	}
	if !oneOf(c.TimeSyncImpl, "auto", "chrony", "ntpd", "timesyncd") {
		return fmt.Errorf("10-time.yml: time_sync_impl=%q 无效（仅支持 auto / chrony / ntpd / timesyncd）", c.TimeSyncImpl)
	}
	if !oneOf(c.ImagesLoadMode, "auto", "registry", "tar") {
		return fmt.Errorf("40-images.yml: images_load_mode=%q 无效（仅支持 auto / registry / tar）", c.ImagesLoadMode)
	}
	if c.ImagesCopyConcurrency <= 0 {
		return fmt.Errorf("40-images.yml: images_copy_concurrency=%d 必须 > 0", c.ImagesCopyConcurrency)
	}
	if c.ImagesRegistryPortRange != "" {
		if err := validatePortRange(c.ImagesRegistryPortRange); err != nil {
			return fmt.Errorf("40-images.yml: images_registry_port_range=%q 无效: %w", c.ImagesRegistryPortRange, err)
		}
	}
	if !oneOf(c.SyncTransport, "auto", "tree", "p2p", "stream", "hub") {
		return fmt.Errorf("50-sync.yml: sync_transport=%q 无效（仅支持 auto / tree / p2p / stream / hub）", c.SyncTransport)
	}
	if !oneOf(c.SyncEngine, "auto", "rsync", "tar") {
		return fmt.Errorf("50-sync.yml: sync_engine=%q 无效（仅支持 auto / rsync / tar）", c.SyncEngine)
	}
	if c.SyncForks <= 0 {
		return fmt.Errorf("50-sync.yml: sync_forks=%d 必须 > 0", c.SyncForks)
	}
	if c.SyncRetries < 0 {
		return fmt.Errorf("50-sync.yml: sync_retries=%d 不能为负", c.SyncRetries)
	}
	if c.SyncProbeTimeoutSec <= 0 {
		return fmt.Errorf("50-sync.yml: sync_probe_timeout_sec=%d 必须 > 0", c.SyncProbeTimeoutSec)
	}
	if !oneOf(c.DiskFS, "xfs", "ext4") {
		return fmt.Errorf("60-disk.yml: disk_fs=%q 无效（仅支持 xfs / ext4）", c.DiskFS)
	}
	if c.ExecDefaultForks <= 0 {
		return fmt.Errorf("70-exec.yml: exec_default_forks=%d 必须 > 0", c.ExecDefaultForks)
	}
	if c.ExecTimeoutSec < 0 {
		return fmt.Errorf("70-exec.yml: exec_timeout_sec=%d 不能为负", c.ExecTimeoutSec)
	}
	if !oneOf(c.LBRuntime, "auto", "containerd", "docker") {
		return fmt.Errorf("80-lb.yml: lb_runtime=%q 无效（仅支持 auto / containerd / docker）", c.LBRuntime)
	}
	if c.LBVRID < 1 || c.LBVRID > 255 {
		return fmt.Errorf("80-lb.yml: lb_vrid=%d 必须在 1-255 之间", c.LBVRID)
	}
	if c.LBVIPPrefix < 0 || c.LBVIPPrefix > 32 {
		return fmt.Errorf("80-lb.yml: lb_vip_prefix=%d 必须在 0-32 之间", c.LBVIPPrefix)
	}
	if c.LBStatsPort < 1 || c.LBStatsPort > 65535 {
		return fmt.Errorf("80-lb.yml: lb_stats_port=%d 必须在 1-65535 之间", c.LBStatsPort)
	}
	if c.LBBasePriority < 1 || c.LBBasePriority > 254 {
		return fmt.Errorf("80-lb.yml: lb_base_priority=%d 必须在 1-254 之间", c.LBBasePriority)
	}
	if c.LBPriorityStep < 1 || c.LBPriorityStep > 50 {
		return fmt.Errorf("80-lb.yml: lb_priority_step=%d 必须在 1-50 之间", c.LBPriorityStep)
	}
	if c.LBCheckIntervalSec < 1 || c.LBCheckFall < 1 || c.LBCheckRise < 1 {
		return fmt.Errorf("80-lb.yml: lb_check_interval_sec/fall/rise 必须 >= 1")
	}
	if c.LBMaxConn < 1 {
		return fmt.Errorf("80-lb.yml: lb_maxconn=%d 必须 >= 1", c.LBMaxConn)
	}
	if err := validateVRRPAuthPass(c.LBAuthPass, "lb_auth_pass"); err != nil {
		return err
	}
	if !c.LBPreempt && c.LBCheckWeight != 0 {
		return fmt.Errorf("80-lb.yml: nopreempt 模式（lb_preempt=false）下 lb_check_weight 必须为 0（非 0 weight 仅降权不会触发 BACKUP 抢占，故障时 VIP 无法切走；置 0 后脚本失败直入 FAULT 立即切主）")
	}
	if c.LBEnabled {
		if err := c.ValidateLB(); err != nil {
			return err
		}
	}
	return nil
}

var (
	lbNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	k8sReservedPorts = map[int]string{
		6443:  "kube-apiserver",
		2379:  "etcd-client",
		2380:  "etcd-peer",
		10250: "kubelet",
		10257: "kube-controller-manager",
		10259: "kube-scheduler",
	}
)

// ResolveLBVIPs normalizes lb_vip (single-VIP default) and lb_vips (multi-VIP extension).
func (c *Config) ResolveLBVIPs() ([]EffectiveLBVIP, error) {
	var out []EffectiveLBVIP
	seenAddr := make(map[string]bool)

	if strings.TrimSpace(c.LBVIP) != "" {
		ip, pfx, err := parseVIPAddr(c.LBVIP, c.LBVIPPrefix)
		if err != nil {
			return nil, fmt.Errorf("80-lb.yml: lb_vip=%q 无效: %w", c.LBVIP, err)
		}
		out = append(out, EffectiveLBVIP{
			Name:         "primary",
			Address:      ip,
			Prefix:       pfx,
			Interface:    strings.TrimSpace(c.LBInterface),
			VRID:         c.LBVRID,
			AuthPass:     c.LBAuthPass,
			TrackHAProxy: true,
		})
		seenAddr[ip] = true
	}

	for i, item := range c.LBVIPs {
		if strings.TrimSpace(item.Address) == "" {
			return nil, fmt.Errorf("80-lb.yml: lb_vips[%d].address 不能为空", i)
		}
		ip, pfx, err := parseVIPAddr(item.Address, item.Prefix)
		if err != nil {
			return nil, fmt.Errorf("80-lb.yml: lb_vips[%d].address=%q 无效: %w", i, item.Address, err)
		}
		if len(c.LBVIPs) > 0 && seenAddr[ip] {
			continue
		}
		if pfx == 0 {
			pfx = c.LBVIPPrefix
		}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = fmt.Sprintf("vip%d", i+1)
		}
		iface := strings.TrimSpace(item.Interface)
		if iface == "" {
			iface = strings.TrimSpace(c.LBInterface)
		}
		vrid := item.VRID
		if vrid == 0 {
			vrid = c.LBVRID + i
		}
		auth := item.AuthPass
		if auth == "" {
			auth = c.LBAuthPass
		}
		track := true
		if item.TrackHAProxy != nil {
			track = *item.TrackHAProxy
		}
		out = append(out, EffectiveLBVIP{
			Name:         name,
			Address:      ip,
			Prefix:       pfx,
			Interface:    iface,
			VRID:         vrid,
			AuthPass:     auth,
			TrackHAProxy: track,
		})
		seenAddr[ip] = true
	}
	return out, nil
}

// ValidateLB performs full validation of VIPs, L4/L7 services, ports, and co-location guardrails.
func (c *Config) ValidateLB() error {
	if strings.TrimSpace(c.LBGroup) == "" {
		return fmt.Errorf("80-lb.yml: lb_group 不能为空")
	}
	if strings.TrimSpace(c.LBContainerdNS) == "" {
		return fmt.Errorf("80-lb.yml: lb_containerd_namespace 不能为空")
	}
	if !strings.HasPrefix(strings.TrimSpace(c.LBDataDir), "/") {
		return fmt.Errorf("80-lb.yml: lb_data_dir=%q 必须是绝对路径", c.LBDataDir)
	}
	if strings.TrimSpace(c.LBHAProxyImage) == "" || strings.TrimSpace(c.LBKeepalivedImage) == "" {
		return fmt.Errorf("80-lb.yml: lb_haproxy_image 与 lb_keepalived_image 不能为空")
	}

	vips, err := c.ResolveLBVIPs()
	if err != nil {
		return err
	}
	if len(vips) == 0 {
		return fmt.Errorf("80-lb.yml: 请至少配置一个 VIP（lb_vip 或 lb_vips）")
	}

	vipNames := make(map[string]EffectiveLBVIP, len(vips))
	vipAddrs := make(map[string]EffectiveLBVIP, len(vips))
	usedVRIDs := make(map[int]string, len(vips))
	for _, v := range vips {
		if !lbNameRe.MatchString(v.Name) {
			return fmt.Errorf("80-lb.yml: VIP 名称 %q 无效（仅支持字母/数字/._-）", v.Name)
		}
		if _, dup := vipNames[v.Name]; dup {
			return fmt.Errorf("80-lb.yml: VIP 名称重复：%q", v.Name)
		}
		if _, dup := vipAddrs[v.Address]; dup {
			return fmt.Errorf("80-lb.yml: VIP 地址重复：%q", v.Address)
		}
		if v.Prefix < 0 || v.Prefix > 32 {
			return fmt.Errorf("80-lb.yml: VIP %s prefix=%d 必须在 0-32 之间", v.Name, v.Prefix)
		}
		if v.VRID < 1 || v.VRID > 255 {
			return fmt.Errorf("80-lb.yml: VIP %s vrid=%d 必须在 1-255 之间", v.Name, v.VRID)
		}
		if prev, dup := usedVRIDs[v.VRID]; dup {
			return fmt.Errorf("80-lb.yml: VRID %d 在 VIP %s 与 %s 间重复", v.VRID, prev, v.Name)
		}
		if err := validateVRRPAuthPass(v.AuthPass, "VIP "+v.Name+" auth_pass"); err != nil {
			return err
		}
		vipNames[v.Name] = v
		vipAddrs[v.Address] = v
		usedVRIDs[v.VRID] = v.Name
	}

	if len(c.LBL4Services)+len(c.LBL7Services) == 0 {
		return fmt.Errorf("80-lb.yml: 请至少配置一个负载服务（lb_l4_services 或 lb_l7_services）")
	}

	resolveVIPKey := func(ref, svcName string) (string, error) {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return "*", nil
		}
		if v, ok := vipNames[ref]; ok {
			return v.Address, nil
		}
		if v, ok := vipAddrs[ref]; ok {
			return v.Address, nil
		}
		return "", fmt.Errorf("80-lb.yml: 服务 %s 引用的 vip=%q 不在已配置 VIP 列表中", svcName, ref)
	}

	svcNames := make(map[string]bool)
	boundPorts := make(map[int]map[string]string) // port -> vipKey -> svcName
	registerBind := func(port int, vipKey, svcName string) error {
		if port < 1 || port > 65535 {
			return fmt.Errorf("80-lb.yml: 服务 %s listen_port=%d 必须在 1-65535 之间", svcName, port)
		}
		if port == c.LBStatsPort {
			return fmt.Errorf("80-lb.yml: 服务 %s listen_port=%d 与 lb_stats_port 冲突", svcName, port)
		}
		if c.LBGroup == "k8s_master" && !c.LBAllowK8sPorts {
			if comp, reserved := k8sReservedPorts[port]; reserved {
				return fmt.Errorf("80-lb.yml: 服务 %s 监听端口 %d 与 k8s_master 控制面组件 %s 冲突（建议 K8s API LB 使用 16443，确需放开请设 lb_allow_k8s_ports: true）", svcName, port, comp)
			}
		}
		if boundPorts[port] == nil {
			boundPorts[port] = make(map[string]string)
		}
		if vipKey == "*" {
			for k, prev := range boundPorts[port] {
				return fmt.Errorf("80-lb.yml: 服务 %s 监听 *:%d 与服务 %s（%s:%d）端口冲突", svcName, port, prev, k, port)
			}
		} else {
			if prev, ok := boundPorts[port]["*"]; ok {
				return fmt.Errorf("80-lb.yml: 服务 %s 监听 %s:%d 与服务 %s（*:%d）端口冲突", svcName, vipKey, port, prev, port)
			}
			if prev, ok := boundPorts[port][vipKey]; ok {
				return fmt.Errorf("80-lb.yml: 服务 %s 与服务 %s 重复监听 %s:%d", svcName, prev, vipKey, port)
			}
		}
		boundPorts[port][vipKey] = svcName
		return nil
	}

	for _, svc := range c.LBL4Services {
		if !lbNameRe.MatchString(svc.Name) {
			return fmt.Errorf("80-lb.yml: L4 服务名称 %q 无效", svc.Name)
		}
		if svcNames[svc.Name] {
			return fmt.Errorf("80-lb.yml: 服务名称重复：%q", svc.Name)
		}
		svcNames[svc.Name] = true
		vipKey, err := resolveVIPKey(svc.VIP, svc.Name)
		if err != nil {
			return err
		}
		if err := registerBind(svc.ListenPort, vipKey, svc.Name); err != nil {
			return err
		}
		if !oneOf(svc.Balance, "", "roundrobin", "leastconn", "source") {
			return fmt.Errorf("80-lb.yml: L4 服务 %s balance=%q 无效（支持 roundrobin / leastconn / source）", svc.Name, svc.Balance)
		}
		if !oneOf(svc.Check, "", "tcp", "none", "http", "https") {
			return fmt.Errorf("80-lb.yml: L4 服务 %s check=%q 无效（支持 tcp / none / http / https）", svc.Name, svc.Check)
		}
		hasStatic := len(svc.Backends) > 0
		hasGroup := strings.TrimSpace(svc.BackendsGroup) != "" && svc.BackendPort >= 1 && svc.BackendPort <= 65535
		if !hasStatic && !hasGroup {
			return fmt.Errorf("80-lb.yml: L4 服务 %s 必须配置 backends 或 backends_group + backend_port", svc.Name)
		}
	}

	for _, svc := range c.LBL7Services {
		if !lbNameRe.MatchString(svc.Name) {
			return fmt.Errorf("80-lb.yml: L7 服务名称 %q 无效", svc.Name)
		}
		if svcNames[svc.Name] {
			return fmt.Errorf("80-lb.yml: 服务名称重复：%q", svc.Name)
		}
		svcNames[svc.Name] = true
		vipKey, err := resolveVIPKey(svc.VIP, svc.Name)
		if err != nil {
			return err
		}
		if err := registerBind(svc.ListenPort, vipKey, svc.Name); err != nil {
			return err
		}
		if svc.HTTPS {
			if svc.TLS == nil {
				return fmt.Errorf("80-lb.yml: L7 HTTPS 服务 %s 缺少 tls 证书配置", svc.Name)
			}
			hasPEM := strings.TrimSpace(svc.TLS.PEMFile) != ""
			hasPair := strings.TrimSpace(svc.TLS.CertFile) != "" && strings.TrimSpace(svc.TLS.KeyFile) != ""
			if !hasPEM && !hasPair {
				return fmt.Errorf("80-lb.yml: L7 HTTPS 服务 %s 的 tls 必须指定 pem_file 或 cert_file + key_file", svc.Name)
			}
		}
		if !svc.RedirectHTTPS && len(svc.Routes) == 0 {
			return fmt.Errorf("80-lb.yml: L7 服务 %s 至少需要配置一条 routes 规则", svc.Name)
		}
		for i, rt := range svc.Routes {
			if !oneOf(rt.Balance, "", "roundrobin", "leastconn", "source") {
				return fmt.Errorf("80-lb.yml: L7 服务 %s routes[%d] balance=%q 无效", svc.Name, i, rt.Balance)
			}
			hasStatic := len(rt.Backends) > 0
			hasGroup := strings.TrimSpace(rt.BackendsGroup) != "" && rt.BackendPort >= 1 && rt.BackendPort <= 65535
			if !hasStatic && !hasGroup {
				return fmt.Errorf("80-lb.yml: L7 服务 %s routes[%d] 必须配置 backends 或 backends_group + backend_port", svc.Name, i)
			}
		}
	}
	return nil
}

func parseVIPAddr(raw string, fallbackPrefix int) (string, int, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "/") {
		ip, ipNet, err := net.ParseCIDR(raw)
		if err != nil {
			return "", 0, err
		}
		v4 := ip.To4()
		if v4 == nil {
			return "", 0, fmt.Errorf("目前仅支持 IPv4 VIP 地址")
		}
		ones, _ := ipNet.Mask.Size()
		return v4.String(), ones, nil
	}
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() == nil {
		return "", 0, fmt.Errorf("不是合法的 IPv4 地址")
	}
	return ip.To4().String(), fallbackPrefix, nil
}

func validateVRRPAuthPass(pass, field string) error {
	if len(pass) > 8 {
		return fmt.Errorf("80-lb.yml: %s=%q 长度超过 VRRP 限制（最多 8 个字符）", field, pass)
	}
	if strings.ContainsAny(pass, " \t\n\r") {
		return fmt.Errorf("80-lb.yml: %s 不能包含空白字符", field)
	}
	return nil
}

func validatePortRange(s string) error {
	parts := strings.Split(strings.TrimSpace(s), "-")
	if len(parts) != 2 {
		return fmt.Errorf("expected start-end")
	}
	a, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	b, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || a < 1 || b > 65535 || a > b {
		return fmt.Errorf("must satisfy 1 <= start <= end <= 65535")
	}
	return nil
}

func oneOf(val string, choices ...string) bool {
	for _, c := range choices {
		if val == c {
			return true
		}
	}
	return false
}
