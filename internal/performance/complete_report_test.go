package performance

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"voice-qa/internal/perfetto"
)

func completeReportFixture() CompleteReport {
	input := CompleteReport{Title: "AI问答性能测试报告", GeneratedAt: "2026-11-04T12:00:00+08:00", OutputDir: "/tmp/output/performance/reports/test", StartupThresholdMS: 5000}
	session := Result{Success: true, ResultDir: "/tmp/output/performance/three devices", Protocol: Protocol{Package: "com.zjdx.neuralnexus", CreatedAt: input.GeneratedAt, Rounds: 4, Scenarios: []Scenario{{Name: "AI聊天", X: 1, Y: 2}}, Thresholds: DefaultThresholds(), SettleMilliseconds: 1200}}
	for i, model := range []string{"ZXV10", "SK-L1001", "IP700A"} {
		serial := fmt.Sprintf("192.0.2.%d:5555", i+1)
		d := passingDeviceResult()
		d.Serial, d.Metadata.Serial, d.Metadata.Model = serial, serial, model
		d.Rounds, d.ScenariosPerRound = 4, 1
		d.Logcat.UniqueLineCount = 100
		d.ResultDir = filepath.Join(session.ResultDir, model)
		session.Results = append(session.Results, d)
		session.Protocol.Devices = append(session.Protocol.Devices, serial)
		group := StartupReportGroup{Label: serial + " | am start -W -n com.zjdx.neuralnexus/.SplashActivity"}
		for round := 0; round < 5; round++ {
			group.Runs = append(group.Runs, perfetto.LaunchResult{Success: true, Serial: serial, PackageName: session.Protocol.Package, Component: "com.zjdx.neuralnexus/.SplashActivity", ForceStopBefore: true, StopReason: "manual", ManualDurationMS: int64((i+1)*1000 + round*100), TotalTimeMS: 500 + round*10, WaitTimeMS: 520 + round*10, Timestamp: fmt.Sprintf("2026-11-04 11:0%d:00.000", round), ResultDir: fmt.Sprintf("/tmp/output/perf/device-%d-run-%d", i, round)})
		}
		input.StartupGroups = append(input.StartupGroups, group)
	}
	input.Sessions = []Result{session}
	return input
}

func TestCompleteReportThreeDevicesAndFullStartupStatistics(t *testing.T) {
	report, err := BuildCompleteReport(completeReportFixture())
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"# AI问答性能测试报告", "设备：3 台", "ZXV10", "SK-L1001", "IP700A", "建议阈值：整体通过", "| 完整加载平均值 | 1200.00 ms |", "| 完整加载中位数 | 1200.00 ms |", "| 完整加载 P90 | 1360.00 ms |", "| 完整加载最小 / 最大 | 1000 / 1400 ms |", "| 完整加载标准差 / 波动系数 | 141.42 ms / 11.8% |", "| 完整加载平均值 | 2200.00 ms |", "| 完整加载平均值 | 3200.00 ms |", "| TotalTime 平均 / P90 | 520.00 / 536.00 ms |", "| WaitTime 平均 / P90 | 540.00 / 556.00 ms |", "| 有效样本（手动 / TotalTime / WaitTime） | 5 / 5 / 5 |", "交互 CPU 样本峰值（top）", "PSS 平均 / P90 / 最小 / 最大", "Slow bitmap uploads", "AudioFocus", "report-data.json", "three%20devices/ZXV10/samples.csv", "不能用交互时长冒算吞吐"} {
		if !strings.Contains(report, text) {
			t.Errorf("missing %q", text)
		}
	}
	for n := 1; n <= 13; n++ {
		if !strings.Contains(report, fmt.Sprintf("## %d.", n)) {
			t.Errorf("missing section %d", n)
		}
	}
	if strings.Count(report, "| 轮次 | 完整加载手动计时 | TotalTime | WaitTime |") != 3 {
		t.Fatal("not all device rounds are present")
	}
	for _, line := range []string{"| 5 | 1400 | 540 | 560 |", "| 5 | 2400 | 540 | 560 |", "| 5 | 3400 | 540 | 560 |"} {
		if !strings.Contains(report, line) {
			t.Errorf("missing final round %q", line)
		}
	}
}

