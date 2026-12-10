package performance

import (
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	"voice-qa/internal/perfetto"
)

type StartupReportGroup struct {
	Label string                  `json:"label"`
	Runs  []perfetto.LaunchResult `json:"runs"`
}

type CompleteReport struct {
	Title              string               `json:"title"`
	GeneratedAt        string               `json:"generatedAt"`
	OutputDir          string               `json:"-"`
	StartupThresholdMS float64              `json:"startupThresholdMs"`
	StartupGroups      []StartupReportGroup `json:"startupGroups"`
	Sessions           []Result             `json:"sessions"`
}

type completeColumn struct {
	device   DeviceResult
	protocol Protocol
	label    string
	issues   []string
	present  bool
	batch    int
	root     string
}

type completeRow struct {
	name  string
	value func(completeColumn) string
}

// BuildCompleteReport uses saved evidence only; it never starts another device test.
func BuildCompleteReport(input CompleteReport) (string, error) {
	if input.StartupThresholdMS <= 0 || math.IsNaN(input.StartupThresholdMS) || math.IsInf(input.StartupThresholdMS, 0) {
		return "", fmt.Errorf("完整加载建议阈值必须大于 0")
	}
	var columns []completeColumn
	seen := map[string]bool{}
	packageName := ""
	checkPackage := func(name string) error {
		if !packageNamePattern.MatchString(name) {
			return fmt.Errorf("结果缺少有效应用包名")
		}
		if packageName != "" && packageName != name {
			return fmt.Errorf("所选结果包含不同应用包名，请分别生成报告")
		}
		packageName = name
		return nil
	}
	var issues []string
	for sessionIndex, session := range input.Sessions {
		if err := checkPackage(session.Protocol.Package); err != nil {
			return "", err
		}
		limits := session.Protocol.Thresholds
		for _, limit := range []float64{limits.CPUAveragePercent, limits.CPUPeakPercent, limits.PSSAverageMB, limits.JankyFramesPercent, limits.FrameP90MS} {
			if limit <= 0 || math.IsNaN(limit) || math.IsInf(limit, 0) {
				return "", fmt.Errorf("批次 %d 缺少有效建议阈值，请检查原始采集协议", sessionIndex+1)
			}
		}
		var devices []string
		deviceSet := map[string]bool{}
		for _, serial := range session.Protocol.Devices {
			if !deviceSet[serial] {
				devices = append(devices, serial)
				deviceSet[serial] = true
			}
		}
		for _, device := range session.Results {
			found := false
			for _, serial := range devices {
				found = found || serial == device.Serial
			}
			if !found {
				devices = append(devices, device.Serial)
			}
		}
		if len(devices) == 0 {
			return "", fmt.Errorf("综合性能结果没有设备信息")
		}
		for _, serial := range devices {
			if strings.TrimSpace(serial) == "" {
				return "", fmt.Errorf("结果缺少设备标识")
			}
			column := completeColumn{device: DeviceResult{Serial: serial}, protocol: session.Protocol, batch: sessionIndex + 1, root: session.ResultDir}
			for _, device := range session.Results {
				if device.Serial == serial {
					column.device, column.present = device, true
					break
				}
			}
			if !column.present {
				column.issues = append(column.issues, "综合性能未完成或未采集")
			} else {
				column.issues = append(column.issues, assessDevice(column.device, session.Protocol.Thresholds).Issues...)
				if column.device.Logcat.UniqueLineCount == 0 {
					column.issues = append(column.issues, "无有效日志证据，不能确认崩溃、ANR 与音频焦点")
				}
				if column.device.GfxInfo.TotalFrames <= 0 || column.device.GfxInfo.P90MS <= 0 {
					column.issues = append(column.issues, "帧统计或帧 P90 数据不足")
				}
				if s := column.device.Samples; s.Threads.Count != s.SampleCount {
					column.issues = append(column.issues, fmt.Sprintf("线程有效采样不足：%d/%d", s.Threads.Count, s.SampleCount))
				}
			}
			if session.Stopped {
				column.issues = append(column.issues, "本批次被停止，结果仅代表已采集部分")
			}
			for _, runError := range session.Errors {
				if runError.Serial == "" || runError.Serial == serial {
					column.issues = append(column.issues, runError.Message)
				}
			}
			columns = append(columns, column)
			seen[serial] = true
		}
	}
	for _, group := range input.StartupGroups {
		if len(group.Runs) == 0 {
			return "", fmt.Errorf("启动分组没有测试记录")
		}
		for _, run := range group.Runs {
			if err := checkPackage(run.PackageName); err != nil {
				return "", err
			}
			if strings.TrimSpace(run.Serial) == "" {
				return "", fmt.Errorf("启动记录缺少设备标识")
			}
			if !seen[run.Serial] {
				columns = append(columns, completeColumn{device: DeviceResult{Serial: run.Serial}, label: deviceDisplaySerial(run.Serial), issues: []string{"未选择该设备的综合性能结果"}})
				seen[run.Serial] = true
			}
		}
	}
	if len(columns) == 0 || len(columns) > 32 {
		return "", fmt.Errorf("请选择有效测试结果，单份报告最多展示 32 个设备批次")
	}
	completeColumnLabels(columns, len(input.Sessions) > 1)
	for i := range columns {
		column := &columns[i]
		coldGroups := completeColdGroups(input.StartupGroups, column.device.Serial)
		if len(coldGroups) == 0 {
			column.issues = append(column.issues, "缺少 force-stop 或实测冷启动记录，完整可操作时间为 N/A")
		}
		for _, group := range coldGroups {
			primary, source := completeStartupPrimaryValues(group)
			if len(primary) == 0 {
				column.issues = append(column.issues, "冷启动缺少有效手动完整加载计时，不能用 TotalTime 替代")
			} else if mean := metricStats(primary).Mean; mean > input.StartupThresholdMS {
				if source == "total" {
					column.issues = append(column.issues, fmt.Sprintf("冷启动 TotalTime 平均值 %.2f ms 超过建议值 %.0f ms", mean, input.StartupThresholdMS))
				} else {
					column.issues = append(column.issues, fmt.Sprintf("手动完整加载平均值 %.2f ms 超过建议值 %.0f ms", mean, input.StartupThresholdMS))
				}
			}
		}
		for _, group := range input.StartupGroups {
			for _, run := range group.Runs {
				if run.Serial == column.device.Serial && !run.Success {
					column.issues = append(column.issues, "存在启动失败记录："+run.Message)
				}
			}
		}
		for _, issue := range column.issues {
			issues = append(issues, column.label+"："+issue)
		}
	}
	var b strings.Builder
	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = "应用性能测试报告"
	}
	fmt.Fprintf(&b, "# %s\n\n> 应用包名：%s  \n> 生成时间：%s  \n> 设备：%d 台；综合性能批次：%d；启动条件分组：%d。\n\n", completeText(title), completeText(packageName), completeText(input.GeneratedAt), len(seen), len(input.Sessions), len(input.StartupGroups))
	completeConclusion(&b, input, columns, len(issues) == 0)
	b.WriteString("### 1.1 核心指标\n\n")
	completeCoreTable(&b, columns, input)
	b.WriteString("### 1.2 名词与统计口径\n\n| 术语 | 含义 |\n|---|---|\n| 手动完整加载 | 操作者确认页面完全加载并可继续操作的总等待时间，包含人工判断误差。 |\n| TotalTime / WaitTime | Activity 首帧相关辅助指标，不替代完整可操作时间。 |\n| CPU | top 主进程离散采样；100% 约相当于一个核心，峰值不是未采样时刻的绝对峰值。 |\n| PSS / MiB | 比例分摊共享内存后的占用，1024 KiB = 1 MiB；RSS 不与 PSS 相加。 |\n| P90 | 90% 分位值；采样数据按线性插值计算，帧分位数保留 gfxinfo 输出。 |\n| N/A | 未采集或证据不足，不等于 0 或通过。 |\n\n")
	b.WriteString("## 2. 测试范围与数据边界\n\n本报告只汇总所选已保存记录，不执行新点击、启动、停止或清数据命令。设备、启动条件和综合性能批次分别统计，不计算跨设备平均值。启动记录未保存 APK 版本及哈希，因此与综合性能结果仅按设备和包名关联，不据此宣称同一 APK 或同一时间窗口。\n\n")
	completeEnvironmentSection(&b, columns)
	b.WriteString("## 4. 测试方法\n\n")
	for i, session := range input.Sessions {
		p := session.Protocol
		fmt.Fprintf(&b, "- 批次 %d：%s；%d 个场景 × %d 轮；交互后等待 %d ms；CPU 平均/峰值建议值 %.1f%%/%.1f%%，PSS %.1f MiB，Janky %.1f%%，帧 P90 %.1f ms。\n", i+1, completeText(p.CreatedAt), len(p.Scenarios), p.Rounds, p.SettleMilliseconds, p.Thresholds.CPUAveragePercent, p.Thresholds.CPUPeakPercent, p.Thresholds.PSSAverageMB, p.Thresholds.JankyFramesPercent, p.Thresholds.FrameP90MS)
	}
	b.WriteString("\n综合性能采集前应用需已在前台；场景 -1,-1 仅采样不点击。CPU 来自 top 和既有 /proc 区间统计，内存来自 meminfo；采集会尝试清空 logcat、重置 gfxinfo 并保存前后证据。本次导出不会重复执行这些操作。\n\n")
	completeStartupSection(&b, input)
	completeResourceSections(&b, columns)
	for i := range issues {
		issues[i] = completeText(issues[i])
	}
	writeRecommendationsSection(&b, issues)
	b.WriteString("未选择同条件历史基线，不生成版本提升百分比；示例报告中的历史数值、额外对照和人工诊断不会套用到本次结果。\n\n")
	b.WriteString("## 12. 证据与产物\n\n本目录的 `report-data.json` 保存本次选择及数据快照；下方链接指向原采集证据，移动报告时需同时保留原始结果目录。\n\n")
	for i, session := range input.Sessions {
		fmt.Fprintf(&b, "- 批次 %d：[结构化结果](%s) / [采集协议](%s)\n", i+1, completeLink(input.OutputDir, filepath.Join(session.ResultDir, "combined-results.json")), completeLink(input.OutputDir, filepath.Join(session.ResultDir, "protocol.json")))
		for _, d := range session.Results {
			fmt.Fprintf(&b, "  - %s：[样本 CSV](%s) / [汇总](%s) / [前截图](%s) / [后截图](%s) / [连续日志](%s) / [gfxinfo](%s)\n", completeText(deviceDisplayName(d)), completeLink(input.OutputDir, filepath.Join(d.ResultDir, "samples.csv")), completeLink(input.OutputDir, filepath.Join(d.ResultDir, "summary.json")), completeLink(input.OutputDir, filepath.Join(d.ResultDir, "screen-before.png")), completeLink(input.OutputDir, filepath.Join(d.ResultDir, "screen-after.png")), completeLink(input.OutputDir, filepath.Join(d.ResultDir, "logcat-live.txt")), completeLink(input.OutputDir, filepath.Join(d.ResultDir, "gfxinfo-final.txt")))
		}
	}
	for _, group := range input.StartupGroups {
		for _, run := range group.Runs {
			fmt.Fprintf(&b, "- 启动 %s / %s：[metadata.json](%s)\n", completeText(run.Serial), completeText(run.Timestamp), completeLink(input.OutputDir, filepath.Join(run.ResultDir, "metadata.json")))
		}
	}
	b.WriteString("\n## 13. 限制说明\n\n1. 手动计时优先用于完整加载结论；自动停止、超时和失败记录不计入手动耗时。force-stop 未启用的记录不冒充冷启动。\n2. 不同启动参数、不同批次、APK 版本及时间窗口不混算；同设备重复测试以批次分别展示。\n3. top 离散采样可能遗漏瞬时峰值；gfxinfo 不代表真实屏幕 FPS 或服务端首字、首音时延。\n4. 日志事件缺失不能证明长期零故障；FATAL 与 am_crash 分开列出，避免把同一崩溃简单重复相加。\n5. 没有独立采集停止/恢复焦点、真实音频质量、ASR 准确率、长稳、弱网、功耗与温升，本报告不对此作通过判定。\n6. 网络未保存独立读取窗口，不能用交互时长冒算吞吐；/proc CPU 保留原采集口径，不冒充示例中的另测辅助样本。\n")
	return b.String(), nil
}

