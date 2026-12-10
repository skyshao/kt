package transfer

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/vault"
)

// CopyOpts configures a single ./kt images copy invocation.
type CopyOpts struct {
	Src         string
	Dest        string
	All         bool
	ExplicitAll bool
	NoAll       bool
	Arch        string
	OS          string
	Format      string
	FormatSet   bool
	Insecure    bool
	SrcCreds    string
	DestCreds   string
	UseVault    bool
	DryRun      bool
	Extra       []string
}

// CopyPlan holds the resolved skopeo arguments and diagnostics for one image copy.
type CopyPlan struct {
	SkopeoBin        string
	Args             []string
	NormSrc          string
	NormDest         string
	AllArch          bool
	AutoSingleReason string
}

// ImagePair represents one source->destination mapping for batch copy (--from-file).
type ImagePair struct {
	Src  string `yaml:"src"`
	Dest string `yaml:"dest"`
}

// LoadOpts configures ./kt images load.
type LoadOpts struct {
	Src           string
	TargetPattern string
	Forks         int
	Runtime       string // auto | containerd | docker
	Namespace     string
	RemoteDir     string
	LoadMode      string // auto | registry | tar
	All           bool
	Arch          string
	OS            string
	Insecure      bool
	SrcCreds      string
	KeepRemote    bool
	NoExtractArch bool
	DryRun        bool
	RunID         string
}

// ResolveSkopeo locates skopeo via KT_SKOPEO_BIN > <root>/bin/skopeo > PATH.
func ResolveSkopeo(rootDir string) (string, error) {
	if env := os.Getenv("KT_SKOPEO_BIN"); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env, nil
		}
	}
	localBin := filepath.Join(rootDir, "bin", "skopeo")
	if st, err := os.Stat(localBin); err == nil && !st.IsDir() {
		return localBin, nil
	}
	if p, err := exec.LookPath("skopeo"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("控制机未找到 skopeo（请将静态 skopeo 放入 %s 或安装系统 skopeo）", localBin)
}

// ResolveSkopeoPolicy returns policy flags matching lib/cmd-images.sh resolve_skopeo_policy.
func ResolveSkopeoPolicy(rootDir string, extra []string) ([]string, error) {
	for _, a := range extra {
		if a == "--policy" || strings.HasPrefix(a, "--policy=") || a == "--insecure-policy" {
			return nil, nil
		}
	}
	if env := os.Getenv("KT_SKOPEO_POLICY"); env != "" {
		if _, err := os.Stat(env); err != nil {
			return nil, fmt.Errorf("KT_SKOPEO_POLICY 指向的文件不存在：%s", env)
		}
		return []string{"--policy", env}, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := os.Stat(filepath.Join(home, ".config", "containers", "policy.json")); err == nil {
			return nil, nil
		}
	}
	if _, err := os.Stat("/etc/containers/policy.json"); err == nil {
		return nil, nil
	}
	bundled := filepath.Join(rootDir, "lib", "skopeo-policy.json")
	if _, err := os.Stat(bundled); err == nil {
		return []string{"--policy", bundled}, nil
	}
	return []string{"--insecure-policy"}, nil
}

// NormalizeRef adds skopeo transport prefixes to local files/directories.
func NormalizeRef(ref, role, format string) (string, error) {
	prefixes := []string{"docker://", "docker-archive:", "oci-archive:", "oci:", "dir:", "docker-daemon:", "containers-storage:", "sif:"}
	for _, p := range prefixes {
		if strings.HasPrefix(ref, p) {
			return ref, nil
		}
	}
	if role == "src" {
		st, err := os.Stat(ref)
		if err != nil {
			return "", fmt.Errorf("源路径不存在（若为镜像仓库请加 docker:// 前缀）：%s", ref)
		}
		if st.IsDir() {
			if _, err := os.Stat(filepath.Join(ref, "oci-layout")); err == nil {
				return "oci:" + ref, nil
			}
			return "dir:" + ref, nil
		}
		if tarHasOCILayout(ref) {
			return "oci-archive:" + ref, nil
		}
		return "docker-archive:" + ref, nil
	}
	if format == "oci" {
		return "oci-archive:" + ref, nil
	}
	return "docker-archive:" + ref, nil
}

