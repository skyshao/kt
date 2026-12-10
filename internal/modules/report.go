package modules

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// SummaryDocument mirrors reports/prep-summary-<run_id>.json produced by summary.json.j2.
type SummaryDocument struct {
	RunID       string               `json:"run_id"`
	Mode        string               `json:"mode"`
	GeneratedAt string               `json:"generated_at"`
	Report      string               `json:"report"`
	Addr        map[string]string    `json:"addr"`
	Hosts       map[string][]Finding `json:"hosts"`
}

// WriteReport writes prep-report-<runID>.md and prep-summary-<runID>.json under <root>/reports.
func WriteReport(
	rootDir, runID, mode, reportTitle string,
	reports []HostReport,
	modTitles map[string]string,
) (mdPath string, jsonPath string, failCount int, warnCount int, err error) {
	repDir := filepath.Join(rootDir, "reports")
	if err = os.MkdirAll(repDir, 0755); err != nil {
		return "", "", 0, 0, err
	}

	sorted := make([]HostReport, len(reports))
	copy(sorted, reports)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	type modStat struct {
		OK, Warn, Fail, Info int
	}
	var modOrder []string
	modSeen := make(map[string]bool)
	stats := make(map[string]*modStat)

	var totalOK, totalWarn, totalFail, totalInfo int
	addrMap := make(map[string]string, len(sorted))
	hostsMap := make(map[string][]Finding, len(sorted))

	for _, hr := range sorted {
		addrMap[hr.Name] = hr.Addr
		if hr.Findings == nil {
			hostsMap[hr.Name] = []Finding{}
		} else {
			hostsMap[hr.Name] = hr.Findings
		}
		for _, f := range hr.Findings {
			if !modSeen[f.Module] {
				modSeen[f.Module] = true
				modOrder = append(modOrder, f.Module)
				stats[f.Module] = &modStat{}
			}
			st := stats[f.Module]
			switch f.Level {
			case "ok":
				st.OK++
				totalOK++
			case "warn":
				st.Warn++
				totalWarn++
			case "fail":
				st.Fail++
				totalFail++
			default:
				st.Info++
				totalInfo++
			}
		}
	}

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	relMD := fmt.Sprintf("reports/prep-report-%s.md", runID)
	mdPath = filepath.Join(repDir, fmt.Sprintf("prep-report-%s.md", runID))
	jsonPath = filepath.Join(repDir, fmt.Sprintf("prep-summary-%s.json", runID))

	sumDoc := SummaryDocument{
		RunID:       runID,
		Mode:        mode,
		GeneratedAt: nowStr,
		Report:      relMD,
		Addr:        addrMap,
		Hosts:       hostsMap,
	}
	jBytes, err := json.MarshalIndent(sumDoc, "", "  ")
	if err != nil {
		return "", "", 0, 0, err
	}
	if err := os.WriteFile(jsonPath, append(jBytes, '\n'), 0644); err != nil {
		return "", "", 0, 0, err
	}

	if reportTitle == "" {
		reportTitle = "K8s 安装前置检查报告"
	}
	titleOf := func(m string) string {
		if t, ok := modTitles[m]; ok && t != "" {
			return t
		}
		return m
	}

	var md strings.Builder
	md.WriteString(fmt.Sprintf("# %s\n\n", reportTitle))
	md.WriteString("| 项目 | 值 |\n| --- | --- |\n")
	md.WriteString(fmt.Sprintf("| 执行时间 | %s |\n", nowStr))
	md.WriteString(fmt.Sprintf("| run_id | `%s` |\n", runID))
	md.WriteString(fmt.Sprintf("| 模式 | %s |\n", mode))
	md.WriteString(fmt.Sprintf("| 节点数 | %d |\n", len(sorted)))
	md.WriteString(fmt.Sprintf("| 检查模块 | %s |\n", strings.Join(modOrder, "、")))
	md.WriteString("| 工具 | kt（不安装 K8s，只做安装前置） |\n\n")

	md.WriteString("## 一、总体结论\n\n")
	if totalFail == 0 {
		md.WriteString("> **GO** —— 未发现阻塞项。可以交给安装方执行 KubeKey 部署。\n\n")
	} else {
		md.WriteString(fmt.Sprintf("> **NO-GO** —— 存在 **%d** 项阻塞，需先解决。阻塞项见第三节。\n\n", totalFail))
	}
	md.WriteString(fmt.Sprintf("- 通过 **%d** 项，告警 **%d** 项，阻塞 **%d** 项，提示 **%d** 项。\n\n", totalOK, totalWarn, totalFail, totalInfo))

	md.WriteString("## 二、模块汇总\n\n")
	md.WriteString("| 模块 | 名称 | 通过 | 告警 | 阻塞 |\n| --- | --- | ---: | ---: | ---: |\n")
	for _, m := range modOrder {
		st := stats[m]
		failCell := "—"
		if st.Fail > 0 {
			failCell = fmt.Sprintf("%d", st.Fail)
		}
		md.WriteString(fmt.Sprintf("| `%s` | %s | %d | %d | %s |\n", m, titleOf(m), st.OK, st.Warn, failCell))
	}
	md.WriteByte('\n')

	md.WriteString("## 三、阻塞项（必须解决后才能交接）\n\n")
	if totalFail == 0 {
		md.WriteString("_无。_\n\n")
	} else {
		md.WriteString("| 主机 | 模块 | 检查项 | 说明 |\n| --- | --- | --- | --- |\n")
		for _, hr := range sorted {
			for _, f := range hr.Findings {
				if f.Level == "fail" {
					md.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", hr.Name, titleOf(f.Module), f.Item, f.Detail))
				}
			}
		}
		md.WriteByte('\n')
	}

	md.WriteString("## 四、告警项（建议处理，不阻断安装）\n\n")
	if totalWarn == 0 {
		md.WriteString("_无。_\n\n")
	} else {
		md.WriteString("| 主机 | 模块 | 检查项 | 说明 |\n| --- | --- | --- | --- |\n")
		for _, hr := range sorted {
			for _, f := range hr.Findings {
				if f.Level == "warn" {
					md.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", hr.Name, titleOf(f.Module), f.Item, f.Detail))
				}
			}
		}
		md.WriteByte('\n')
	}

	md.WriteString("## 五、节点概览\n\n")
	md.WriteString("| 主机 | IP | NTP 实现 | containerd | docker | 端口冲突 | 阻塞 | 告警 |\n| --- | --- | --- | --- | --- | --- | ---: | ---: |\n")
	for _, hr := range sorted {
		fCnt, wCnt := 0, 0
		for _, f := range hr.Findings {
			if f.Level == "fail" {
				fCnt++
			} else if f.Level == "warn" {
				wCnt++
			}
		}
		fCell, wCell := "—", "—"
		if fCnt > 0 {
			fCell = fmt.Sprintf("%d", fCnt)
		}
		if wCnt > 0 {
			wCell = fmt.Sprintf("%d", wCnt)
		}
		ntpFam := emptyDash(hr.TimeInfo.Family)
		ctr := emptyDash(hr.RuntimeInfo.Containerd)
		dck := emptyDash(hr.RuntimeInfo.Docker)
		conf := hr.PortsInfo.Conflict
		if conf == "" {
			conf = "无"
		}
		md.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s | %s |\n",
			hr.Name, hr.Addr, ntpFam, ctr, dck, conf, fCell, wCell))
	}
	md.WriteByte('\n')

	md.WriteString("## 六、分模块明细\n\n")
	lvlMap := map[string]string{"ok": "通过", "warn": "告警", "fail": "阻塞", "info": "提示"}
	for _, m := range modOrder {
		md.WriteString(fmt.Sprintf("### %s（`%s`）\n\n", titleOf(m), m))
		md.WriteString("| 主机 | 检查项 | 结论 | 说明 |\n| --- | --- | --- | --- |\n")
		for _, hr := range sorted {
			for _, f := range hr.Findings {
				if f.Module == m {
					lvlText := lvlMap[f.Level]
					if lvlText == "" {
						lvlText = f.Level
					}
					md.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", hr.Name, f.Item, lvlText, f.Detail))
				}
			}
		}
		md.WriteByte('\n')
	}

	if err := os.WriteFile(mdPath, []byte(md.String()), 0644); err != nil {
		return "", "", 0, 0, err
	}
	return mdPath, jsonPath, totalFail, totalWarn, nil
}

func emptyDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// RenderOverview renders the CJK-width-aligned terminal overview table matching lib/summary.py.
func RenderOverview(reports []HostReport, reportRelPath string, color bool) string {
	sorted := make([]HostReport, len(reports))
	copy(sorted, reports)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	wrap := func(code, text string) string {
		if !color {
			return text
		}
		return "\033[" + code + "m" + text + "\033[0m"
	}

	type row struct {
		name      string
		addr      string
		ok, warn  int
		fail      int
		verdict   string
		failItems []Finding
	}
	var rows []row
	nameW := displayWidth("主机")
	addrW := displayWidth("地址")

	for _, hr := range sorted {
		var okN, warnN, failN int
		var fails []Finding
		for _, f := range hr.Findings {
			switch f.Level {
			case "ok":
				okN++
			case "warn":
				warnN++
			case "fail":
				failN++
				fails = append(fails, f)
			}
		}
		v := "未检查"
		if len(hr.Findings) > 0 {
			if failN > 0 {
				v = "不通过"
			} else {
				v = "通过"
			}
		}
		addr := hr.Addr
		if addr == "" {
			addr = "—"
		}
		if w := displayWidth(hr.Name); w > nameW {
			nameW = w
		}
		if w := displayWidth(addr); w > addrW {
			addrW = w
		}
		rows = append(rows, row{
			name:      hr.Name,
			addr:      addr,
			ok:        okN,
			warn:      warnN,
			fail:      failN,
			verdict:   v,
			failItems: fails,
		})
	}

	if len(rows) == 0 {
		return wrap("33", "本轮没有任何检查结论") + "\n"
	}

	var sb strings.Builder
	sb.WriteByte('\n')
	head := fmt.Sprintf("  %s  %s  %s  %s  %s  %s",
		padDisplay("主机", nameW), padDisplay("地址", addrW),
		padDisplay("通过", 4), padDisplay("告警", 4), padDisplay("阻塞", 4), "结论")
	sb.WriteString(wrap("1", head) + "\n")

	var totalFail, totalWarn, badN int
	for _, r := range rows {
		totalFail += r.fail
		totalWarn += r.warn
		vStr := r.verdict
		switch r.verdict {
		case "不通过":
			badN++
			vStr = wrap("31", r.verdict)
		case "通过":
			vStr = wrap("32", r.verdict)
		default:
			vStr = wrap("2", r.verdict)
		}
		sb.WriteString(fmt.Sprintf("  %s  %s  %4d  %4d  %4d  %s\n",
			padDisplay(r.name, nameW), padDisplay(r.addr, addrW), r.ok, r.warn, r.fail, vStr))
	}

	if badN > 0 {
		sb.WriteString("\n" + wrap("1", "  阻塞项：") + "\n")
		for _, r := range rows {
			if r.verdict != "不通过" {
				continue
			}
			limit := len(r.failItems)
			if limit > 3 {
				limit = 3
			}
			for _, it := range r.failItems[:limit] {
				label := it.Item
				if it.Module != "" {
					label = it.Module + " · " + it.Item
				}
				sb.WriteString(fmt.Sprintf("    %s %s\n", wrap("31", "✗"), label))
				if d := truncDisplay(it.Detail, 56); d != "" {
					sb.WriteString(wrap("2", "      "+d) + "\n")
				}
			}
			if len(r.failItems) > 3 {
				sb.WriteString(wrap("2", fmt.Sprintf("      … 另有 %d 条阻塞，见报告", len(r.failItems)-3)) + "\n")
			}
		}
	}

	sb.WriteByte('\n')
	if totalFail == 0 {
		sum := fmt.Sprintf("GO —— %d 台主机全部通过", len(rows))
		if totalWarn > 0 {
			sum += fmt.Sprintf("，%d 项告警（不阻断安装）", totalWarn)
		}
		sb.WriteString("  " + wrap("32", sum) + "\n")
	} else {
		sum := fmt.Sprintf("NO-GO —— %d 项阻塞，%d 台主机中 %d 台不通过", totalFail, len(rows), badN)
		if totalWarn > 0 {
			sum += fmt.Sprintf("，另有 %d 项告警", totalWarn)
		}
		sb.WriteString("  " + wrap("31", sum) + "\n")
	}
	if reportRelPath != "" {
		sb.WriteString("  " + wrap("2", "明细："+reportRelPath) + "\n")
	}
	return sb.String()
}

func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		if isWideRune(r) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func isWideRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana) ||
		(r >= 0xFF01 && r <= 0xFF60) || (r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x3000 && r <= 0x303F)
}

func padDisplay(s string, target int) string {
	diff := target - displayWidth(s)
	if diff <= 0 {
		return s
	}
	return s + strings.Repeat(" ", diff)
}

func truncDisplay(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if displayWidth(s) <= limit {
		return s
	}
	var out strings.Builder
	used := 0
	for _, r := range s {
		w := 1
		if isWideRune(r) {
			w = 2
		}
		if used+w > limit-1 {
			break
		}
		out.WriteRune(r)
		used += w
	}
	return out.String() + "…"
}