func completeColumnLabels(columns []completeColumn, multipleBatches bool) {
	models := map[string]map[string]bool{}
	for _, c := range columns {
		model := strings.TrimSpace(c.device.Metadata.Model)
		if models[model] == nil {
			models[model] = map[string]bool{}
		}
		models[model][c.device.Serial] = true
	}
	for i := range columns {
		c := &columns[i]
		model := strings.TrimSpace(c.device.Metadata.Model)
		c.label = model
		if model == "" {
			c.label = deviceDisplaySerial(c.device.Serial)
		} else if len(models[model]) > 1 {
			c.label += "（" + c.device.Serial + "）"
		}
		if multipleBatches && c.batch > 0 {
			c.label += fmt.Sprintf(" / 批次 %d", c.batch)
		}
	}
}

func completeCoreTable(b *strings.Builder, columns []completeColumn, input CompleteReport) {
	limitText := func(get func(Thresholds) float64, unit string) string {
		limit := 0.0
		for _, c := range columns {
			value := get(c.protocol.Thresholds)
			if value <= 0 {
				continue
			}
			if limit > 0 && value != limit {
				return "按各批次建议值，见第 4 节"
			}
			limit = value
		}
		if limit == 0 {
			return "N/A（未选择综合性能批次）"
		}
		return fmt.Sprintf("<= %g%s", limit, unit)
	}
	rows := []struct {
		name, criterion string
		value           func(completeColumn) string
	}{
		{"冷启动到完全可操作", fmt.Sprintf("<= %g ms", input.StartupThresholdMS), func(c completeColumn) string {
			groups := completeColdGroups(input.StartupGroups, c.device.Serial)
			if len(groups) > 1 {
				return fmt.Sprintf("%d 组启动条件，详见第 5 节", len(groups))
			}
			if len(groups) == 0 {
				return "-"
			}
			primary, source := completeStartupPrimaryValues(groups[0])
			s := metricStats(primary)
			if source == "total" {
				if s.Count == 0 {
					return "-"
				}
				status := "达标"
				if s.Mean > input.StartupThresholdMS {
					status = "超阈值待复核"
				}
				return fmt.Sprintf("%.2f ms（TotalTime，%s）", s.Mean, status)
			}
			return completeThreshold(s.Mean, s.Count > 0, input.StartupThresholdMS, " ms", 2)
		}},
		{"交互 PSS 平均", limitText(func(t Thresholds) float64 { return t.PSSAverageMB }, " MiB"), func(c completeColumn) string {
			s := c.device.Samples.PSSKB
			return completeThreshold(s.Mean/1024, s.Count > 0, c.protocol.Thresholds.PSSAverageMB, " MiB", 1)
		}},
		{"交互 CPU 平均（top）", limitText(func(t Thresholds) float64 { return t.CPUAveragePercent }, "%"), func(c completeColumn) string {
			s := c.device.Samples.TopCPUPercent
			return completeThreshold(s.Mean, s.Count > 0, c.protocol.Thresholds.CPUAveragePercent, "%", 2)
		}},
		{"交互 CPU 样本峰值（top）", limitText(func(t Thresholds) float64 { return t.CPUPeakPercent }, "%"), func(c completeColumn) string {
			s := c.device.Samples.TopCPUPercent
			return completeThreshold(s.Max, s.Count > 0, c.protocol.Thresholds.CPUPeakPercent, "%", 2)
		}},
		{"Janky frames", limitText(func(t Thresholds) float64 { return t.JankyFramesPercent }, "%"), func(c completeColumn) string {
			g := c.device.GfxInfo
			return completeThreshold(g.JankyPercent, g.Available && g.TotalFrames > 0, c.protocol.Thresholds.JankyFramesPercent, "%", 2)
		}},
		{"P90 帧耗时", limitText(func(t Thresholds) float64 { return t.FrameP90MS }, " ms"), func(c completeColumn) string {
			g := c.device.GfxInfo
			return completeThreshold(g.P90MS, g.Available && g.P90MS > 0, c.protocol.Thresholds.FrameP90MS, " ms", -1)
		}},
		{"崩溃 / ANR", "0 / 0", func(c completeColumn) string {
			if !c.present || c.device.Logcat.UniqueLineCount == 0 {
				return "-（无日志证据）"
			}
			l := c.device.Logcat
			if l.FatalExceptionCount == 0 && l.AMCrashCount == 0 {
				return fmt.Sprintf("0 / %d（观察值）", l.ANRCount)
			}
			return fmt.Sprintf("FATAL %d、am_crash %d / %d（观察值）", l.FatalExceptionCount, l.AMCrashCount, l.ANRCount)
		}},
		{"AudioFocus 请求速率", "无正式数值阈值，避免连续重复申请", func(c completeColumn) string {
			if !c.present || c.device.Logcat.UniqueLineCount == 0 {
				return "-（无日志证据）"
			}
			l := c.device.Logcat
			return fmt.Sprintf("%.3f 次/s；%d 次", l.AudioFocusRequestsPerSecond, l.AudioFocusRequestCount)
		}},
	}
	for start := 0; start < len(columns); start += completeTableMaxColumns {
		end := start + completeTableMaxColumns
		if end > len(columns) {
			end = len(columns)
		}
		chunk := columns[start:end]
		if len(columns) > completeTableMaxColumns {
			fmt.Fprintf(b, "> 设备分表（第 %d–%d 列，共 %d 列）\n\n", start+1, end, len(columns))
		}
		b.WriteString("| 指标 | 建议阈值/口径 |")
		for _, c := range chunk {
			fmt.Fprintf(b, " %s |", completeCellText(c.label))
		}
		b.WriteString("\n|---|---|")
		for range chunk {
			b.WriteString("---|")
		}
		b.WriteString("\n")
		for _, row := range rows {
			// Criteria are generated from validated numbers, not evidence text.
			fmt.Fprintf(b, "| %s | %s |", row.name, row.criterion)
			for _, c := range chunk {
				fmt.Fprintf(b, " %s |", completeCellText(row.value(c)))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("内存沿用 1024 换算方式，本报告规范标作 MiB；CPU 100% 约等于占用一个核心，允许出现大于 100% 的数值。\n\n- / N/A 表示未采集或证据不足；超过建议值标为“超阈值待复核”，不自动认定为“可接受”。FATAL 与 am_crash 可能记录同一崩溃，不直接相加，明细见第 9 节。\n\n")
}

func isColdLaunchGroup(group StartupReportGroup) bool {
	if len(group.Runs) == 0 {
		return false
	}
	for _, run := range group.Runs {
		if !run.IsColdLaunch() {
			return false
		}
	}
	return true
}

func isBatchStartupGroup(group StartupReportGroup) bool {
	for _, run := range group.Runs {
		if run.StopReason == "batch" {
			return true
		}
	}
	return false
}

// completeStartupPrimaryValues 优先返回有效手动完整加载耗时；若为机器批量自动测试（无手动计时），则按 TotalTime 计算。
func completeStartupPrimaryValues(group StartupReportGroup) ([]float64, string) {
	if manual := completeStartupValues(group, "manual"); len(manual) > 0 {
		return manual, "manual"
	}
	if isBatchStartupGroup(group) {
		if total := completeStartupValues(group, "total"); len(total) > 0 {
			return total, "total"
		}
	}
	return nil, ""
}

func completeColdGroups(groups []StartupReportGroup, serial string) []StartupReportGroup {
	var result []StartupReportGroup
	for _, group := range groups {
		if len(group.Runs) > 0 && group.Runs[0].Serial == serial && isColdLaunchGroup(group) {
			result = append(result, group)
		}
	}
	return result
}

func completeResourceSections(b *strings.Builder, columns []completeColumn) {
	b.WriteString("## 6. CPU 表现\n\n")
	statsText := func(s MetricStats, scale float64, unit string) string {
		if s.Count == 0 {
			return "N/A"
		}
		return fmt.Sprintf("%.2f / %.2f / %.2f / %.2f%s", s.Mean/scale, s.P90/scale, s.Min/scale, s.Max/scale, unit)
	}
	completeTable(b, columns, []completeRow{
		{"样本数（实际 / 计划）", func(c completeColumn) string {
			if !c.present {
				return "N/A"
			}
			return fmt.Sprintf("%d / %d", c.device.Samples.SampleCount, c.device.Rounds*c.device.ScenariosPerRound)
		}},
		{"top CPU 平均 / P90 / 最小 / 最大", func(c completeColumn) string { return statsText(c.device.Samples.TopCPUPercent, 1, "%") }},
		{"/proc 区间 CPU 样本数", func(c completeColumn) string {
			return completeNumber(float64(c.device.Samples.IntervalCPUPercent.Count), c.device.Samples.IntervalCPUPercent.Count > 0, "")
		}},
		{"/proc 区间 CPU 平均 / P90 / 最小 / 最大", func(c completeColumn) string { return statsText(c.device.Samples.IntervalCPUPercent, 1, "%") }},
	})
	b.WriteString("### 6.1 各业务场景\n\n")
	var names []string
	seen := map[string]bool{}
	for _, c := range columns {
		for _, s := range c.device.Samples.PerScenario {
			if !seen[s.ScenarioName] {
				seen[s.ScenarioName] = true
				names = append(names, s.ScenarioName)
			}
		}
	}
	var rows []completeRow
	for _, name := range names {
		rows = append(rows, completeRow{name, func(c completeColumn) string {
			var parts []string
			for _, s := range c.device.Samples.PerScenario {
				if s.ScenarioName == name {
					parts = append(parts, fmt.Sprintf("场景%d：%s / %s（%d 样本）", s.ScenarioIndex+1, completeNumber(s.TopCPUPercent.Mean, s.TopCPUPercent.Count > 0, "%"), completeNumber(s.PSSKB.Mean/1024, s.PSSKB.Count > 0, " MiB"), s.SampleCount))
				}
			}
			if len(parts) == 0 {
				return "N/A"
			}
			return strings.Join(parts, "；")
		}})
	}
	if len(rows) > 0 {
		completeTable(b, columns, rows)
	} else {
		b.WriteString("N/A：无场景采样。\n\n")
	}
	b.WriteString("每格为该场景 CPU / PSS 平均值；同名场景按原序号区分，不能视为该业务的独占成本。\n\n## 7. 内存表现\n\n")
	completeTable(b, columns, []completeRow{
		{"PSS 平均 / P90 / 最小 / 最大", func(c completeColumn) string { return statsText(c.device.Samples.PSSKB, 1024, " MiB") }},
		{"测试前 / 后 PSS", func(c completeColumn) string {
			d := c.device
			return completeNumber(float64(d.MemoryBefore.PSSKB)/1024, d.MemoryBefore.Available, " MiB") + " / " + completeNumber(float64(d.MemoryFinal.PSSKB)/1024, d.MemoryFinal.Available, " MiB")
		}},
		{"PSS 前后差值", func(c completeColumn) string {
			d := c.device
			return completeNumber(float64(d.MemoryFinal.PSSKB-d.MemoryBefore.PSSKB)/1024, d.MemoryBefore.Available && d.MemoryFinal.Available, " MiB")
		}},
		{"线程最小 / 最大", func(c completeColumn) string {
			s := c.device.Samples.Threads
			return completeNumber(s.Min, s.Count > 0, "") + " / " + completeNumber(s.Max, s.Count > 0, "")
		}},
		{"主进程 RSS 平均 / P90 / 最小 / 最大", func(c completeColumn) string { return statsText(c.device.Samples.VMRSSKB, 1024, " MiB") }},
		{"WebView 前 / 后", func(c completeColumn) string {
			d := c.device
			return completeNumber(float64(d.MemoryBefore.WebViews), d.MemoryBefore.Available, "") + " / " + completeNumber(float64(d.MemoryFinal.WebViews), d.MemoryFinal.Available, "")
		}},
	})
	b.WriteString("### 7.1 测试后内存构成\n\n")
	var memoryRows []completeRow
	for _, item := range []struct {
		name  string
		value func(MemorySnapshot) int64
	}{
		{"Java Heap", func(m MemorySnapshot) int64 { return m.JavaHeapKB }},
		{"Native Heap", func(m MemorySnapshot) int64 { return m.NativeHeapKB }},
		{"Code", func(m MemorySnapshot) int64 { return m.CodeKB }},
		{"Private Other", func(m MemorySnapshot) int64 { return m.PrivateOtherKB }},
		{"System", func(m MemorySnapshot) int64 { return m.SystemKB }},
		{"TOTAL PSS", func(m MemorySnapshot) int64 { return m.PSSKB }},
	} {
		memoryRows = append(memoryRows, completeRow{item.name, func(c completeColumn) string {
			return completeNumber(float64(item.value(c.device.MemoryFinal))/1024, c.device.MemoryFinal.Available, " MiB")
		}})
	}
	completeTable(b, columns, memoryRows)
	b.WriteString("Stack 与 Graphics 未保存在既有结构化结果中，不填零；短时 PSS 差值不能单独证明内存泄漏。未采集进程重启对照时，不生成示例中的额外对照结论。\n\n## 8. 渲染流畅度\n\n")
	var gfxRows []completeRow
	for _, item := range []struct {
		name, unit string
		value      func(GfxMetrics) float64
	}{
		{"统计帧数", "", func(g GfxMetrics) float64 { return float64(g.TotalFrames) }},
		{"卡顿帧数", "", func(g GfxMetrics) float64 { return float64(g.JankyFrames) }},
		{"Janky frames", "%", func(g GfxMetrics) float64 { return g.JankyPercent }},
		{"P50", " ms", func(g GfxMetrics) float64 { return g.P50MS }},
		{"P90", " ms", func(g GfxMetrics) float64 { return g.P90MS }},
		{"P95", " ms", func(g GfxMetrics) float64 { return g.P95MS }},
		{"P99", " ms", func(g GfxMetrics) float64 { return g.P99MS }},
		{"Missed Vsync", "", func(g GfxMetrics) float64 { return float64(g.MissedVsync) }},
		{"High input latency", "", func(g GfxMetrics) float64 { return float64(g.HighInputLatency) }},
		{"Slow UI thread", "", func(g GfxMetrics) float64 { return float64(g.SlowUIThread) }},
		{"Slow bitmap uploads", "", func(g GfxMetrics) float64 { return float64(g.SlowBitmapUploads) }},
		{"Slow draw commands", "", func(g GfxMetrics) float64 { return float64(g.SlowDrawCommands) }},
		{"Frame deadline missed", "", func(g GfxMetrics) float64 { return float64(g.FrameDeadlineMissed) }},
	} {
		gfxRows = append(gfxRows, completeRow{item.name, func(c completeColumn) string {
			g := c.device.GfxInfo
			v := item.value(g)
			return completeNumber(v, g.Available && g.TotalFrames > 0 && (item.unit != " ms" || v > 0), item.unit)
		}})
	}
	completeTable(b, columns, gfxRows)
	b.WriteString("帧分位值来自 gfxinfo；不同厂商统计范围可能不同，各原因计数不能直接相加，也不能用总帧数推算真实 FPS。\n\n## 9. 稳定性与 AudioFocus\n\n")
	completeTable(b, columns, []completeRow{
		{"开始 / 结束时间", func(c completeColumn) string {
			if strings.TrimSpace(c.device.StartedAt) == "" && strings.TrimSpace(c.device.FinishedAt) == "" {
				return "N/A / N/A"
			}
			return valueOrNA(c.device.StartedAt) + "\n" + valueOrNA(c.device.FinishedAt)
		}},
		{"受控窗口时长", func(c completeColumn) string {
			return completeNumber(c.device.ElapsedSeconds, c.present && c.device.ElapsedSeconds > 0, " s")
		}},
		{"初始 / 最终 PID", func(c completeColumn) string {
			return completeNumber(float64(c.device.InitialPID), c.device.InitialPID > 0, "") + " / " + completeNumber(float64(c.device.FinalPID), c.device.FinalPID > 0, "")
		}},
		{"前台 / 存活样本", func(c completeColumn) string {
			s := c.device.Samples
			if s.SampleCount == 0 {
				return "N/A"
			}
			return fmt.Sprintf("%d/%d；%d/%d", s.ForegroundSamples, s.SampleCount, s.ProcessAliveSamples, s.SampleCount)
		}},
		{"日志行数", func(c completeColumn) string {
			return completeNumber(float64(c.device.Logcat.UniqueLineCount), c.present && c.device.Logcat.UniqueLineCount > 0, "")
		}},
		{"FATAL / am_crash / ANR", completeCrashes},
		{"AudioFocus 次数 / 频率", completeAudio},
		{"AudioFocus 首条 / 末条", func(c completeColumn) string {
			first := strings.TrimSpace(c.device.Logcat.AudioFocusFirstLine)
			last := strings.TrimSpace(c.device.Logcat.AudioFocusLastLine)
			if first == "" && last == "" {
				return "N/A / N/A"
			}
			return "首条：" + valueOrNA(first) + "\n末条：" + valueOrNA(last)
		}},
	})
	b.WriteString("仅表示采集窗口内观察值；没有日志证据时不将零计数视为稳定性通过。AudioFocus 超过 1 次/s 沿用工具风险规则，不是统一行业阈值。停止/恢复/退出焦点专项、角色切换覆盖及语音负载有效性未独立验证。\n\n## 10. 网络与系统辅助指标\n\n")
	completeTable(b, columns, []completeRow{
		{"UID 接收增量", func(c completeColumn) string {
			n := c.device.NetworkDelta
			return completeNumber(float64(n.RXBytes)/(1024*1024), n.Available, " MiB")
		}},
		{"UID 发送增量", func(c completeColumn) string {
			n := c.device.NetworkDelta
			return completeNumber(float64(n.TXBytes)/(1024*1024), n.Available, " MiB")
		}},
		{"UID 总增量", func(c completeColumn) string {
			n := c.device.NetworkDelta
			return completeNumber(float64(n.TotalBytes)/(1024*1024), n.Available, " MiB")
		}},
		{"网络数据状态", func(c completeColumn) string {
			n := c.device.NetworkDelta
			if n.Available {
				return "已采集（沿用原 UID 统计口径）"
			}
			return "N/A：" + valueOrNA(n.Reason)
		}},
	})
	b.WriteString("没有独立网络读取窗口，不计算吞吐。温升、能耗和电池占位值不纳入结论；本次导出不改变原采集的网络统计口径。\n\n")
}

func completeStartupValues(group StartupReportGroup, metric string) []float64 {
	var values []float64
	for _, run := range group.Runs {
		if !run.Success {
			continue
		}
		var value int64
		switch metric {
		case "manual":
			value = run.ValidManualDurationMS()
		case "total":
			value = int64(run.TotalTimeMS)
		case "wait":
			value = int64(run.WaitTimeMS)
		}
		if value > 0 {
			values = append(values, float64(value))
		}
	}
	sort.Float64s(values)
	return values
}

func completeStartupModeLabel(group StartupReportGroup) string {
	first := group.Runs[0]
	switch {
	case first.ForceStopBefore:
		return "冷启动（force-stop）"
	case first.ClearDataBefore:
		return "冷启动（pm clear）"
	case isColdLaunchGroup(group):
		if state := first.ResolvedLaunchState(); state == "COLD" {
			return "冷启动（实测 LaunchState=COLD）"
		}
		return "冷启动（启动前进程未运行）"
	default:
		return "其他启动（未检测到冷启动）"
	}
}

func completeStartupSection(b *strings.Builder, input CompleteReport) {
	b.WriteString("## 5. 冷启动到完全可操作\n\n")
	if len(input.StartupGroups) == 0 {
		b.WriteString("N/A：未选择启动测试记录。\n\n")
		return
	}
	for index, group := range input.StartupGroups {
		first := group.Runs[0]
		mode := completeStartupModeLabel(group)
		extra := ""
		if state := first.ResolvedLaunchState(); state != "" {
			extra += fmt.Sprintf("；LaunchState：%s", state)
		}
		if first.ProcessNotRunningBefore {
			extra += "；启动前进程未运行：true"
		}
		fmt.Fprintf(b, "### 5.%d %s / %s\n\n设备 %s；组件为 %s；启动前 force-stop：%t；pm clear：%t%s。\n\n%s\n\n", index+1, completeText(first.Serial), mode, completeText(first.Serial), completeText(valueOrNA(first.Component)), first.ForceStopBefore, first.ClearDataBefore, extra, completeText(group.Label))
		successes := 0
		for _, run := range group.Runs {
			if run.Success {
				successes++
			}
		}
		fmt.Fprintf(b, "完整加载建议值：<= %g ms。\n\n| 指标 | 结果 |\n|---|---|\n| 成功次数 | %d/%d（%.1f%%） |\n", input.StartupThresholdMS, successes, len(group.Runs), float64(successes)*100/float64(len(group.Runs)))
		manual := completeStartupValues(group, "manual")
		primary, source := completeStartupPrimaryValues(group)
		s := metricStats(primary)
		available := s.Count > 0
		median, std := 0.0, 0.0
		if available {
			median = percentile(primary, .5)
			for _, value := range primary {
				std += (value - s.Mean) * (value - s.Mean)
			}
			std = math.Sqrt(std / float64(s.Count))
		}
		unitSuffix := " ms"
		rangeSuffix := " ms"
		devSuffix := ""
		if source == "total" {
			unitSuffix = " ms（TotalTime）"
			rangeSuffix = " ms（TotalTime）"
			devSuffix = "（TotalTime）"
		}
		fmt.Fprintf(b, "| 完整加载平均值 | %s |\n| 完整加载中位数 | %s |\n| 完整加载 P90 | %s |\n", completeNumber(s.Mean, available, unitSuffix), completeNumber(median, available, unitSuffix), completeNumber(s.P90, available, unitSuffix))
		minMax, deviation := "N/A", "N/A"
		if available {
			minMax = fmt.Sprintf("%.0f / %.0f%s", s.Min, s.Max, rangeSuffix)
			deviation = fmt.Sprintf("%.2f ms / %.1f%%%s", std, std/s.Mean*100, devSuffix)
		}
		fmt.Fprintf(b, "| 完整加载最小 / 最大 | %s |\n| 完整加载标准差 / 波动系数 | %s |\n", minMax, deviation)
		total := metricStats(completeStartupValues(group, "total"))
		wait := metricStats(completeStartupValues(group, "wait"))
		for _, item := range []struct {
			name  string
			stats MetricStats
		}{{"TotalTime", total}, {"WaitTime", wait}} {
			value := "N/A"
			if item.stats.Count > 0 {
				value = fmt.Sprintf("%.2f / %.2f ms", item.stats.Mean, item.stats.P90)
			}
			fmt.Fprintf(b, "| %s 平均 / P90 | %s |\n", item.name, value)
		}
		fmt.Fprintf(b, "| 有效样本（手动 / TotalTime / WaitTime） | %d / %d / %d |\n", len(manual), total.Count, wait.Count)
		b.WriteString("\n| 轮次 | 完整加载手动计时 | TotalTime | WaitTime |\n|---|---:|---:|---:|\n")
		for i, run := range group.Runs {
			manualCell := "--"
			if v := run.ValidManualDurationMS(); v > 0 {
				manualCell = completeNumber(float64(v), true, "")
			}
			fmt.Fprintf(b, "| %d | %s | %s | %s |\n", i+1, manualCell, completeNumber(float64(run.TotalTimeMS), run.Success && run.TotalTimeMS > 0, ""), completeNumber(float64(run.WaitTimeMS), run.Success && run.WaitTimeMS > 0, ""))
		}
		b.WriteString("\n")
		if source == "total" {
			b.WriteString("- 本组为机器批量自动测试（无手动停止计时），完整加载汇总指标按 `TotalTime` 计算，明细表“完整加载手动计时”列显示 `--`。\n")
		}
		for i, run := range group.Runs {
			if !run.Success {
				fmt.Fprintf(b, "- 第 %d 轮：失败：%s；开始时间：%s；停止原因：%s。\n", i+1, completeText(run.Message), completeText(valueOrNA(run.Timestamp)), completeText(valueOrNA(run.StopReason)))
			} else if run.ValidManualDurationMS() <= 0 && run.StopReason != "batch" {
				fmt.Fprintf(b, "- 第 %d 轮：未取得有效手动计时；开始时间：%s；停止原因：%s。\n", i+1, completeText(valueOrNA(run.Timestamp)), completeText(valueOrNA(run.StopReason)))
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("上表耗时单位均为 ms。“完整加载手动计时”终点为操作者看到页面完全加载且可继续操作，包含人工判断误差；机器批量自动测试无手动计时时，明细表手动列显示 `--`，完整加载汇总指标与核心表按 `TotalTime` 计算并标注。冷启动判定支持勾选 force-stop / pm clear、启动前无目标进程以及 `am start -W` 实测 `LaunchState=COLD`。\n\n")
}

const (
	completeTableMaxColumns = 3
	completeTableWrapWidth  = 24
	completeTableHexChunk   = 16
)

func completeTable(b *strings.Builder, columns []completeColumn, rows []completeRow) {
	completeTableHeading(b, columns, rows, "指标")
}

func completeTableHeading(b *strings.Builder, columns []completeColumn, rows []completeRow, heading string) {
	for start := 0; start < len(columns); start += completeTableMaxColumns {
		end := start + completeTableMaxColumns
		if end > len(columns) {
			end = len(columns)
		}
		chunk := columns[start:end]
		if len(columns) > completeTableMaxColumns {
			fmt.Fprintf(b, "> 设备分表（第 %d–%d 列，共 %d 列）\n\n", start+1, end, len(columns))
		}
		fmt.Fprintf(b, "| %s |", heading)
		for _, c := range chunk {
			fmt.Fprintf(b, " %s |", completeCellText(c.label))
		}
		b.WriteString("\n|---|")
		for range chunk {
			b.WriteString("---|")
		}
		b.WriteString("\n")
		for _, row := range rows {
			fmt.Fprintf(b, "| %s |", completeText(row.name))
			for _, c := range chunk {
				fmt.Fprintf(b, " %s |", completeCellText(row.value(c)))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
}

func completeNumber(value float64, available bool, unit string) string {
	if !available || math.IsNaN(value) || math.IsInf(value, 0) {
		return "N/A"
	}
	if unit == "" && value == math.Trunc(value) {
		return fmt.Sprintf("%.0f", value)
	}
	return fmt.Sprintf("%.2f%s", value, unit)
}

func completeThreshold(value float64, available bool, limit float64, unit string, digits int) string {
	if !available || math.IsNaN(value) || math.IsInf(value, 0) {
		return "-"
	}
	state := "达标"
	if value > limit {
		state = "超阈值待复核"
	}
	text := fmt.Sprintf("%g", value)
	if digits >= 0 {
		text = fmt.Sprintf("%.*f", digits, value)
	}
	return fmt.Sprintf("%s%s（%s）", text, unit, state)
}

func completeCrashes(c completeColumn) string {
	if !c.present || c.device.Logcat.UniqueLineCount == 0 {
		return "N/A（无日志证据）"
	}
	l := c.device.Logcat
	return fmt.Sprintf("%d / %d / %d（窗口观察值）", l.FatalExceptionCount, l.AMCrashCount, l.ANRCount)
}

func completeAudio(c completeColumn) string {
	if !c.present || c.device.Logcat.UniqueLineCount == 0 {
		return "N/A（无日志证据）"
	}
	l := c.device.Logcat
	return fmt.Sprintf("%d 次 / %.3f 次/s", l.AudioFocusRequestCount, l.AudioFocusRequestsPerSecond)
}

func completeText(value string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "\\|", "\r", " ", "\n", " ", "`", "'", "[", "\\[", "]", "\\]")
	return r.Replace(value)
}

// completeCellText 先对单元格内容做安全转义，再对显式换行和超长无空格字符串（如 SHA-256、系统构建指纹、长日志 Token）插入 <br> 折行，确保导出 PDF 不溢出列宽。
func completeCellText(value string) string {
	normalized := strings.ReplaceAll(value, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	rawLines := strings.Split(normalized, "\n")
	outLines := make([]string, 0, len(rawLines))
	for _, rawLine := range rawLines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		for i, token := range fields {
			fields[i] = wrapTableToken(token)
		}
		outLines = append(outLines, strings.Join(fields, " "))
	}
	if len(outLines) == 0 {
		return ""
	}
	return strings.Join(outLines, "<br>")
}

func isLongHexToken(token string) bool {
	if len(token) < 32 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func wrapTableToken(token string) string {
	if isLongHexToken(token) {
		var parts []string
		for i := 0; i < len(token); i += completeTableHexChunk {
			end := i + completeTableHexChunk
			if end > len(token) {
				end = len(token)
			}
			parts = append(parts, completeText(token[i:end]))
		}
		return strings.Join(parts, "<br>")
	}
	runes := []rune(token)
	if len(runes) <= completeTableWrapWidth {
		return completeText(token)
	}
	// 仅对包含连续长 ASCII 片段（如系统构建指纹、类名/参数、时间戳）或超长标识的 Token 折行，避免拆散常规中文短语。
	if !hasLongASCIIBreakCandidate(runes) {
		return completeText(token)
	}
	var parts []string
	start := 0
	for start < len(runes) {
		remain := len(runes) - start
		if remain <= completeTableWrapWidth {
			parts = append(parts, completeText(string(runes[start:])))
			break
		}
		cut := start + completeTableWrapWidth
		best := -1
		for i := cut; i >= start+completeTableWrapWidth/2; i-- {
			switch runes[i-1] {
			case '/', ':', '=', '@', ',', ';', '-', '_', '.', '（':
				best = i
			}
			if best != -1 {
				break
			}
		}
		if best != -1 {
			cut = best
		}
		parts = append(parts, completeText(string(runes[start:cut])))
		start = cut
	}
	return strings.Join(parts, "<br>")
}

func hasLongASCIIBreakCandidate(runes []rune) bool {
	asciiRun := 0
	for _, r := range runes {
		if r < 128 {
			asciiRun++
			if asciiRun >= 20 {
				return true
			}
		} else {
			asciiRun = 0
		}
	}
	return false
}

func completeLink(root, path string) string {
	u := url.URL{Path: relativePath(root, path)}
	return strings.ReplaceAll(strings.ReplaceAll(u.String(), "(", "%28"), ")", "%29")
}
