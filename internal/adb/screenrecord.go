package adb

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultScreenrecordFPS   = 30
	maxAndroidScreenrecordS  = 180
	screenrecordStartupWait  = 250 * time.Millisecond
	screenrecordStopWait     = 8 * time.Second
	screenrecordFlushWait    = 350 * time.Millisecond
	screenrecordPullTimeout  = 60 * time.Second
	screenrecordProbeTimeout = 30 * time.Second
)

var (
	ffmpegDurationPattern = regexp.MustCompile(`Duration:\s*(\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?`)
	ffmpegFramePattern    = regexp.MustCompile(`frame=\s*(\d+)`)
	ffmpegPTSTimePattern  = regexp.MustCompile(`pts_time:([0-9]+(?:\.[0-9]+)?)`)
)

// VideoRecordingStats 记录本次录屏原始文件与 CFR 规范化结果
type VideoRecordingStats struct {
	RawFrames        int           `json:"rawFrames"`
	RawDuration      time.Duration `json:"rawDuration"`
	LastFramePTS     time.Duration `json:"lastFramePts"`
	FinalFrames      int           `json:"finalFrames"`
	FinalDuration    time.Duration `json:"finalDuration"`
	Normalized       bool          `json:"normalized"`
	NormalizeWarning string        `json:"normalizeWarning,omitempty"`
}

// VideoRecorder 视频录制器
type VideoRecorder struct {
	cmd         *exec.Cmd
	serial      string
	devicePath  string
	localPath   string
	mu          sync.Mutex
	stopped     bool
	maxDuration int // 最大录制时长（秒）
	startedAt   time.Time
	waitDone    chan error
	outputBuf   *cappedBuffer
	stats       VideoRecordingStats
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		remain := b.max - b.buf.Len()
		if len(p) > remain {
			b.buf.Write(p[:remain])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// getAndroidVersion 获取 Android 版本号
func getAndroidVersion() int {
	return getAndroidVersionForDevice("")
}

func getAndroidVersionForDevice(serial string) int {
	adb := findAdb()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, withDeviceArgs(serial, "shell", "getprop", "ro.build.version.sdk")...)
	hideWindow(cmd)
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return 0
	}
	version := strings.TrimSpace(string(output))
	var v int
	fmt.Sscanf(version, "%d", &v)
	return v
}

// StartVideoRecording 开始录制屏幕视频
// outputPath: 本地保存路径
// maxDuration: 最大录制时长（秒），0 表示使用默认值 180 秒
func StartVideoRecording(outputPath string, maxDuration int) (*VideoRecorder, error) {
	return StartVideoRecordingForDevice("", outputPath, maxDuration)
}

// StartVideoRecordingForDevice 开始录制指定设备的屏幕视频
func StartVideoRecordingForDevice(serial, outputPath string, maxDuration int) (*VideoRecorder, error) {
	adbMutex.Lock()
	defer adbMutex.Unlock()

	adb := findAdb()

	if maxDuration <= 0 || maxDuration > maxAndroidScreenrecordS {
		maxDuration = maxAndroidScreenrecordS
	}

	// 若屏幕已亮起则直接开录，避免每次无条件唤醒+等待导致开头约 2 秒漏录
	_ = prepareDeviceForScreenRecording(adb, serial)

	devicePath := "/sdcard/recording_tmp.mp4"

	// 清理可能残留的旧临时文件
	rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	rmCmd := exec.CommandContext(rmCtx, adb, withDeviceArgs(serial, "shell", "rm", "-f", devicePath)...)
	hideWindow(rmCmd)
	rmCmd.WaitDelay = time.Second
	_ = rmCmd.Run()
	rmCancel()

	_ = os.Remove(outputPath)
	_ = os.Remove(outputPath + ".tmp")

	// 不追加 --bugreport：它会叠加调试信息条并改变部分机型的首帧行为
	args := []string{"shell", "screenrecord", "--time-limit", fmt.Sprintf("%d", maxDuration), devicePath}
	cmd := exec.Command(adb, withDeviceArgs(serial, args...)...)
	hideWindow(cmd)

	outBuf := newCappedBuffer(8192)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动录制失败: %w", err)
	}
	startedAt := time.Now()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	// 短暂观察，若 screenrecord 立即报错退出则第一时间暴露错误
	select {
	case err := <-waitDone:
		detail := outBuf.String()
		if detail != "" {
			return nil, fmt.Errorf("启动录制失败: %s (%v)", detail, err)
		}
		if err != nil {
			return nil, fmt.Errorf("启动录制失败: %w", err)
		}
		return nil, fmt.Errorf("screenrecord 进程启动后立即退出，请检查设备存储空间与屏幕状态")
	case <-time.After(screenrecordStartupWait):
	}

	return &VideoRecorder{
		cmd:         cmd,
		serial:      serial,
		devicePath:  devicePath,
		localPath:   outputPath,
		maxDuration: maxDuration,
		startedAt:   startedAt,
		waitDone:    waitDone,
		outputBuf:   outBuf,
	}, nil
}