func tarHasOCILayout(tarPath string) bool {
	f, err := os.Open(tarPath)
	if err != nil {
		return false
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err != nil {
			return false
		}
		if strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./") == "oci-layout" {
			return true
		}
	}
}

// BuildCopyPlan validates flags and constructs the exact skopeo copy command line.
func BuildCopyPlan(rootDir, skopeoBin string, opts CopyOpts, ledger *vault.Ledger) (*CopyPlan, error) {
	if opts.Src == "" || opts.Dest == "" {
		return nil, fmt.Errorf("用法：kt images copy <SRC> <DEST> [选项]")
	}
	if opts.ExplicitAll && opts.NoAll {
		return nil, fmt.Errorf("--all 与 --no-all 不能同时指定")
	}
	if opts.ExplicitAll && opts.Arch != "" {
		return nil, fmt.Errorf("--all 与 --arch 不能同时指定")
	}

	allArch := opts.All
	if opts.NoAll || opts.Arch != "" {
		allArch = false
	}
	if allArch && !opts.ExplicitAll {
		for _, ex := range opts.Extra {
			if ex == "--multi-arch" || strings.HasPrefix(ex, "--multi-arch=") {
				allArch = false
				break
			}
		}
	}

	destCreds := opts.DestCreds
	if opts.UseVault && destCreds == "" && ledger != nil {
		u, p, ok := ledger.ResolveRegistryCred(opts.Dest)
		if !ok {
			return nil, fmt.Errorf("台账中未找到匹配的仓库凭据（请检查 vault_registry_credentials），或改用 --dest-creds")
		}
		destCreds = u + ":" + p
	}

	format := opts.Format
	if !opts.FormatSet || format == "" {
		if allArch {
			format = "oci"
		} else {
			format = "docker"
		}
	}

	normSrc, err := NormalizeRef(opts.Src, "src", format)
	if err != nil {
		return nil, err
	}
	normDest, err := NormalizeRef(opts.Dest, "dest", format)
	if err != nil {
		return nil, err
	}

	autoSingleReason := ""
	if allArch {
		for _, incompat := range []string{"docker-archive:", "docker-daemon:", "dir:"} {
			if strings.HasPrefix(normDest, incompat) {
				if opts.ExplicitAll {
					return nil, fmt.Errorf("目标传输格式（%s）不支持多架构 --all；导出多架构本地包请用 --format oci，或指定 --arch / --no-all", incompat)
				}
				allArch = false
				autoSingleReason = strings.TrimSuffix(incompat, ":") + " 不支持多架构，已自动切换为单架构"
				break
			}
		}
	}

	policyArgs, err := ResolveSkopeoPolicy(rootDir, opts.Extra)
	if err != nil {
		return nil, err
	}

	var args []string
	args = append(args, policyArgs...)
	if opts.Arch != "" {
		osName := opts.OS
		if osName == "" {
			osName = "linux"
		}
		args = append(args, "--override-os", osName, "--override-arch", opts.Arch)
	}
	args = append(args, "copy")
	if allArch {
		args = append(args, "--all")
	}
	if opts.Insecure {
		if strings.HasPrefix(normSrc, "docker://") {
			args = append(args, "--src-tls-verify=false")
		}
		if strings.HasPrefix(normDest, "docker://") {
			args = append(args, "--dest-tls-verify=false")
		}
	}
	if opts.SrcCreds != "" {
		args = append(args, "--src-creds", opts.SrcCreds)
	}
	if destCreds != "" {
		args = append(args, "--dest-creds", destCreds)
	}
	args = append(args, opts.Extra...)
	args = append(args, normSrc, normDest)

	return &CopyPlan{
		SkopeoBin:        skopeoBin,
		Args:             args,
		NormSrc:          normSrc,
		NormDest:         normDest,
		AllArch:          allArch,
		AutoSingleReason: autoSingleReason,
	}, nil
}

