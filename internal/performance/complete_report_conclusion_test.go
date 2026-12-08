package performance

import (
	"fmt"
	"strings"
	"testing"
)

func conclusionSection(t *testing.T, input CompleteReport) string {
	t.Helper()
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	section := strings.Split(strings.Split(report, "## 1. 综合结论\n")[1], "### 1.1")[0]
	if strings.Count(section, "\n- ") != 2 || strings.Index(section, "- 冷启动") > strings.Index(section, "- 综合性能") {
		t.Fatal("conclusion must describe startup first, then performance, in two bullets")
	}
	return section
}

func TestCompleteConclusionMatchesRequestedTwoDeviceFormat(t *testing.T) {
	input := completeReportFixture()
	input.StartupGroups = input.StartupGroups[:2]
	session := &input.Sessions[0]
	session.Results = session.Results[:2]
	session.Protocol.Devices = session.Protocol.Devices[:2]
	session.Protocol.Scenarios = nil
	for i := 0; i < 12; i++ {
		session.Protocol.Scenarios = append(session.Protocol.Scenarios, Scenario{Name: fmt.Sprintf("card-%d", i+1), X: 10, Y: 20})
	}
	serials := []string{"192.0.2.111:5555", "192.0.2.60:5555"}
	durations := [][]int64{{2250, 2260, 2265, 2270, 2317}, {2400, 2410, 2420, 2430, 2459}}
	for i := range session.Results {
		d := &session.Results[i]
		d.Serial, d.Metadata.Serial = serials[i], serials[i]
		d.ScenariosPerRound = 12
		d.Samples.SampleCount, d.Samples.TopCPUPercent.Count, d.Samples.PSSKB.Count = 48, 48, 48
		d.Samples.Threads.Count, d.Samples.ForegroundSamples, d.Samples.ProcessAliveSamples = 48, 48, 48
		session.Protocol.Devices[i] = serials[i]
		for j := range input.StartupGroups[i].Runs {
			run := &input.StartupGroups[i].Runs[j]
			run.Serial, run.ManualDurationMS = serials[i], durations[i][j]
		}
	}
	section := conclusionSection(t, input)
	for _, want := range []string{
		"**按参考报告列出的数值建议阈值：整体通过。**",
		"- 冷启动到完全可操作平均耗时：`.111` 为 **2272.40** ms、`.60` 为 **2423.80** ms，均低于 5000 ms 参考值。",
		"- 综合性能：2 台均完成 12 张卡片 × 4 轮交互，各 48 次点击、48 组 CPU/PSS/线程/前台样本；结果按样机分别展示，不取跨机平均。",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("missing %q\n%s", want, section)
		}
	}
}

func TestCompleteConclusionDoesNotInventMissingOrPassingData(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*CompleteReport)
	}{
		{"manual missing", "`.1` 为 N/A（缺少有效手动计时）", func(r *CompleteReport) {
			for i := range r.StartupGroups[0].Runs {
				r.StartupGroups[0].Runs[i].StopReason = "timeout"
			}
		}},
		{"manual above limit", "`.1` 为 **6000.00** ms（超过参考值）", func(r *CompleteReport) {
			for i := range r.StartupGroups[0].Runs {
				r.StartupGroups[0].Runs[i].ManualDurationMS = 6000
			}
		}},
		{"missing performance", "未选择综合性能结果", func(r *CompleteReport) { r.Sessions = nil }},
		{"missing device", "`.3` 未完成或未采集", func(r *CompleteReport) { r.Sessions[0].Results = r.Sessions[0].Results[:2] }},
		{"stopped", "批次已停止", func(r *CompleteReport) { r.Sessions[0].Stopped = true }},
		{"missing threads", "线程 0", func(r *CompleteReport) { r.Sessions[0].Results[0].Samples.Threads.Count = 0 }},
		{"missing CPU", "CPU 3", func(r *CompleteReport) { r.Sessions[0].Results[0].Samples.TopCPUPercent.Count = 3 }},
		{"run error", "存在采集错误", func(r *CompleteReport) { r.Sessions[0].Errors = []RunError{{Message: "failed"}} }},
		{"failed launch", "存在启动失败记录", func(r *CompleteReport) { r.StartupGroups[0].Runs[0].Success = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := completeReportFixture()
			tc.change(&input)
			section := conclusionSection(t, input)
			if !strings.Contains(section, tc.want) || !strings.Contains(section, "不能判定整体通过") {
				t.Fatalf("wrong conclusion:\n%s", section)
			}
		})
	}
}

func TestCompleteConclusionKeepsBatchAndClickBoundaries(t *testing.T) {
	input := completeReportFixture()
	for i := range input.StartupGroups[0].Runs {
		input.StartupGroups[0].Runs[i].ManualDurationMS = 5000
	}
	second := input.Sessions[0]
	second.Protocol.Scenarios = []Scenario{{Name: "observe", X: -1, Y: -1}}
	input.Sessions = append(input.Sessions, second)
	section := conclusionSection(t, input)
	for _, want := range []string{"均不高于 5000 ms", "批次 1：3 台均完成 1 张卡片 × 4 轮交互，各 4 次点击", "批次 2：3 台均完成 1 个场景（0 个点击场景）× 4 轮，未执行点击，各 4 组", "不同批次不混算"} {
		if !strings.Contains(section, want) {
			t.Errorf("missing %q\n%s", want, section)
		}
	}
	if strings.Count(section, "`.1` 为 **5000.00**") != 1 {
		t.Fatal("startup summary duplicated across performance batches")
	}
	group := input.StartupGroups[0]
	input.StartupGroups = append(input.StartupGroups, group)
	section = conclusionSection(t, input)
	if !strings.Contains(section, "（启动条件 1）") || !strings.Contains(section, "（启动条件 2）") {
		t.Fatal("distinct startup conditions merged")
	}
}

func TestCompleteSummaryDeviceLabelsAvoidAmbiguousSuffixes(t *testing.T) {
	for _, serials := range [][]string{
		{"192.0.2.111:5555", "198.51.100.111:5555"},
		{"192.0.2.111:5555", "192.0.2.111:5556"},
		{"usb-device", "192.0.2.111:5555"},
		{"[2001:db8::1]:5555", "[2001:db8::2]:5555"},
	} {
		var columns []completeColumn
		for _, serial := range serials {
			columns = append(columns, completeColumn{device: DeviceResult{Serial: serial}})
		}
		labels := completeSummaryDeviceLabels(columns)
		for _, serial := range serials {
			if labels[serial] != "`"+serial+"`" {
				t.Errorf("ambiguous serial was shortened: %s -> %s", serial, labels[serial])
			}
		}
	}
}
