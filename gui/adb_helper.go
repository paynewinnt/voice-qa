package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"voice-qa/internal/adb"
	"voice-qa/internal/config"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// AdbVendorGuide 描述单类音箱/设备的无线 ADB 开启指引
type AdbVendorGuide struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	Tag                  string   `json:"tag"`
	Summary              string   `json:"summary"`
	Steps                []string `json:"steps"`
	Notice               string   `json:"notice,omitempty"`
	SupportsExternalTool bool     `json:"supportsExternalTool,omitempty"`
	DefaultToolHint      string   `json:"defaultToolHint,omitempty"`
	DefaultPort          int      `json:"defaultPort"`
}

// AdbVendorToolInfo 描述本机配置的厂商 ADB 工具状态
type AdbVendorToolInfo struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Exists    bool   `json:"exists"`
	Supported bool   `json:"supported"`
	Message   string `json:"message,omitempty"`
}

// GetAdbHelperVendors 返回内置音箱/设备厂商的无线 ADB 开启指引列表
func (a *App) GetAdbHelperVendors() []AdbVendorGuide {
	return []AdbVendorGuide{
		{
			ID:      "zte",
			Name:    "中兴音箱",
			Tag:     "需群内授权码",
			Summary: "长按组合键调出二维码，向群内申请授权码后开启无线 ADB（5555）。",
			Steps: []string{
				"长按设备「关机键 + 音量减」，等待出现引导页。",
				"连续点击左上角「如下操作」小字 6 次，调出授权二维码。",
				"二维码发群里获取授权码并在设备端输入完成开启，下方自动等连会立即接通。",
			},
			Notice:      "默认端口 5555；建议先点下方「开始等待并自动连接」，设备授权完成后会秒连。",
			DefaultPort: 5555,
		},
		{
			ID:      "chaoge",
			Name:    "朝歌音箱",
			Tag:     "需厂商 PC 工具",
			Summary: "启动本机已授权的朝歌官方工具（SHCMCC_PC_tools.exe）开启无线 ADB。",
			Steps: []string{
				"首次使用先点击「选择工具」定位 SHCMCC_PC_tools.exe（会自动记住路径）。",
				"若未注册，在工具内点击「注册」并将注册码发群里申请权限。",
				"后续直接点「启动工具并自动等连」：拉起工具的同时后台监听 5555，开启即秒连。",
			},
			Notice:               "仅启动本机已授权官方工具，不绕过厂商注册或权限校验。",
			SupportsExternalTool: true,
			DefaultToolHint:      "SHCMCC_PC_tools.exe",
			DefaultPort:          5555,
		},
		{
			ID:      "tianyi",
			Name:    "天邑音箱",
			Tag:     "24h 有效 · 需授权码",
			Summary: "设备顶部组合按键拉起二维码与授权码输入框，输入授权码开启无线 ADB。",
			Steps: []string{
				"5 秒内连续按设备顶部「音量减」键 10 次。",
				"3 秒内连续按「禁用唤醒」键 5 次，拉起二维码和授权码输入框。",
				"拍照发群里获取授权码并输入，下方自动等连会在 5555 开放后立刻连入。",
			},
			Notice:      "单次开启可维持 24 小时，期间重启不失效；超过 24 小时后重启或恢复出厂会失效，需重新申请授权码。",
			DefaultPort: 5555,
		},
		{
			ID:      "skyworth",
			Name:    "创维音箱",
			Tag:     "实体按键直接开",
			Summary: "无需授权码，按固定顺序循环按键 3 轮直接开放 5555 端口。",
			Steps: []string{
				"先在下方填好 IP 并点「开始等待并自动连接」。",
				"在设备上循环按 3 次：「关闭麦克风」→「音量减」→「音量加」。",
				"端口开放后工具会自动完成 adb connect 并勾选该设备。",
			},
			DefaultPort: 5555,
		},
		{
			ID:      "generic",
			Name:    "Android 11+ 无线调试",
			Tag:     "免线配对",
			Summary: "适用于开启了系统「开发者选项 → 无线调试」的安卓设备。",
			Steps: []string{
				"在设备「开发者选项」中打开「无线调试」，点击「使用配对码配对设备」。",
				"切换到上方「Android 11+ 无线配对」标签页，点击「自动发现配对端口」自动填入地址。",
				"只需输入屏幕上的 6 位配对码即可一键配对并连接。",
			},
			DefaultPort: 5555,
		},
	}
}