// ParseImageListFile parses a plain-text (<src> [dest]) or YAML ([{src, dest}]) image manifest.
func ParseImageListFile(listPath, destPrefix string) ([]ImagePair, error) {
	b, err := os.ReadFile(listPath)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return nil, fmt.Errorf("镜像清单文件为空：%s", listPath)
	}

	var pairs []ImagePair
	if strings.HasPrefix(trimmed, "-") || strings.HasSuffix(listPath, ".yml") || strings.HasSuffix(listPath, ".yaml") {
		if err := yaml.Unmarshal(b, &pairs); err == nil && len(pairs) > 0 && pairs[0].Src != "" {
			return applyDestPrefix(pairs, destPrefix)
		}
	}

	for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		src := fields[0]
		dest := ""
		if len(fields) >= 2 {
			dest = fields[1]
		}
		pairs = append(pairs, ImagePair{Src: src, Dest: dest})
	}
	return applyDestPrefix(pairs, destPrefix)
}

func applyDestPrefix(pairs []ImagePair, destPrefix string) ([]ImagePair, error) {
	prefix := strings.TrimRight(destPrefix, "/")
	for i := range pairs {
		if !strings.Contains(pairs[i].Src, "://") {
			pairs[i].Src = "docker://" + pairs[i].Src
		}
		if pairs[i].Dest == "" {
			if prefix == "" {
				return nil, fmt.Errorf("镜像 %s 未指定目标地址且未传 --dest-prefix", pairs[i].Src)
			}
			stripped := strings.TrimPrefix(pairs[i].Src, "docker://")
			// Replace registry host or append path under destPrefix
			if idx := strings.IndexByte(stripped, '/'); idx >= 0 {
				pairs[i].Dest = prefix + stripped[idx:]
			} else {
				pairs[i].Dest = prefix + "/" + stripped
			}
		}
		if !strings.Contains(pairs[i].Dest, "://") {
			pairs[i].Dest = "docker://" + pairs[i].Dest
		}
	}
	return pairs, nil
}