func prepareDeviceForScreenRecording(adbPath, serial string) error {
	// 快速检测屏幕状态：若已亮屏直接返回，避免无谓的 1.5~2s 唤醒等待
	if isDisplayOn(adbPath, serial) {
		return nil
	}

	wakeCtx, wakeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	wakeCmd := exec.CommandContext(wakeCtx, adbPath, withDeviceArgs(serial, "shell", "input", "keyevent", "KEYCODE_WAKEUP")...)
	hideWindow(wakeCmd)
	wakeCmd.WaitDelay = time.Second
	output, err := wakeCmd.CombinedOutput()
	wakeCancel()
	if err != nil {
		return fmt.Errorf("唤醒屏幕失败: %w, 输出: %s", err, strings.TrimSpace(string(output)))
	}

	dismissCtx, dismissCancel := context.WithTimeout(context.Background(), 3*time.Second)
	dismissCmd := exec.CommandContext(dismissCtx, adbPath, withDeviceArgs(serial, "shell", "wm", "dismiss-keyguard")...)
	hideWindow(dismissCmd)
	dismissCmd.WaitDelay = time.Second
	_ = dismissCmd.Run()
	dismissCancel()

	for i := 0; i < 12; i++ {
		if isDisplayOn(adbPath, serial) {
			time.Sleep(500 * time.Millisecond)
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nil
}

func isDisplayOn(adbPath, serial string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbPath, withDeviceArgs(serial, "shell", "dumpsys", "power")...)
	hideWindow(cmd)
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return true
	}
	return parseDisplayOnFromPowerDump(string(output))
}

func parseDisplayOnFromPowerDump(text string) bool {
	return strings.Contains(text, "Display Power: state=ON") ||
		strings.Contains(text, "mWakefulness=Awake") ||
		strings.Contains(text, "mScreenOn=true") ||
		strings.Contains(text, "mInteractive=true")
}