func (a *App) startAdbHelperOperation(requestID string, timeout time.Duration) (context.Context, func(), error) {
	a.adbHelperMu.Lock()
	defer a.adbHelperMu.Unlock()
	if requestID == "" || len(requestID) > 100 {
		return nil, nil, fmt.Errorf("开启 ADB 任务编号无效")
	}
	if requestID == a.adbHelperCanceledRequestID {
		return nil, nil, context.Canceled
	}
	if a.adbHelperCancel != nil {
		return nil, nil, fmt.Errorf("已有开启 ADB 任务正在执行，请先停止当前任务")
	}
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	a.adbHelperRequestID, a.adbHelperCancel = requestID, cancel
	return ctx, func() {
		cancel()
		a.adbHelperMu.Lock()
		a.adbHelperRequestID, a.adbHelperCancel = "", nil
		a.adbHelperMu.Unlock()
	}, nil
}

func (a *App) cancelAdbHelperOperation(requestID string) bool {
	a.adbHelperMu.Lock()
	defer a.adbHelperMu.Unlock()
	if a.adbHelperCancel == nil {
		if requestID != "" {
			a.adbHelperCanceledRequestID = requestID
			return true
		}
		return false
	}
	if requestID != "" && a.adbHelperRequestID != requestID {
		return false
	}
	a.adbHelperCancel()
	return true
}

// CancelAdbHelperOperation 取消正在进行的开启 ADB / 自动等待任务
func (a *App) CancelAdbHelperOperation(requestID string) bool {
	if requestID == "" || len(requestID) > 100 {
		return false
	}
	return a.cancelAdbHelperOperation(requestID)
}

// DiscoverWirelessPairEndpoints 通过 mDNS 自动发现局域网内正在广播的 Android 11+ 无线配对/调试端口
func (a *App) DiscoverWirelessPairEndpoints() ([]adb.WirelessPairEndpoint, error) {
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	endpoints, err := adb.DiscoverWirelessPairEndpointsContext(parent)
	if err != nil {
		return nil, err
	}
	if endpoints == nil {
		endpoints = []adb.WirelessPairEndpoint{}
	}
	return endpoints, nil
}

// PairWirelessAdb 执行 Android 11+ 无线调试配对（可选自动连接调试端口）
func (a *App) PairWirelessAdb(requestID, pairAddress, pairingCode, connectAddress string) adb.PairResult {
	ctx, finish, err := a.startAdbHelperOperation(requestID, 45*time.Second)
	if err != nil {
		return adb.PairResult{PairAddress: strings.TrimSpace(pairAddress), Message: err.Error()}
	}
	defer finish()
	return adb.PairContext(ctx, pairAddress, pairingCode, connectAddress)
}

// WaitAndConnectAdb 持续等待目标 IP/端口开放 ADB 并自动执行连接
func (a *App) WaitAndConnectAdb(requestID, address string, timeoutSeconds int) adb.WaitConnectResult {
	if timeoutSeconds <= 0 {
		timeoutSeconds = 120
	}
	if timeoutSeconds < 5 {
		timeoutSeconds = 5
	}
	if timeoutSeconds > 600 {
		timeoutSeconds = 600
	}
	timeout := time.Duration(timeoutSeconds) * time.Second
	ctx, finish, err := a.startAdbHelperOperation(requestID, timeout+15*time.Second)
	if err != nil {
		return adb.WaitConnectResult{
			Address:  strings.TrimSpace(address),
			Canceled: errors.Is(err, context.Canceled),
			Message:  err.Error(),
		}
	}
	defer finish()
	return adb.WaitAndConnectContext(ctx, address, timeout, func(progress adb.WaitConnectProgress) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "adb-helper-progress", map[string]interface{}{
				"requestID": requestID,
				"progress":  progress,
			})
		}
	})
}

// GetAdbVendorToolInfo 返回当前已配置的本机厂商 ADB 工具状态
func (a *App) GetAdbVendorToolInfo() AdbVendorToolInfo {
	a.configMu.RLock()
	toolPath := ""
	if a.cfg != nil {
		toolPath = strings.TrimSpace(a.cfg.AdbVendorToolPath)
	}
	a.configMu.RUnlock()
	return inspectAdbVendorToolPath(toolPath, goruntime.GOOS)
}

