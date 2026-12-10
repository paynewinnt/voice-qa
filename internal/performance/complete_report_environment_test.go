package performance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompleteReportEnvironmentMatchesReferenceWithSavedEvidence(t *testing.T) {
	input := completeReportFixture()
	root := t.TempDir()
	input.Sessions[0].ResultDir = root
	for i := range input.Sessions[0].Results {
		d := &input.Sessions[0].Results[i]
		d.ResultDir = filepath.Join(root, d.Metadata.Model)
		if err := os.MkdirAll(d.ResultDir, 0755); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{
			"getprop.txt":      "[ro.board.platform]: [rk356x]\r\n[ro.product.cpu.abi]: [armeabi-v7a]\r\n",
			"proc-meminfo.txt": "MemTotal: 2097152 kB\nMemAvailable: 524288 kB\nSwapTotal: 1048576 kB\nSwapFree: 0 kB\n",
		} {
			if err := os.WriteFile(filepath.Join(d.ResultDir, name), []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}
		d.ScreenBefore = ScreenEvidence{ValidPNG: true, Width: 1280, Height: 800}
	}
	input.Sessions[0].Results[1].ScreenBefore.ValidPNG = false
	input.Sessions[0].Results[2].ScreenBefore.ValidPNG = false
	input.Sessions[0].Results[2].ScreenAfter = ScreenEvidence{ValidPNG: true, Width: 1920, Height: 1080}
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	section := strings.Split(strings.Split(report, "## 3. 测试环境\n")[1], "## 4.")[0]
	for _, want := range []string{
		"### 3.1 主机与连接", "### 3.2 应用与设备",
		"采集主机系统：N/A（所选记录未保存）", "ADB 版本：N/A（所选记录未保存）",
		"| 项目 | ZXV10 | SK-L1001 | IP700A |", "| ADB 地址 | 192.0.2.1:5555 |",
		"| 厂商 | Example | Example | Example |",
		"| 系统报告平台 / ABI | rk356x / armeabi-v7a | rk356x / armeabi-v7a | rk356x / armeabi-v7a |",
		"| 在线 CPU 核心数 | N/A（未保存） |", "| 应用最后更新时间 |", "| APK SHA-256 |",
		"| 物理坐标 | 1920x1080 | 1920x1080 | 1920x1080 |",
		"| 截图分辨率 | 1280x800 | N/A | 1920x1080 |",
		"| 总内存 | 2048.0 MiB | 2048.0 MiB | 2048.0 MiB |",
		"| 采样前可用内存 | 512.0 MiB | 512.0 MiB | 512.0 MiB |",
		"| Swap 总量 / 空闲 | 1024.0 / 0.0 MiB | 1024.0 / 0.0 MiB | 1024.0 / 0.0 MiB |",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestCompleteReportEnvironmentDoesNotInventMissingFields(t *testing.T) {
	input := completeReportFixture()
	input.Sessions[0].ResultDir = t.TempDir()
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"| 总内存 | N/A | N/A | N/A |", "| 系统报告平台 / ABI | N/A / N/A |", "| Swap 总量 / 空闲 | N/A | N/A | N/A |", "getprop.txt：未保存", "proc-meminfo.txt：未保存"} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestReadCompleteEvidenceRejectsUnsafeAndOversizedFiles(t *testing.T) {
	root := t.TempDir()
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "getprop.txt"), []byte("private data"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readCompleteEvidence(root, out, "getprop.txt"); err == nil {
		t.Fatal("outside evidence accepted")
	}
	link := filepath.Join(root, "getprop.txt")
	if err := os.Symlink(filepath.Join(out, "getprop.txt"), link); err == nil {
		if _, err := readCompleteEvidence(root, root, "getprop.txt"); err == nil {
			t.Fatal("symlink escape accepted")
		}
	}
	if err := os.WriteFile(filepath.Join(root, "large.txt"), make([]byte, 2*1024*1024+1), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readCompleteEvidence(root, root, "large.txt"); err == nil {
		t.Fatal("oversized evidence accepted")
	}
	if err := os.Mkdir(filepath.Join(root, "directory.txt"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := readCompleteEvidence(root, root, "directory.txt"); err == nil {
		t.Fatal("directory accepted as evidence")
	}
}

func TestCompleteReportEnvironmentDisplaysCollectedHostADBAndCPUCores(t *testing.T) {
	input := completeReportFixture()
	root := t.TempDir()
	input.Sessions[0].ResultDir = root
	input.Sessions[0].Protocol.HostOS = "Windows 10.0.22631 (amd64)"
	input.Sessions[0].Protocol.ADBVersion = "Android Debug Bridge version 1.0.41 (Version 37.0.0-123456)"
	input.Sessions[0].Results[0].Metadata.OnlineCPUCores = 4
	input.Sessions[0].Results[0].Metadata.OnlineCPUList = "0-3"

	for i := range input.Sessions[0].Results {
		d := &input.Sessions[0].Results[i]
		d.ResultDir = filepath.Join(root, "device-"+d.Metadata.Model)
		if err := os.MkdirAll(d.ResultDir, 0755); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := os.WriteFile(filepath.Join(d.ResultDir, "cpu-online.txt"), []byte("0,2-3\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if i == 2 {
			if err := os.WriteFile(filepath.Join(d.ResultDir, "cpu-online.txt"), []byte("nproc: 8\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	report, err := BuildCompleteReport(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"采集主机系统：Windows 10.0.22631 (amd64)",
		"ADB 版本：Android Debug Bridge version 1.0.41 (Version 37.0.0-123456)",
		"| 在线 CPU 核心数 | 4 核（0-3） | 3 核（0,2-3） | 8 核 |",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q\n%s", want, report)
		}
	}
	if got := formatADBVersionOutput("Android Debug Bridge version 1.0.41\nVersion 37.0.0-14957704\nInstalled as D:\\adb\\adb.exe\n"); got != "Android Debug Bridge version 1.0.41 (Version 37.0.0-14957704)" {
		t.Fatalf("unexpected formatted adb version: %q", got)
	}
	if cores, list := parseOnlineCPUList("0-3"); cores != 4 || list != "0-3" {
		t.Fatalf("unexpected online cpu list: %d %q", cores, list)
	}
	if cores, list := parseOnlineCPUEvidence("nproc: 6\n"); cores != 6 || list != "" {
		t.Fatalf("unexpected nproc parse: %d %q", cores, list)
	}
}