func TestCompleteReportDoesNotPassMissingOrExceededEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*CompleteReport)
	}{
		{"manual above limit", "手动完整加载平均值", func(r *CompleteReport) {
			for i := range r.StartupGroups[0].Runs {
				r.StartupGroups[0].Runs[i].ManualDurationMS = 9000
			}
		}},
		{"timeout stop", "缺少有效手动", func(r *CompleteReport) {
			for i := range r.StartupGroups[0].Runs {
				r.StartupGroups[0].Runs[i].StopReason = "timeout"
			}
		}},
		{"not cold", "缺少 force-stop", func(r *CompleteReport) {
			for i := range r.StartupGroups[0].Runs {
				r.StartupGroups[0].Runs[i].ForceStopBefore = false
			}
		}},
		{"startup failure", "存在启动失败", func(r *CompleteReport) { r.StartupGroups[0].Runs[0].Success = false }},
		{"missing device", "综合性能未完成", func(r *CompleteReport) { r.Sessions[0].Results = r.Sessions[0].Results[:2] }},
		{"no logs", "无有效日志证据", func(r *CompleteReport) { r.Sessions[0].Results[0].Logcat.UniqueLineCount = 0 }},
		{"no frames", "帧统计或帧 P90 数据不足", func(r *CompleteReport) { r.Sessions[0].Results[0].GfxInfo.TotalFrames = 0 }},
		{"run stopped", "本批次被停止", func(r *CompleteReport) { r.Sessions[0].Stopped = true }},
		{"run errors", "permission denied", func(r *CompleteReport) { r.Sessions[0].Errors = []RunError{{Message: "permission denied"}} }},
		{"jank above limit", "Janky frames", func(r *CompleteReport) { r.Sessions[0].Results[0].GfxInfo.JankyPercent = 60 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := completeReportFixture()
			tc.change(&input)
			report, err := BuildCompleteReport(input)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(report, "不能判定整体通过") || !strings.Contains(report, tc.want) {
				t.Fatalf("wrong conclusion for %s", tc.name)
			}
		})
	}
}

func TestCompleteReportSeparatesBatchesAndLaunchConditions(t *testing.T) {
	input := completeReportFixture()
	second := input.Sessions[0]
	second.Protocol.CreatedAt = "2026-11-04T14:00:00+08:00"
	input.Sessions = append(input.Sessions, second)
	group := input.StartupGroups[0]
	group.Runs = append([]perfetto.LaunchResult(nil), group.Runs...)
	for i := range group.Runs {
		group.Runs[i].ClearDataBefore = true
		group.Runs[i].ManualDurationMS = 4000
	}
	input.StartupGroups = append(input.StartupGroups, group)
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"批次 1", "批次 2", "2 组启动条件", "pm clear：true", "| 完整加载平均值 | 4000.00 ms |", "不计算跨设备平均值", "未选择同条件历史基线"} {
		if !strings.Contains(report, text) {
			t.Errorf("missing %q", text)
		}
	}
}

func TestCompleteReportCoreMatchesReferenceLayout(t *testing.T) {
	report, err := BuildCompleteReport(completeReportFixture())
	if err != nil {
		t.Fatal(err)
	}
	core := strings.Split(strings.Split(report, "### 1.1 核心指标\n")[1], "### 1.2")[0]
	for _, row := range []string{
		"| 指标 | 建议阈值/口径 | ZXV10 | SK-L1001 | IP700A |",
		"| 冷启动到完全可操作 | <= 5000 ms | 1200.00 ms（达标） | 2200.00 ms（达标） | 3200.00 ms（达标） |",
		"| 交互 PSS 平均 | <= 120 MiB | 82.0 MiB（达标） | 82.0 MiB（达标） | 82.0 MiB（达标） |",
		"| 交互 CPU 平均（top） | <= 50% | 20.00%（达标） | 20.00%（达标） | 20.00%（达标） |",
		"| 交互 CPU 样本峰值（top） | <= 120% | 40.00%（达标） | 40.00%（达标） | 40.00%（达标） |",
		"| Janky frames | <= 20% | 5.00%（达标） | 5.00%（达标） | 5.00%（达标） |",
		"| P90 帧耗时 | <= 24 ms | 16 ms（达标） | 16 ms（达标） | 16 ms（达标） |",
		"| 崩溃 / ANR | 0 / 0 | 0 / 0（观察值） | 0 / 0（观察值） | 0 / 0（观察值） |",
		"| AudioFocus 请求速率 | 无正式数值阈值，避免连续重复申请 | 0.000 次/s；0 次 | 0.000 次/s；0 次 | 0.000 次/s；0 次 |",
	} {
		if !strings.Contains(core, row) {
			t.Errorf("missing reference row %q", row)
		}
	}
	if strings.Contains(core, "| 判定 |") || strings.Contains(core, "（达标，") {
		t.Fatal("legacy core layout still present")
	}
}