// Stats 返回本次录屏结束后的统计与规范化信息
func (r *VideoRecorder) Stats() VideoRecordingStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// Stop 停止录制、拉取视频，并通过内置 ffmpeg 做 CFR 补帧规范化（失败时自动回退保留原始视频）
func (r *VideoRecorder) Stop() error {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	startedAt := r.startedAt
	maxDuration := r.maxDuration
	r.mu.Unlock()

	stopRequestedAt := time.Now()
	var recordedDuration time.Duration
	if !startedAt.IsZero() {
		recordedDuration = stopRequestedAt.Sub(startedAt)
		if recordedDuration < 0 {
			recordedDuration = 0
		}
		if maxDuration > 0 {
			maxDur := time.Duration(maxDuration) * time.Second
			if recordedDuration > maxDur {
				recordedDuration = maxDur
			}
		}
	}

	adb := findAdb()

	// 发送 SIGINT 优雅停止 screenrecord，确保设备端 MPEG4Writer 写出完整的 moov 索引
	if r.cmd != nil && r.cmd.Process != nil {
		sendScreenrecordSignal(adb, r.serial, "-SIGINT")
		if !waitRecorderExit(r.waitDone, r.cmd, screenrecordStopWait) {
			sendScreenrecordSignal(adb, r.serial, "-2")
			if !waitRecorderExit(r.waitDone, r.cmd, 2*time.Second) {
				_ = r.cmd.Process.Kill()
				waitRecorderExit(r.waitDone, r.cmd, time.Second)
			}
		}
	}

	// 留出短暂落盘时间，确保设备端文件句柄完全 flush
	time.Sleep(screenrecordFlushWait)

	// 先拉取到纯 ASCII 临时目录，规避 Windows adb pull 非 ASCII 路径问题，并在同目录完成 ffmpeg 规范化
	tmpDir, err := os.MkdirTemp("", "voice-qa-rec-*")
	if err != nil {
		return fmt.Errorf("创建录屏临时目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	rawPath := filepath.Join(tmpDir, "raw.mp4")
	pullOut, pullErr := pullScreenrecordFile(adb, r.serial, r.devicePath, rawPath)
	// 若网络 ADB 在录屏期间瞬断导致 offline，仅针对当前目标重连一次并补发停止信号后重试拉取
	if pullErr != nil && isTCPAddress(r.serial) && isOfflinePullError(pullOut, pullErr) {
		if reconnectScreenrecordTarget(adb, r.serial) {
			sendScreenrecordSignal(adb, r.serial, "-SIGINT")
			time.Sleep(screenrecordFlushWait)
			pullOut, pullErr = pullScreenrecordFile(adb, r.serial, r.devicePath, rawPath)
		}
	}

	// 无论拉取结果如何都尝试清理设备临时文件
	rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	rmCmd := exec.CommandContext(rmCtx, adb, withDeviceArgs(r.serial, "shell", "rm", "-f", r.devicePath)...)
	hideWindow(rmCmd)
	rmCmd.WaitDelay = time.Second
	_ = rmCmd.Run()
	rmCancel()

	if pullErr != nil {
		return fmt.Errorf("拉取视频失败: %w, 输出: %s", pullErr, strings.TrimSpace(pullOut))
	}
	info, statErr := os.Stat(rawPath)
	if statErr != nil || info.Size() == 0 {
		return fmt.Errorf("设备端生成的录屏文件为空，请检查设备存储空间或屏幕状态")
	}

	normPath := filepath.Join(tmpDir, "normalized.mp4")
	stats, finalSrc := finalizeScreenRecording(findFFmpeg(), rawPath, normPath, recordedDuration, maxDuration)

	if err := os.MkdirAll(filepath.Dir(r.localPath), 0755); err != nil {
		return fmt.Errorf("创建目标录屏目录失败: %w", err)
	}
	if err := moveOrCopyFileAtomic(finalSrc, r.localPath); err != nil {
		return fmt.Errorf("保存视频文件失败: %w", err)
	}

	r.mu.Lock()
	r.stats = stats
	r.mu.Unlock()
	return nil
}

// IsRecording 检查是否正在录制
func (r *VideoRecorder) IsRecording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.stopped
}

func sendScreenrecordSignal(adbPath, serial, signalFlag string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbPath, withDeviceArgs(serial, "shell", "pkill", signalFlag, "screenrecord")...)
	hideWindow(cmd)
	cmd.WaitDelay = time.Second
	_ = cmd.Run()
}

func pullScreenrecordFile(adbPath, serial, devicePath, localPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), screenrecordPullTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbPath, withDeviceArgs(serial, "pull", devicePath, localPath)...)
	hideWindow(cmd)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func isOfflinePullError(output string, err error) bool {
	combined := strings.ToLower(output)
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	if strings.Contains(combined, "device ") && strings.Contains(combined, "not found") {
		return true
	}
	for _, token := range []string{"device offline", "device not found", "closed", "broken pipe", "cannot connect", "protocol fault"} {
		if strings.Contains(combined, token) {
			return true
		}
	}
	return false
}

func isTCPAddress(serial string) bool {
	host, portText, err := net.SplitHostPort(strings.TrimSpace(serial))
	if err != nil || host == "" {
		return false
	}
	port, err := strconv.Atoi(portText)
	return err == nil && port >= 1 && port <= 65535
}

