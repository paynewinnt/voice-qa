package adb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apkConnectionTimeout     = 15 * time.Second
	apkSessionCmdTimeout     = 30 * time.Second
	apkStreamStallTimeout    = 60 * time.Second
	apkStreamResponseTimeout = 90 * time.Second
	apkStreamTransferTimeout = 15 * time.Minute
	apkPushStallTimeout      = 90 * time.Second
	apkPushTransferTimeout   = 15 * time.Minute
	apkCommitTimeout         = 5 * time.Minute
	apkInstallTimeout        = 30 * time.Minute
	apkStreamProgressTick    = 2 * time.Second
	apkPollInterval          = 5 * time.Second
	apkHealthProbeInterval   = 10 * time.Second
	apkHealthProbeTimeout    = 5 * time.Second
	legacyAPKCache           = "/data/local/tmp/voice-qa-apk-cache.apk"
)

var (
	errAPKStreamStalled = errors.New("流式传输停滞")
	errAPKPushStalled   = errors.New("临时传输停滞")
	errAPKDeviceOffline = errors.New("设备连接中断")

	installSessionIDPattern = regexp.MustCompile(`\[(\d+)\]`)
	streamedBytesPattern    = regexp.MustCompile(`streamed\s+(\d+)\s+bytes`)
)

type apkInstallConfig struct {
	connectionTimeout     time.Duration
	sessionCmdTimeout     time.Duration
	streamStallTimeout    time.Duration
	streamResponseTimeout time.Duration
	streamTransferTimeout time.Duration
	pushStallTimeout      time.Duration
	pushTransferTimeout   time.Duration
	commitTimeout         time.Duration
	streamProgressTick    time.Duration
	pollInterval          time.Duration
	healthProbeInterval   time.Duration
	healthProbeTimeout    time.Duration
}

func defaultAPKInstallConfig() apkInstallConfig {
	return apkInstallConfig{
		connectionTimeout:     apkConnectionTimeout,
		sessionCmdTimeout:     apkSessionCmdTimeout,
		streamStallTimeout:    apkStreamStallTimeout,
		streamResponseTimeout: apkStreamResponseTimeout,
		streamTransferTimeout: apkStreamTransferTimeout,
		pushStallTimeout:      apkPushStallTimeout,
		pushTransferTimeout:   apkPushTransferTimeout,
		commitTimeout:         apkCommitTimeout,
		streamProgressTick:    apkStreamProgressTick,
		pollInterval:          apkPollInterval,
		healthProbeInterval:   apkHealthProbeInterval,
		healthProbeTimeout:    apkHealthProbeTimeout,
	}
}

type apkCommandRunner func(context.Context, string, ...string) (string, error)
type apkStreamWriter func(ctx context.Context, serial, sessionID, localPath string, size int64, cfg apkInstallConfig, onProgress func(sent int64)) (string, error)

// InstallAPK prefers monitored streaming directly into Android Package Manager
// (install-create / install-write / install-commit) with real byte progress,
// stall detection, and device liveness monitoring. If streaming fails or stalls
// before commit, it abandons the uncommitted session and falls back to a
// temporary push + pm install -r flow that removes the temporary APK immediately.
// No uninstall, data clearing, downgrade, or post-commit retry is attempted.
func InstallAPK(ctx context.Context, serial, apkPath string, progress func(string)) (string, error) {
	return installAPK(ctx, serial, apkPath, progress, defaultAPKInstallConfig(), runAPKCommand, streamAPKToADBSession)
}

func runAPKCommand(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := CommandContext(ctx, args...)
	// ADB only receives an ASCII basename; Windows handles the Unicode cwd.
	if !filepath.IsAbs(cmd.Path) {
		absolute, err := filepath.Abs(cmd.Path)
		if err != nil {
			return "", err
		}
		cmd.Path = absolute
	}
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	HideWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return strings.TrimSpace(string(output)), err
}