// RunImagesCopyBatch executes multiple skopeo copy operations concurrently with bounded workers.
func RunImagesCopyBatch(ctx context.Context, rootDir, skopeoBin string, pairs []ImagePair, baseOpts CopyOpts, ledger *vault.Ledger, concurrency int, out io.Writer) error {
	if concurrency <= 0 {
		concurrency = 4
	}
	if concurrency > len(pairs) {
		concurrency = len(pairs)
	}

	plans := make([]*CopyPlan, len(pairs))
	for i, p := range pairs {
		o := baseOpts
		o.Src = p.Src
		o.Dest = p.Dest
		pl, err := BuildCopyPlan(rootDir, skopeoBin, o, ledger)
		if err != nil {
			return fmt.Errorf("[%d] %s: %w", i+1, p.Src, err)
		}
		plans[i] = pl
	}

	if baseOpts.DryRun {
		for i, pl := range plans {
			fmt.Fprintf(out, "  [%d/%d] %s %s\n", i+1, len(plans), pl.SkopeoBin, strings.Join(pl.Args, " "))
		}
		return nil
	}

	jobs := make(chan int, len(plans))
	for i := range plans {
		jobs <- i
	}
	close(jobs)

	var mu sync.Mutex
	var errs []string
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				pl := plans[idx]
				cmd := exec.CommandContext(ctx, pl.SkopeoBin, pl.Args...)
				outBytes, err := cmd.CombinedOutput()
				mu.Lock()
				if err != nil {
					fmt.Fprintf(out, "  [FAIL] %s -> %s: %v\n", pl.NormSrc, pl.NormDest, err)
					errs = append(errs, fmt.Sprintf("%s: %v (%s)", pl.NormSrc, err, strings.TrimSpace(string(outBytes))))
				} else {
					fmt.Fprintf(out, "  [OK  ] %s -> %s\n", pl.NormSrc, pl.NormDest)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(errs) > 0 {
		return fmt.Errorf("批量镜像拷贝 %d/%d 失败:\n  - %s", len(errs), len(plans), strings.Join(errs, "\n  - "))
	}
	return nil
}

// RunImagesLoad loads an image tar/dir/docker-ref locally or distributes to target hosts.
// When LoadMode is auto/registry and target nodes use containerd + can reach the control-node
// EphemeralRegistry, pulls layer-deduplicated images directly via `ctr images pull`;
// otherwise automatically falls back per-node to tar distribution + import.
func RunImagesLoad(
	ctx context.Context,
	pool *sshpool.Pool,
	targets []sshpool.Target,
	cfg *config.Config,
	rootDir string,
	opts LoadOpts,
	out io.Writer,
) error {
	if opts.All && opts.Arch != "" {
		return fmt.Errorf("--all 与 --arch 不能同时指定")
	}
	if opts.Runtime == "" {
		opts.Runtime = "auto"
	}
	if opts.Namespace == "" {
		opts.Namespace = cfg.ImagesContainerdNamespace
	}
	if opts.RemoteDir == "" {
		opts.RemoteDir = cfg.ImagesRemoteTmpDir
	}
	if opts.LoadMode == "" {
		opts.LoadMode = cfg.ImagesLoadMode
	}

	// Prepare local archive if source is docker:// or dir: or needs arch extraction
	tarPath := ""
	cleanupTmp := ""
	defer func() {
		if cleanupTmp != "" {
			_ = os.Remove(cleanupTmp)
		}
	}()

	isRemoteRef := strings.HasPrefix(opts.Src, "docker://") || strings.HasPrefix(opts.Src, "oci:") || strings.HasPrefix(opts.Src, "dir:")
	if isRemoteRef {
		skBin, err := ResolveSkopeo(rootDir)
		if err != nil {
			return err
		}
		tarPath = filepath.Join(os.TempDir(), fmt.Sprintf("kt-images-%s.tar", opts.RunID))
		cleanupTmp = tarPath
		destRef := "docker-archive:" + tarPath
		if opts.All {
			destRef = "oci-archive:" + tarPath
		}
		pl, err := BuildCopyPlan(rootDir, skBin, CopyOpts{
			Src:      opts.Src,
			Dest:     destRef,
			All:      opts.All,
			NoAll:    !opts.All,
			Arch:     opts.Arch,
			OS:       opts.OS,
			Insecure: opts.Insecure,
			SrcCreds: opts.SrcCreds,
		}, nil)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "==> 从源拉取镜像归档：%s -> %s\n", opts.Src, destRef)
		if !opts.DryRun {
			cmd := exec.CommandContext(ctx, pl.SkopeoBin, pl.Args...)
			cmd.Stdout = out
			cmd.Stderr = out
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("拉取镜像失败：%w", err)
			}
		}
	} else {
		rawFile := strings.TrimPrefix(strings.TrimPrefix(opts.Src, "docker-archive:"), "oci-archive:")
		if _, err := os.Stat(rawFile); err != nil {
			return fmt.Errorf("镜像 tar 文件不存在：%s", rawFile)
		}
		abs, _ := filepath.Abs(rawFile)
		tarPath = abs
	}

	// Local load when no -g targets given
	if len(targets) == 0 {
		if opts.DryRun {
			fmt.Fprintf(out, "  [DRY-RUN] 本机导入 %s (runtime=%s, ns=%s)\n", tarPath, opts.Runtime, opts.Namespace)
			return nil
		}
		cmd := exec.CommandContext(ctx, "bash", "-c", buildRemoteImportScript(tarPath, opts))
		cmd.Stdout = out
		cmd.Stderr = out
		return cmd.Run()
	}

	if opts.DryRun {
		fmt.Fprintf(out, "  [DRY-RUN] 远程加载 %s -> %d 台主机（load_mode=%s, runtime=%s）\n", tarPath, len(targets), opts.LoadMode, opts.Runtime)
		return nil
	}

	// Attempt EphemeralRegistry fast-path for containerd targets when load-mode is auto/registry
	var tarFallbackTargets []sshpool.Target
	if (opts.LoadMode == "auto" || opts.LoadMode == "registry") && opts.Runtime != "docker" {
		listenIP := cfg.ImagesRegistryListen
		if listenIP == "" {
			listenIP = DetectOutboundIP(targets[0].Addr)
		}
		reg, regErr := StartEphemeralRegistry(tarPath, listenIP, cfg.ImagesRegistryPortRange, "")
		if regErr == nil && len(reg.Repos) > 0 {
			defer reg.Close()
			fmt.Fprintf(out, "==> 临时只读 OCI Registry 就绪：http://%s（含 %d 个镜像标签，按层去重直拉）\n", reg.Endpoint(), len(reg.Repos))
			reachable, isolated := ProbeReachability(ctx, pool, targets, reg.ListenIP, reg.Port, 2)
			tarFallbackTargets = append(tarFallbackTargets, isolated...)
			if len(isolated) > 0 {
				fmt.Fprintf(out, "  [WARN] %d 台节点不可达临时 Registry，自动降级 tar 分发：%s\n", len(isolated), joinTargetNames(isolated))
			}

			if len(reachable) > 0 {
				res := sshpool.RunBatch(ctx, reachable, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
					if err := pullFromEphemeralRegistry(ctx, pool, t, reg, opts); err != nil {
						return "", err
					}
					fmt.Fprintf(out, "  [OK  ] %s (registry 直拉完成)\n", t.Name)
					return "ok", nil
				})
				for _, r := range res {
					if r.Err != nil {
						if opts.LoadMode == "registry" {
							return fmt.Errorf("%s: registry 直拉失败: %w", r.Target.Name, r.Err)
						}
						fmt.Fprintf(out, "  [WARN] %s registry 直拉失败（%v），降级 tar 导入\n", r.Target.Name, r.Err)
						tarFallbackTargets = append(tarFallbackTargets, r.Target)
					}
				}
			}
		} else {
			if reg != nil {
				reg.Close()
			}
			tarFallbackTargets = targets
		}
	} else {
		tarFallbackTargets = targets
	}

	if len(tarFallbackTargets) == 0 {
		return nil
	}

	// Tar distribution + import fallback
	remoteTar := strings.TrimRight(opts.RemoteDir, "/") + "/" + filepath.Base(tarPath)
	fmt.Fprintf(out, "==> 分发镜像 tar 到 %d 台主机：%s -> %s\n", len(tarFallbackTargets), tarPath, remoteTar)

	res := sshpool.RunBatch(ctx, tarFallbackTargets, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		if err := pool.CopyPath(ctx, t, tarPath, remoteTar, sshpool.CopyOpts{Become: true, Mode: 0644}); err != nil {
			return "", err
		}
		script := buildRemoteImportScript(remoteTar, opts)
		if !opts.KeepRemote {
			script += fmt.Sprintf("\nrm -f %s\n", sshpool.ShellQuote(remoteTar))
		}
		execRes, err := pool.Exec(ctx, t, script, sshpool.ExecOpts{Become: true, Timeout: 30 * time.Minute})
		if err != nil {
			return "", fmt.Errorf("%s: 远端导入镜像失败: %w (%s)", t.Name, err, strings.TrimSpace(execRes.Stderr))
		}
		fmt.Fprintf(out, "  [OK  ] %s (tar 导入完成)\n", t.Name)
		return "ok", nil
	})

	for _, r := range res {
		if r.Err != nil {
			return r.Err
		}
	}
	return nil
}

