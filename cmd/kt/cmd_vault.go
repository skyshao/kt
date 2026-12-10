package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"kt/internal/vault"
)

func printVaultUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt vault <子命令>

子命令:
  init       由模板生成 group_vars/all/vault.yml 并加密
  edit       交互编辑台账（临时 0600 缓冲，退出自动重新加密）
  view       解密并打印明文到终端
  status     打印台账加密状态与生效字段（口令仅显示长度）
  names      只列顶级变量名
  check      校验已加密且口令可用
  rekey      更换 Vault 口令
  encrypt    将明文台账就地加密
  decrypt    临时解密台账为明文（改完记得 encrypt）

口令来源: KT_VAULT_PASSWORD / KT_VAULT_PASS_FILE / .vault_pass，都没有时交互询问。
`)
}

func (a *appContext) cmdVault(args []string, stdout, stderr io.Writer) int {
	sub := "help"
	if len(args) > 0 {
		sub = args[0]
	}

	switch sub {
	case "-h", "--help", "help":
		printVaultUsage(stdout)
		return 0
	case "init":
		return a.vaultInit(stdout, stderr)
	case "view":
		return a.vaultView(stdout, stderr)
	case "names":
		return a.vaultNames(stdout, stderr)
	case "edit":
		return a.vaultEdit(stdout, stderr)
	case "encrypt":
		return a.vaultEncrypt(stdout, stderr)
	case "decrypt":
		return a.vaultDecrypt(stdout, stderr)
	case "rekey":
		return a.vaultRekey(stdout, stderr)
	case "check":
		return a.vaultCheck(stdout, stderr)
	case "status":
		return a.vaultStatus(stdout, stderr)
	default:
		logErr(stderr, fmt.Sprintf("未知 vault 子命令：%s（用 kt vault -h 查看）", sub))
		return 1
	}
}

func (a *appContext) vaultInit(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	ex := a.vaultExample()
	if _, err := os.Stat(vf); err == nil {
		logErr(stderr, fmt.Sprintf("%s 已存在。修改用 vault edit，换口令用 vault rekey", vf))
		return 1
	}
	tpl, err := os.ReadFile(ex)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少模板 %s: %v", ex, err))
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(vf), 0755); err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	pw, err := resolveNewOrExistingPassword(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	enc, err := vault.Encrypt(tpl, pw)
	if err != nil {
		logErr(stderr, fmt.Sprintf("加密失败：%v", err))
		return 1
	}
	if err := writeFileAtomic(vf, enc, 0600); err != nil {
		logErr(stderr, fmt.Sprintf("写入 %s 失败：%v", vf, err))
		return 1
	}
	logInfo(stdout, fmt.Sprintf("已由模板生成并加密 %s ✓", vf))
	logInfo(stdout, "下一步：kt vault edit 填入现场真实凭据")
	return 0
}

func resolveNewOrExistingPassword(rootDir string) (string, error) {
	if os.Getenv("KT_VAULT_PASSWORD") != "" || os.Getenv("KT_VAULT_PASS_FILE") != "" {
		return vault.ResolvePassword(rootDir, "")
	}
	if _, err := os.Stat(filepath.Join(rootDir, ".vault_pass")); err == nil {
		return vault.ResolvePassword(rootDir, "")
	}
	p1, err := vault.PromptPassword("设置新 Vault 口令: ")
	if err != nil {
		return "", err
	}
	p2, err := vault.PromptPassword("再次确认 Vault 口令: ")
	if err != nil {
		return "", err
	}
	if p1 != p2 {
		return "", fmt.Errorf("两次输入的 Vault 口令不一致")
	}
	return p1, nil
}

func (a *appContext) readDecryptedVault() ([]byte, string, error) {
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		return nil, "", fmt.Errorf("缺少 %s（先执行 kt vault init）: %w", vf, err)
	}
	pw, err := vault.ResolvePassword(a.rootDir, "")
	if err != nil {
		return nil, "", err
	}
	if !vault.IsEncrypted(raw) {
		return raw, pw, nil
	}
	plain, err := vault.Decrypt(raw, pw)
	if err != nil {
		return nil, "", err
	}
	return plain, pw, nil
}

func (a *appContext) vaultView(stdout, stderr io.Writer) int {
	plain, _, err := a.readDecryptedVault()
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	_, _ = stdout.Write(plain)
	if len(plain) > 0 && plain[len(plain)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	return 0
}

func (a *appContext) vaultNames(stdout, stderr io.Writer) int {
	plain, _, err := a.readDecryptedVault()
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	for _, n := range vault.VariableNames(plain) {
		fmt.Fprintln(stdout, n)
	}
	return 0
}

func (a *appContext) vaultEdit(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少 %s，请先执行 kt vault init", vf))
		return 1
	}
	pw, err := vault.ResolvePassword(a.rootDir, "")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	plain := raw
	if vault.IsEncrypted(raw) {
		plain, err = vault.Decrypt(raw, pw)
		if err != nil {
			logErr(stderr, fmt.Sprintf("解密失败：%v", err))
			return 1
		}
	}

	tmp, err := os.CreateTemp("", "kt-vault-*.yml")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_ = tmp.Chmod(0600)
	if _, err := tmp.Write(plain); err != nil {
		_ = tmp.Close()
		logErr(stderr, err.Error())
		return 1
	}
	_ = tmp.Close()

	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = os.Getenv("VISUAL")
	}
	if editor == "" {
		if runtime.GOOS == "windows" {
			editor = "notepad.exe"
		} else {
			editor = "vi"
		}
	}
	cmd := exec.Command(editor, tmpPath)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		logErr(stderr, fmt.Sprintf("编辑器 %s 异常退出：%v", editor, err))
		return 1
	}

	updated, err := os.ReadFile(tmpPath)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	enc, err := vault.Encrypt(updated, pw)
	if err != nil {
		logErr(stderr, fmt.Sprintf("重新加密失败：%v", err))
		return 1
	}
	if err := writeFileAtomic(vf, enc, 0600); err != nil {
		logErr(stderr, fmt.Sprintf("写入 %s 失败：%v", vf, err))
		return 1
	}
	logInfo(stdout, "台账已保存并重新加密 ✓")
	return 0
}

func (a *appContext) vaultEncrypt(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少 %s", vf))
		return 1
	}
	if vault.IsEncrypted(raw) {
		logInfo(stdout, "已是密文，无需重复加密")
		return 0
	}
	pw, err := resolveNewOrExistingPassword(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	enc, err := vault.Encrypt(raw, pw)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if err := writeFileAtomic(vf, enc, 0600); err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	logInfo(stdout, "已加密 ✓")
	return 0
}

func (a *appContext) vaultDecrypt(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少 %s", vf))
		return 1
	}
	if !vault.IsEncrypted(raw) {
		logWarn(stderr, "台账当前已是明文状态")
		return 0
	}
	pw, err := vault.ResolvePassword(a.rootDir, "")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	plain, err := vault.Decrypt(raw, pw)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if err := writeFileAtomic(vf, plain, 0600); err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	logWarn(stdout, "当前是明文状态！改完必须执行：kt vault encrypt")
	return 0
}

func (a *appContext) vaultRekey(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少 %s", vf))
		return 1
	}
	oldPW, err := vault.ResolvePassword(a.rootDir, "输入当前 Vault 口令: ")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	plain := raw
	if vault.IsEncrypted(raw) {
		plain, err = vault.Decrypt(raw, oldPW)
		if err != nil {
			logErr(stderr, fmt.Sprintf("原口令解密失败：%v", err))
			return 1
		}
	}

	p1, err := vault.PromptPassword("输入新 Vault 口令: ")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	p2, err := vault.PromptPassword("再次确认新 Vault 口令: ")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if p1 != p2 {
		logErr(stderr, "两次输入的新口令不一致")
		return 1
	}
	enc, err := vault.Encrypt(plain, p1)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if err := writeFileAtomic(vf, enc, 0600); err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	logInfo(stdout, "Vault 口令已更换 ✓")
	return 0
}

func (a *appContext) vaultCheck(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少 %s", vf))
		return 1
	}
	if !vault.IsEncrypted(raw) {
		logErr(stderr, fmt.Sprintf("%s 是明文！请先执行 kt vault encrypt", vf))
		return 1
	}
	pw, err := vault.ResolvePassword(a.rootDir, "")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	plain, err := vault.Decrypt(raw, pw)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	res := vault.Preflight(plain)
	logInfo(stdout, fmt.Sprintf("解密成功 ✓（%s）", res.Message))
	if res.Code == vault.PreflightEmpty {
		logWarn(stderr, res.Message)
		return 1
	}
	return 0
}

func (a *appContext) vaultStatus(stdout, stderr io.Writer) int {
	vf := a.vaultFile()
	info, err := os.Stat(vf)
	if err != nil {
		logErr(stderr, fmt.Sprintf("缺少 %s，请先执行 kt vault init", vf))
		return 1
	}
	raw, err := os.ReadFile(vf)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	logStep(stdout, "台账状态")
	fmt.Fprintf(stdout, "  文件：%s\n", vf)
	if vault.IsEncrypted(raw) {
		fmt.Fprintln(stdout, "  加密：是（$ANSIBLE_VAULT）")
	} else {
		logWarn(stderr, "  加密：否 —— 这是明文文件，里面是真实口令，改完请执行 kt vault encrypt")
	}
	fmt.Fprintf(stdout, "  最后修改：%s\n", info.ModTime().Format("2006-01-02 15:04:05"))

	if _, err := os.Stat(filepath.Join(a.rootDir, "group_vars", "all_vault.yml")); err == nil {
		logWarn(stderr, "  另有旧台账 group_vars/all_vault.yml（不会被加载）")
	}
	if exInfo, err := os.Stat(a.vaultExample()); err == nil && exInfo.ModTime().After(info.ModTime()) {
		logWarn(stderr, "  group_vars/all/vault.yml.example 比台账还新 —— 确认没有把口令填进模板文件")
	}

	plain, _, err := a.readDecryptedVault()
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	fmt.Fprintln(stdout, "  解密字段预览（口令类已脱敏）：")
	fmt.Fprint(stdout, vault.MaskDump(plain))
	res := vault.Preflight(plain)
	fmt.Fprintf(stdout, "  预检结论：%s\n", strings.ReplaceAll(res.Message, "\n", " | "))
	return 0
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".kt-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
