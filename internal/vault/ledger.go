package vault

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// HostCredential represents per-host or per-group credential overrides in vault.yml.
type HostCredential struct {
	User           string `yaml:"user"`
	Password       string `yaml:"password"`
	BecomePassword string `yaml:"become_password"`
	Port           int    `yaml:"port"`
	KeyFile        string `yaml:"key_file"`
}

// RegistryCredential holds username and password for a container registry.
type RegistryCredential struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// Ledger models the decrypted contents of group_vars/all/vault.yml.
type Ledger struct {
	DefaultUser           string                        `yaml:"vault_default_user"`
	DefaultPassword       string                        `yaml:"vault_default_password"`
	DefaultBecomePassword string                        `yaml:"vault_default_become_password"`
	DefaultPort           int                           `yaml:"vault_default_port"`
	DefaultKeyFile        string                        `yaml:"vault_default_key_file"`
	GroupCredentials      map[string]HostCredential     `yaml:"vault_group_credentials"`
	Credentials           map[string]HostCredential     `yaml:"vault_credentials"`
	RegistryCredentials   map[string]RegistryCredential `yaml:"vault_registry_credentials"`
	RegistryUsername      string                        `yaml:"vault_registry_username"`
	RegistryPassword      string                        `yaml:"vault_registry_password"`
}

// HostCred is the resolved effective SSH/sudo credential for a target host.
type HostCred struct {
	User           string
	Password       string
	BecomePassword string
	Port           int
	KeyFile        string
	Become         bool
}

// PreflightCode mirrors the legacy preflight status codes in lib/common.sh.
type PreflightCode int

const (
	PreflightOK                PreflightCode = 0
	PreflightEmpty             PreflightCode = 1
	PreflightError             PreflightCode = 2
	PreflightMissingBecomeWarn PreflightCode = 3
	PreflightPartialDefault    PreflightCode = 4
)

// PreflightResult summarizes credential readiness in decrypted vault YAML.
type PreflightResult struct {
	Code      PreflightCode
	Message   string
	HasPW     bool
	HasKey    bool
	HasBecome bool
}

// ParseLedger parses decrypted YAML bytes into a Ledger.
func ParseLedger(rawYAML []byte) (*Ledger, error) {
	var l Ledger
	if len(strings.TrimSpace(string(rawYAML))) == 0 {
		return &l, nil
	}
	if err := yaml.Unmarshal(rawYAML, &l); err != nil {
		return nil, fmt.Errorf("parse vault yaml: %w", err)
	}
	return &l, nil
}

// LoadEncryptedLedger reads, decrypts, and parses a vault file.
func LoadEncryptedLedger(path, password string) (*Ledger, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var plain []byte
	if IsEncrypted(raw) {
		plain, err = Decrypt(raw, password)
		if err != nil {
			return nil, nil, err
		}
	} else {
		plain = raw
	}
	ledger, err := ParseLedger(plain)
	if err != nil {
		return nil, nil, err
	}
	return ledger, plain, nil
}

// ResolveHostCred applies 3-tier precedence: host override > group override > global default.
func (l *Ledger) ResolveHostCred(hostname string, groups []string, invUser string, invPort int) HostCred {
	defUser := l.DefaultUser
	if defUser == "" {
		defUser = invUser
	}
	if defUser == "" {
		defUser = "root"
	}
	defPort := l.DefaultPort
	if defPort <= 0 {
		defPort = invPort
	}
	if defPort <= 0 {
		defPort = 22
	}

	cred := HostCred{
		User:           defUser,
		Password:       l.DefaultPassword,
		BecomePassword: l.DefaultBecomePassword,
		Port:           defPort,
		KeyFile:        l.DefaultKeyFile,
	}

	for _, g := range groups {
		if gc, ok := l.GroupCredentials[g]; ok {
			mergeCred(&cred, gc)
			break
		}
	}
	if hc, ok := l.Credentials[hostname]; ok {
		mergeCred(&cred, hc)
	}

	if cred.BecomePassword == "" {
		cred.BecomePassword = cred.Password
	}
	cred.Become = cred.User != "root"
	return cred
}

