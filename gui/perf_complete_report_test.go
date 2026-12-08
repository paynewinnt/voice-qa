package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voice-qa/internal/config"
	"voice-qa/internal/perfetto"
	"voice-qa/internal/performance"
)

func writeCompleteFixture(t *testing.T, path string, data any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := saveJSON(path, data); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateCompletePerformanceReportIncludesThreeDevicesAndSnapshot(t *testing.T) {
	app := NewApp()
	app.cfg = config.DefaultConfig()
	app.cfg.OutputDir = filepath.Join(t.TempDir(), "中文 output")
	request := CompletePerformanceReportRequest{Title: "三台设备性能测试报告", StartupThresholdMS: 5000}
	sessionDir := filepath.Join(app.cfg.OutputDir, "performance", "run 1")
	session := performance.Result{Protocol: performance.Protocol{Package: "com.example.app", Thresholds: performance.DefaultThresholds()}}
	for i := 0; i < 3; i++ {
		serial := fmt.Sprintf("device-%d", i)
		session.Protocol.Devices = append(session.Protocol.Devices, serial)
		session.Results = append(session.Results, performance.DeviceResult{Serial: serial, Slug: serial})
		for n := 0; n < 5; n++ {
			dir := filepath.Join(app.cfg.OutputDir, "perf", fmt.Sprintf("device-%d-round-%d", i, n))
			writeCompleteFixture(t, filepath.Join(dir, "metadata.json"), perfetto.LaunchResult{Success: true, Serial: serial, PackageName: "com.example.app", Component: "com.example.app/.Main", ForceStopBefore: true, StopReason: "manual", ManualDurationMS: int64(1000 + i*100 + n*10), TotalTimeMS: 500, WaitTimeMS: 510})
			request.StartupResultDirs = append(request.StartupResultDirs, dir)
		}
	}
	writeCompleteFixture(t, filepath.Join(sessionDir, "combined-results.json"), session)
	request.PerformanceResultDirs = []string{sessionDir, sessionDir}
	request.StartupResultDirs = append(request.StartupResultDirs, request.StartupResultDirs[0])
	result := app.GenerateCompletePerformanceReport(request)
	if !result.Success {
		t.Fatalf("export failed: %+v", result)
	}
	data, err := os.ReadFile(result.ReportFile)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(result.ReportFile) != ".md" || !strings.Contains(string(data), "设备：3 台；综合性能批次：1；启动条件分组：3") {
		t.Fatal("wrong report selection")
	}
	for _, text := range []string{"按参考报告列出的数值建议阈值", "- 冷启动到完全可操作平均耗时：", "- 综合性能：", "| 指标 | 建议阈值/口径 |", "交互 CPU 样本峰值（top）", "### 3.1 主机与连接", "### 3.2 应用与设备", "## 5. 冷启动到完全可操作", "| 指标 | 结果 |", "| 完整加载标准差 / 波动系数 |", "| 轮次 | 完整加载手动计时 | TotalTime | WaitTime |"} {
		if !strings.Contains(string(data), text) {
			t.Errorf("export button output missing %q", text)
		}
	}
	var snapshot performance.CompleteReport
	raw, err := os.ReadFile(filepath.Join(result.ResultDir, "report-data.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Sessions) != 1 || len(snapshot.StartupGroups) != 3 || len(snapshot.StartupGroups[0].Runs) != 5 {
		t.Fatalf("wrong snapshot: %+v", snapshot)
	}
	again := app.GenerateCompletePerformanceReport(request)
	if !again.Success || again.ResultDir == result.ResultDir {
		t.Fatalf("export overwrote previous result: %+v", again)
	}
	if !strings.Contains(string(data), "不能判定整体通过") {
		t.Fatal("missing performance data incorrectly passed")
	}
}

func TestCompletePerformanceReportRejectsUnsafeOrInvalidFiles(t *testing.T) {
	app := NewApp()
	app.cfg = config.DefaultConfig()
	app.cfg.OutputDir = t.TempDir()
	root := filepath.Join(app.cfg.OutputDir, "perf")
	dir := filepath.Join(root, "valid")
	run := perfetto.LaunchResult{Success: true, Serial: "device", PackageName: "com.example.app", StopReason: "manual", ManualDurationMS: 1000}
	writeCompleteFixture(t, filepath.Join(dir, "metadata.json"), run)
	request := CompletePerformanceReportRequest{StartupThresholdMS: 5000, StartupResultDirs: []string{dir}}
	out := t.TempDir()
	writeCompleteFixture(t, filepath.Join(out, "metadata.json"), run)
	for _, tc := range []struct {
		name   string
		change func(*CompletePerformanceReportRequest)
	}{
		{"outside root", func(r *CompletePerformanceReportRequest) { r.StartupResultDirs = []string{out} }},
		{"missing result", func(r *CompletePerformanceReportRequest) {
			r.StartupResultDirs = []string{filepath.Join(root, "missing")}
		}},
		{"empty", func(r *CompletePerformanceReportRequest) { r.StartupResultDirs = nil }},
		{"invalid limit", func(r *CompletePerformanceReportRequest) { r.StartupThresholdMS = 0 }},
		{"too many", func(r *CompletePerformanceReportRequest) { r.StartupResultDirs = make([]string, 501) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request
			tc.change(&r)
			if got := app.GenerateCompletePerformanceReport(r); got.Success {
				t.Fatalf("invalid request accepted: %+v", got)
			}
		})
	}
	link := filepath.Join(root, "linked")
	if err := os.Symlink(out, link); err == nil {
		r := request
		r.StartupResultDirs = []string{link}
		if got := app.GenerateCompletePerformanceReport(r); got.Success {
			t.Fatal("symlink escape accepted")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte("{}\n{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := app.GenerateCompletePerformanceReport(request); got.Success || !strings.Contains(got.Message, "多余") {
		t.Fatalf("trailing JSON accepted: %+v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.overallPerfCancel = cancel
	app.ctx = ctx
	if got := app.GenerateCompletePerformanceReport(request); got.Success || !strings.Contains(got.Message, "先结束") {
		t.Fatal("export allowed during capture")
	}
}

func TestCompletePerformanceReportKeepsLaunchConditionsSeparate(t *testing.T) {
	app := NewApp()
	app.cfg = config.DefaultConfig()
	app.cfg.OutputDir = t.TempDir()
	r := CompletePerformanceReportRequest{StartupThresholdMS: 5000}
	for i, component := range []string{"com.example.app/.Main", "com.example.app/com.example.app.Main", "com.example.app/.Other"} {
		dir := filepath.Join(app.cfg.OutputDir, "perf", fmt.Sprint(i))
		writeCompleteFixture(t, filepath.Join(dir, "metadata.json"), perfetto.LaunchResult{Serial: "device", PackageName: "com.example.app", Component: component, Success: true, StopReason: "manual", Timestamp: "2026-11-04 12:00:00.000", StoppedAt: "2026-11-04 12:00:02.000"})
		r.StartupResultDirs = append(r.StartupResultDirs, dir)
	}
	got := app.GenerateCompletePerformanceReport(r)
	if !got.Success {
		t.Fatal(got.Message)
	}
	data, err := os.ReadFile(got.ReportFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "启动条件分组：2") || !strings.Contains(string(data), "2000.00") {
		t.Fatal("launch grouping or legacy manual timing lost")
	}
}
