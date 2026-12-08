package performance

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type completeEnvironment struct {
	platform, abi string
	memory        map[string]int64
	notes         []string
}

func completeEnvironmentSection(b *strings.Builder, columns []completeColumn) {
	b.WriteString("## 3. 测试环境\n\n### 3.1 主机与连接\n\n```text\n采集主机系统：N/A（所选记录未保存）\nADB 版本：N/A（所选记录未保存）\n连接目标：见下表 ADB 地址\n```\n\n这里只展示采集时保存的信息，不以导出报告时的电脑环境代替测试主机。\n\n### 3.2 应用与设备\n\n")
	environments := make(map[string]completeEnvironment)
	for _, c := range columns {
		e := completeEnvironment{memory: map[string]int64{}}
		if c.present {
			props, err := readCompleteEvidence(c.root, c.device.ResultDir, "getprop.txt")
			if err != nil {
				e.notes = append(e.notes, "getprop.txt："+err.Error())
			} else {
				values := parseGetProp(props)
				e.platform, e.abi = values["ro.board.platform"], values["ro.product.cpu.abi"]
			}
			memory, err := readCompleteEvidence(c.root, c.device.ResultDir, "proc-meminfo.txt")
			if err != nil {
				e.notes = append(e.notes, "proc-meminfo.txt："+err.Error())
			} else {
				for _, key := range []string{"MemTotal", "MemAvailable", "SwapTotal", "SwapFree"} {
					value := firstMatch(memory, `(?m)^`+key+`:\s*(\d+)\s+kB\s*$`)
					n, err := strconv.ParseInt(value, 10, 64)
					if err != nil {
						e.notes = append(e.notes, key+" 缺失或无效")
						continue
					}
					e.memory[key] = n
				}
			}
		}
		environments[c.label] = e
	}
	memoryValue := func(c completeColumn, key string) string {
		value, ok := environments[c.label].memory[key]
		if !ok {
			return "N/A"
		}
		return fmt.Sprintf("%.1f MiB", float64(value)/1024)
	}
	completeTableHeading(b, columns, []completeRow{
		{"ADB 地址", func(c completeColumn) string { return c.device.Serial }},
		{"厂商", func(c completeColumn) string { return valueOrNA(c.device.Metadata.Manufacturer) }},
		{"Android / SDK", func(c completeColumn) string {
			return valueOrNA(c.device.Metadata.Android) + " / " + valueOrNA(c.device.Metadata.SDK)
		}},
		{"系统报告平台 / ABI", func(c completeColumn) string {
			e := environments[c.label]
			return valueOrNA(e.platform) + " / " + valueOrNA(e.abi)
		}},
		{"在线 CPU 核心数", func(c completeColumn) string { return "N/A（未保存）" }},
		{"系统构建", func(c completeColumn) string { return valueOrNA(c.device.Metadata.BuildFingerprint) }},
		{"应用版本 / versionCode", func(c completeColumn) string {
			p := c.device.Metadata.Package
			return valueOrNA(p.VersionName) + " / " + valueOrNA(p.VersionCode)
		}},
		{"应用最后更新时间", func(c completeColumn) string { return valueOrNA(c.device.Metadata.Package.LastUpdateTime) }},
		{"物理坐标", func(c completeColumn) string {
			return valueOrNA(firstMatch(c.device.Metadata.PhysicalSize, `(?:Physical size:\s*)?(\d+\s*x\s*\d+)`))
		}},
		{"截图分辨率", func(c completeColumn) string {
			for _, s := range []ScreenEvidence{c.device.ScreenBefore, c.device.ScreenAfter} {
				if s.ValidPNG && s.Width > 0 && s.Height > 0 {
					return fmt.Sprintf("%dx%d", s.Width, s.Height)
				}
			}
			return "N/A"
		}},
		{"显示密度", func(c completeColumn) string { return valueOrNA(c.device.Metadata.Density) }},
		{"总内存", func(c completeColumn) string { return memoryValue(c, "MemTotal") }},
		{"采样前可用内存", func(c completeColumn) string { return memoryValue(c, "MemAvailable") }},
		{"Swap 总量 / 空闲", func(c completeColumn) string {
			memory := environments[c.label].memory
			total, totalOK := memory["SwapTotal"]
			free, freeOK := memory["SwapFree"]
			if !totalOK || !freeOK {
				return "N/A"
			}
			return fmt.Sprintf("%.1f / %.1f MiB", float64(total)/1024, float64(free)/1024)
		}},
		{"UID", func(c completeColumn) string {
			return completeNumber(float64(c.device.Metadata.Package.UserID), c.device.Metadata.Package.UserID > 0, "")
		}},
		{"APK SHA-256", func(c completeColumn) string { return valueOrNA(c.device.Metadata.APKSHA256) }},
	}, "项目")
	b.WriteString("平台、ABI 与系统内存取自原采集目录的 getprop.txt、proc-meminfo.txt；截图尺寸取有效前截图，缺失时取有效后截图。缺失证据标 N/A，不由型号猜测。不同 APK 哈希或版本的结果不能作为同版本对照。\n\n")
	for _, c := range columns {
		if notes := environments[c.label].notes; len(notes) > 0 {
			fmt.Fprintf(b, "- %s：%s。\n", completeText(c.label), completeText(strings.Join(notes, "；")))
		}
	}
	b.WriteString("\n")
}

// Only read bounded, regular evidence files inside the selected session directory.
func readCompleteEvidence(root, dir, name string) (string, error) {
	if root == "" || dir == "" {
		return "", fmt.Errorf("未保存证据目录")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("采集目录不可用")
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(filepath.Join(dir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("未保存")
		}
		return "", fmt.Errorf("无法定位证据: %w", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("证据路径超出所选采集目录")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	const maxSize = 2 * 1024 * 1024
	if !info.Mode().IsRegular() || info.Size() > maxSize {
		return "", fmt.Errorf("证据不是普通文件或超过 2 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxSize {
		return "", fmt.Errorf("证据超过 2 MiB")
	}
	return string(data), nil
}