func mergeCred(dst *HostCred, ov HostCredential) {
	if ov.User != "" {
		dst.User = ov.User
	}
	if ov.Password != "" {
		dst.Password = ov.Password
	}
	if ov.BecomePassword != "" {
		dst.BecomePassword = ov.BecomePassword
	}
	if ov.Port > 0 {
		dst.Port = ov.Port
	}
	if ov.KeyFile != "" {
		dst.KeyFile = ov.KeyFile
	}
}

// ResolveRegistryCred matches registry host credentials with single-entry and global fallback.
func (l *Ledger) ResolveRegistryCred(targetRef string) (username, password string, ok bool) {
	host := extractRegistryHost(targetRef)
	if len(l.RegistryCredentials) > 0 {
		if entry, exists := l.RegistryCredentials[host]; exists && entry.Username != "" {
			return entry.Username, entry.Password, true
		}
		if len(l.RegistryCredentials) == 1 {
			for _, entry := range l.RegistryCredentials {
				if entry.Username != "" {
					return entry.Username, entry.Password, true
				}
			}
		}
	}
	if l.RegistryUsername != "" {
		return l.RegistryUsername, l.RegistryPassword, true
	}
	return "", "", false
}

var schemePrefixRe = regexp.MustCompile(`^[a-zA-Z0-9+.-]+://`)

func extractRegistryHost(target string) string {
	s := schemePrefixRe.ReplaceAllString(strings.TrimSpace(target), "")
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		return s[:idx]
	}
	return s
}

var (
	inlineCommentRe = regexp.MustCompile(`[ \t]+#.*$`)
	pwFieldRe       = regexp.MustCompile(`(^|[\s{,])(vault_default_password|password):[ \t]*[^\s#,}]`)
	keyFieldRe      = regexp.MustCompile(`(^|[\s{,])(vault_default_key_file|key_file):[ \t]*[^\s#,}]`)
	becomeFieldRe   = regexp.MustCompile(`(^|[\s{,])(vault_default_become_password|become_password):[ \t]*[^\s#,}]`)
	changeMeValRe   = regexp.MustCompile(`CHANGE_ME[^"'\s]*`)
	secretKeyRe     = regexp.MustCompile(`(?i)(password|passwd|secret|token)`)
	yamlKVLineRe    = regexp.MustCompile(`^([ \t]*)([A-Za-z_][A-Za-z0-9_.-]*):[ \t]*(.*)$`)
)

func activeLines(raw string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		cleaned := inlineCommentRe.ReplaceAllString(line, "")
		out = append(out, cleaned)
	}
	return out
}

// Preflight inspects decrypted vault YAML for placeholders, empty credentials, and become readiness.
func Preflight(rawYAML []byte) PreflightResult {
	active := activeLines(string(rawYAML))

	var normRealLines []string
	var changeMeHits []string
	for _, line := range active {
		if strings.Contains(line, "CHANGE_ME") {
			masked := changeMeValRe.ReplaceAllString(line, "<占位值>")
			changeMeHits = append(changeMeHits, "  "+strings.TrimSpace(masked))
			continue
		}
		norm := strings.ReplaceAll(strings.ReplaceAll(line, `""`, ""), `''`, "")
		normRealLines = append(normRealLines, norm)
	}

	var hasPW, hasKey, hasBecome bool
	for _, line := range normRealLines {
		if pwFieldRe.MatchString(line) {
			hasPW = true
		}
		if keyFieldRe.MatchString(line) {
			hasKey = true
		}
		if becomeFieldRe.MatchString(line) {
			hasBecome = true
		}
	}

	if len(changeMeHits) > 0 {
		hits := strings.Join(changeMeHits, "\n")
		if hasPW || hasKey {
			return PreflightResult{
				Code:      PreflightPartialDefault,
				HasPW:     hasPW,
				HasKey:    hasKey,
				HasBecome: hasBecome,
				Message:   "默认值仍是模板占位值（只对没被 vault_credentials / vault_group_credentials 覆盖的主机生效）：\n" + hits,
			}
		}
		return PreflightResult{
			Code:    PreflightEmpty,
			Message: "台账里这些字段还是模板占位值 CHANGE_ME：\n" + hits,
		}
	}

	if !hasPW && !hasKey {
		return PreflightResult{
			Code:    PreflightEmpty,
			Message: "台账里没有任何密码或私钥：\n  vault_default_password / vault_default_key_file 为空\n  vault_credentials / vault_group_credentials 里也没有 password / key_file",
		}
	}

	l, err := ParseLedger(rawYAML)
	defUser := "root"
	if err == nil && l.DefaultUser != "" {
		defUser = l.DefaultUser
	}
	if !hasBecome && defUser != "root" {
		return PreflightResult{
			Code:      PreflightMissingBecomeWarn,
			HasPW:     hasPW,
			HasKey:    hasKey,
			HasBecome: hasBecome,
			Message:   fmt.Sprintf("密码/私钥已配置，但登录账号 %s 不是 root 且没填 become 口令 —— sudo 要口令时会卡在密码提示（配了 NOPASSWD 免密可忽略）", defUser),
		}
	}

	flag := func(b bool) string {
		if b {
			return "有"
		}
		return "无"
	}
	return PreflightResult{
		Code:      PreflightOK,
		HasPW:     hasPW,
		HasKey:    hasKey,
		HasBecome: hasBecome,
		Message:   fmt.Sprintf("密码 %s / 私钥 %s / become 口令 %s", flag(hasPW), flag(hasKey), flag(hasBecome)),
	}
}

