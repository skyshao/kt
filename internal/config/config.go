package config

import (
	"fmt"
	"os"
	"path/filepath"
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