func pullFromEphemeralRegistry(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, reg *EphemeralRegistry, opts LoadOpts) error {
	var sb strings.Builder
	sb.WriteString("set -e\n")
	sb.WriteString("command -v ctr >/dev/null 2>&1 || { echo 'NO_CTR'; exit 2; }\n")
	if opts.Runtime == "auto" {
		sb.WriteString("systemctl is-active --quiet containerd 2>/dev/null || { echo 'NO_CTR_ACTIVE'; exit 2; }\n")
	}

	platFlags := ""
	if opts.All {
		platFlags = "--all-platforms"
	} else if opts.Arch != "" {
		osName := opts.OS
		if osName == "" {
			osName = "linux"
		}
		platFlags = fmt.Sprintf("--platform %s/%s", osName, opts.Arch)
	}

	creds := reg.Username + ":" + reg.Password
	for _, origRef := range reg.Repos {
		repo, tag := splitRepoTag(origRef)
		pullRef := fmt.Sprintf("%s/%s:%s", reg.Endpoint(), repo, tag)
		sb.WriteString(fmt.Sprintf("ctr -n %s images pull --plain-http %s -u %s %s\n",
			sshpool.ShellQuote(opts.Namespace), platFlags, sshpool.ShellQuote(creds), sshpool.ShellQuote(pullRef)))
		sb.WriteString(fmt.Sprintf("ctr -n %s images tag --force %s %s >/dev/null\n",
			sshpool.ShellQuote(opts.Namespace), sshpool.ShellQuote(pullRef), sshpool.ShellQuote(origRef)))
		sb.WriteString(fmt.Sprintf("ctr -n %s images rm %s >/dev/null 2>&1 || true\n",
			sshpool.ShellQuote(opts.Namespace), sshpool.ShellQuote(pullRef)))
	}

	res, err := pool.Exec(ctx, t, sb.String(), sshpool.ExecOpts{Become: true, Timeout: 30 * time.Minute})
	if err != nil {
		return fmt.Errorf("%w (%s)", err, strings.TrimSpace(res.Stdout+" "+res.Stderr))
	}
	return nil
}