func TestCompleteReportCorePreservesMissingExceededAndDistinctConditions(t *testing.T) {
	input := completeReportFixture()
	input.StartupGroups = input.StartupGroups[:1]
	input.Sessions[0].Results[0].Samples.PSSKB.Mean = 152.5 * 1024
	input.Sessions[0].Results[0].GfxInfo.JankyPercent = 60.23
	input.Sessions[0].Results[0].Logcat.FatalExceptionCount = 2
	input.Sessions[0].Results[0].Logcat.AMCrashCount = 2
	input.Sessions[0].Results[1].Logcat.UniqueLineCount = 0
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"| 冷启动到完全可操作 | <= 5000 ms | 1200.00 ms（达标） | - | - |", "152.5 MiB（超阈值待复核）", "60.23%（超阈值待复核）", "FATAL 2、am_crash 2 / 0（观察值）", "-（无日志证据）", "不能判定整体通过"} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q", want)
		}
	}
	second := input.Sessions[0]
	second.Protocol.Thresholds.CPUAveragePercent = 10
	input.Sessions = append(input.Sessions, second)
	report, err = BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "| 交互 CPU 平均（top） | 按各批次建议值，见第 4 节 |") || !strings.Contains(report, "20.00%（超阈值待复核）") {
		t.Fatal("different batch thresholds were flattened")
	}
}

func TestCompleteReportLabelsDisambiguateSameModel(t *testing.T) {
	input := completeReportFixture()
	input.Sessions[0].Results[1].Metadata.Model = "ZXV10"
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "| ZXV10（192.0.2.1:5555） | ZXV10（192.0.2.2:5555） | IP700A |") {
		t.Fatal("same-model devices cannot be distinguished")
	}
}

func TestCompleteReportStartupKeepsFailedAndAutomaticRecordsVisible(t *testing.T) {
	input := completeReportFixture()
	group := &input.StartupGroups[0]
	group.Runs[0].Success = false
	group.Runs[0].Message = "test failure"
	group.Runs[1].StopReason = "timeout"
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## 5. 冷启动到完全可操作", "| 成功次数 | 4/5（80.0%） |", "| 完整加载平均值 | 1300.00 ms |", "| 有效样本（手动 / TotalTime / WaitTime） | 3 / 4 / 4 |", "| 1 | -- | N/A | N/A |", "| 2 | -- | 510 | 530 |", "第 1 轮：失败：test failure", "停止原因：timeout"} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestCompleteReportRecognizesRealColdLaunchAndBatchTotalTime(t *testing.T) {
	input := completeReportFixture()
	// Device 0: manual launch without force-stop checkbox, detected as cold via am start -W LaunchState: COLD.
	for i := range input.StartupGroups[0].Runs {
		r := &input.StartupGroups[0].Runs[i]
		r.ForceStopBefore = false
		r.RawOutput = "Starting: Intent\nStatus: ok\nLaunchState: COLD\nTotalTime: 600\n"
	}
	// Device 1: manual launch without force-stop checkbox, detected as cold via pre-launch process check.
	for i := range input.StartupGroups[1].Runs {
		r := &input.StartupGroups[1].Runs[i]
		r.ForceStopBefore = false
		r.ProcessNotRunningBefore = true
	}
	// Device 2: machine batch launch (no manual duration, uses TotalTime).
	totals := []int{2750, 2838, 2838, 2838, 2838}
	for i := range input.StartupGroups[2].Runs {
		r := &input.StartupGroups[2].Runs[i]
		r.ForceStopBefore = true
		r.ClearDataBefore = true
		r.StopReason = "batch"
		r.ManualDurationMS = 0
		r.TotalTimeMS = totals[i]
		r.WaitTimeMS = 1500
	}

	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**按参考报告列出的数值建议阈值：整体通过。**",
		"`.1` 为 **1200.00** ms",
		"`.2` 为 **2200.00** ms",
		"`.3` 为 **2820.40** ms（TotalTime）",
		"| 冷启动到完全可操作 | <= 5000 ms | 1200.00 ms（达标） | 2200.00 ms（达标） | 2820.40 ms（TotalTime，达标） |",
		"冷启动（实测 LaunchState=COLD）",
		"冷启动（启动前进程未运行）",
		"| 完整加载平均值 | 2820.40 ms（TotalTime） |",
		"| 完整加载中位数 | 2838.00 ms（TotalTime） |",
		"| 完整加载 P90 | 2838.00 ms（TotalTime） |",
		"| 完整加载最小 / 最大 | 2750 / 2838 ms（TotalTime） |",
		"| 完整加载标准差 / 波动系数 | 35.20 ms / 1.2%（TotalTime） |",
		"| 1 | -- | 2750 | 1500 |",
		"| 5 | -- | 2838 | 1500 |",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q\n%s", want, report)
		}
	}
	if strings.Contains(report, "| 1 | N/A | 2750") {
		t.Fatal("manual column in batch table should show -- instead of N/A")
	}

	// Verify HOT launch without force-stop is still NOT treated as cold start.
	hotInput := completeReportFixture()
	for i := range hotInput.StartupGroups[0].Runs {
		r := &hotInput.StartupGroups[0].Runs[i]
		r.ForceStopBefore = false
		r.RawOutput = "Status: ok\nLaunchState: HOT\nTotalTime: 100\n"
	}
	hotReport, err := BuildCompleteReport(hotInput)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hotReport, "不能判定整体通过") || !strings.Contains(hotReport, "其他启动（未检测到冷启动）") {
		t.Fatalf("HOT launch was mistakenly classified as cold:\n%s", hotReport)
	}
}