func installAPK(
	ctx context.Context,
	serial, apkPath string,
	progress func(string),
	cfg apkInstallConfig,
	runner apkCommandRunner,
	streamer apkStreamWriter,
) (message string, resultErr error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return "", fmt.Errorf("请先选择安装目标设备")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	emit := func(msg string) {
		if progress != nil {
			progress(msg)
		}
	}
	run := func(parent context.Context, timeout time.Duration, dir string, args ...string) (string, error) {
		commandCtx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		output, err := runner(commandCtx, dir, args...)
		if err != nil && commandCtx.Err() != nil {
			err = commandCtx.Err()
		}
		return strings.TrimSpace(output), err
	}
	check := func() (string, error) { return run(ctx, cfg.connectionTimeout, "", "-s", serial, "get-state") }
	reconnectNetwork := func() error {
		emit("设备离线或通道异常，正在重新连接当前网络设备")
		// Do not kill the shared ADB server or disconnect unrelated devices.
		disconnected, disconnectErr := run(ctx, cfg.connectionTimeout, "", "disconnect", serial)
		if disconnectErr != nil {
			return apkStageError("断开失效连接失败", disconnected, disconnectErr)
		}
		connected, connectErr := run(ctx, cfg.connectionTimeout, "", "connect", serial)
		if connectErr != nil {
			return apkStageError("重新连接设备失败", connected, connectErr)
		}
		state, err := check()
		if apkDeviceState(state) == "offline" || strings.Contains(state, "device offline") {
			emit("等待目标设备恢复在线（最多 15 秒）")
			waitOutput, waitErr := run(ctx, cfg.connectionTimeout, "", "-s", serial, "wait-for-device")
			if waitErr != nil {
				return apkStageError("等待设备恢复在线失败", waitOutput, waitErr)
			}
			state, err = check()
		}
		if err != nil || apkDeviceState(state) != "device" {
			return apkStageError("设备仍未就绪；请检查网络、ADB 端口和调试授权", connected+"\n"+state, err)
		}
		return nil
	}
	ensureOnline := func(verifyShell bool) error {
		emit("检查设备连接（最多 15 秒）")
		state, err := check()
		if err == nil && apkDeviceState(state) == "device" {
			if !verifyShell {
				return nil
			}
			// Verify the transport actually responds instead of relying only on cached host state.
			if _, shellErr := run(ctx, cfg.healthProbeTimeout, "", append([]string{"-s", serial}, ShellArgs("true")...)...); shellErr == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, _, parseErr := net.SplitHostPort(serial); parseErr == nil {
				return reconnectNetwork()
			}
			return fmt.Errorf("设备 ADB 通道无响应，请检查 USB 连接后重试")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.Contains(strings.ToLower(state), "unauthorized") {
			return fmt.Errorf("设备未授权，请在设备上确认 USB/无线调试授权：%s", state)
		}
		if _, _, parseErr := net.SplitHostPort(serial); parseErr != nil {
			return apkStageError("设备未就绪，请检查 USB 连接并刷新设备列表", state, err)
		}
		return reconnectNetwork()
	}
	if err := ensureOnline(false); err != nil {
		return "", err
	}

	emit("准备本机英文临时副本，兼容中文路径")
	dir, err := os.MkdirTemp("", "voice-qa-apk-")
	if err != nil {
		return "", fmt.Errorf("创建 APK 临时目录失败: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			emit(fmt.Sprintf("警告：本机临时目录清理失败 %s: %v", dir, err))
		}
	}()
	localAPK := filepath.Join(dir, "package.apk")
	apkSize, err := copyInstallAPK(ctx, apkPath, localAPK)
	if err != nil {
		return "", fmt.Errorf("准备 APK 失败: %w", err)
	}

	// Remove only our previous version's fixed cache; never touch installed APKs.
	emit("清理旧版工具遗留的固定 APK 缓存")
	cleanupOutput, cleanupErr := run(ctx, 10*time.Second, "", append([]string{"-s", serial}, ShellArgs("rm", "-f", legacyAPKCache)...)...)
	if cleanupErr != nil {
		warning := fmt.Sprintf("旧版 APK 缓存清理失败（%s）：%v", legacyAPKCache, apkStageError("清理", cleanupOutput, cleanupErr))
		emit("警告：" + warning)
		defer func() {
			if resultErr != nil {
				resultErr = fmt.Errorf("%w；%s", resultErr, warning)
			} else {
				message += "；" + warning
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Stage 1: Prefer monitored streaming directly into Package Manager without staging an APK on device.
	streamMessage, fallbackReason, pendingAbandonSession, streamErr := tryMonitoredStreamInstall(ctx, serial, localAPK, apkSize, cfg, emit, run, runner, streamer)
	if streamErr == nil {
		return streamMessage, nil
	}
	if fallbackReason == "" {
		return "", streamErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Stage 2: Pre-commit fallback to chunked ADB push + pm install -r, removing the temporary APK immediately.
	emit(fmt.Sprintf("直接流式传输未完成（%s），未提交安装；正在自动切换为临时传输覆盖安装（结束后立即清理设备临时文件）", fallbackReason))
	if err := ensureOnline(true); err != nil {
		return "", fmt.Errorf("流式传输异常后恢复设备连接失败：%w", err)
	}
	if pendingAbandonSession != "" {
		// Retry session cleanup now that the transport is healthy, freeing /data/app/vmdl*.tmp.
		_, _ = run(context.Background(), 10*time.Second, "", append([]string{"-s", serial}, ShellArgs("cmd", "package", "install-abandon", pendingAbandonSession)...)...)
	}

	remote := "/data/local/tmp/" + filepath.Base(dir) + ".apk"
	defer func() {
		// Always clean up this operation's temporary file, even after cancellation or failure.
		rmOut, rmErr := run(context.Background(), 10*time.Second, "", append([]string{"-s", serial}, ShellArgs("rm", "-f", remote)...)...)
		if rmErr != nil {
			warning := fmt.Sprintf("设备临时 APK 清理失败（%s）：%v", remote, apkStageError("清理", rmOut, rmErr))
			emit("警告：" + warning)
			if resultErr != nil {
				resultErr = fmt.Errorf("%w；%s", resultErr, warning)
			} else {
				message += "；" + warning
			}
		}
	}()

	emit(fmt.Sprintf("正在临时传输 APK（%s，超过 %s 无进展将自动中止）", formatAPKBytes(apkSize), cfg.pushStallTimeout.Truncate(time.Second)))
	pushOut, pushErr := monitoredPushAPK(ctx, serial, dir, remote, apkSize, cfg, emit, runner)
	if pushErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", fmt.Errorf("安装已取消（临时传输阶段中止，已清理设备临时文件，原应用未受影响）: %w", context.Canceled)
		}
		return "", apkStageError("临时传输 APK 失败（未进入安装阶段，原应用未受影响）", pushOut, pushErr)
	}

	emit(fmt.Sprintf("临时传输完成，正在保留数据覆盖安装（pm install -r，最多 %s）", cfg.commitTimeout.Truncate(time.Second)))
	commitOut, commitErr := runMonitoredCommit(ctx, serial, cfg, emit, runner, append([]string{"-s", serial}, ShellArgs("pm", "install", "-r", remote)...))
	if commitErr == nil && apkInstallSucceeded(commitOut) {
		return "安装成功（流式传输异常后已通过临时传输覆盖安装，保留应用数据并已清理设备临时文件）", nil
	}
	return "", formatCommitFailure("保留数据覆盖安装失败", commitOut, commitErr)
}

// tryMonitoredStreamInstall attempts install-create -> monitored install-write -> install-commit.
// If it returns a non-empty fallbackReason, installation was never committed on the device and
// any created session has been abandoned (or returned in pendingAbandon if cleanup failed before reconnect),
// so falling back to push + pm install is safe.
func tryMonitoredStreamInstall(
	ctx context.Context,
	serial, localAPK string,
	apkSize int64,
	cfg apkInstallConfig,
	emit func(string),
	run func(context.Context, time.Duration, string, ...string) (string, error),
	runner apkCommandRunner,
	streamer apkStreamWriter,
) (message string, fallbackReason string, pendingAbandon string, err error) {
	emit(fmt.Sprintf("正在创建流式安装会话（%s），不在设备端另存 APK", formatAPKBytes(apkSize)))
	createOut, createErr := run(ctx, cfg.sessionCmdTimeout, "", append([]string{"-s", serial}, ShellArgs("cmd", "package", "install-create", "-r", "-S", strconv.FormatInt(apkSize, 10))...)...)
	if ctx.Err() != nil {
		return "", "", "", fmt.Errorf("安装已取消（尚未开始传输，原应用未受影响）: %w", ctx.Err())
	}
	if createErr != nil {
		if apkDeterministicPMError(createOut) {
			return "", "", "", formatDeterministicPMError("创建流式安装会话失败", createOut, createErr)
		}
		return "", shortDiagnostic("创建流式会话失败", createOut, createErr), "", createErr
	}
	sessionID := parseInstallSessionID(createOut)
	if sessionID == "" {
		if apkDeterministicPMError(createOut) {
			return "", "", "", formatDeterministicPMError("创建流式安装会话失败", createOut, nil)
		}
		return "", shortDiagnostic("设备未返回有效安装会话 ID", createOut, nil), "", fmt.Errorf("未解析到安装会话 ID: %s", createOut)
	}

	committed := false
	abandoned := false
	abandonFailed := false
	abandonSession := func() {
		if committed || abandoned {
			return
		}
		abandoned = true
		if _, abErr := run(context.Background(), 10*time.Second, "", append([]string{"-s", serial}, ShellArgs("cmd", "package", "install-abandon", sessionID)...)...); abErr != nil {
			abandonFailed = true
		}
	}
	defer abandonSession()

	emit(fmt.Sprintf("正在直接流式传输 APK（会话 %s，%s，超过 %s 无写入将自动中止）", sessionID, formatAPKBytes(apkSize), cfg.streamStallTimeout.Truncate(time.Second)))
	streamCtx, cancelStream := context.WithTimeout(ctx, cfg.streamTransferTimeout)
	defer cancelStream()
	monCtx, stopMonitor, offlineReason := startDeviceHealthMonitor(streamCtx, serial, cfg.healthProbeInterval, cfg.healthProbeTimeout, runner)

	started := time.Now()
	lastEmit := time.Time{}
	announced100 := false
	streamOut, streamErr := streamer(monCtx, serial, sessionID, localAPK, apkSize, cfg, func(sent int64) {
		now := time.Now()
		if sent >= apkSize {
			if !announced100 {
				announced100 = true
				emit(fmt.Sprintf("正在直接流式传输：100.0%%（%s / %s），等待设备确认写入", formatAPKBytes(apkSize), formatAPKBytes(apkSize)))
			}
			return
		}
		if !lastEmit.IsZero() && now.Sub(lastEmit) < cfg.streamProgressTick {
			return
		}
		lastEmit = now
		emit(formatTransferProgress("正在直接流式传输", sent, apkSize, time.Since(started)))
	})
	stopMonitor()

	if ctx.Err() != nil {
		abandonSession()
		return "", "", "", fmt.Errorf("安装已取消（流式传输阶段中止，已清理设备端未提交会话，原应用未受影响）: %w", ctx.Err())
	}
	if streamErr != nil || !apkStreamWriteSucceeded(streamOut, apkSize) {
		abandonSession()
		leftoverSession := ""
		if abandonFailed {
			leftoverSession = sessionID
		}
		if apkDeterministicPMError(streamOut) {
			return "", "", "", formatDeterministicPMError("直接流式传输被设备拒绝", streamOut, streamErr)
		}
		if reason := offlineReason(); reason != "" {
			return "", reason, leftoverSession, fmt.Errorf("%w: %s", errAPKDeviceOffline, reason)
		}
		if streamErr == nil {
			streamErr = fmt.Errorf("未收到设备写入确认: %s", strings.TrimSpace(streamOut))
		}
		return "", shortDiagnostic("流式写入异常", streamOut, streamErr), leftoverSession, streamErr
	}

	// Commit phase: from this point on, Package Manager owns the transaction; never retry or fall back.
	committed = true
	emit(fmt.Sprintf("流式传输完成，正在提交设备 Package Manager 安装（会话 %s，最多 %s）", sessionID, cfg.commitTimeout.Truncate(time.Second)))
	commitOut, commitErr := runMonitoredCommit(ctx, serial, cfg, emit, runner, append([]string{"-s", serial}, ShellArgs("cmd", "package", "install-commit", sessionID)...))
	if commitErr == nil && apkInstallSucceeded(commitOut) {
		return "安装成功（直接流式覆盖，保留应用数据，未在设备端另存 APK）", "", "", nil
	}
	if apkDeterministicPMError(commitOut) {
		// Best-effort cleanup of a rejected session if Package Manager left it open.
		_, _ = run(context.Background(), 10*time.Second, "", append([]string{"-s", serial}, ShellArgs("cmd", "package", "install-abandon", sessionID)...)...)
	}
	return "", "", "", formatCommitFailure("直接流式安装提交失败", commitOut, commitErr)
}

func runMonitoredCommit(
	parent context.Context,
	serial string,
	cfg apkInstallConfig,
	emit func(string),
	runner apkCommandRunner,
	args []string,
) (string, error) {
	commitCtx, cancelCommit := context.WithTimeout(parent, cfg.commitTimeout)
	defer cancelCommit()
	monCtx, stopMonitor, offlineReason := startDeviceHealthMonitor(commitCtx, serial, cfg.healthProbeInterval, cfg.healthProbeTimeout, runner)
	defer stopMonitor()

	type cmdResult struct {
		output string
		err    error
	}
	done := make(chan cmdResult, 1)
	go func() {
		output, err := runner(monCtx, "", args...)
		if err != nil && monCtx.Err() != nil {
			err = monCtx.Err()
		}
		done <- cmdResult{output: strings.TrimSpace(output), err: err}
	}()

	ticker := time.NewTicker(cfg.pollInterval)
	defer ticker.Stop()
	started := time.Now()
	for {
		select {
		case finished := <-done:
			if finished.err != nil {
				if reason := offlineReason(); reason != "" && parent.Err() == nil && commitCtx.Err() == nil {
					return finished.output, fmt.Errorf("%w: %s", errAPKDeviceOffline, reason)
				}
			}
			return finished.output, finished.err
		case <-monCtx.Done():
			finished := <-done
			if finished.err == nil && apkInstallSucceeded(finished.output) {
				return finished.output, nil
			}
			if reason := offlineReason(); reason != "" && parent.Err() == nil && commitCtx.Err() == nil {
				return finished.output, fmt.Errorf("%w: %s", errAPKDeviceOffline, reason)
			}
			if finished.err == nil {
				finished.err = monCtx.Err()
			}
			return finished.output, finished.err
		case <-ticker.C:
			emit(fmt.Sprintf("正在提交设备安装：已耗时 %s，等待 Package Manager 返回结果", time.Since(started).Truncate(time.Second)))
		}
	}
}

func monitoredPushAPK(
	parent context.Context,
	serial, dir, remote string,
	apkSize int64,
	cfg apkInstallConfig,
	emit func(string),
	runner apkCommandRunner,
) (string, error) {
	pushCtx, cancelPush := context.WithTimeout(parent, cfg.pushTransferTimeout)
	defer cancelPush()
	monCtx, stopMonitor, offlineReason := startDeviceHealthMonitor(pushCtx, serial, cfg.healthProbeInterval, cfg.healthProbeTimeout, runner)
	defer stopMonitor()

	type cmdResult struct {
		output string
		err    error
	}
	done := make(chan cmdResult, 1)
	go func() {
		output, err := runner(monCtx, dir, "-s", serial, "push", "package.apk", remote)
		if err != nil && monCtx.Err() != nil {
			err = monCtx.Err()
		}
		done <- cmdResult{output: strings.TrimSpace(output), err: err}
	}()

	ticker := time.NewTicker(cfg.pollInterval)
	defer ticker.Stop()
	started := time.Now()
	lastProgress := started
	var lastBytes int64 = -1
	var stallErr error

	for {
		select {
		case finished := <-done:
			if finished.err != nil && stallErr != nil && parent.Err() == nil {
				return finished.output, stallErr
			}
			if finished.err != nil {
				if reason := offlineReason(); reason != "" && parent.Err() == nil && pushCtx.Err() == nil {
					return finished.output, fmt.Errorf("%w: %s", errAPKDeviceOffline, reason)
				}
			}
			return finished.output, finished.err
		case <-monCtx.Done():
			finished := <-done
			if finished.err == nil {
				return finished.output, nil
			}
			if stallErr != nil && parent.Err() == nil {
				return finished.output, stallErr
			}
			if reason := offlineReason(); reason != "" && parent.Err() == nil && pushCtx.Err() == nil {
				return finished.output, fmt.Errorf("%w: %s", errAPKDeviceOffline, reason)
			}
			return finished.output, finished.err
		case <-ticker.C:
			written, ok := queryRemoteFileSize(monCtx, serial, remote, cfg.healthProbeTimeout, runner)
			now := time.Now()
			if ok && written > lastBytes {
				lastBytes = written
				lastProgress = now
			}
			if ok && written >= apkSize {
				emit(fmt.Sprintf("正在临时传输 APK：100.0%%（%s / %s），等待 ADB 确认完成", formatAPKBytes(apkSize), formatAPKBytes(apkSize)))
			} else if ok && written > 0 {
				emit(formatTransferProgress("正在临时传输 APK", written, apkSize, now.Sub(started)))
			} else {
				emit(fmt.Sprintf("正在临时传输 APK：已耗时 %s，等待设备写入数据", now.Sub(started).Truncate(time.Second)))
			}
			if now.Sub(lastProgress) >= cfg.pushStallTimeout {
				stallErr = fmt.Errorf("%w（连续 %s 未检测到设备端新增字节）", errAPKPushStalled, cfg.pushStallTimeout.Truncate(time.Second))
				cancelPush()
			}
		}
	}
}

func queryRemoteFileSize(parent context.Context, serial, remote string, timeout time.Duration, runner apkCommandRunner) (int64, bool) {
	probeCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	out, err := runner(probeCtx, "", append([]string{"-s", serial}, ShellArgs("stat", "-c", "%s", remote)...)...)
	if err == nil {
		if size, ok := parseDecimalSize(out); ok {
			return size, true
		}
	}
	if parent.Err() != nil {
		return 0, false
	}
	fallbackCtx, cancelFallback := context.WithTimeout(parent, timeout)
	defer cancelFallback()
	out, err = runner(fallbackCtx, "", append([]string{"-s", serial}, ShellArgs("ls", "-ln", remote)...)...)
	if err == nil {
		if size, ok := parseLsFileSize(out); ok {
			return size, true
		}
	}
	return 0, false
}

func parseDecimalSize(output string) (int64, bool) {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 1 {
			if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func parseLsFileSize(output string) (int64, bool) {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		// Typical `ls -ln` line: -rw-r--r-- 1 2000 2000 123456 2026-11-23 17:00 /data/local/tmp/...
		if len(fields) >= 5 && strings.HasPrefix(fields[0], "-") {
			if n, err := strconv.ParseInt(fields[4], 10, 64); err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func startDeviceHealthMonitor(
	parent context.Context,
	serial string,
	interval, probeTimeout time.Duration,
	runner apkCommandRunner,
) (context.Context, func(), func() string) {
	monCtx, monCancel := context.WithCancel(parent)
	if interval <= 0 {
		return monCtx, monCancel, func() string { return "" }
	}
	var mu sync.Mutex
	var reason string
	setReason := func(msg string) {
		mu.Lock()
		if reason == "" {
			reason = msg
		}
		mu.Unlock()
	}
	getReason := func() string {
		mu.Lock()
		defer mu.Unlock()
		return reason
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		consecutiveErrors := 0
		for {
			select {
			case <-monCtx.Done():
				return
			case <-ticker.C:
				probeCtx, stopProbe := context.WithTimeout(monCtx, probeTimeout)
				stateOut, err := runner(probeCtx, "", "-s", serial, "get-state")
				stopProbe()
				if monCtx.Err() != nil {
					return
				}
				state := apkDeviceState(stateOut)
				if err == nil && state == "device" {
					consecutiveErrors = 0
					continue
				}
				lower := strings.ToLower(stateOut)
				if state == "offline" || state == "unauthorized" || strings.Contains(lower, "not found") || strings.Contains(lower, "device offline") {
					detail := strings.TrimSpace(stateOut)
					if detail == "" && err != nil {
						detail = err.Error()
					}
					setReason(fmt.Sprintf("目标设备已离线或断开（%s）", detail))
					monCancel()
					return
				}
				consecutiveErrors++
				if consecutiveErrors >= 2 {
					detail := strings.TrimSpace(stateOut)
					if detail == "" && err != nil {
						detail = err.Error()
					}
					setReason(fmt.Sprintf("连续检测设备状态异常（%s）", detail))
					monCancel()
					return
				}
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			monCancel()
			<-done
		})
	}
	return monCtx, stop, getReason
}

func adbServerAddress() string {
	host := strings.TrimSpace(os.Getenv("ANDROID_ADB_SERVER_ADDRESS"))
	if host == "" {
		host = "127.0.0.1"
	}
	port := strings.TrimSpace(os.Getenv("ANDROID_ADB_SERVER_PORT"))
	if port == "" {
		port = "5037"
	}
	return net.JoinHostPort(host, port)
}

func streamAPKToADBSession(
	ctx context.Context,
	serial, sessionID, localPath string,
	size int64,
	cfg apkInstallConfig,
	onProgress func(sent int64),
) (string, error) {
	return streamAPKToADBSessionAt(ctx, adbServerAddress(), serial, sessionID, localPath, size, cfg, onProgress)
}

func streamAPKToADBSessionAt(
	ctx context.Context,
	serverAddr, serial, sessionID, localPath string,
	size int64,
	cfg apkInstallConfig,
	onProgress func(sent int64),
) (string, error) {
	if !isAllDigits(sessionID) {
		return "", fmt.Errorf("无效的安装会话 ID: %q", sessionID)
	}
	file, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	dialer := &net.Dialer{
		Timeout:   cfg.connectionTimeout,
		KeepAlive: 15 * time.Second,
	}
	conn, err := dialer.DialContext(ctx, "tcp", serverAddr)
	if err != nil {
		return "", fmt.Errorf("连接本地 ADB 服务失败（%s）: %w", serverAddr, err)
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()

	if err := conn.SetDeadline(time.Now().Add(cfg.connectionTimeout)); err != nil {
		return "", err
	}
	if err := sendADBRequest(conn, "host:transport:"+serial); err != nil {
		return "", fmt.Errorf("选择目标设备传输通道失败: %w", err)
	}
	execCmd := fmt.Sprintf("exec:cmd package install-write -S %d %s base.apk -", size, sessionID)
	if err := sendADBRequest(conn, execCmd); err != nil {
		return "", fmt.Errorf("打开设备流式写入通道失败: %w", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return "", err
	}

	type readResult struct {
		output string
		err    error
	}
	readDone := make(chan readResult, 1)
	go func() {
		raw, readErr := io.ReadAll(io.LimitReader(conn, 64*1024))
		readDone <- readResult{output: strings.TrimSpace(string(raw)), err: readErr}
	}()

	buf := make([]byte, 64*1024)
	var sent int64
	for sent < size {
		if err := ctx.Err(); err != nil {
			_ = conn.Close()
			res := <-readDone
			return res.output, err
		}
		toRead := int64(len(buf))
		if remaining := size - sent; remaining < toRead {
			toRead = remaining
		}
		n, readErr := file.Read(buf[:toRead])
		if n > 0 {
			chunk := buf[:n]
			for len(chunk) > 0 {
				if err := conn.SetWriteDeadline(time.Now().Add(cfg.streamStallTimeout)); err != nil {
					_ = conn.Close()
					res := <-readDone
					return res.output, err
				}
				written, writeErr := conn.Write(chunk)
				if written > 0 {
					sent += int64(written)
					chunk = chunk[written:]
					if onProgress != nil {
						onProgress(sent)
					}
				}
				if writeErr != nil {
					if ctx.Err() != nil {
						_ = conn.Close()
						res := <-readDone
						return res.output, ctx.Err()
					}
					var netErr net.Error
					if errors.As(writeErr, &netErr) && netErr.Timeout() {
						_ = conn.Close()
						res := <-readDone
						return res.output, fmt.Errorf("%w（已发送 %s / %s，连续 %s 无数据写入）", errAPKStreamStalled, formatAPKBytes(sent), formatAPKBytes(size), cfg.streamStallTimeout.Truncate(time.Second))
					}
					// Allow the concurrent reader to capture any error output sent by cmd package before closing.
					_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					res := <-readDone
					return res.output, fmt.Errorf("流式传输写入中断（已发送 %s / %s）: %w", formatAPKBytes(sent), formatAPKBytes(size), writeErr)
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = conn.Close()
			res := <-readDone
			return res.output, readErr
		}
	}
	if sent != size {
		_ = conn.Close()
		res := <-readDone
		return res.output, fmt.Errorf("本地 APK 实际读取字节数与预期不符（%d / %d）", sent, size)
	}

	// Do NOT half-close the ADB smartsocket write side: ADB server treats client FIN as stream close.
	// cmd package install-write -S <size> exits automatically after consuming exact <size> bytes.
	_ = conn.SetReadDeadline(time.Now().Add(cfg.streamResponseTimeout))
	res := <-readDone
	if ctx.Err() != nil {
		return res.output, ctx.Err()
	}
	if res.err != nil {
		var netErr net.Error
		if errors.As(res.err, &netErr) && netErr.Timeout() {
			return res.output, fmt.Errorf("%w（已发送 100%%，连续 %s 未收到设备写入确认）", errAPKStreamStalled, cfg.streamResponseTimeout.Truncate(time.Second))
		}
		return res.output, res.err
	}
	return res.output, nil
}

func sendADBRequest(conn net.Conn, payload string) error {
	header := fmt.Sprintf("%04x%s", len(payload), payload)
	if _, err := io.WriteString(conn, header); err != nil {
		return err
	}
	status := make([]byte, 4)
	if _, err := io.ReadFull(conn, status); err != nil {
		return err
	}
	switch string(status) {
	case "OKAY":
		return nil
	case "FAIL":
		lengthHex := make([]byte, 4)
		if _, err := io.ReadFull(conn, lengthHex); err != nil {
			return fmt.Errorf("ADB 返回 FAIL 且无法读取错误长度: %w", err)
		}
		length, err := strconv.ParseInt(string(lengthHex), 16, 32)
		if err != nil || length < 0 || length > 64*1024 {
			return fmt.Errorf("ADB 返回 FAIL（长度无效: %q）", string(lengthHex))
		}
		msg := make([]byte, length)
		if _, err := io.ReadFull(conn, msg); err != nil {
			return fmt.Errorf("ADB 返回 FAIL: %w", err)
		}
		return fmt.Errorf("ADB 拒绝请求: %s", strings.TrimSpace(string(msg)))
	default:
		return fmt.Errorf("ADB 返回未知响应状态: %q", string(status))
	}
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseInstallSessionID(output string) string {
	match := installSessionIDPattern.FindStringSubmatch(output)
	if len(match) < 2 {
		return ""
	}
	return match[1]
}

func apkStreamWriteSucceeded(output string, expectedSize int64) bool {
	if apkDeterministicPMError(output) {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Success") {
			if match := streamedBytesPattern.FindStringSubmatch(trimmed); len(match) >= 2 {
				streamed, err := strconv.ParseInt(match[1], 10, 64)
				return err == nil && streamed == expectedSize
			}
			return true
		}
	}
	return false
}

func apkDeterministicPMError(output string) bool {
	for _, marker := range []string{
		"Failure [",
		"INSTALL_FAILED_",
		"INSTALL_PARSE_FAILED_",
		"UPDATE_INCOMPATIBLE",
		"INCONSISTENT_CERTIFICATES",
		"SHARED_USER_INCOMPATIBLE",
		"VERSION_DOWNGRADE",
		"INSUFFICIENT_STORAGE",
		"NO_MATCHING_ABIS",
		"CPU_ABI_INCOMPATIBLE",
		"OLDER_SDK",
		"USER_RESTRICTED",
	} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

func formatDeterministicPMError(stage, output string, err error) error {
	detail := apkStageError(stage, output, err)
	if hint := apkInstallHint(output); hint != "" {
		return fmt.Errorf("%s\n%w", hint, detail)
	}
	return detail
}

func formatCommitFailure(stage, output string, commitErr error) error {
	if commitErr == nil {
		commitErr = fmt.Errorf("未收到 Package Manager 的 Success 标记")
	}
	detail := apkStageError(stage, output, commitErr)
	hint := apkInstallHint(output)
	if errors.Is(commitErr, context.DeadlineExceeded) || errors.Is(commitErr, context.Canceled) || errors.Is(commitErr, errAPKDeviceOffline) || apkTransportError(output) {
		hint = "安装提交阶段超时、取消或连接中断，设备端安装结果尚不确定，请恢复连接并查询应用版本后再决定是否重试；未自动重试、卸载或清理应用数据"
	}
	if hint != "" {
		return fmt.Errorf("%s\n%w", hint, detail)
	}
	return detail
}

func shortDiagnostic(label, output string, err error) string {
	trimmed := strings.TrimSpace(output)
	if trimmed != "" {
		lines := strings.Split(trimmed, "\n")
		first := strings.TrimSpace(lines[0])
		if len(first) > 120 {
			first = first[:120] + "..."
		}
		return label + "：" + first
	}
	if err != nil {
		return label + "：" + err.Error()
	}
	return label
}

func formatTransferProgress(prefix string, sent, total int64, elapsed time.Duration) string {
	percent := 0.0
	if total > 0 {
		percent = float64(sent) * 100 / float64(total)
		if percent > 100 {
			percent = 100
		}
	}
	speedText := ""
	if seconds := elapsed.Seconds(); seconds >= 0.5 && sent > 0 {
		mibPerSec := float64(sent) / (1024 * 1024) / seconds
		speedText = fmt.Sprintf("，%.2f MiB/s", mibPerSec)
	}
	return fmt.Sprintf("%s：%.1f%%（%s / %s%s，已耗时 %s）", prefix, percent, formatAPKBytes(sent), formatAPKBytes(total), speedText, elapsed.Truncate(time.Second))
}

func formatAPKBytes(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	if size < 1024*1024 {
		return fmt.Sprintf("%.1f KiB", float64(size)/1024)
	}
	return fmt.Sprintf("%.1f MiB", float64(size)/(1024*1024))
}

func copyInstallAPK(ctx context.Context, source, target string) (int64, error) {
	info, err := os.Stat(source)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return 0, fmt.Errorf("APK 必须是非空的普通文件")
	}
	input, err := os.Open(source)
	if err != nil {
		return 0, err
	}
	defer input.Close()
	output, err := os.Create(target)
	if err != nil {
		return 0, err
	}
	defer output.Close()
	buffer := make([]byte, 128*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, readErr := input.Read(buffer)
		if n > 0 {
			written, writeErr := output.Write(buffer[:n])
			if writeErr != nil {
				return 0, writeErr
			}
			if written != n {
				return 0, io.ErrShortWrite
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, readErr
		}
	}
	if total != info.Size() {
		return 0, fmt.Errorf("复制期间 APK 大小发生变化，请重新选择稳定的安装文件")
	}
	if err := output.Chmod(0644); err != nil {
		return 0, err
	}
	if err := output.Close(); err != nil {
		return 0, err
	}
	return total, nil
}

func apkDeviceState(output string) string {
	for _, line := range strings.Split(output, "\n") {
		switch state := strings.TrimSpace(line); state {
		case "device", "offline", "unauthorized", "recovery", "bootloader", "sideload":
			return state
		}
	}
	return ""
}

func apkStageError(stage, output string, err error) error {
	if strings.TrimSpace(output) == "" {
		output = "ADB 未返回详细输出"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s：操作超时；%s: %w", stage, output, err)
	}
	if err != nil {
		return fmt.Errorf("%s：%s: %w", stage, output, err)
	}
	return fmt.Errorf("%s：%s", stage, output)
}

func apkTransportError(output string) bool {
	output = strings.ToLower(output)
	if strings.Contains(output, "device '") && strings.Contains(output, "' not found") {
		return true
	}
	for _, marker := range []string{"device offline", "device not found", "no devices/emulators found", "transport error", "connection reset", "connection closed", "error: closed", "broken pipe", "protocol fault", "failed to read", "failed to write"} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

func apkInstallSucceeded(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "Failure [") || strings.Contains(line, "INSTALL_FAILED_") || strings.Contains(line, "INSTALL_PARSE_FAILED_") {
			return false
		}
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "Success" {
			return true
		}
	}
	return false
}

func apkInstallHint(output string) string {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "streaming install on unsupported device") ||
		(strings.Contains(lower, "unknown option") && (strings.Contains(lower, "--streaming") || strings.Contains(lower, "--no-incremental"))) {
		return "当前 ADB 或设备不支持直接流式安装，请检查内置 ADB 和设备 Android 版本"
	}
	switch {
	case strings.Contains(output, "UPDATE_INCOMPATIBLE"), strings.Contains(output, "INCONSISTENT_CERTIFICATES"), strings.Contains(output, "SHARED_USER_INCOMPATIBLE"):
		return "新旧 APK 签名或共享用户不兼容，无法保留数据覆盖；请使用与已安装应用相同签名的 APK，工具不会自动卸载"
	case strings.Contains(output, "VERSION_DOWNGRADE"):
		return "新 APK 的 versionCode 低于已安装版本，即使显示的版本名称相同也会被拒绝；请提供 versionCode 不低于已安装版本的同签名 APK，未自动降级或卸载"
	case strings.Contains(output, "INSUFFICIENT_STORAGE"):
		return "设备存储空间不足，请先释放空间后重试；未清理应用数据"
	case strings.Contains(output, "NO_MATCHING_ABIS"), strings.Contains(output, "CPU_ABI_INCOMPATIBLE"):
		return "APK 的 CPU 架构与设备不兼容，请使用适配此设备的安装包"
	case strings.Contains(output, "OLDER_SDK"):
		return "设备 Android 版本低于 APK 的最低要求，请使用兼容安装包"
	case strings.Contains(output, "USER_RESTRICTED"), strings.Contains(output, "INSTALL_FAILED_ABORTED"):
		return "设备系统策略或用户确认阻止了安装，请检查设备上的安装授权提示"
	case strings.Contains(output, "INSTALL_PARSE_FAILED_"), strings.Contains(output, "INSTALL_FAILED_INVALID_APK"):
		return "APK 无法解析或签名无效，请确认安装包完整且已正确签名"
	case strings.Contains(output, "INSTALL_FAILED_ALREADY_EXISTS"):
		return "设备拒绝了保留数据覆盖安装（已使用 -r），请检查安装策略及原始错误；未自动卸载"
	}
	return ""
}