// MaskDump formats vault YAML fields while masking secret values to their length.
func MaskDump(rawYAML []byte) string {
	var out strings.Builder
	for _, line := range strings.Split(strings.ReplaceAll(string(rawYAML), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" {
			continue
		}
		line = inlineCommentRe.ReplaceAllString(line, "")
		m := yamlKVLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		indent, key, val := m[1], m[2], strings.TrimSpace(m[3])
		if val == "" {
			fmt.Fprintf(&out, "    %s%s:\n", indent, key)
			continue
		}
		var shown string
		switch val {
		case `""`, `''`, `{}`, `[]`, `~`, `null`, `Null`, `NULL`:
			shown = "（空）"
		default:
			if secretKeyRe.MatchString(key) {
				raw := strings.TrimSuffix(strings.TrimPrefix(val, `"`), `"`)
				raw = strings.TrimSuffix(strings.TrimPrefix(raw, `'`), `'`)
				if strings.Contains(raw, "CHANGE_ME") {
					shown = "（还是模板占位值 CHANGE_ME）"
				} else {
					shown = fmt.Sprintf("******（%d 字符）", len([]rune(raw)))
				}
			} else if strings.Contains(val, "CHANGE_ME") {
				shown = "（还是模板占位值 CHANGE_ME）"
			} else {
				shown = val
			}
		}
		fmt.Fprintf(&out, "    %s%s: %s\n", indent, key, shown)
	}
	return out.String()
}

// VariableNames returns top-level YAML keys found in rawYAML.
func VariableNames(rawYAML []byte) []string {
	var names []string
	for _, line := range strings.Split(strings.ReplaceAll(string(rawYAML), "\r\n", "\n"), "\n") {
		if m := regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*):`).FindStringSubmatch(line); m != nil {
			names = append(names, m[1])
		}
	}
	return names
}

// ResolvePassword obtains the vault password from env, password file, .vault_pass, or terminal prompt.
func ResolvePassword(rootDir, prompt string) (string, error) {
	if pw := os.Getenv("KT_VAULT_PASSWORD"); pw != "" {
		return pw, nil
	}
	if pf := os.Getenv("KT_VAULT_PASS_FILE"); pf != "" {
		if b, err := os.ReadFile(pf); err == nil {
			pw := strings.TrimRight(string(b), "\r\n")
			if pw != "" {
				return pw, nil
			}
		}
	}
	if rootDir != "" {
		if b, err := os.ReadFile(filepath.Join(rootDir, ".vault_pass")); err == nil {
			pw := strings.TrimRight(string(b), "\r\n")
			if pw != "" {
				return pw, nil
			}
		}
	}
	if prompt == "" {
		prompt = "Vault 口令（仅存本进程内存，不落盘）: "
	}
	return PromptPassword(prompt)
}

// PromptPassword reads a password from stdin without echoing when attached to a terminal.
func PromptPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		pw := string(b)
		if pw == "" {
			return "", errors.New("Vault 口令不能为空")
		}
		return pw, nil
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	pw := strings.TrimRight(line, "\r\n")
	if pw == "" {
		return "", errors.New("Vault 口令不能为空")
	}
	return pw, nil
}