func TestCompleteReportRejectsMixedPackagesAndEscapesText(t *testing.T) {
	input := completeReportFixture()
	input.StartupGroups[0].Runs[0].PackageName = "com.other.app"
	if _, err := BuildCompleteReport(input); err == nil {
		t.Fatal("mixed packages accepted")
	}
	input = completeReportFixture()
	input.Sessions[0].Results[0].Metadata.Model = "<script>alert(1)</script>|bad\n# heading"
	input.Sessions[0].Errors = []RunError{{Message: "<img src=x onerror=alert(1)>\n# injected"}}
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(report, "<script>") || strings.Contains(report, "<img") || strings.Contains(report, "\n# injected") {
		t.Fatal("unescaped evidence text")
	}
	if _, err := BuildCompleteReport(CompleteReport{StartupThresholdMS: 5000}); err == nil {
		t.Fatal("empty report accepted")
	}
}

func TestCompleteReportWrapsLongFieldsAndPaginatesWideDeviceTables(t *testing.T) {
	input := completeReportFixture()
	// Add 2 more devices (total 5) to trigger automatic 3-column PDF pagination.
	for i := 3; i < 5; i++ {
		serial := fmt.Sprintf("192.0.2.%d:5555", i+1)
		d := passingDeviceResult()
		d.Serial, d.Metadata.Serial, d.Metadata.Model = serial, serial, fmt.Sprintf("DEV-%d", i+1)
		d.Rounds, d.ScenariosPerRound = 4, 1
		d.Logcat.UniqueLineCount = 100
		d.Metadata.BuildFingerprint = "SK-L1001/SK-L1001/SK-L1001:9/PPR1.180610.011/20261010:userdebug/test-keys"
		d.Metadata.APKSHA256 = "64d158e28137b1f73810d5a0dbab6b6b2f7ea97d94cbd0999541063326d70c21"
		input.Sessions[0].Results = append(input.Sessions[0].Results, d)
		input.Sessions[0].Protocol.Devices = append(input.Sessions[0].Protocol.Devices, serial)
	}
	input.Sessions[0].Results[0].Metadata.BuildFingerprint = "ZTE/rk356x_box_32/rk356x_box_32:9/PI/20260817:user/release-keys"
	input.Sessions[0].Results[0].Metadata.APKSHA256 = "64d158e28137b1f73810d5a0dbab6b6b2f7ea97d94cbd0999541063326d70c21"

	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"> 设备分表（第 1–3 列，共 5 列）",
		"> 设备分表（第 4–5 列，共 5 列）",
		"64d158e28137b1f7<br>3810d5a0dbab6b6b<br>2f7ea97d94cbd099<br>9541063326d70c21",
		"ZTE/rk356x_box_32/<br>",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q\n%s", want, report)
		}
	}
	// Unbroken 64-char SHA must not appear inside a table row.
	if strings.Contains(report, "| 64d158e28137b1f73810d5a0dbab6b6b2f7ea97d94cbd0999541063326d70c21 |") {
		t.Fatal("SHA-256 was not wrapped for PDF width")
	}
}