func reconnectScreenrecordTarget(adbPath, serial string) bool {
	discCtx, discCancel := context.WithTimeout(context.Background(), 5*time.Second)
	discCmd := exec.CommandContext(discCtx, adbPath, "disconnect", serial)
	hideWindow(discCmd)
	discCmd.WaitDelay = time.Second
	_ = discCmd.Run()
	discCancel()

	connCtx, connCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer connCancel()
	_, err := ConnectContext(connCtx, serial)
	return err == nil
}

func waitRecorderExit(waitDone chan error, cmd *exec.Cmd, timeout time.Duration) bool {
	if waitDone == nil {
		if cmd != nil {
			_ = cmd.Wait()
		}
		return true
	}
	select {
	case <-waitDone:
		return true
	case <-time.After(timeout):
		return false
	}
}

type rawVideoProbe struct {
	Frames       int
	Duration     time.Duration
	LastFramePTS time.Duration
}

// parseFFmpegProbeOutput 从 `ffmpeg -i <file> -vf showinfo -f null -` 的 stderr 提取帧数、时长与末帧 PTS
func parseFFmpegProbeOutput(output string) rawVideoProbe {
	var probe rawVideoProbe
	if m := ffmpegDurationPattern.FindStringSubmatch(output); len(m) >= 4 {
		hours, _ := strconv.Atoi(m[1])
		mins, _ := strconv.Atoi(m[2])
		secs, _ := strconv.Atoi(m[3])
		frac := 0.0
		if len(m) >= 5 && m[4] != "" {
			frac, _ = strconv.ParseFloat("0."+m[4], 64)
		}
		totalSec := float64(hours*3600+mins*60+secs) + frac
		probe.Duration = time.Duration(math.Round(totalSec * float64(time.Second)))
	}
	if matches := ffmpegFramePattern.FindAllStringSubmatch(output, -1); len(matches) > 0 {
		last := matches[len(matches)-1]
		if len(last) >= 2 {
			probe.Frames, _ = strconv.Atoi(last[1])
		}
	}
	ptsMatches := ffmpegPTSTimePattern.FindAllStringSubmatch(output, -1)
	if len(ptsMatches) > 0 {
		if probe.Frames == 0 {
			probe.Frames = len(ptsMatches)
		}
		for _, m := range ptsMatches {
			if len(m) < 2 {
				continue
			}
			sec, err := strconv.ParseFloat(m[1], 64)
			if err != nil || sec < 0 {
				continue
			}
			d := time.Duration(math.Round(sec * float64(time.Second)))
			if d > probe.LastFramePTS {
				probe.LastFramePTS = d
			}
		}
	}
	return probe
}

// computeRecordingTargetDuration 计算 CFR 规范化的目标时长：
// - 静屏被 MPEG4Writer 截断时（如录 15.7s 只剩 10.04s），恢复到实际录制时长；
// - 静屏被 MPEG4Writer 虚增时（如录 7s 却报 10.08s，而末帧在 5.04s），按实际录制时长裁剪；
// - 动态画面绝不截断任何真实捕获帧（始终 >= LastFramePTS + 0.25s）。
func computeRecordingTargetDuration(recordedDuration time.Duration, maxDurationSec int, probe rawVideoProbe) time.Duration {
	target := recordedDuration
	if maxDurationSec > 0 {
		maxDur := time.Duration(maxDurationSec) * time.Second
		if target > maxDur {
			target = maxDur
		}
	}
	if probe.LastFramePTS > 0 {
		minForRealFrames := probe.LastFramePTS + 250*time.Millisecond
		if target < minForRealFrames {
			target = minForRealFrames
		}
	}
	if target <= 0 {
		target = probe.Duration
	}
	if target <= 0 && probe.Frames > 0 {
		target = time.Second
	}
	if target > 0 && target < 500*time.Millisecond {
		target = 500 * time.Millisecond
	}
	return target
}