// SelectAdbVendorTool 通过系统文件对话框选择本机厂商 ADB 工具（如 SHCMCC_PC_tools.exe）并保存
func (a *App) SelectAdbVendorTool() (AdbVendorToolInfo, error) {
	filters := []runtime.FileFilter{
		{DisplayName: "所有文件", Pattern: "*.*"},
	}
	if goruntime.GOOS == "windows" {
		filters = []runtime.FileFilter{
			{DisplayName: "可执行程序 (*.exe)", Pattern: "*.exe"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		}
	}
	selected, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title:   "选择本机厂商 ADB 开启工具（如 SHCMCC_PC_tools.exe）",
		Filters: filters,
	})
	if err != nil {
		return a.GetAdbVendorToolInfo(), err
	}
	selected = strings.TrimSpace(selected)
	if selected == "" {
		return a.GetAdbVendorToolInfo(), nil
	}
	info := inspectAdbVendorToolPath(selected, goruntime.GOOS)
	if !info.Exists {
		return info, fmt.Errorf("%s", info.Message)
	}
	if !info.Supported {
		return info, fmt.Errorf("%s", info.Message)
	}
	if err := a.persistAdbVendorToolPath(info.Path); err != nil {
		return info, err
	}
	return info, nil
}

// ClearAdbVendorTool 清除已保存的厂商 ADB 工具路径
func (a *App) ClearAdbVendorTool() (AdbVendorToolInfo, error) {
	if err := a.persistAdbVendorToolPath(""); err != nil {
		return a.GetAdbVendorToolInfo(), err
	}
	return a.GetAdbVendorToolInfo(), nil
}

// LaunchAdbVendorTool 启动用户通过文件对话框配置的本机厂商 ADB 工具
func (a *App) LaunchAdbVendorTool() AdbResult {
	info := a.GetAdbVendorToolInfo()
	if info.Path == "" {
		return AdbResult{Success: false, Message: "尚未选择本机厂商工具，请先点击「选择工具」定位 SHCMCC_PC_tools.exe"}
	}
	if !info.Exists || !info.Supported {
		return AdbResult{Success: false, Message: info.Message}
	}
	return launchAdbVendorToolExec(info.Path, func(cmd *exec.Cmd) error {
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	})
}

func launchAdbVendorToolExec(toolPath string, start func(*exec.Cmd) error) AdbResult {
	cmd := exec.Command(toolPath)
	cmd.Dir = filepath.Dir(toolPath)
	if err := start(cmd); err != nil {
		return AdbResult{Success: false, Message: fmt.Sprintf("启动厂商工具失败：%v", err)}
	}
	return AdbResult{Success: true, Message: fmt.Sprintf("已启动厂商工具：%s", filepath.Base(toolPath))}
}

func (a *App) persistAdbVendorToolPath(toolPath string) error {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	if a.cfg == nil {
		a.cfg = config.DefaultConfig()
	}
	nextCfg := cloneConfig(a.cfg)
	nextCfg.AdbVendorToolPath = strings.TrimSpace(toolPath)
	if err := nextCfg.Save(resolveConfigSavePath()); err != nil {
		return err
	}
	a.cfg = nextCfg
	return nil
}

func inspectAdbVendorToolPath(rawPath, goos string) AdbVendorToolInfo {
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" {
		return AdbVendorToolInfo{
			Supported: goos == "windows",
			Message:   "尚未选择厂商工具",
		}
	}
	absPath, err := filepath.Abs(cleaned)
	if err != nil {
		return AdbVendorToolInfo{Path: cleaned, Name: filepath.Base(cleaned), Message: "工具路径无效"}
	}
	info := AdbVendorToolInfo{
		Path: absPath,
		Name: filepath.Base(absPath),
	}
	stat, err := os.Stat(absPath)
	if err != nil {
		info.Message = fmt.Sprintf("找不到厂商工具文件：%s", info.Name)
		return info
	}
	if stat.IsDir() {
		info.Message = "请选择可执行文件而非目录"
		return info
	}
	info.Exists = true
	ext := strings.ToLower(filepath.Ext(absPath))
	if goos == "windows" {
		if ext != ".exe" {
			info.Message = "为保证安全，Windows 下仅支持启动 .exe 厂商工具"
			return info
		}
		info.Supported = true
		info.Message = "已就绪"
		return info
	}
	if ext == ".exe" {
		info.Message = "当前非 Windows 系统，无法直接运行 .exe 厂商工具"
		return info
	}
	if stat.Mode()&0111 == 0 {
		info.Message = "所选文件缺少可执行权限"
		return info
	}
	info.Supported = true
	info.Message = "已就绪"
	return info
}