func buildRemoteImportScript(tarFile string, opts LoadOpts) string {
	allStr := "false"
	if opts.All {
		allStr = "true"
	}
	osName := opts.OS
	if osName == "" {
		osName = "linux"
	}
	return fmt.Sprintf(`set -e
TAR=%s
RT=%s
NS=%s
ALL_ARCH=%s
ARCH=%s
OS=%s
if [ "$RT" = "auto" ]; then
  if command -v ctr >/dev/null 2>&1 && systemctl is-active --quiet containerd 2>/dev/null; then
    RT="containerd"
  elif command -v docker >/dev/null 2>&1 && systemctl is-active --quiet docker 2>/dev/null; then
    RT="docker"
  elif command -v ctr >/dev/null 2>&1; then
    RT="containerd"
  elif command -v docker >/dev/null 2>&1; then
    RT="docker"
  else
    echo "未找到可用的 containerd(ctr) 或 docker" >&2
    exit 1
  fi
fi
if [ "$RT" = "containerd" ]; then
  if [ "$ALL_ARCH" = "true" ]; then
    ctr -n "$NS" images import --all-platforms "$TAR"
  elif [ -n "$ARCH" ]; then
    ctr -n "$NS" images import --platform "${OS}/${ARCH}" "$TAR"
  else
    ctr -n "$NS" images import "$TAR"
  fi
else
  docker load -i "$TAR"
fi
`, sshpool.ShellQuote(tarFile), sshpool.ShellQuote(opts.Runtime), sshpool.ShellQuote(opts.Namespace),
		sshpool.ShellQuote(allStr), sshpool.ShellQuote(opts.Arch), sshpool.ShellQuote(osName))
}