// finalizeScreenRecording 将原始变帧率录屏规范化为标准 30fps CFR + faststart MP4；
// 若本机缺少 ffmpeg 或转码失败，自动保留原始视频并在 stats.NormalizeWarning 记录原因。
func finalizeScreenRecording(ffmpegBin, rawPath, normPath string, recordedDuration time.Duration, maxDurationSec int) (VideoRecordingStats, string) {
	stats := VideoRecordingStats{}
	if strings.TrimSpace(ffmpegBin) == "" {
		stats.NormalizeWarning = "未找到 ffmpeg"
		return stats, rawPath
	}

	// 1. 探测原始视频帧数、容器时长和末帧 PTS
	probeCtx, probeCancel := context.WithTimeout(context.Background(), screenrecordProbeTimeout)
	probeCmd := exec.CommandContext(probeCtx, ffmpegBin, "-hide_banner", "-i", rawPath, "-vf", "showinfo", "-f", "null", "-")
	hideWindow(probeCmd)
	probeCmd.WaitDelay = time.Second
	probeOut, probeErr := probeCmd.CombinedOutput()
	probeCancel()

	probe := parseFFmpegProbeOutput(string(probeOut))
	stats.RawFrames = probe.Frames
	stats.RawDuration = probe.Duration
	stats.LastFramePTS = probe.LastFramePTS

	if probeErr != nil && probe.Frames == 0 && probe.Duration == 0 {
		stats.NormalizeWarning = fmt.Sprintf("探测原视频失败: %v", probeErr)
		return stats, rawPath
	}

	target := computeRecordingTargetDuration(recordedDuration, maxDurationSec, probe)
	if target <= 0 {
		stats.NormalizeWarning = "无法确定目标时长"
		return stats, rawPath
	}

	// 2. 用 tpad(克隆末帧) + fps=30 补齐静止画面与末尾缺失时长，并生成常规关键帧与 faststart 索引
	padDuration := target - probe.Duration + 2*time.Second
	if padDuration < 2*time.Second {
		padDuration = 2 * time.Second
	}
	vf := fmt.Sprintf(
		"tpad=stop_mode=clone:stop_duration=%.2f,fps=%d,scale=trunc(iw/2)*2:trunc(ih/2)*2",
		padDuration.Seconds(),
		defaultScreenrecordFPS,
	)

	encodeTimeout := 45 * time.Second
	if scaled := target * 2; scaled > encodeTimeout {
		encodeTimeout = scaled
	}
	encCtx, encCancel := context.WithTimeout(context.Background(), encodeTimeout)
	encCmd := exec.CommandContext(
		encCtx,
		ffmpegBin,
		"-y",
		"-hide_banner",
		"-i", rawPath,
		"-vf", vf,
		"-t", fmt.Sprintf("%.3f", target.Seconds()),
		"-an",
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-crf", "23",
		"-g", strconv.Itoa(defaultScreenrecordFPS*2),
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		normPath,
	)
	hideWindow(encCmd)
	encCmd.WaitDelay = time.Second
	encOut, encErr := encCmd.CombinedOutput()
	encCancel()
	if encErr != nil {
		_ = os.Remove(normPath)
		stats.NormalizeWarning = fmt.Sprintf("ffmpeg 补帧转码失败: %v", encErr)
		return stats, rawPath
	}

	normInfo, statErr := os.Stat(normPath)
	if statErr != nil || normInfo.Size() == 0 {
		_ = os.Remove(normPath)
		stats.NormalizeWarning = "补帧输出文件为空"
		return stats, rawPath
	}

	encProbe := parseFFmpegProbeOutput(string(encOut))
	stats.Normalized = true
	stats.FinalDuration = target
	if encProbe.Frames > 0 {
		stats.FinalFrames = encProbe.Frames
	} else {
		stats.FinalFrames = int(math.Round(target.Seconds() * defaultScreenrecordFPS))
	}
	return stats, normPath
}

// moveOrCopyFileAtomic 将 srcPath 原子保存到 dstPath，兼容 Windows 跨盘符移动与非 ASCII 目标路径
func moveOrCopyFileAtomic(srcPath, dstPath string) error {
	if err := os.Rename(srcPath, dstPath); err == nil {
		return nil
	}

	tmpDst := dstPath + ".tmp"
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmpDst)
		return err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmpDst)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	if err := os.Rename(tmpDst, dstPath); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	_ = os.Remove(srcPath)
	return nil
}
