package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"voice-qa/internal/adb"
	"voice-qa/internal/androidmanifest"
	"voice-qa/internal/audio"
	"voice-qa/internal/config"
	"voice-qa/internal/logassert"
	"voice-qa/internal/perfetto"
	"voice-qa/internal/performance"
	"voice-qa/internal/player"
	"voice-qa/internal/tts"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

const (
	defaultModel              = "zh_CN-huayan-medium.onnx"
	defaultFileNameMaxLength  = 30
	cloudUpdateURL            = "https://124.223.218.142/voice-qa/latest.json"
	maxUpdateManifestBytes    = 1 << 20
	updateConnectTimeout      = 30 * time.Second
	updateHeaderTimeout       = 2 * time.Minute
	updateDownloadIdleTimeout = 5 * time.Minute
)

var (
	appVersion                   = "dev"
	defaultUpdateURL             = cloudUpdateURL
	errUpdateDownloadIdleTimeout = errors.New("更新包下载长时间无数据")
	perfIntentIdentifierPattern  = regexp.MustCompile(`^[A-Za-z0-9_.$]+$`)
)

// App struct
type App struct {
	ctx                   context.Context
	cfg                   *config.Config
	configMu              sync.RWMutex
	ttsEngine             tts.Engine // TTS 引擎接口
	generateCmd           *exec.Cmd  // 当前生成进程
	playCmd               *exec.Cmd  // 当前播放进程
	playDir               string     // 播放目录（默认为 output）
	playDevice            string     // 播放模式目标设备序列号
	activePlayDevice      string
	perfSession           *perfetto.Session
	perfLogcat            *perfetto.LogcatSession
	perfResult            *perfetto.LaunchResult
	perfTimer             *time.Timer
	perfBusy              bool
	perfBatchCancel       context.CancelFunc
	perfStartedAt         time.Time
	perfRelease           func()
	perfStopMu            sync.Mutex
	perfLastStop          PerfettoStopResult
	deviceTaskMu          sync.Mutex
	deviceTasks           map[string]string
	manualRecorder        *adb.VideoRecorder
	manualRecordPath      string
	manualRecordSerial    string
	manualRecordStartedAt time.Time
	screenshotCancel      context.CancelFunc
	cmdMu                 sync.Mutex // 保护 generateCmd 和 playCmd 的互斥锁
	updateMu              sync.Mutex
	downloadedUpdatePath  string
	updateDownloadCancel  context.CancelFunc
	updateDownloadSeq     uint64
	overallPerfMu         sync.Mutex
	overallPerfCancel     context.CancelFunc
	manifestScanMu        sync.Mutex
	manifestScanCache     map[string]packageManifestScan
	lanMu                      sync.Mutex
	lanRequestID               string
	lanCanceledRequestID       string
	lanCancel                  context.CancelFunc
	lanCandidates              map[string]bool
	adbHelperMu                sync.Mutex
	adbHelperRequestID         string
	adbHelperCanceledRequestID string
	adbHelperCancel            context.CancelFunc
	installMu                  sync.Mutex
	installCancel              context.CancelFunc
	installSeq                 uint64
	adbCmdMu                   sync.Mutex
	adbCmdCancel               context.CancelFunc
	adbCmdSeq                  uint64
	logcatMu                   sync.RWMutex
	lastLogcat                 *cachedLogcatSnapshot
}

// NewApp 创建新的 App 实例
func NewApp() *App {
	return &App{manifestScanCache: make(map[string]packageManifestScan)}
}

// startup 在应用启动时调用
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx

	// 加载配置
	cfg, err := config.LoadOrCreate("")
	if err != nil {
		cfg = config.DefaultConfig()
	}
	a.cfg = cfg

	// 初始化 TTS 引擎
	a.initTTSEngine()
}

// shutdown 在应用关闭时清理后台任务和播放资源
func (a *App) shutdown(ctx context.Context) {
	a.cancelLANOperation("")
	a.cancelAdbHelperOperation("")
	a.cmdMu.Lock()
	genCancel := generateCancel
	playCancel := playCancel
	perfBatchCancel := a.perfBatchCancel
	perfSession := a.perfSession
	perfLogcat := a.perfLogcat
	manualRecorder := a.manualRecorder
	screenshotCancel := a.screenshotCancel
	if a.perfTimer != nil {
		a.perfTimer.Stop()
		a.perfTimer = nil
	}
	a.perfBatchCancel = nil
	a.perfSession = nil
	a.perfLogcat = nil
	a.manualRecorder = nil
	a.manualRecordPath = ""
	a.manualRecordSerial = ""
	a.manualRecordStartedAt = time.Time{}
	a.cmdMu.Unlock()
	a.overallPerfMu.Lock()
	overallPerfCancel := a.overallPerfCancel
	a.overallPerfCancel = nil
	a.overallPerfMu.Unlock()
	a.installMu.Lock()
	installCancel := a.installCancel
	a.installCancel = nil
	a.installMu.Unlock()
	a.adbCmdMu.Lock()
	adbCmdCancel := a.adbCmdCancel
	a.adbCmdCancel = nil
	a.adbCmdMu.Unlock()
	a.updateMu.Lock()
	updateCancel := a.updateDownloadCancel
	a.updateDownloadCancel = nil
	a.updateMu.Unlock()

	if genCancel != nil {
		genCancel()
	}
	if playCancel != nil {
		playCancel()
	}
	if perfBatchCancel != nil {
		perfBatchCancel()
	}
	if screenshotCancel != nil {
		screenshotCancel()
	}
	if installCancel != nil {
		installCancel()
	}
	if adbCmdCancel != nil {
		adbCmdCancel()
	}
	if updateCancel != nil {
		updateCancel()
	}
	if perfSession != nil {
		_, _ = perfSession.StopAndPull()
	}
	if perfLogcat != nil {
		_ = perfLogcat.Stop()
	}
	if manualRecorder != nil {
		_ = manualRecorder.Stop()
	}
	if overallPerfCancel != nil {
		overallPerfCancel()
	}

	player.StopAllPlayback()
	adb.Shutdown()
}

func (a *App) initTTSEngine() {
	voiceID := a.cfg.VoiceID
	if voiceID == "" {
		// 默认使用 Piper
		modelName := a.cfg.ModelFile
		if modelName == "" {
			modelName = defaultModel
		}
		modelPath := tts.FindModelPath(modelName)
		a.ttsEngine = tts.NewPiper(modelPath)
	} else {
		a.ttsEngine = tts.CreateEngine(voiceID)
	}
}

// GetConfig 获取当前配置
func (a *App) GetConfig() *config.Config {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return cloneConfig(a.cfg)
}

// GetVoices 获取可用的声音列表
func (a *App) GetVoices() []tts.VoiceInfo {
	return tts.GetAvailableVoices()
}

// SetVoice 设置当前声音
func (a *App) SetVoice(voiceID string) {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.cfg.VoiceID = voiceID
	a.initTTSEngine()
}

// SaveConfig 保存配置
func (a *App) SaveConfig(cfg *config.Config) error {
	nextCfg, err := prepareConfigForSave(cfg)
	if err != nil {
		return err
	}

	// AdbVendorToolPath 仅通过原生文件选择对话框修改，保存普通配置时保留原值，防止误清或前端注入
	a.configMu.RLock()
	if a.cfg != nil {
		nextCfg.AdbVendorToolPath = a.cfg.AdbVendorToolPath
	}
	a.configMu.RUnlock()

	// 保存到文件
	configPath := resolveConfigSavePath()

	if err := nextCfg.Save(configPath); err != nil {
		return err
	}

	a.configMu.Lock()
	a.cfg = nextCfg
	a.initTTSEngine()
	a.configMu.Unlock()
	return nil
}

func resolveConfigSavePath() string {
	if configPath := config.FindConfigFile(); configPath != "" {
		return configPath
	}
	if exePath, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exePath), "config.json")
	}
	return "config.json"
}

func prepareConfigForSave(cfg *config.Config) (*config.Config, error) {
	if cfg == nil {
		return nil, fmt.Errorf("配置不能为空")
	}

	nextCfg := cloneConfig(cfg)
	nextCfg.TextFile = strings.TrimSpace(nextCfg.TextFile)
	nextCfg.OutputDir = strings.TrimSpace(nextCfg.OutputDir)
	nextCfg.ModelFile = strings.TrimSpace(nextCfg.ModelFile)
	nextCfg.VoiceID = strings.TrimSpace(nextCfg.VoiceID)
	if nextCfg.TextFile == "" {
		nextCfg.TextFile = "text.txt"
	}
	if nextCfg.OutputDir == "" {
		nextCfg.OutputDir = "output"
	}
	if nextCfg.FileNameMaxLength < 1 || nextCfg.FileNameMaxLength > 200 {
		return nil, fmt.Errorf("文件名最大字符数必须在 1 到 200 之间")
	}

	floatFields := []struct {
		name  string
		value float64
	}{
		{name: "结束前截图秒数", value: nextCfg.ScreenshotBeforeEnd},
		{name: "录屏开始延迟秒数", value: nextCfg.RecordingStartDelay},
		{name: "录屏提前停止秒数", value: nextCfg.RecordingEndBeforeEnd},
	}
	for _, field := range floatFields {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) || field.value < 0 {
			return nil, fmt.Errorf("%s必须是非负数", field.name)
		}
	}

	if len(nextCfg.Template) > 0 {
		mainCount := 0
		for index, segment := range nextCfg.Template {
			switch segment.Type {
			case "voice":
				if strings.TrimSpace(segment.Text) == "" {
					return nil, fmt.Errorf("模板第 %d 段的语音文本不能为空", index+1)
				}
				if segment.Text == "$MAIN" {
					mainCount++
				}
			case "silence":
				if math.IsNaN(segment.Seconds) || math.IsInf(segment.Seconds, 0) || segment.Seconds < 0 {
					return nil, fmt.Errorf("模板第 %d 段的静音时长必须是非负数", index+1)
				}
			default:
				return nil, fmt.Errorf("模板第 %d 段类型无效", index+1)
			}
		}
		if mainCount != 1 {
			return nil, fmt.Errorf("模板必须且只能包含一个 $MAIN（主文本）片段")
		}
	}

	return nextCfg, nil
}

func cloneConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return config.DefaultConfig()
	}

	cloned := *cfg
	if cfg.Template != nil {
		cloned.Template = append([]config.TemplateSegment(nil), cfg.Template...)
	}
	return &cloned
}

// GetPlayDir 获取当前播放目录
func (a *App) GetPlayDir() string {
	if a.playDir == "" {
		return a.cfg.OutputDir
	}
	return a.playDir
}

// SetPlayDir 设置播放目录
func (a *App) SetPlayDir(dir string) {
	a.playDir = dir
}

// GetPlayDevice 获取当前播放目标设备
func (a *App) GetPlayDevice() string {
	a.cmdMu.Lock()
	defer a.cmdMu.Unlock()
	return a.playDevice
}

// SetPlayDevice 设置当前播放目标设备
func (a *App) SetPlayDevice(serial string) {
	a.cmdMu.Lock()
	a.playDevice = strings.TrimSpace(serial)
	a.cmdMu.Unlock()
}

// SelectPlayDir 选择播放目录
func (a *App) SelectPlayDir() (string, error) {
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择播放目录",
	})
	if err != nil {
		return "", err
	}
	if dir != "" {
		a.playDir = dir
	}
	return dir, nil
}

// GetSubDirs 获取指定目录下的子目录列表
func (a *App) GetSubDirs(baseDir string) ([]string, error) {
	if baseDir == "" {
		baseDir = "."
	}

	// 获取绝对路径
	baseDir = resolveRelativeToExe(baseDir)

	var dirs []string

	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return dirs, nil
	}

	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			dirs = append(dirs, entry.Name())
		}
	}

	return dirs, nil
}

// GetTextList 获取文本列表
func (a *App) GetTextList() ([]string, error) {
	return readTextList(a.GetConfig().TextFile)
}

func readTextList(textFile string) ([]string, error) {
	if textFile == "" {
		textFile = "text.txt"
	}

	// 查找文件
	if !filepath.IsAbs(textFile) {
		absPath := resolveRelativeToExe(textFile)
		if _, err := os.Stat(absPath); err == nil {
			textFile = absPath
		}
	}

	data, err := os.ReadFile(textFile)
	if err != nil {
		return nil, err
	}

	// 处理 UTF-8 BOM (Windows 记事本可能添加)
	content := string(data)
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")

	lines := strings.Split(content, "\n")
	var result []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			result = append(result, line)
		}
	}
	return result, nil
}

// SaveTextList 保存文本列表
func (a *App) SaveTextList(texts []string) error {
	textFile := a.cfg.TextFile
	if textFile == "" {
		textFile = "text.txt"
	}

	// 查找文件路径
	textFile = resolveRelativeToExe(textFile)

	content := strings.Join(texts, "\n")
	return os.WriteFile(textFile, []byte(content), 0644)
}

// GenerateResult 生成结果
type GenerateResult struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	File    string `json:"file"`
}

// GenerateSingle 生成单条语音
func (a *App) GenerateSingle(text string, simple bool) GenerateResult {
	outputDir := a.resolvedOutputDir()

	// 创建输出目录
	os.MkdirAll(outputDir, 0755)

	// 生成文件名
	safeName := sanitizeFileName(truncate(text, a.cfg.FileNameMaxLength))
	outputFile := filepath.Join(outputDir, safeName+".wav")

	var err error
	if simple {
		err = a.ttsEngine.Synthesize(text, outputFile)
	} else {
		err = a.generateFullAudio(text, outputFile)
	}

	if err != nil {
		return GenerateResult{Success: false, Message: err.Error()}
	}

	if err := upsertPlayManifestEntry(outputDir, playManifestEntry{
		Index:   0,
		Text:    strings.TrimSpace(text),
		WavFile: filepath.Base(outputFile),
	}); err != nil {
		return GenerateResult{
			Success: false,
			Message: fmt.Sprintf("生成成功，但写入 manifest 失败: %v", err),
			File:    outputFile,
		}
	}

	return GenerateResult{Success: true, Message: "生成成功", File: outputFile}
}

// GenerateBatch 批量生成语音
func (a *App) GenerateBatch(texts []string, simple bool) []GenerateResult {
	var results []GenerateResult
	manifestEntries := make([]playManifestEntry, 0, len(texts))

	outputDir := a.resolvedOutputDir()

	// 创建输出目录
	os.MkdirAll(outputDir, 0755)

	for i, text := range texts {
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}

		// 发送进度事件
		runtime.EventsEmit(a.ctx, "generate-progress", map[string]interface{}{
			"current": i + 1,
			"total":   len(texts),
			"text":    text,
		})

		safeName := sanitizeFileName(truncate(text, a.cfg.FileNameMaxLength))
		outputFile := filepath.Join(outputDir, fmt.Sprintf("%04d%s.wav", i+1, safeName))

		var err error
		if simple {
			err = a.ttsEngine.Synthesize(text, outputFile)
		} else {
			err = a.generateFullAudio(text, outputFile)
		}

		if err != nil {
			results = append(results, GenerateResult{Success: false, Message: err.Error(), File: outputFile})
		} else {
			manifestEntries = append(manifestEntries, playManifestEntry{
				Index:   i + 1,
				Text:    text,
				WavFile: filepath.Base(outputFile),
			})
			results = append(results, GenerateResult{Success: true, Message: "生成成功", File: outputFile})
		}
	}

	if len(manifestEntries) > 0 {
		_ = writePlayManifest(outputDir, manifestEntries)
	}

	return results
}

// generateFullAudio 根据模板生成完整音频
func (a *App) generateFullAudio(text, outputPath string) error {
	a.configMu.RLock()
	cfg, engine := cloneConfig(a.cfg), a.ttsEngine
	a.configMu.RUnlock()
	return generateFullAudioContext(context.Background(), cfg, engine, text, outputPath)
}

func generateFullAudioContext(ctx context.Context, cfg *config.Config, engine tts.Engine, text, outputPath string) error {
	// 创建临时目录
	tmpDir, err := os.MkdirTemp("", "tts-")
	if err != nil {
		return fmt.Errorf("创建临时目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	// 获取模板
	template := cfg.GetTemplate()

	// 用于存储生成的语音文件
	voiceFiles := make(map[string]string)
	voiceIndex := 0

	// 第一遍：生成所有语音文件
	for _, seg := range template {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seg.Type == "voice" {
			voiceText := seg.Text
			if voiceText == "$MAIN" {
				voiceText = text
			}

			voiceFile := filepath.Join(tmpDir, fmt.Sprintf("voice_%d.wav", voiceIndex))
			if err := tts.SynthesizeContext(ctx, engine, voiceText, voiceFile); err != nil {
				return fmt.Errorf("生成语音失败 [%s]: %w", voiceText, err)
			}
			voiceFiles[seg.Text] = voiceFile
			voiceIndex++
		}
	}

	// 第二遍：构建音频片段序列
	var segments []audio.AudioSegment

	for _, seg := range template {
		switch seg.Type {
		case "silence":
			if seg.Seconds > 0 {
				segments = append(segments, audio.AudioSegment{SilenceSeconds: seg.Seconds})
			}
		case "voice":
			if voiceFile, ok := voiceFiles[seg.Text]; ok {
				segments = append(segments, audio.AudioSegment{FilePath: voiceFile})
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	return audio.ConcatWAVFiles(segments, outputPath)
}

// CheckAdbDevice 检查 ADB 设备
func (a *App) CheckAdbDevice() error {
	return adb.CheckDevice()
}

// PlayResult 播放结果
type PlayResult struct {
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	WavFile    string `json:"wavFile"`
	LogFile    string `json:"logFile"`
	Screenshot string `json:"screenshot"`
}

// PlaySingle 播放单条语音
func (a *App) PlaySingle(wavFile string) PlayResult {
	// 获取音频时长
	duration, err := player.GetWAVDuration(wavFile)
	if err != nil {
		return PlayResult{Success: false, Message: fmt.Sprintf("获取音频时长失败: %v", err)}
	}

	// 生成日志和截图文件名
	baseName := strings.TrimSuffix(wavFile, ".wav")
	logFile := baseName + ".log"
	pngFile := baseName + ".png"

	// 启动 logcat
	recorder, err := adb.StartLogcat(logFile)
	if err != nil {
		return PlayResult{Success: false, Message: fmt.Sprintf("启动logcat失败: %v", err)}
	}

	// 计算截图时间
	screenshotTime := duration - a.cfg.ScreenshotBeforeEnd
	if screenshotTime < 0 {
		screenshotTime = duration / 2
	}

	// 截图定时器
	screenshotDone := make(chan bool, 1)
	go func() {
		// 等待截图时间后再截图
		time.Sleep(time.Duration(screenshotTime * float64(time.Second)))
		adb.Screenshot(pngFile)
		screenshotDone <- true
	}()

	// 播放（阻塞直到播放完成）
	if err := player.Play(wavFile); err != nil {
		recorder.Stop()
		return PlayResult{Success: false, Message: fmt.Sprintf("播放失败: %v", err)}
	}

	// 等待截图完成
	select {
	case <-screenshotDone:
	case <-time.After(5 * time.Second):
		// 截图超时，继续
	}

	// 停止 logcat 记录
	recorder.Stop()

	return PlayResult{
		Success:    true,
		Message:    "播放完成",
		WavFile:    wavFile,
		LogFile:    logFile,
		Screenshot: pngFile,
	}
}

// SelectFile 选择文件
func (a *App) SelectFile(title string, filters []string) (string, error) {
	return runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: title,
		Filters: []runtime.FileFilter{
			{DisplayName: "文本文件", Pattern: "*.txt"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
}

// SelectDirectory 选择目录
func (a *App) SelectDirectory(title string) (string, error) {
	return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: title,
	})
}

// OpenDirectory 打开目录
func (a *App) OpenDirectory(path string) error {
	path = resolveRelativeToExe(path)

	// 确保目录存在
	os.MkdirAll(path, 0755)

	// Windows 使用 explorer 打开目录
	if goruntime.GOOS == "windows" {
		cmd := exec.Command("explorer", path)
		return cmd.Start()
	}

	// 其他系统使用默认方式
	runtime.BrowserOpenURL(a.ctx, "file://"+path)
	return nil
}

type UpdateInfo struct {
	Version string               `json:"version"`
	Notes   string               `json:"notes"`
	URL     string               `json:"url"`
	SHA256  string               `json:"sha256"`
	History []UpdateHistoryEntry `json:"history"`
}

type UpdateHistoryEntry struct {
	Version string   `json:"version"`
	Date    string   `json:"date"`
	Notes   []string `json:"notes"`
}

type UpdateCheckResult struct {
	Success        bool                 `json:"success"`
	Message        string               `json:"message"`
	CurrentVersion string               `json:"currentVersion"`
	LatestVersion  string               `json:"latestVersion"`
	HasUpdate      bool                 `json:"hasUpdate"`
	Notes          string               `json:"notes"`
	URL            string               `json:"url"`
	SHA256         string               `json:"sha256"`
	UpdateJSONURL  string               `json:"updateJsonUrl"`
	History        []UpdateHistoryEntry `json:"history"`
	ResumableBytes int64                `json:"resumableBytes,omitempty"`
	ResumableTotal int64                `json:"resumableTotal,omitempty"`
}

type UpdateDownloadResult struct {
	Success    bool   `json:"success"`
	Canceled   bool   `json:"canceled,omitempty"`
	Resumable  bool   `json:"resumable,omitempty"`
	Resumed    bool   `json:"resumed,omitempty"`
	Message    string `json:"message"`
	FilePath   string `json:"filePath"`
	Dir        string `json:"dir"`
	Size       int64  `json:"size"`
	Downloaded int64  `json:"downloaded,omitempty"`
	Total      int64  `json:"total,omitempty"`
	SHA256     string `json:"sha256"`
}

type UpdateSource struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

func (a *App) GetAppVersion() string {
	return appVersion
}

func (a *App) GetDefaultUpdateURL() string {
	return defaultUpdateURL
}

func (a *App) GetUpdateSources() []UpdateSource {
	return []UpdateSource{
		{Label: "公网云服务器", URL: defaultUpdateURL},
	}
}

func (a *App) CheckUpdate(updateJSONURL string) UpdateCheckResult {
	updateJSONURL = strings.TrimSpace(updateJSONURL)
	if updateJSONURL == "" {
		updateJSONURL = defaultUpdateURL
	}

	info, err := fetchUpdateInfo(updateJSONURL)
	if err != nil {
		return UpdateCheckResult{Success: false, Message: err.Error(), CurrentVersion: appVersion, UpdateJSONURL: updateJSONURL}
	}
	downloadURL, err := resolveUpdateURL(updateJSONURL, info.URL)
	if err != nil {
		return UpdateCheckResult{Success: false, Message: err.Error(), CurrentVersion: appVersion, UpdateJSONURL: updateJSONURL}
	}

	hasUpdate := compareVersions(info.Version, appVersion) > 0
	message := "当前已是最新版本"
	if hasUpdate {
		message = fmt.Sprintf("发现新版本 %s", info.Version)
	}
	normalizedSHA := strings.ToLower(strings.TrimSpace(info.SHA256))
	resumableBytes, resumableTotal := a.inspectResumableUpdate(downloadURL, normalizedSHA)
	return UpdateCheckResult{
		Success:        true,
		Message:        message,
		CurrentVersion: appVersion,
		LatestVersion:  info.Version,
		HasUpdate:      hasUpdate,
		Notes:          info.Notes,
		URL:            downloadURL,
		SHA256:         normalizedSHA,
		UpdateJSONURL:  updateJSONURL,
		History:        info.History,
		ResumableBytes: resumableBytes,
		ResumableTotal: resumableTotal,
	}
}

type updateActivityReader struct {
	reader     io.Reader
	activity   chan<- struct{}
	downloaded int64
	onProgress func(int64)
}

func (r *updateActivityReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.downloaded += int64(n)
		if r.onProgress != nil {
			r.onProgress(r.downloaded)
		}
		select {
		case r.activity <- struct{}{}:
		default:
		}
	}
	return n, err
}

func newUpdateDownloadClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   updateConnectTimeout,
		KeepAlive: 30 * time.Second,
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          10,
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   updateConnectTimeout,
			ResponseHeaderTimeout: updateHeaderTimeout,
			ExpectContinueTimeout: time.Second,
		},
	}
}

func copyUpdateBody(dst io.Writer, src io.ReadCloser, idleTimeout time.Duration) (int64, error) {
	return copyUpdateBodyWithProgress(dst, src, idleTimeout, nil)
}

func copyUpdateBodyWithProgress(dst io.Writer, src io.ReadCloser, idleTimeout time.Duration, onProgress func(int64)) (int64, error) {
	if idleTimeout <= 0 {
		return io.Copy(dst, &updateActivityReader{reader: src, onProgress: onProgress})
	}

	progress := make(chan struct{}, 1)
	type copyResult struct {
		size int64
		err  error
	}
	result := make(chan copyResult, 1)
	go func() {
		size, err := io.Copy(dst, &updateActivityReader{reader: src, activity: progress, onProgress: onProgress})
		result <- copyResult{size: size, err: err}
	}()

	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	for {
		select {
		case res := <-result:
			return res.size, res.err
		case <-progress:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(idleTimeout)
		case <-timer.C:
			select {
			case res := <-result:
				return res.size, res.err
			default:
			}
			select {
			case <-progress:
				timer.Reset(idleTimeout)
				continue
			default:
			}
			_ = src.Close()
			res := <-result
			return res.size, fmt.Errorf("%w（连续 %s 未收到数据）", errUpdateDownloadIdleTimeout, idleTimeout)
		}
	}
}

// CancelUpdateDownload 暂停/取消当前正在进行的更新包下载（已下载的分片会保留用于断点续传）
func (a *App) CancelUpdateDownload() AdbResult {
	a.updateMu.Lock()
	cancel := a.updateDownloadCancel
	a.updateMu.Unlock()
	if cancel == nil {
		return AdbResult{Success: false, Message: "当前没有正在进行的更新包下载"}
	}
	cancel()
	return AdbResult{Success: true, Message: "正在暂停下载并保存已下载进度"}
}

func (a *App) DownloadUpdate(updateURL, expectedSHA256 string) UpdateDownloadResult {
	updateURL = strings.TrimSpace(updateURL)
	if updateURL == "" {
		return UpdateDownloadResult{Success: false, Message: "更新包 URL 为空"}
	}
	parsed, err := parseHTTPURL(updateURL, "更新包 URL")
	if err != nil {
		return UpdateDownloadResult{Success: false, Message: err.Error()}
	}

	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	downloadCtx, cancel := context.WithCancel(parent)
	a.updateMu.Lock()
	if a.updateDownloadCancel != nil {
		a.updateMu.Unlock()
		cancel()
		return UpdateDownloadResult{Success: false, Message: "当前已有更新包正在下载，请等待完成或先暂停"}
	}
	a.downloadedUpdatePath = ""
	a.updateDownloadSeq++
	seq := a.updateDownloadSeq
	a.updateDownloadCancel = cancel
	a.updateMu.Unlock()
	defer func() {
		cancel()
		a.updateMu.Lock()
		if a.updateDownloadSeq == seq {
			a.updateDownloadCancel = nil
		}
		a.updateMu.Unlock()
	}()

	fileName := safeUpdateFileName(parsed.Path)
	updateDir := a.updateDownloadDir()
	if err := os.MkdirAll(updateDir, 0755); err != nil {
		fallbackDir := filepath.Join(a.resolvedOutputDir(), "updates")
		if fallbackErr := os.MkdirAll(fallbackDir, 0755); fallbackErr != nil {
			return UpdateDownloadResult{Success: false, Message: fmt.Sprintf("创建更新目录失败: %v", err)}
		}
		updateDir = fallbackDir
	}

	client := newUpdateDownloadClient()
	defer client.CloseIdleConnections()

	result := downloadUpdateArchive(
		downloadCtx,
		client,
		parsed.String(),
		expectedSHA256,
		updateDir,
		fileName,
		defaultUpdateDownloadOptions(),
		func(downloaded, total int64, resumed bool) {
			a.emitUpdateDownloadProgress(downloaded, total, resumed)
		},
	)
	if result.Success {
		a.setDownloadedUpdatePath(result.FilePath)
	}
	return result
}

func (a *App) emitUpdateDownloadProgress(downloaded, total int64, resumed bool) {
	if a.ctx == nil {
		return
	}
	percent := float64(-1)
	if total > 0 {
		percent = math.Min(100, float64(downloaded)*100/float64(total))
	}
	runtime.EventsEmit(a.ctx, "update-download-progress", map[string]interface{}{
		"downloaded": downloaded,
		"total":      total,
		"percent":    percent,
		"resumed":    resumed,
	})
}

func (a *App) updateDownloadDir() string {
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		parentDir := filepath.Dir(exeDir)
		if parentDir != "" && parentDir != "." && parentDir != exeDir {
			return parentDir
		}
	}
	return filepath.Join(a.resolvedOutputDir(), "updates")
}

func fetchUpdateInfo(updateJSONURL string) (UpdateInfo, error) {
	parsed, err := parseHTTPURL(updateJSONURL, "版本清单 URL")
	if err != nil {
		return UpdateInfo{}, err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(parsed.String())
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxUpdateManifestBytes {
		return UpdateInfo{}, fmt.Errorf("版本清单过大，最大允许 %d 字节", maxUpdateManifestBytes)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpdateManifestBytes+1))
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("读取版本清单失败: %w", err)
	}
	if len(body) > maxUpdateManifestBytes {
		return UpdateInfo{}, fmt.Errorf("版本清单过大，最大允许 %d 字节", maxUpdateManifestBytes)
	}
	var info UpdateInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return UpdateInfo{}, fmt.Errorf("解析版本清单失败: %w", err)
	}
	info.Version = strings.TrimSpace(info.Version)
	info.URL = strings.TrimSpace(info.URL)
	info.Notes = strings.TrimSpace(info.Notes)
	info.History = normalizeUpdateHistory(info.History)
	if info.Version == "" {
		return UpdateInfo{}, fmt.Errorf("版本清单缺少 version")
	}
	if info.URL == "" {
		return UpdateInfo{}, fmt.Errorf("版本清单缺少 url")
	}
	return info, nil
}

func normalizeUpdateHistory(history []UpdateHistoryEntry) []UpdateHistoryEntry {
	normalized := make([]UpdateHistoryEntry, 0, len(history))
	for _, entry := range history {
		entry.Version = strings.TrimSpace(entry.Version)
		entry.Date = strings.TrimSpace(entry.Date)
		notes := make([]string, 0, len(entry.Notes))
		for _, note := range entry.Notes {
			if note = strings.TrimSpace(note); note != "" {
				notes = append(notes, note)
			}
		}
		if entry.Version == "" || len(notes) == 0 {
			continue
		}
		entry.Notes = notes
		normalized = append(normalized, entry)
	}
	return normalized
}

func resolveUpdateURL(baseURL, updatePath string) (string, error) {
	parsedUpdate, err := url.Parse(strings.TrimSpace(updatePath))
	if err != nil {
		return "", fmt.Errorf("更新包 URL 无效: %w", err)
	}
	if parsedUpdate.IsAbs() {
		resolved, err := parseHTTPURL(parsedUpdate.String(), "更新包 URL")
		if err != nil {
			return "", err
		}
		return resolved.String(), nil
	}
	parsedBase, err := parseHTTPURL(baseURL, "版本清单 URL")
	if err != nil {
		return "", err
	}
	resolved, err := parseHTTPURL(parsedBase.ResolveReference(parsedUpdate).String(), "更新包 URL")
	if err != nil {
		return "", err
	}
	return resolved.String(), nil
}

func parseHTTPURL(rawURL, label string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("%s 无效", label)
	}
	if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return nil, fmt.Errorf("%s 无效，仅支持 HTTP 或 HTTPS", label)
	}
	return parsed, nil
}

func compareVersions(a, b string) int {
	ap := versionParts(a)
	bp := versionParts(b)
	maxLen := len(ap)
	if len(bp) > maxLen {
		maxLen = len(bp)
	}
	for i := 0; i < maxLen; i++ {
		var av, bv int
		if i < len(ap) {
			av = ap[i]
		}
		if i < len(bp) {
			bv = bp[i]
		}
		if av > bv {
			return 1
		}
		if av < bv {
			return -1
		}
	}
	return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
}

func versionParts(version string) []int {
	fields := strings.FieldsFunc(version, func(r rune) bool {
		return r < '0' || r > '9'
	})
	parts := make([]int, 0, len(fields))
	for _, field := range fields {
		if field == "" {
			continue
		}
		var value int
		fmt.Sscanf(field, "%d", &value)
		parts = append(parts, value)
	}
	return parts
}

// OpenTextFile 打开文本文件进行编辑
func (a *App) OpenTextFile() error {
	textFile := a.cfg.TextFile
	if textFile == "" {
		textFile = "text.txt"
	}

	// 获取绝对路径
	textFile = resolveRelativeToExe(textFile)

	// 如果文件不存在，创建空文件
	if _, err := os.Stat(textFile); os.IsNotExist(err) {
		os.WriteFile(textFile, []byte(""), 0644)
	}

	// Windows 使用 notepad 打开文件
	if goruntime.GOOS == "windows" {
		cmd := exec.Command("notepad.exe", textFile)
		return cmd.Start()
	}

	// 其他系统使用默认程序
	runtime.BrowserOpenURL(a.ctx, "file://"+textFile)
	return nil
}

// OpenTestReport 打开测试报告文件
func (a *App) OpenTestReport() error {
	reportFile := latestPlayReportForDir(a.resolvedPlayDir())
	if reportFile == "" {
		return fmt.Errorf("测试报告不存在，请先执行播放模式")
	}

	// Windows 使用 notepad 打开文件
	if goruntime.GOOS == "windows" {
		cmd := exec.Command("notepad.exe", reportFile)
		return cmd.Start()
	}

	// 其他系统使用默认程序
	runtime.BrowserOpenURL(a.ctx, "file://"+reportFile)
	return nil
}

// AdbResult ADB 操作结果
type AdbResult struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// ConnectAdb 连接 ADB 设备
func (a *App) ConnectAdb(ip string) AdbResult {
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	result, err := adb.ConnectContext(parent, ip)
	if err != nil {
		return AdbResult{Success: false, Message: err.Error()}
	}
	return AdbResult{Success: true, Message: result}
}

// DisconnectDevice 断开指定 ADB 设备
func (a *App) DisconnectDevice(serial string) AdbResult {
	cmd := adb.Command("disconnect", serial)
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return AdbResult{Success: false, Message: fmt.Sprintf("断开失败: %s %v", string(output), err)}
	}
	return AdbResult{Success: true, Message: fmt.Sprintf("已断开 %s", serial)}
}

// DisconnectAllDevices 断开所有 ADB 设备
func (a *App) DisconnectAllDevices() AdbResult {
	cmd := adb.Command("disconnect")
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return AdbResult{Success: false, Message: fmt.Sprintf("断开失败: %s %v", string(output), err)}
	}
	return AdbResult{Success: true, Message: "已断开所有设备"}
}

// SelectApkFiles 打开文件对话框选择 APK 文件（支持多选）
func (a *App) SelectApkFiles() ([]string, error) {
	return runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择 APK 文件",
		Filters: []runtime.FileFilter{
			{DisplayName: "APK 文件 (*.apk)", Pattern: "*.apk"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
}

// InstallApkResult 安装 APK 结果
type InstallApkResult struct {
	Serial   string `json:"serial"`
	ApkFile  string `json:"apkFile"`
	Success  bool   `json:"success"`
	Canceled bool   `json:"canceled,omitempty"`
	Message  string `json:"message"`
}

// CancelInstallApk 取消当前正在进行的 APK 安装任务
func (a *App) CancelInstallApk() AdbResult {
	a.installMu.Lock()
	cancel := a.installCancel
	a.installMu.Unlock()
	if cancel == nil {
		return AdbResult{Success: false, Message: "当前没有正在进行的 APK 安装任务"}
	}
	cancel()
	return AdbResult{Success: true, Message: "已发送取消请求，正在停止安装并清理临时资源"}
}

// InstallApk 安装 APK 到指定设备
func (a *App) InstallApk(serial, apkPath string) InstallApkResult {
	apkPath = strings.TrimSpace(apkPath)
	baseName := filepath.Base(apkPath)
	if apkPath == "" {
		return InstallApkResult{Success: false, Message: "APK 文件路径不能为空"}
	}
	if !strings.EqualFold(filepath.Ext(apkPath), ".apk") {
		return InstallApkResult{ApkFile: baseName, Success: false, Message: "请选择 .apk 文件"}
	}
	info, err := os.Stat(apkPath)
	if err != nil {
		return InstallApkResult{ApkFile: baseName, Success: false, Message: fmt.Sprintf("APK 文件不可用: %v", err)}
	}
	if info.IsDir() {
		return InstallApkResult{ApkFile: baseName, Success: false, Message: "APK 路径不能是目录"}
	}

	resolvedSerial, err := a.resolveAdbDevice(serial)
	if err != nil {
		return InstallApkResult{ApkFile: baseName, Success: false, Message: err.Error()}
	}
	release, err := a.acquireDeviceTasks([]string{resolvedSerial}, "安装 APK")
	if err != nil {
		return InstallApkResult{Serial: resolvedSerial, ApkFile: baseName, Message: err.Error()}
	}
	defer release()

	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	a.installMu.Lock()
	a.installSeq++
	seq := a.installSeq
	a.installCancel = cancel
	a.installMu.Unlock()
	defer func() {
		cancel()
		a.installMu.Lock()
		if a.installSeq == seq {
			a.installCancel = nil
		}
		a.installMu.Unlock()
	}()

	message, err := adb.InstallAPK(ctx, resolvedSerial, apkPath, func(message string) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "apk-install-progress", map[string]string{
				"serial": resolvedSerial, "apkFile": baseName, "message": message,
			})
		}
	})
	if err != nil {
		return InstallApkResult{
			Serial:   resolvedSerial,
			ApkFile:  baseName,
			Canceled: errors.Is(err, context.Canceled),
			Message:  err.Error(),
		}
	}
	return InstallApkResult{Serial: resolvedSerial, ApkFile: baseName, Success: true, Message: message}
}

// AdbCommandResult ADB 命令执行结果
type AdbCommandResult struct {
	Success  bool   `json:"success"`
	Canceled bool   `json:"canceled,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Streamed bool   `json:"streamed,omitempty"`
	Message  string `json:"message"`
	Command  string `json:"command"`
	Output   string `json:"output"`
}

// AdbCommandOutputEvent ADB 自定义命令执行时的实时输出行事件。
type AdbCommandOutputEvent struct {
	Line  string `json:"line"`
	Level string `json:"level,omitempty"`
}

// LogcatQueryOptions logcat 查询选项。
type LogcatQueryOptions struct {
	PackageName    string   `json:"packageName"`
	Keyword        string   `json:"keyword"`
	ExcludeKeyword string   `json:"excludeKeyword"`
	ContextBefore  int      `json:"contextBefore"`
	ContextAfter   int      `json:"contextAfter"`
	Lines          int      `json:"lines"`
	Buffers        []string `json:"buffers"`
	MinLevel       string   `json:"minLevel"`
	UsePid         bool     `json:"usePid"`
	SaveToFile     bool     `json:"saveToFile"`
}

// LogcatQueryResult logcat 查询结果。
type LogcatQueryResult struct {
	Success        bool             `json:"success"`
	Message        string           `json:"message"`
	Command        string           `json:"command"`
	Output         string           `json:"output"`
	RawOutput      string           `json:"rawOutput,omitempty"`
	FilePath       string           `json:"filePath"`
	Dir            string           `json:"dir"`
	Serial         string           `json:"serial"`
	PackageName    string           `json:"packageName"`
	Pid            string           `json:"pid"`
	UsedPid        bool             `json:"usedPid"`
	RequestedLines int              `json:"requestedLines,omitempty"`
	EffectiveLines int              `json:"effectiveLines,omitempty"`
	LinesClamped   bool             `json:"linesClamped,omitempty"`
	TotalLines     int              `json:"totalLines"`
	MatchedLines   int              `json:"matchedLines"`
	DisplayedLines int              `json:"displayedLines"`
	ExcludedLines  int              `json:"excludedLines"`
	PreviewLines   int              `json:"previewLines,omitempty"`
	Truncated      bool             `json:"truncated,omitempty"`
	PreviewStartNo int              `json:"previewStartNo,omitempty"`
	HasCachedRaw   bool             `json:"hasCachedRaw,omitempty"`
	TopTags        []LogcatTagCount `json:"topTags,omitempty"`
	Keyword        string           `json:"keyword,omitempty"`
	ExcludeKeyword string           `json:"excludeKeyword,omitempty"`
	ContextBefore  int              `json:"contextBefore,omitempty"`
	ContextAfter   int              `json:"contextAfter,omitempty"`
}

// HeartbeatPopupAnalysisOptions 心跳和弹窗日志分析选项。
type HeartbeatPopupAnalysisOptions struct {
	PackageName string   `json:"packageName"`
	Lines       int      `json:"lines"`
	Buffers     []string `json:"buffers"`
	UsePid      bool     `json:"usePid"`
	SaveToFile  bool     `json:"saveToFile"`
}

// HeartbeatPopupAnalysisResult 心跳和弹窗日志分析汇总。
type HeartbeatPopupAnalysisResult struct {
	Success         bool                                 `json:"success"`
	Message         string                               `json:"message"`
	PackageName     string                               `json:"packageName"`
	Devices         []DeviceHeartbeatPopupAnalysisResult `json:"devices"`
	TotalHeartbeats int                                  `json:"totalHeartbeats"`
	TotalPopups     int                                  `json:"totalPopups"`
	FilePath        string                               `json:"filePath"`
	Dir             string                               `json:"dir"`
}

// DeviceHeartbeatPopupAnalysisResult 单台设备心跳和弹窗日志分析结果。
type DeviceHeartbeatPopupAnalysisResult struct {
	Success     bool             `json:"success"`
	Message     string           `json:"message"`
	Serial      string           `json:"serial"`
	PackageName string           `json:"packageName"`
	Pid         string           `json:"pid"`
	UsedPid     bool             `json:"usedPid"`
	Command     string           `json:"command"`
	TotalLines  int              `json:"totalLines"`
	Heartbeats  []HeartbeatEvent `json:"heartbeats"`
	Popups      []PopupEvent     `json:"popups"`
	NextCheckAt string           `json:"nextCheckAt"`
}

// HeartbeatEvent 心跳日志事件。
type HeartbeatEvent struct {
	Time       string `json:"time"`
	Direction  string `json:"direction"`
	ResultType string `json:"resultType"`
	TaskID     string `json:"taskId"`
	DevID      string `json:"devId"`
	URL        string `json:"url"`
	Raw        string `json:"raw"`
}

// PopupEvent 弹窗日志事件。
type PopupEvent struct {
	FocusTime   string `json:"focusTime"`
	PrepareTime string `json:"prepareTime"`
	CreateTime  string `json:"createTime"`
	TriggerTime string `json:"triggerTime"`
	ScheduledAt string `json:"scheduledAt"`
	Title       string `json:"title"`
	PlanID      string `json:"planId"`
	Content     string `json:"content"`
	Raw         string `json:"raw"`
}

// ManualRecordingResult 手动录屏操作结果
type ManualRecordingResult struct {
	Success     bool   `json:"success"`
	Message     string `json:"message"`
	Path        string `json:"path"`
	Serial      string `json:"serial"`
	DurationMs  int64  `json:"durationMs"`
	SaveMs      int64  `json:"saveMs"`
	RawFrames   int    `json:"rawFrames,omitempty"`
	FinalFrames int    `json:"finalFrames,omitempty"`
	Normalized  bool   `json:"normalized,omitempty"`
}

// RunAdbCommand 执行 adb 命令，adb 仅使用程序目录或当前目录下的 adb/adb.exe
var adbCommandDefaultTimeout = 60 * time.Second

const maxAdbCommandOutputBytes = 512 * 1024

type adbOutputStreamer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	pending   string
	truncated bool
	maxBytes  int
	emitted   int
	onLine    func(string)
}

func newAdbOutputStreamer(maxBytes int, onLine func(string)) *adbOutputStreamer {
	return &adbOutputStreamer{
		maxBytes: maxBytes,
		onLine:   onLine,
	}
}

func (s *adbOutputStreamer) Write(p []byte) (int, error) {
	var lines []string
	s.mu.Lock()
	if s.buf.Len() < s.maxBytes {
		remain := s.maxBytes - s.buf.Len()
		if len(p) <= remain {
			s.buf.Write(p)
		} else {
			s.buf.Write(p[:remain])
			s.truncated = true
		}
	} else {
		s.truncated = true
	}
	if s.onLine != nil {
		chunk := strings.ReplaceAll(string(p), "\r\n", "\n")
		chunk = strings.ReplaceAll(chunk, "\r", "\n")
		s.pending += chunk
		for {
			idx := strings.IndexByte(s.pending, '\n')
			if idx < 0 {
				break
			}
			line := strings.TrimSpace(s.pending[:idx])
			s.pending = s.pending[idx+1:]
			if line != "" {
				lines = append(lines, line)
				s.emitted++
			}
		}
	}
	s.mu.Unlock()
	for _, line := range lines {
		s.onLine(line)
	}
	return len(p), nil
}

func (s *adbOutputStreamer) Flush() {
	var last string
	s.mu.Lock()
	if s.onLine != nil {
		last = strings.TrimSpace(s.pending)
		s.pending = ""
		if last != "" {
			s.emitted++
		}
	}
	s.mu.Unlock()
	if last != "" {
		s.onLine(last)
	}
}

func (s *adbOutputStreamer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := strings.TrimSpace(s.buf.String())
	if s.truncated {
		out += "\n...(输出超过 512 KiB，已截断)"
	}
	return out
}

func (s *adbOutputStreamer) EmittedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitted
}

func (a *App) emitAdbCommandLine(line, level string) {
	if a.ctx != nil && strings.TrimSpace(line) != "" {
		runtime.EventsEmit(a.ctx, "dev-command-output", AdbCommandOutputEvent{
			Line:  line,
			Level: level,
		})
	}
}

// CancelAdbCommand 停止当前正在执行的自定义 ADB 命令。
func (a *App) CancelAdbCommand() bool {
	a.adbCmdMu.Lock()
	cancel := a.adbCmdCancel
	a.adbCmdMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func (a *App) RunAdbCommand(serial, commandText string) AdbCommandResult {
	commandText = strings.TrimSpace(commandText)
	if commandText == "" {
		return AdbCommandResult{Success: false, Message: "请输入 ADB 命令"}
	}

	args, err := adb.ParseArgs(commandText)
	if err != nil {
		return AdbCommandResult{Success: false, Message: err.Error()}
	}
	if len(args) == 0 {
		return AdbCommandResult{Success: false, Message: "请输入有效的 ADB 命令"}
	}

	if strings.EqualFold(args[0], "adb") {
		args = args[1:]
	}
	if len(args) == 0 {
		return AdbCommandResult{Success: false, Message: "请输入 adb 后面的命令参数"}
	}

	a.adbCmdMu.Lock()
	if a.adbCmdCancel != nil {
		a.adbCmdMu.Unlock()
		return AdbCommandResult{Success: false, Message: "当前已有 ADB 命令在执行，请先点击“停止执行”"}
	}
	runCtx, cancel := context.WithCancel(context.Background())
	a.adbCmdSeq++
	seq := a.adbCmdSeq
	a.adbCmdCancel = cancel
	a.adbCmdMu.Unlock()
	defer func() {
		cancel()
		a.adbCmdMu.Lock()
		if a.adbCmdSeq == seq {
			a.adbCmdCancel = nil
		}
		a.adbCmdMu.Unlock()
	}()

	if serial != "" && !hasAdbTargetArg(args) {
		args = append([]string{"-s", serial}, args...)
		return a.runAdbCommandArgsContext(runCtx, args)
	}

	if serial == "" && !hasAdbTargetArg(args) && shouldAutoTargetAdbCommand(args) {
		devices, err := a.GetConnectedDevices()
		if err == nil {
			switch len(devices) {
			case 1:
				args = append([]string{"-s", devices[0]}, args...)
				return a.runAdbCommandArgsContext(runCtx, args)
			default:
				if len(devices) > 1 {
					return a.runAdbCommandForDevicesContext(runCtx, devices, args)
				}
			}
		}
	}

	return a.runAdbCommandArgsContext(runCtx, args)
}

func runAdbCommandArgs(args []string) AdbCommandResult {
	return (&App{}).runAdbCommandArgsContext(context.Background(), args)
}

func (a *App) runAdbCommandArgsContext(ctx context.Context, args []string) AdbCommandResult {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := adbCommandDefaultTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	displayCmd := "adb " + strings.Join(args, " ")
	a.emitAdbCommandLine("$ "+displayCmd, "info")

	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var onLine func(string)
	if a.ctx != nil {
		onLine = func(line string) {
			a.emitAdbCommandLine(line, "normal")
		}
	}
	streamer := newAdbOutputStreamer(maxAdbCommandOutputBytes, onLine)

	cmd := adb.CommandContext(cmdCtx, args...)
	hideConsoleWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout = streamer
	cmd.Stderr = streamer

	err := cmd.Run()
	streamer.Flush()

	outStr := streamer.String()
	streamed := a.ctx != nil

	if err != nil {
		if ctx.Err() != nil {
			return AdbCommandResult{
				Success:  false,
				Canceled: true,
				Streamed: streamed,
				Message:  "命令已手动停止",
				Command:  displayCmd,
				Output:   outStr,
			}
		}
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return AdbCommandResult{
				Success:  false,
				TimedOut: true,
				Streamed: streamed,
				Message:  fmt.Sprintf("命令执行超时（%s），已自动停止（如 ping/top/logcat 等持续输出命令请加次数限制，或随时点击“停止执行”）", timeout),
				Command:  displayCmd,
				Output:   outStr,
			}
		}
		message := err.Error()
		if outStr != "" {
			message = outStr
		}
		return AdbCommandResult{
			Success:  false,
			Streamed: streamed,
			Message:  message,
			Command:  displayCmd,
			Output:   outStr,
		}
	}

	if outStr == "" {
		outStr = "(无输出)"
		a.emitAdbCommandLine(outStr, "normal")
	}

	return AdbCommandResult{
		Success:  true,
		Streamed: streamed,
		Message:  "命令执行成功",
		Command:  displayCmd,
		Output:   outStr,
	}
}

func (a *App) runAdbCommandForDevicesContext(ctx context.Context, devices []string, args []string) AdbCommandResult {
	var output strings.Builder
	successCount := 0
	canceled := false
	timedOut := false
	streamed := a.ctx != nil
	for i, device := range devices {
		if ctx.Err() != nil {
			canceled = true
			break
		}
		a.emitAdbCommandLine(fmt.Sprintf("===== %s =====", device), "info")
		deviceArgs := append([]string{"-s", device}, args...)
		result := a.runAdbCommandArgsContext(ctx, deviceArgs)
		if i > 0 {
			output.WriteString("\n\n")
		}
		fmt.Fprintf(&output, "===== %s =====\n", device)
		fmt.Fprintf(&output, "$ %s\n", result.Command)
		if result.Output != "" {
			output.WriteString(result.Output)
		} else {
			output.WriteString(result.Message)
		}
		if result.Success {
			successCount++
		} else if result.Message != "" && !strings.Contains(result.Output, result.Message) {
			fmt.Fprintf(&output, "\n%s", result.Message)
		}
		if result.Canceled {
			canceled = true
			break
		}
		if result.TimedOut {
			timedOut = true
		}
	}

	success := !canceled && successCount == len(devices)
	message := fmt.Sprintf("已对 %d 台设备执行命令", len(devices))
	if canceled {
		message = fmt.Sprintf("命令已手动停止（已完成 %d/%d 台设备）", successCount, len(devices))
	} else if timedOut {
		message = fmt.Sprintf("部分设备命令执行超时（%d/%d 成功）", successCount, len(devices))
	} else if !success {
		message = fmt.Sprintf("部分设备执行失败：%d/%d 成功", successCount, len(devices))
	}

	return AdbCommandResult{
		Success:  success,
		Canceled: canceled,
		TimedOut: timedOut,
		Streamed: streamed,
		Message:  message,
		Command:  "adb " + strings.Join(args, " ") + "  # auto all devices",
		Output:   strings.TrimSpace(output.String()),
	}
}

func shouldAutoTargetAdbCommand(args []string) bool {
	command := primaryAdbCommand(args)
	if command == "" {
		return false
	}
	switch command {
	case "devices", "connect", "disconnect", "start-server", "kill-server", "version", "help", "keygen", "server-status", "reconnect", "track-devices", "mdns":
		return false
	default:
		return true
	}
}

func primaryAdbCommand(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		if arg == "" {
			continue
		}
		switch arg {
		case "-s", "-t", "-H", "-P", "-L":
			i++
			continue
		case "-d", "-e", "-a":
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return strings.ToLower(arg)
	}
	return ""
}

// QueryLogcat 查询设备 logcat，可按包名 PID、包名文本、包含关键字（含前后上下文行）和排除关键字过滤。
func (a *App) QueryLogcat(serial string, opts LogcatQueryOptions) LogcatQueryResult {
	resolvedSerial, err := a.resolveAdbDevice(serial)
	if err != nil {
		return LogcatQueryResult{Success: false, Message: err.Error()}
	}

	requestedLines := opts.Lines
	effectiveLines, linesClamped := normalizeLogcatLinesWithClamp(opts.Lines)
	if requestedLines <= 0 {
		requestedLines = effectiveLines
	}

	opts.PackageName = strings.TrimSpace(opts.PackageName)
	opts.Keyword = strings.TrimSpace(opts.Keyword)
	opts.ExcludeKeyword = strings.TrimSpace(opts.ExcludeKeyword)
	opts.ContextBefore = normalizeLogcatContextLines(opts.ContextBefore)
	opts.ContextAfter = normalizeLogcatContextLines(opts.ContextAfter)
	opts.Lines = effectiveLines
	opts.Buffers = normalizeLogcatBuffers(opts.Buffers)
	opts.MinLevel = normalizeLogcatLevel(opts.MinLevel)

	pid := ""
	if opts.UsePid && opts.PackageName != "" {
		pid = a.findPackagePid(resolvedSerial, opts.PackageName)
	}

	raw, displayCmd, usedPid, err := a.runLogcatDump(resolvedSerial, opts, pid)
	if err != nil && pid != "" {
		raw, displayCmd, usedPid, err = a.runLogcatDump(resolvedSerial, opts, "")
	}
	if err != nil {
		return LogcatQueryResult{
			Success:        false,
			Message:        err.Error(),
			Command:        displayCmd,
			Serial:         resolvedSerial,
			PackageName:    opts.PackageName,
			Pid:            pid,
			RequestedLines: requestedLines,
			EffectiveLines: effectiveLines,
			LinesClamped:   linesClamped,
		}
	}

	totalLines := countNonEmptyLines(raw)
	requirePackageText := opts.PackageName != "" && !usedPid
	snapshot := &cachedLogcatSnapshot{
		Command:        displayCmd,
		Serial:         resolvedSerial,
		PackageName:    opts.PackageName,
		Pid:            pid,
		UsedPid:        usedPid,
		RequirePackage: requirePackageText,
		RequestedLines: requestedLines,
		EffectiveLines: effectiveLines,
		LinesClamped:   linesClamped,
		TotalLines:     totalLines,
		RawOutput:      raw,
	}
	a.logcatMu.Lock()
	a.lastLogcat = snapshot
	a.logcatMu.Unlock()

	filterOpts := logcatFilterOptions{
		PackageName:    opts.PackageName,
		Keyword:        opts.Keyword,
		ExcludeKeyword: opts.ExcludeKeyword,
		ContextBefore:  opts.ContextBefore,
		ContextAfter:   opts.ContextAfter,
		RequirePackage: requirePackageText,
	}
	filtered := filterLogcatWithOptions(raw, filterOpts)
	fullOutput := filtered.Output
	if strings.TrimSpace(fullOutput) == "" {
		fullOutput = "(无匹配日志)"
	}

	fullResult := LogcatQueryResult{
		Success:        true,
		Message:        "日志查询完成",
		Command:        displayCmd,
		Output:         fullOutput,
		Serial:         resolvedSerial,
		PackageName:    opts.PackageName,
		Pid:            pid,
		UsedPid:        usedPid,
		RequestedLines: requestedLines,
		EffectiveLines: effectiveLines,
		LinesClamped:   linesClamped,
		TotalLines:     totalLines,
		MatchedLines:   filtered.MatchedLines,
		DisplayedLines: filtered.DisplayedLines,
		ExcludedLines:  filtered.ExcludedLines,
		Keyword:        opts.Keyword,
		ExcludeKeyword: opts.ExcludeKeyword,
		ContextBefore:  opts.ContextBefore,
		ContextAfter:   opts.ContextAfter,
	}
	if usedPid {
		fullResult.Message = fmt.Sprintf("日志查询完成，已按 PID %s 过滤", pid)
	} else if opts.PackageName != "" && opts.UsePid {
		fullResult.Message = "日志查询完成，未获取到运行中 PID，已按包名文本过滤"
	} else if opts.PackageName != "" {
		fullResult.Message = "日志查询完成，已按包名文本过滤"
	}
	if linesClamped {
		fullResult.Message += fmt.Sprintf("（请求 %d 行，已按上限 %d 行查询）", requestedLines, effectiveLines)
	}

	if opts.SaveToFile {
		filePath, dir, err := a.saveLogcatQueryResult(fullResult)
		if err != nil {
			fullResult.Success = false
			fullResult.Message = fmt.Sprintf("日志查询完成，但保存失败: %v", err)
			return fullResult
		}
		fullResult.FilePath = filePath
		fullResult.Dir = dir
		fullResult.Message += fmt.Sprintf("，已保存全部 %d 行到文件", fullResult.DisplayedLines)
	}

	preview, previewLines, truncated, startNo := buildLogcatPreview(fullOutput, filtered.DisplayedLines, maxLogcatPreviewLines)
	guiResult := fullResult
	guiResult.Output = preview
	guiResult.PreviewLines = previewLines
	guiResult.Truncated = truncated
	guiResult.PreviewStartNo = startNo
	guiResult.HasCachedRaw = true
	guiResult.TopTags = collectTopLogcatTags(raw, filterOpts)
	if totalLines <= maxLogcatPreviewLines {
		guiResult.RawOutput = raw
	}
	if truncated {
		guiResult.Message += fmt.Sprintf("；页面预览最新 %d / %d 行", previewLines, filtered.DisplayedLines)
	}

	return guiResult
}

// FilterCachedLogcat 对最近一次查询缓存在后端的完整 logcat 快照执行二次筛选（不重新拉取 ADB）。
func (a *App) FilterCachedLogcat(req LogcatFilterRequest) LogcatQueryResult {
	a.logcatMu.RLock()
	snapshot := a.lastLogcat
	a.logcatMu.RUnlock()
	if snapshot == nil {
		return LogcatQueryResult{Success: false, Message: "暂无已查询的日志缓存，请先点击查询日志"}
	}

	keyword := strings.TrimSpace(req.Keyword)
	excludeKeyword := strings.TrimSpace(req.ExcludeKeyword)
	before := normalizeLogcatContextLines(req.ContextBefore)
	after := normalizeLogcatContextLines(req.ContextAfter)

	filterOpts := logcatFilterOptions{
		PackageName:    snapshot.PackageName,
		Keyword:        keyword,
		ExcludeKeyword: excludeKeyword,
		ContextBefore:  before,
		ContextAfter:   after,
		RequirePackage: snapshot.RequirePackage,
	}
	filtered := filterLogcatWithOptions(snapshot.RawOutput, filterOpts)
	fullOutput := filtered.Output
	if strings.TrimSpace(fullOutput) == "" {
		fullOutput = "(无匹配日志)"
	}

	preview, previewLines, truncated, startNo := buildLogcatPreview(fullOutput, filtered.DisplayedLines, maxLogcatPreviewLines)
	result := LogcatQueryResult{
		Success:        true,
		Message:        "日志筛选完成",
		Command:        snapshot.Command,
		Output:         preview,
		Serial:         snapshot.Serial,
		PackageName:    snapshot.PackageName,
		Pid:            snapshot.Pid,
		UsedPid:        snapshot.UsedPid,
		RequestedLines: snapshot.RequestedLines,
		EffectiveLines: snapshot.EffectiveLines,
		LinesClamped:   snapshot.LinesClamped,
		TotalLines:     snapshot.TotalLines,
		MatchedLines:   filtered.MatchedLines,
		DisplayedLines: filtered.DisplayedLines,
		ExcludedLines:  filtered.ExcludedLines,
		PreviewLines:   previewLines,
		Truncated:      truncated,
		PreviewStartNo: startNo,
		HasCachedRaw:   true,
		TopTags:        collectTopLogcatTags(snapshot.RawOutput, filterOpts),
		Keyword:        keyword,
		ExcludeKeyword: excludeKeyword,
		ContextBefore:  before,
		ContextAfter:   after,
	}
	if snapshot.TotalLines <= maxLogcatPreviewLines {
		result.RawOutput = snapshot.RawOutput
	}
	return result
}

// SaveCachedLogcat 对后端缓存的完整 logcat 快照按当前筛选条件执行全量导出（不受前端预览行数限制）。
func (a *App) SaveCachedLogcat(req LogcatFilterRequest) LogcatQueryResult {
	a.logcatMu.RLock()
	snapshot := a.lastLogcat
	a.logcatMu.RUnlock()
	if snapshot == nil {
		return LogcatQueryResult{Success: false, Message: "暂无已查询的日志缓存，请先点击查询日志"}
	}

	keyword := strings.TrimSpace(req.Keyword)
	excludeKeyword := strings.TrimSpace(req.ExcludeKeyword)
	before := normalizeLogcatContextLines(req.ContextBefore)
	after := normalizeLogcatContextLines(req.ContextAfter)

	filtered := filterLogcatWithOptions(snapshot.RawOutput, logcatFilterOptions{
		PackageName:    snapshot.PackageName,
		Keyword:        keyword,
		ExcludeKeyword: excludeKeyword,
		ContextBefore:  before,
		ContextAfter:   after,
		RequirePackage: snapshot.RequirePackage,
	})
	if strings.TrimSpace(filtered.Output) == "" {
		return LogcatQueryResult{Success: false, Message: "当前筛选结果为空，没有可保存的日志内容"}
	}

	fullResult := LogcatQueryResult{
		Success:        true,
		Command:        snapshot.Command,
		Output:         filtered.Output,
		Serial:         snapshot.Serial,
		PackageName:    snapshot.PackageName,
		Pid:            snapshot.Pid,
		UsedPid:        snapshot.UsedPid,
		RequestedLines: snapshot.RequestedLines,
		EffectiveLines: snapshot.EffectiveLines,
		LinesClamped:   snapshot.LinesClamped,
		TotalLines:     snapshot.TotalLines,
		MatchedLines:   filtered.MatchedLines,
		DisplayedLines: filtered.DisplayedLines,
		ExcludedLines:  filtered.ExcludedLines,
		Keyword:        keyword,
		ExcludeKeyword: excludeKeyword,
		ContextBefore:  before,
		ContextAfter:   after,
	}
	filePath, dir, err := a.saveLogcatQueryResult(fullResult)
	if err != nil {
		return LogcatQueryResult{Success: false, Message: fmt.Sprintf("保存日志失败: %v", err)}
	}
	fullResult.FilePath = filePath
	fullResult.Dir = dir
	fullResult.Output = ""
	fullResult.Message = fmt.Sprintf("当前筛选日志（共 %d 行）已保存到 %s", filtered.DisplayedLines, filePath)
	return fullResult
}

// SaveLogcatResult 保存当前筛选后的 logcat 日志到 output/logcat。
func (a *App) SaveLogcatResult(result LogcatQueryResult) LogcatQueryResult {
	result.PackageName = strings.TrimSpace(result.PackageName)
	result.Keyword = strings.TrimSpace(result.Keyword)
	result.ExcludeKeyword = strings.TrimSpace(result.ExcludeKeyword)
	result.ContextBefore = normalizeLogcatContextLines(result.ContextBefore)
	result.ContextAfter = normalizeLogcatContextLines(result.ContextAfter)

	if strings.TrimSpace(result.Output) == "" {
		result.Success = false
		result.Message = "没有可保存的日志内容"
		return result
	}

	filePath, dir, err := a.saveLogcatQueryResult(result)
	if err != nil {
		result.Success = false
		result.Message = fmt.Sprintf("保存日志失败: %v", err)
		return result
	}
	result.Success = true
	result.FilePath = filePath
	result.Dir = dir
	result.Message = "当前筛选日志已保存到 " + filePath
	return result
}

// ClearDeviceLogcat 清空设备 logcat 缓冲区。
func (a *App) ClearDeviceLogcat(serial string, buffers []string) AdbCommandResult {
	resolvedSerial, err := a.resolveAdbDevice(serial)
	if err != nil {
		return AdbCommandResult{Success: false, Message: err.Error()}
	}

	normalizedBuffers := normalizeLogcatBuffers(buffers)
	args := []string{"-s", resolvedSerial, "logcat"}
	for _, buffer := range normalizedBuffers {
		args = append(args, "-b", buffer)
	}
	args = append(args, "-c")
	displayCmd := "adb " + strings.Join(args, " ")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := adb.CommandContext(ctx, args...)
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	outStr := strings.TrimSpace(string(output))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return AdbCommandResult{Success: false, Message: "清空日志超时", Command: displayCmd, Output: outStr}
		}
		if len(normalizedBuffers) == 1 && normalizedBuffers[0] == "all" {
			fallbackArgs := []string{"-s", resolvedSerial, "logcat", "-c"}
			fallbackCmd := adb.Command(fallbackArgs...)
			hideConsoleWindow(fallbackCmd)
			fallbackOutput, fallbackErr := fallbackCmd.CombinedOutput()
			fallbackOut := strings.TrimSpace(string(fallbackOutput))
			if fallbackErr == nil {
				a.logcatMu.Lock()
				a.lastLogcat = nil
				a.logcatMu.Unlock()
				return AdbCommandResult{Success: true, Message: "日志已清空", Command: "adb " + strings.Join(fallbackArgs, " "), Output: emptyAsDash(fallbackOut)}
			}
			return AdbCommandResult{Success: false, Message: fmt.Sprintf("清空日志失败: %s %v；fallback: %s %v", outStr, err, fallbackOut, fallbackErr), Command: displayCmd, Output: outStr}
		}
		return AdbCommandResult{Success: false, Message: fmt.Sprintf("清空日志失败: %s %v", outStr, err), Command: displayCmd, Output: outStr}
	}

	a.logcatMu.Lock()
	a.lastLogcat = nil
	a.logcatMu.Unlock()
	return AdbCommandResult{Success: true, Message: "日志已清空", Command: displayCmd, Output: emptyAsDash(outStr)}
}

func (a *App) GetLogcatOutputDir() string {
	return filepath.Join(a.resolvedOutputDir(), "logcat")
}

// AnalyzeHeartbeatPopupLogs 分析 com.zjdx.neuralnexus 的心跳和悬浮弹窗日志。
func (a *App) AnalyzeHeartbeatPopupLogs(serial string, opts HeartbeatPopupAnalysisOptions) HeartbeatPopupAnalysisResult {
	opts.PackageName = strings.TrimSpace(opts.PackageName)
	if opts.PackageName == "" {
		opts.PackageName = "com.zjdx.neuralnexus"
	}
	opts.Lines = normalizeAnalysisLogcatLines(opts.Lines)
	opts.Buffers = normalizeLogcatBuffers(opts.Buffers)

	devices, err := a.resolveAnalysisDevices(serial)
	if err != nil {
		return HeartbeatPopupAnalysisResult{Success: false, Message: err.Error(), PackageName: opts.PackageName}
	}

	result := HeartbeatPopupAnalysisResult{
		Success:     true,
		PackageName: opts.PackageName,
	}

	for _, device := range devices {
		deviceResult := a.analyzeHeartbeatPopupForDevice(device, opts)
		result.Devices = append(result.Devices, deviceResult)
		result.TotalHeartbeats += len(deviceResult.Heartbeats)
		result.TotalPopups += len(deviceResult.Popups)
		if !deviceResult.Success {
			result.Success = false
		}
	}

	result.Message = fmt.Sprintf("分析完成：%d 台设备，心跳 %d 条，弹窗 %d 次", len(result.Devices), result.TotalHeartbeats, result.TotalPopups)
	if !result.Success {
		result.Message = "部分设备分析失败，" + result.Message
	}

	if opts.SaveToFile {
		filePath, dir, err := a.saveHeartbeatPopupAnalysis(result)
		if err != nil {
			result.Success = false
			result.Message += fmt.Sprintf("；保存失败: %v", err)
			return result
		}
		result.FilePath = filePath
		result.Dir = dir
		result.Message += "，已保存到文件"
	}

	return result
}

func (a *App) resolveAnalysisDevices(serial string) ([]string, error) {
	serial = strings.TrimSpace(serial)
	if serial == "__all__" {
		devices, err := a.GetConnectedDevices()
		if err != nil {
			return nil, err
		}
		if len(devices) == 0 {
			return nil, fmt.Errorf("未检测到可用设备")
		}
		return devices, nil
	}

	resolved, err := a.resolveAdbDevice(serial)
	if err != nil {
		return nil, err
	}
	return []string{resolved}, nil
}

func (a *App) analyzeHeartbeatPopupForDevice(serial string, opts HeartbeatPopupAnalysisOptions) DeviceHeartbeatPopupAnalysisResult {
	logOpts := LogcatQueryOptions{
		PackageName: opts.PackageName,
		Lines:       opts.Lines,
		Buffers:     opts.Buffers,
		UsePid:      opts.UsePid,
	}

	pid := ""
	if opts.UsePid && opts.PackageName != "" {
		pid = a.findPackagePid(serial, opts.PackageName)
	}

	raw, displayCmd, usedPid, err := a.runLogcatDump(serial, logOpts, pid)
	if err != nil && pid != "" {
		raw, displayCmd, usedPid, err = a.runLogcatDump(serial, logOpts, "")
	}
	if err != nil {
		return DeviceHeartbeatPopupAnalysisResult{
			Success:     false,
			Message:     err.Error(),
			Serial:      serial,
			PackageName: opts.PackageName,
			Pid:         pid,
			Command:     displayCmd,
		}
	}

	heartbeats, popups, nextCheckAt := parseHeartbeatPopupLog(raw)
	message := fmt.Sprintf("心跳 %d 条，弹窗 %d 次", len(heartbeats), len(popups))
	if usedPid && pid != "" {
		message += fmt.Sprintf("，按 PID %s 查询", pid)
	} else {
		message += "，按包名/关键词日志分析"
	}

	return DeviceHeartbeatPopupAnalysisResult{
		Success:     true,
		Message:     message,
		Serial:      serial,
		PackageName: opts.PackageName,
		Pid:         pid,
		UsedPid:     usedPid,
		Command:     displayCmd,
		TotalLines:  countNonEmptyLines(raw),
		Heartbeats:  heartbeats,
		Popups:      popups,
		NextCheckAt: nextCheckAt,
	}
}

func (a *App) runLogcatDump(serial string, opts LogcatQueryOptions, pid string) (string, string, bool, error) {
	args := []string{"-s", serial, "logcat", "-d", "-v", "time"}
	for _, buffer := range opts.Buffers {
		args = append(args, "-b", buffer)
	}
	args = append(args, "-t", strconv.Itoa(opts.Lines))
	usedPid := strings.TrimSpace(pid) != ""
	if usedPid {
		args = append(args, "--pid", pid)
	}
	if opts.MinLevel != "" {
		args = append(args, "*:"+opts.MinLevel)
	}
	displayCmd := "adb " + strings.Join(args, " ")

	timeout := 15 * time.Second
	if opts.Lines > 5000 {
		timeout = 30 * time.Second
	}
	if opts.Lines > 50000 {
		timeout = 60 * time.Second
	}
	if opts.Lines > 200000 {
		timeout = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := adb.CommandContext(ctx, args...)
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	outStr := strings.TrimRight(string(output), "\r\n")
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return outStr, displayCmd, usedPid, fmt.Errorf("查询日志超时")
		}
		return outStr, displayCmd, usedPid, fmt.Errorf("查询日志失败: %s %v", strings.TrimSpace(outStr), err)
	}
	return outStr, displayCmd, usedPid, nil
}

func (a *App) findPackagePid(serial, packageName string) string {
	packageName = strings.TrimSpace(packageName)
	if packageName == "" {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := adb.CommandContext(ctx, "-s", serial, "shell", "pidof", packageName)
	hideConsoleWindow(cmd)
	output, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(string(output)))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (a *App) saveLogcatQueryResult(result LogcatQueryResult) (string, string, error) {
	logDir := a.GetLogcatOutputDir()
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return "", logDir, err
	}

	nameParts := []string{"logcat", time.Now().Format("20060102-150405")}
	if result.PackageName != "" {
		if safePkg := sanitizeFileName(result.PackageName); safePkg != "" {
			nameParts = append(nameParts, safePkg)
		}
	}
	filePath := filepath.Join(logDir, strings.Join(nameParts, "-")+".txt")
	var content strings.Builder
	if result.Command != "" {
		fmt.Fprintf(&content, "$ %s\n", result.Command)
	}
	fmt.Fprintf(&content, "device: %s\n", emptyAsDash(result.Serial))
	if result.PackageName != "" {
		fmt.Fprintf(&content, "package: %s\n", result.PackageName)
	}
	if result.Pid != "" {
		fmt.Fprintf(&content, "pid: %s\n", result.Pid)
	}
	if result.EffectiveLines > 0 {
		if result.LinesClamped && result.RequestedLines > result.EffectiveLines {
			fmt.Fprintf(&content, "requested_lines: %d (clamped_to: %d)\n", result.RequestedLines, result.EffectiveLines)
		} else {
			fmt.Fprintf(&content, "requested_lines: %d\n", result.EffectiveLines)
		}
	}
	if result.Keyword != "" {
		fmt.Fprintf(&content, "keyword: %s\n", result.Keyword)
		if result.ContextBefore > 0 || result.ContextAfter > 0 {
			fmt.Fprintf(&content, "context: before=%d after=%d\n", result.ContextBefore, result.ContextAfter)
		}
	}
	if result.ExcludeKeyword != "" {
		fmt.Fprintf(&content, "exclude_keyword: %s\n", result.ExcludeKeyword)
	}
	displayedLines := result.DisplayedLines
	if displayedLines <= 0 {
		displayedLines = result.MatchedLines
	}
	if result.Keyword != "" && (result.ContextBefore > 0 || result.ContextAfter > 0) {
		fmt.Fprintf(&content, "matched_lines: %d (displayed: %d / total: %d, excluded: %d)\n\n", result.MatchedLines, displayedLines, result.TotalLines, result.ExcludedLines)
	} else if result.ExcludedLines > 0 {
		fmt.Fprintf(&content, "matched_lines: %d / %d (excluded: %d)\n\n", result.MatchedLines, result.TotalLines, result.ExcludedLines)
	} else {
		fmt.Fprintf(&content, "matched_lines: %d / %d\n\n", result.MatchedLines, result.TotalLines)
	}
	content.WriteString(result.Output)
	if !strings.HasSuffix(result.Output, "\n") {
		content.WriteString("\n")
	}
	if err := os.WriteFile(filePath, []byte(content.String()), 0644); err != nil {
		return "", logDir, err
	}
	return filePath, logDir, nil
}

func (a *App) saveHeartbeatPopupAnalysis(result HeartbeatPopupAnalysisResult) (string, string, error) {
	logDir := a.GetLogcatOutputDir()
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return "", logDir, err
	}

	filePath := filepath.Join(logDir, "heartbeat-popup-"+time.Now().Format("20060102-150405")+".txt")
	var content strings.Builder
	fmt.Fprintf(&content, "package: %s\n", result.PackageName)
	fmt.Fprintf(&content, "devices: %d\n", len(result.Devices))
	fmt.Fprintf(&content, "heartbeats: %d\n", result.TotalHeartbeats)
	fmt.Fprintf(&content, "popups: %d\n\n", result.TotalPopups)

	for _, device := range result.Devices {
		fmt.Fprintf(&content, "===== %s =====\n", device.Serial)
		fmt.Fprintf(&content, "status: %s\n", boolStatus(device.Success))
		fmt.Fprintf(&content, "message: %s\n", device.Message)
		if device.Command != "" {
			fmt.Fprintf(&content, "command: %s\n", device.Command)
		}
		if device.Pid != "" {
			fmt.Fprintf(&content, "pid: %s\n", device.Pid)
		}
		if device.NextCheckAt != "" {
			fmt.Fprintf(&content, "next_popup_check: %s\n", device.NextCheckAt)
		}

		content.WriteString("\nheartbeats:\n")
		if len(device.Heartbeats) == 0 {
			content.WriteString("  (none)\n")
		}
		for _, hb := range device.Heartbeats {
			fmt.Fprintf(&content, "  %s\t%s\t%s\ttaskId=%s\tdevId=%s\turl=%s\n", hb.Time, hb.Direction, emptyAsDash(hb.ResultType), emptyAsDash(hb.TaskID), emptyAsDash(hb.DevID), emptyAsDash(hb.URL))
		}

		content.WriteString("\npopups:\n")
		if len(device.Popups) == 0 {
			content.WriteString("  (none)\n")
		}
		for _, popup := range device.Popups {
			fmt.Fprintf(&content, "  focus=%s\tcreate=%s\tprepare=%s\ttrigger=%s\tplanId=%s\ttitle=%s\n", popup.FocusTime, emptyAsDash(popup.CreateTime), emptyAsDash(popup.PrepareTime), emptyAsDash(popup.TriggerTime), emptyAsDash(popup.PlanID), emptyAsDash(popup.Title))
		}
		content.WriteString("\n")
	}

	if err := os.WriteFile(filePath, []byte(content.String()), 0644); err != nil {
		return "", logDir, err
	}
	return filePath, logDir, nil
}

func parseHeartbeatPopupLog(output string) ([]HeartbeatEvent, []PopupEvent, string) {
	var heartbeats []HeartbeatEvent
	var popups []PopupEvent

	var lastHeartbeatURL string
	var lastPrepare PopupEvent
	var lastCreateTime string
	var lastTriggerTime string
	var lastTriggerTitle string
	var lastScheduledAt string
	var nextCheckAt string

	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		ts := logcatLineTime(line)
		if ts == "" {
			continue
		}

		if strings.Contains(line, "device/heartbeat") && strings.Contains(line, "Request URL:") {
			lastHeartbeatURL = strings.TrimSpace(line[strings.LastIndex(line, "Request URL:")+len("Request URL:"):])
			continue
		}

		if idx := strings.Index(line, "heartbeat json:"); idx >= 0 {
			raw := strings.TrimSpace(line[idx+len("heartbeat json:"):])
			heartbeats = append(heartbeats, HeartbeatEvent{
				Time:      ts,
				Direction: "request",
				DevID:     jsonStringValue(raw, "devId"),
				URL:       lastHeartbeatURL,
				Raw:       raw,
			})
			continue
		}

		if idx := strings.Index(line, "newHeartBeat return data"); idx >= 0 {
			raw := strings.TrimSpace(line[idx:])
			if colon := strings.Index(raw, ":"); colon >= 0 {
				raw = strings.TrimSpace(raw[colon+1:])
			}
			heartbeats = append(heartbeats, HeartbeatEvent{
				Time:       ts,
				Direction:  "response",
				ResultType: heartbeatResultType(raw),
				TaskID:     heartbeatTaskID(raw),
				URL:        lastHeartbeatURL,
				Raw:        raw,
			})
			continue
		}

		if idx := strings.Index(line, "已安排下次弹窗检查:"); idx >= 0 {
			nextCheckAt = strings.TrimSpace(line[idx+len("已安排下次弹窗检查:"):])
			continue
		}

		if idx := strings.Index(line, "已触发弹窗:"); idx >= 0 {
			lastTriggerTime = ts
			lastTriggerTitle = strings.TrimSpace(line[idx+len("已触发弹窗:"):])
			continue
		}

		if idx := strings.Index(line, "触发定时弹窗:"); idx >= 0 {
			lastTriggerTime = ts
			triggerText := strings.TrimSpace(line[idx+len("触发定时弹窗:"):])
			if atIdx := strings.Index(triggerText, " at "); atIdx >= 0 {
				lastTriggerTitle = strings.TrimSpace(triggerText[:atIdx])
				lastScheduledAt = strings.TrimSpace(triggerText[atIdx+len(" at "):])
			} else {
				lastTriggerTitle = triggerText
			}
			continue
		}

		if strings.Contains(line, "准备弹窗") {
			rawJSON := extractJSONObject(line)
			if rawJSON != "" {
				lastPrepare = PopupEvent{
					PrepareTime: ts,
					TriggerTime: lastTriggerTime,
					ScheduledAt: lastScheduledAt,
					Title:       jsonStringValue(rawJSON, "title"),
					PlanID:      jsonNumberOrStringValue(rawJSON, "planId"),
					Content:     jsonStringValue(rawJSON, "content"),
					Raw:         rawJSON,
				}
				if lastPrepare.Title == "" {
					lastPrepare.Title = lastTriggerTitle
				}
			}
			continue
		}

		if strings.Contains(line, "创建悬浮弹窗") {
			lastCreateTime = ts
			continue
		}

		if strings.Contains(line, "悬浮弹窗已获取焦点") {
			popup := lastPrepare
			popup.FocusTime = ts
			popup.CreateTime = lastCreateTime
			if popup.TriggerTime == "" {
				popup.TriggerTime = lastTriggerTime
			}
			if popup.ScheduledAt == "" {
				popup.ScheduledAt = lastScheduledAt
			}
			if popup.Title == "" {
				popup.Title = lastTriggerTitle
			}
			popups = append(popups, popup)
			lastPrepare = PopupEvent{}
			lastCreateTime = ""
			continue
		}
	}

	return heartbeats, popups, nextCheckAt
}

func logcatLineTime(line string) string {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return ""
	}
	if len(fields[0]) != 5 || fields[0][2] != '-' || !strings.Contains(fields[1], ":") {
		return ""
	}
	return fields[0] + " " + fields[1]
}

func extractJSONObject(line string) string {
	start := strings.Index(line, "{")
	end := strings.LastIndex(line, "}")
	if start < 0 || end <= start {
		return ""
	}
	return line[start : end+1]
}

func jsonStringValue(raw, key string) string {
	value, ok := jsonMapValue(raw, key)
	if !ok || value == nil {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func jsonNumberOrStringValue(raw, key string) string {
	value, ok := jsonMapValue(raw, key)
	if !ok || value == nil {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	default:
		return fmt.Sprint(v)
	}
}

func jsonMapValue(raw, key string) (any, bool) {
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, false
	}
	value, ok := data[key]
	return value, ok
}

func heartbeatResultType(raw string) string {
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return ""
	}
	payload, _ := data["data"].(map[string]any)
	if payload == nil {
		return ""
	}
	if value, ok := payload["type"].(string); ok {
		return value
	}
	return ""
}

func heartbeatTaskID(raw string) string {
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return ""
	}
	payload, _ := data["data"].(map[string]any)
	if payload == nil {
		return ""
	}
	if value, ok := payload["taskId"].(string); ok {
		return value
	}
	return ""
}

func normalizeAnalysisLogcatLines(lines int) int {
	if lines <= 0 {
		return 10000
	}
	if lines > 100000 {
		return 100000
	}
	return lines
}

func boolStatus(ok bool) string {
	if ok {
		return "success"
	}
	return "failed"
}

func normalizeLogcatLines(lines int) int {
	effective, _ := normalizeLogcatLinesWithClamp(lines)
	return effective
}

func normalizeLogcatBuffers(buffers []string) []string {
	valid := map[string]bool{
		"main":   true,
		"system": true,
		"crash":  true,
		"events": true,
		"radio":  true,
		"all":    true,
	}
	var normalized []string
	for _, buffer := range buffers {
		buffer = strings.ToLower(strings.TrimSpace(buffer))
		if !valid[buffer] {
			continue
		}
		if buffer == "all" {
			return []string{"all"}
		}
		if !containsString(normalized, buffer) {
			normalized = append(normalized, buffer)
		}
	}
	if len(normalized) == 0 {
		return []string{"all"}
	}
	return normalized
}

func normalizeLogcatLevel(level string) string {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "V", "D", "I", "W", "E", "F", "S":
		return strings.ToUpper(strings.TrimSpace(level))
	default:
		return ""
	}
}

func filterLogcatOutput(output, packageName, keyword string, requirePackage bool) (string, int) {
	filtered := filterLogcatWithOptions(output, logcatFilterOptions{
		PackageName:    packageName,
		Keyword:        keyword,
		RequirePackage: requirePackage,
	})
	return filtered.Output, filtered.MatchedLines
}

func countNonEmptyLines(output string) int {
	count := 0
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) != "" {
			count++
		}
	}
	return count
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func hasAdbTargetArg(args []string) bool {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-d", "-e":
			return true
		case "-s", "-t":
			if i+1 < len(args) && strings.TrimSpace(args[i+1]) != "" {
				return true
			}
			i++
		}
	}
	return false
}

// StartManualScreenRecording 开始手动录屏，文件保存到 output/recordings。
func (a *App) StartManualScreenRecording(serial string) ManualRecordingResult {
	a.cmdMu.Lock()
	if a.manualRecorder != nil {
		path := a.manualRecordPath
		activeSerial := a.manualRecordSerial
		a.cmdMu.Unlock()
		return ManualRecordingResult{Success: false, Message: "录屏已在进行中，请先停止当前录屏", Path: path, Serial: activeSerial}
	}
	a.cmdMu.Unlock()

	resolvedSerial, err := a.resolveAdbDevice(serial)
	if err != nil {
		return ManualRecordingResult{Success: false, Message: err.Error()}
	}

	recordDir := filepath.Join(a.resolvedOutputDir(), "recordings")
	if err := os.MkdirAll(recordDir, 0755); err != nil {
		return ManualRecordingResult{Success: false, Message: fmt.Sprintf("创建录屏目录失败: %v", err), Serial: resolvedSerial}
	}

	fileName := fmt.Sprintf("screenrecord-%s.mp4", time.Now().Format("20060102-150405"))
	outputPath := filepath.Join(recordDir, fileName)
	recorder, err := adb.StartVideoRecordingForDevice(resolvedSerial, outputPath, 180)
	if err != nil {
		return ManualRecordingResult{Success: false, Message: err.Error(), Path: outputPath, Serial: resolvedSerial}
	}

	a.cmdMu.Lock()
	if a.manualRecorder != nil {
		path := a.manualRecordPath
		activeSerial := a.manualRecordSerial
		a.cmdMu.Unlock()
		_ = recorder.Stop()
		return ManualRecordingResult{Success: false, Message: "录屏已在进行中，请先停止当前录屏", Path: path, Serial: activeSerial}
	}
	a.manualRecorder = recorder
	a.manualRecordPath = outputPath
	a.manualRecordSerial = resolvedSerial
	a.manualRecordStartedAt = time.Now()
	a.cmdMu.Unlock()

	return ManualRecordingResult{
		Success: true,
		Message: fmt.Sprintf("已开始录屏：%s（最长 180 秒）", resolvedSerial),
		Path:    outputPath,
		Serial:  resolvedSerial,
	}
}

// StopManualScreenRecording 停止手动录屏并拉取到本地。
func (a *App) StopManualScreenRecording() ManualRecordingResult {
	a.cmdMu.Lock()
	recorder := a.manualRecorder
	outputPath := a.manualRecordPath
	serial := a.manualRecordSerial
	startedAt := a.manualRecordStartedAt
	if recorder == nil {
		a.cmdMu.Unlock()
		return ManualRecordingResult{Success: false, Message: "当前没有正在进行的录屏"}
	}
	a.manualRecorder = nil
	a.manualRecordPath = ""
	a.manualRecordSerial = ""
	a.manualRecordStartedAt = time.Time{}
	a.cmdMu.Unlock()

	stopRequestedAt := time.Now()
	if err := recorder.Stop(); err != nil {
		return ManualRecordingResult{Success: false, Message: fmt.Sprintf("停止录屏失败: %v", err), Path: outputPath, Serial: serial}
	}
	savedAt := time.Now()
	durationMs := stopRequestedAt.Sub(startedAt).Milliseconds()
	if startedAt.IsZero() {
		durationMs = 0
	}
	saveMs := savedAt.Sub(stopRequestedAt).Milliseconds()
	stats := recorder.Stats()
	message := formatManualRecordingSavedMessage(outputPath, durationMs, saveMs, stats)

	return ManualRecordingResult{
		Success:     true,
		Message:     message,
		Path:        outputPath,
		Serial:      serial,
		DurationMs:  durationMs,
		SaveMs:      saveMs,
		RawFrames:   stats.RawFrames,
		FinalFrames: stats.FinalFrames,
		Normalized:  stats.Normalized,
	}
}

func formatManualRecordingSavedMessage(outputPath string, durationMs, saveMs int64, stats adb.VideoRecordingStats) string {
	recSec := float64(durationMs) / 1000
	saveSec := float64(saveMs) / 1000
	if stats.Normalized {
		finalSec := stats.FinalDuration.Seconds()
		if finalSec <= 0 {
			finalSec = recSec
		}
		if stats.RawFrames > 0 && stats.RawFrames <= 5 {
			return fmt.Sprintf("录屏已保存: %s（录制约 %.1f 秒，原始静屏仅 %d 帧，已自动补帧修复至 %.1f 秒/30fps，保存耗时 %.1f 秒）", outputPath, recSec, stats.RawFrames, finalSec, saveSec)
		}
		return fmt.Sprintf("录屏已保存: %s（录制约 %.1f 秒，已规范化为 %.1f 秒/30fps MP4，保存耗时 %.1f 秒）", outputPath, recSec, finalSec, saveSec)
	}
	if stats.NormalizeWarning != "" {
		return fmt.Sprintf("录屏已保存: %s（录制约 %.1f 秒，保存耗时 %.1f 秒；已保留原始录屏：%s）", outputPath, recSec, saveSec, stats.NormalizeWarning)
	}
	return fmt.Sprintf("录屏已保存: %s（录制约 %.1f 秒，保存耗时 %.1f 秒）", outputPath, recSec, saveSec)
}

func (a *App) resolveAdbDevice(serial string) (string, error) {
	serial = strings.TrimSpace(serial)
	if serial != "" {
		return serial, nil
	}

	devices, err := a.GetConnectedDevices()
	if err != nil {
		return "", err
	}
	return resolveAdbDeviceFromList(devices)
}

func resolveAdbDeviceFromList(devices []string) (string, error) {
	switch len(devices) {
	case 0:
		return "", fmt.Errorf("未检测到可用设备")
	case 1:
		return devices[0], nil
	default:
		return "", fmt.Errorf("检测到多台设备，请先在目标设备中选择一台")
	}
}

func truncate(s string, maxLen int) string {
	if maxLen < 1 {
		maxLen = defaultFileNameMaxLength
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen])
}

func sanitizeFileName(s string) string {
	var result strings.Builder
	for _, r := range s {
		if isPunctuation(r) {
			result.WriteRune('_')
		} else if r != '\n' && r != '\r' {
			result.WriteRune(r)
		}
	}
	return result.String()
}

func isPunctuation(r rune) bool {
	punctuations := `，。！？、；：""''（）【】《》·…—～,.!?;:"'()[]<>/-\|*@#$%^&+=` + "`~"
	return strings.ContainsRune(punctuations, r)
}

// legacyRunGenerate 保留旧版入口，转发到当前 GUI 内置批量生成流程。
func (a *App) legacyRunGenerate() {
	go a.runGenerateInBackground()
}

// legacyRunGenerateInBackground 保留旧版后台生成实现，供兼容路径使用。
func (a *App) legacyRunGenerateInBackground() {
	// 获取 exe 所在目录
	exePath, err := os.Executable()
	if err != nil {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("获取程序路径失败: %v", err),
		})
		return
	}
	exeDir := filepath.Dir(exePath)

	// tts.exe 路径
	ttsExe := filepath.Join(exeDir, "tts.exe")
	if goruntime.GOOS != "windows" {
		ttsExe = filepath.Join(exeDir, "tts")
	}

	if _, err := os.Stat(ttsExe); os.IsNotExist(err) {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "error",
			"message": "找不到 tts 命令行工具",
		})
		return
	}

	// 运行 tts.exe
	cmd := exec.Command(ttsExe)
	cmd.Dir = exeDir
	hideConsoleWindow(cmd) // 隐藏控制台窗口
	a.cmdMu.Lock()
	a.generateCmd = cmd // 保存进程引用
	a.cmdMu.Unlock()

	// 获取输出管道
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("获取输出失败: %v", err),
		})
		return
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("获取错误输出失败: %v", err),
		})
		return
	}

	// 启动命令
	if err := cmd.Start(); err != nil {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("启动失败: %v", err),
		})
		return
	}

	runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
		"type":    "start",
		"message": "开始批量生成语音...",
	})

	// 读取输出并推送到前端
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
				"type":    "output",
				"message": line,
			})
		}
	}()

	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
				"type":    "error",
				"message": line,
			})
		}
	}()

	// 等待完成
	err = cmd.Wait()
	a.cmdMu.Lock()
	a.generateCmd = nil // 清除进程引用
	a.cmdMu.Unlock()
	if err != nil {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "done",
			"message": fmt.Sprintf("执行完成(有错误): %v", err),
		})
	} else {
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "done",
			"message": "批量生成完成！",
		})
	}
}

// legacyRunPlay 保留旧版入口，转发到当前 GUI 内置播放流程。
func (a *App) legacyRunPlay() {
	go a.runPlayInBackground()
}

// legacyRunPlayInBackground 保留旧版后台播放实现，供兼容路径使用。
func (a *App) legacyRunPlayInBackground() {
	// 获取 exe 所在目录
	exePath, err := os.Executable()
	if err != nil {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("获取程序路径失败: %v", err),
		})
		return
	}
	exeDir := filepath.Dir(exePath)

	// tts.exe 路径
	ttsExe := filepath.Join(exeDir, "tts.exe")
	if goruntime.GOOS != "windows" {
		ttsExe = filepath.Join(exeDir, "tts")
	}

	if _, err := os.Stat(ttsExe); os.IsNotExist(err) {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "error",
			"message": "找不到 tts 命令行工具",
		})
		return
	}

	// 运行 tts.exe -play [-playdir dir]
	args := []string{"-play"}
	if a.playDir != "" {
		args = append(args, "-playdir", a.playDir)
	}
	cmd := exec.Command(ttsExe, args...)
	cmd.Dir = exeDir
	hideConsoleWindow(cmd) // 隐藏控制台窗口
	a.cmdMu.Lock()
	a.playCmd = cmd // 保存进程引用
	a.cmdMu.Unlock()

	// 获取输出管道
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("获取输出失败: %v", err),
		})
		return
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("获取错误输出失败: %v", err),
		})
		return
	}

	// 启动命令
	if err := cmd.Start(); err != nil {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "error",
			"message": fmt.Sprintf("启动失败: %v", err),
		})
		return
	}

	runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
		"type":    "start",
		"message": "开始播放模式...",
	})

	// 读取输出并推送到前端
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
				"type":    "output",
				"message": line,
			})
		}
	}()

	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
				"type":    "error",
				"message": line,
			})
		}
	}()

	// 等待完成
	err = cmd.Wait()
	a.cmdMu.Lock()
	a.playCmd = nil // 清除进程引用
	a.cmdMu.Unlock()
	if err != nil {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "done",
			"message": fmt.Sprintf("执行完成(有错误): %v", err),
		})
	} else {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "done",
			"message": "播放模式完成！",
		})
	}
}

// legacyStopPlay 保留旧版停止播放实现，供兼容路径使用。
func (a *App) legacyStopPlay() error {
	a.cmdMu.Lock()
	cmd := a.playCmd
	a.cmdMu.Unlock()

	if cmd != nil && cmd.Process != nil {
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "output",
			"message": "正在停止，等待资源清理...",
		})

		// 1. 停止音频播放
		player.StopAllPlayback()

		// 2. 停止所有 adb 相关进程（screenrecord、logcat 等）
		// 这会优雅地停止 screenrecord 确保 MP4 文件正确结束
		adb.StopAllAdbProcesses()

		// 3. 终止播放进程
		err := cmd.Process.Kill()
		a.cmdMu.Lock()
		a.playCmd = nil
		a.cmdMu.Unlock()
		if err != nil {
			return fmt.Errorf("停止失败: %w", err)
		}
		runtime.EventsEmit(a.ctx, "play-output", map[string]interface{}{
			"type":    "done",
			"message": "已停止播放",
		})
	}
	return nil
}

// ===== 性能测试相关方法 =====

// GetConnectedDevices 获取已连接的 ADB 设备列表
func (a *App) GetConnectedDevices() ([]string, error) {
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	cmd := adb.CommandContext(ctx, "devices")
	cmd.WaitDelay = time.Second
	hideConsoleWindow(cmd)
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("执行 adb devices 失败: %w", err)
	}

	var devices []string
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "List of") || strings.HasPrefix(line, "*") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) >= 2 && parts[1] == "device" {
			devices = append(devices, parts[0])
		}
	}
	return devices, nil
}

// GetDevicePackages 获取设备上的所有包名
func (a *App) GetDevicePackages(serial string) ([]string, error) {
	cmd := adb.Command("-s", serial, "shell", "pm", "list", "packages")
	hideConsoleWindow(cmd)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("获取包列表失败: %w", err)
	}

	var packages []string
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		pkg := strings.TrimPrefix(line, "package:")
		pkg = strings.TrimSpace(pkg)
		if pkg != "" {
			packages = append(packages, pkg)
		}
	}
	return packages, nil
}

// ResolveLaunchComponent returns the launcher Activity component for a package.
func (a *App) ResolveLaunchComponent(serial, packageName string) AdbResult {
	serial = strings.TrimSpace(serial)
	packageName = strings.TrimSpace(packageName)
	if serial == "" {
		return AdbResult{Success: false, Message: "请先选择设备"}
	}
	if packageName == "" {
		return AdbResult{Success: false, Message: "请先选择应用包名"}
	}

	launcherTarget := PerfLaunchTarget{
		Action:     "android.intent.action.MAIN",
		Categories: []string{"android.intent.category.LAUNCHER"},
	}
	output, err := runPackageIntentQuery(serial, packageName, "resolve-activity", launcherTarget)
	components := parseComponentQueryOutput(output, packageName)
	if len(components) > 0 {
		return AdbResult{Success: true, Message: components[0]}
	}

	// Older and customized Android builds may not support --components. Keep the
	// package shorthand as a compatibility fallback.
	cmd := adb.Command("-s", serial, "shell", "cmd", "package", "resolve-activity", "--brief", packageName)
	hideConsoleWindow(cmd)
	fallbackOutput, fallbackErr := cmd.CombinedOutput()
	components = parseComponentQueryOutput(string(fallbackOutput), packageName)
	if len(components) > 0 {
		return AdbResult{Success: true, Message: components[0]}
	}
	if err != nil && fallbackErr != nil {
		raw := strings.TrimSpace(strings.Join([]string{output, string(fallbackOutput)}, "\n"))
		return AdbResult{Success: false, Message: fmt.Sprintf("解析启动 Activity 失败: %s %v", raw, fallbackErr)}
	}
	return AdbResult{Success: false, Message: "未找到该包的 launcher Activity，请手动填写完整 Component"}
}

// GetPackageComponents lists likely Activity components for a package.
func (a *App) GetPackageComponents(serial, packageName string) PackageComponentsResult {
	return a.GetPackageComponentsForLaunch(serial, packageName, PerfLaunchTarget{})
}

// GetPackageComponentsForLaunch ranks Activity components against the current Intent.
func (a *App) GetPackageComponentsForLaunch(serial, packageName string, target PerfLaunchTarget) PackageComponentsResult {
	serial = strings.TrimSpace(serial)
	packageName = strings.TrimSpace(packageName)
	if serial == "" {
		return PackageComponentsResult{Success: false, Message: "请先选择设备"}
	}
	if packageName == "" {
		return PackageComponentsResult{Success: false, Message: "请先选择应用包名"}
	}
	criteria, err := normalizePerfIntentTarget(target)
	if err != nil {
		return PackageComponentsResult{Success: false, Message: err.Error()}
	}

	ranker := newPackageComponentRanker(packageName, hasPerfIntentCriteria(criteria))
	if validatePerfComponent(target.Component) == nil && strings.HasPrefix(strings.TrimSpace(target.Component), packageName+"/") {
		ranker.addGrouped(strings.TrimSpace(target.Component), 700, "当前填写", "other")
	}

	recommended := ""
	if hasPerfIntentCriteria(criteria) {
		output, _ := runPackageIntentQuery(serial, packageName, "resolve-activity", criteria)
		resolved := parseComponentQueryOutput(output, packageName)
		if len(resolved) > 0 {
			recommended = resolved[0]
			ranker.addGrouped(resolved[0], 1200, "当前 Intent 精确匹配", "intent")
		}

		output, _ = runPackageIntentQuery(serial, packageName, "query-activities", criteria)
		matchedComponents := parseComponentQueryOutput(output, packageName)
		for index, component := range matchedComponents {
			ranker.addGrouped(component, 1100-min(index, 50), "可处理当前 Intent", "intent")
		}
		if recommended == "" && len(matchedComponents) > 0 {
			recommended = matchedComponents[0]
		}
	}

	launcherResult := a.ResolveLaunchComponent(serial, packageName)
	launcher := ""
	if launcherResult.Success && validatePerfComponent(launcherResult.Message) == nil {
		launcher = launcherResult.Message
		ranker.addGrouped(launcher, 1000, "桌面启动入口", "external")
		if recommended == "" {
			recommended = launcher
		}
	}

	launcherQueries := []struct {
		target PerfLaunchTarget
		score  int
		reason string
	}{
		{
			target: PerfLaunchTarget{Action: "android.intent.action.MAIN", Categories: []string{"android.intent.category.LAUNCHER"}},
			score:  950,
			reason: "桌面启动入口",
		},
		{
			target: PerfLaunchTarget{Action: "android.intent.action.MAIN", Categories: []string{"android.intent.category.LEANBACK_LAUNCHER"}},
			score:  900,
			reason: "电视启动入口",
		},
		{
			target: PerfLaunchTarget{Action: "android.intent.action.MAIN"},
			score:  850,
			reason: "MAIN Activity",
		},
	}
	for _, query := range launcherQueries {
		output, _ := runPackageIntentQuery(serial, packageName, "query-activities", query.target)
		for index, component := range parseComponentQueryOutput(output, packageName) {
			ranker.addGrouped(component, query.score-min(index, 50), query.reason, "external")
		}
	}

	var dumpOutput string
	var dumpErr error
	for _, args := range [][]string{
		{"-s", serial, "shell", "cmd", "package", "dump", packageName},
		{"-s", serial, "shell", "dumpsys", "package", packageName},
	} {
		cmd := adb.Command(args...)
		hideConsoleWindow(cmd)
		output, err := cmd.CombinedOutput()
		dumpOutput = string(output)
		dumpErr = err
		if err == nil && strings.TrimSpace(dumpOutput) != "" {
			break
		}
	}

	for _, component := range parsePackageComponents(dumpOutput, packageName) {
		ranker.addGrouped(component, 300, "Activity 清单候选", "other")
	}
	candidates := ranker.ranked()
	if len(candidates) == 0 {
		if dumpErr != nil {
			return PackageComponentsResult{Success: false, Message: fmt.Sprintf("读取 Component 失败: %v", dumpErr)}
		}
		return PackageComponentsResult{Success: false, Message: "未解析到 Activity Component，请手动填写"}
	}
	if recommended == "" {
		recommended = candidates[0].Component
	}
	components := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		components = append(components, candidate.Component)
	}

	return PackageComponentsResult{
		Success:     true,
		Message:     fmt.Sprintf("已找到 %d 个 Component 候选，并按当前启动参数的匹配度排序", len(components)),
		Components:  components,
		Candidates:  candidates,
		Launcher:    launcher,
		Recommended: recommended,
	}
}

type packageManifestActivity struct {
	Activity           androidmanifest.Activity
	ApplicationEnabled bool
	SourceAPK          string
}

type packageManifestScan struct {
	VersionCode        string
	APKCount           int
	ApplicationEnabled bool
	Activities         []packageManifestActivity
	Warnings           []string
}

// DeepScanPackageComponents pulls installed APK manifests only when explicitly
// requested. Results are cached by device, package, and version code.
func (a *App) DeepScanPackageComponents(serial, packageName string, target PerfLaunchTarget) PackageComponentsResult {
	serial = strings.TrimSpace(serial)
	packageName = strings.TrimSpace(packageName)
	if serial == "" {
		return PackageComponentsResult{Success: false, Message: "请先选择设备"}
	}
	if packageName == "" {
		return PackageComponentsResult{Success: false, Message: "请先选择应用包名"}
	}
	criteria, err := normalizePerfIntentTarget(target)
	if err != nil {
		return PackageComponentsResult{Success: false, Message: err.Error()}
	}

	quick := a.GetPackageComponentsForLaunch(serial, packageName, criteria)
	scan, cacheHit, err := a.loadPackageManifestScan(serial, packageName)
	if err != nil {
		if quick.Success {
			warning := "APK Manifest 深度扫描失败: " + err.Error()
			quick.Message += "；已保留快速匹配结果，但" + warning
			quick.Warnings = []string{warning}
			return quick
		}
		return PackageComponentsResult{Success: false, Message: "APK Manifest 深度扫描失败: " + err.Error()}
	}

	ranker := newPackageComponentRanker(packageName, hasPerfIntentCriteria(criteria))
	for _, candidate := range quick.Candidates {
		ranker.merge(candidate, false)
	}
	if len(quick.Candidates) == 0 {
		for _, component := range quick.Components {
			ranker.addGrouped(component, 300, "Activity 清单候选", "other")
		}
	}

	externalCount := 0
	internalCount := 0
	for _, record := range scan.Activities {
		activity := record.Activity
		component := manifestActivityComponent(packageName, activity.Name)
		if component == "" {
			continue
		}
		exported := activity.EffectiveExported()
		enabled := activity.EffectiveEnabled(scan.ApplicationEnabled && record.ApplicationEnabled)
		launchable := exported && enabled
		group := "internal"
		score := 120
		reason := "内部 Activity（exported=false）"
		if !enabled {
			internalCount++
			reason = "已禁用 Activity"
		} else if launchable {
			externalCount++
			group = "external"
			score = 500
			reason = "Manifest 可外部启动"
			if manifestHasLauncherFilter(activity.IntentFilters) {
				score = 920
				reason = "Manifest 启动入口"
			}
			if hasPerfIntentCriteria(criteria) && manifestMatchesIntent(activity.IntentFilters, criteria) {
				group = "intent"
				score = 1080
				reason = "Manifest 可处理当前 Intent"
			}
		} else {
			internalCount++
		}

		ranker.merge(PackageComponentCandidate{
			Component:        component,
			Reason:           reason,
			Score:            score,
			Group:            group,
			Manifest:         true,
			Exported:         exported,
			ExportedKnown:    true,
			ExportedDeclared: activity.ExportedSet,
			Enabled:          enabled,
			EnabledKnown:     true,
			EnabledDeclared:  activity.EnabledSet,
			Launchable:       launchable,
			ActivityAlias:    activity.Alias,
			TargetActivity:   manifestActivityName(packageName, activity.TargetActivity),
			SourceAPK:        record.SourceAPK,
			IntentFilters:    packageIntentFilters(activity.IntentFilters),
		}, true)
	}

	candidates := ranker.ranked()
	components := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		components = append(components, candidate.Component)
	}
	recommended := findRecommendedManifestCandidate(candidates, quick.Recommended, packageName)
	cacheLabel := "本次读取 APK"
	if cacheHit {
		cacheLabel = "命中版本缓存"
	}
	versionLabel := scan.VersionCode
	if versionLabel == "" {
		versionLabel = "未知"
	}
	message := fmt.Sprintf(
		"Manifest 深度扫描完成：versionCode=%s，%d 个 APK，%d 个 Activity，%d 个可外部启动，%d 个内部或禁用；%s",
		versionLabel, scan.APKCount, len(scan.Activities), externalCount, internalCount, cacheLabel,
	)
	if len(scan.Warnings) > 0 {
		message += fmt.Sprintf("；%d 个 APK Manifest 读取失败", len(scan.Warnings))
	}

	return PackageComponentsResult{
		Success:               len(candidates) > 0,
		Message:               message,
		Components:            components,
		Candidates:            candidates,
		Launcher:              quick.Launcher,
		Recommended:           recommended,
		DeepScanned:           true,
		CacheHit:              cacheHit,
		VersionCode:           scan.VersionCode,
		ManifestActivityCount: len(scan.Activities),
		APKCount:              scan.APKCount,
		Warnings:              append([]string(nil), scan.Warnings...),
	}
}

func (a *App) loadPackageManifestScan(serial, packageName string) (packageManifestScan, bool, error) {
	versionCode, _ := queryPackageVersionCode(serial, packageName)
	cacheKey := ""
	if versionCode != "" {
		cacheKey = serial + "\x00" + packageName + "\x00" + versionCode
		a.manifestScanMu.Lock()
		cached, exists := a.manifestScanCache[cacheKey]
		a.manifestScanMu.Unlock()
		if exists {
			return cached, true, nil
		}
	}

	pathsOutput, err := runManifestADB(30*time.Second, "-s", serial, "shell", "pm", "path", packageName)
	if err != nil {
		return packageManifestScan{}, false, fmt.Errorf("读取 APK 路径: %s", adbFailureText(pathsOutput, err))
	}
	apkPaths := parsePackageAPKPaths(pathsOutput)
	if len(apkPaths) == 0 {
		return packageManifestScan{}, false, fmt.Errorf("设备未返回 %s 的 APK 路径", packageName)
	}
	if len(apkPaths) > 64 {
		return packageManifestScan{}, false, fmt.Errorf("APK split 数量异常: %d", len(apkPaths))
	}
	sort.SliceStable(apkPaths, func(i, j int) bool {
		return strings.HasSuffix(apkPaths[i], "/base.apk") && !strings.HasSuffix(apkPaths[j], "/base.apk")
	})

	tempDir, err := os.MkdirTemp("", "voice-qa-manifest-")
	if err != nil {
		return packageManifestScan{}, false, fmt.Errorf("创建 Manifest 临时目录: %w", err)
	}
	defer os.RemoveAll(tempDir)

	scan := packageManifestScan{
		VersionCode:        versionCode,
		APKCount:           len(apkPaths),
		ApplicationEnabled: true,
	}
	parsedCount := 0
	for index, remotePath := range apkPaths {
		baseName := filepath.Base(strings.ReplaceAll(remotePath, `\`, "/"))
		localPath := filepath.Join(tempDir, fmt.Sprintf("%03d-%s", index, baseName))
		pullOutput, pullErr := runManifestADB(5*time.Minute, "-s", serial, "pull", remotePath, localPath)
		if pullErr != nil {
			scan.Warnings = append(scan.Warnings, fmt.Sprintf("%s: %s", baseName, adbFailureText(pullOutput, pullErr)))
			continue
		}
		manifest, parseErr := androidmanifest.ParseAPK(localPath)
		if parseErr != nil {
			scan.Warnings = append(scan.Warnings, fmt.Sprintf("%s: %v", baseName, parseErr))
			continue
		}
		if manifest.PackageName != "" && manifest.PackageName != packageName {
			scan.Warnings = append(scan.Warnings, fmt.Sprintf("%s: Manifest 包名为 %s", baseName, manifest.PackageName))
			continue
		}
		parsedCount++
		if strings.HasSuffix(remotePath, "/base.apk") {
			scan.ApplicationEnabled = manifest.ApplicationEnabled
		}
		for _, activity := range manifest.Activities {
			scan.Activities = append(scan.Activities, packageManifestActivity{
				Activity:           activity,
				ApplicationEnabled: manifest.ApplicationEnabled,
				SourceAPK:          baseName,
			})
		}
	}
	if parsedCount == 0 {
		return packageManifestScan{}, false, fmt.Errorf("未能读取任何 APK Manifest: %s", strings.Join(scan.Warnings, "；"))
	}

	if cacheKey != "" {
		a.manifestScanMu.Lock()
		if a.manifestScanCache == nil {
			a.manifestScanCache = make(map[string]packageManifestScan)
		}
		packagePrefix := serial + "\x00" + packageName + "\x00"
		for key := range a.manifestScanCache {
			if key != cacheKey && strings.HasPrefix(key, packagePrefix) {
				delete(a.manifestScanCache, key)
			}
		}
		a.manifestScanCache[cacheKey] = scan
		a.manifestScanMu.Unlock()
	}
	return scan, false, nil
}

func queryPackageVersionCode(serial, packageName string) (string, error) {
	output, err := runManifestADB(30*time.Second, "-s", serial, "shell", "dumpsys", "package", packageName)
	match := regexp.MustCompile(`\bversionCode=(\d+)`).FindStringSubmatch(output)
	if len(match) >= 2 {
		return match[1], nil
	}
	if err != nil {
		return "", fmt.Errorf("读取 versionCode: %s", adbFailureText(output, err))
	}
	return "", fmt.Errorf("未找到 versionCode")
}

func runManifestADB(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := adb.CommandContext(ctx, args...)
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(output), fmt.Errorf("命令超时")
	}
	return string(output), err
}

func adbFailureText(output string, err error) string {
	message := strings.TrimSpace(output)
	if message == "" {
		return err.Error()
	}
	return message
}

func parsePackageAPKPaths(output string) []string {
	seen := make(map[string]struct{})
	paths := make([]string, 0)
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "package:") {
			continue
		}
		path := strings.TrimSpace(strings.TrimPrefix(trimmed, "package:"))
		if path == "" || !strings.HasSuffix(strings.ToLower(path), ".apk") {
			continue
		}
		if _, exists := seen[path]; exists {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	return paths
}

func manifestActivityName(packageName, name string) string {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return ""
	case strings.HasPrefix(name, "."):
		return packageName + name
	case !strings.Contains(name, "."):
		return packageName + "." + name
	default:
		return name
	}
}

func manifestActivityComponent(packageName, name string) string {
	className := manifestActivityName(packageName, name)
	if className == "" {
		return ""
	}
	return packageName + "/" + className
}

func manifestHasLauncherFilter(filters []androidmanifest.IntentFilter) bool {
	for _, filter := range filters {
		if containsString(filter.Actions, "android.intent.action.MAIN") &&
			(containsString(filter.Categories, "android.intent.category.LAUNCHER") ||
				containsString(filter.Categories, "android.intent.category.LEANBACK_LAUNCHER")) {
			return true
		}
	}
	return false
}

func manifestMatchesIntent(filters []androidmanifest.IntentFilter, target PerfLaunchTarget) bool {
	for _, filter := range filters {
		if target.Action != "" && !containsString(filter.Actions, target.Action) {
			continue
		}
		categoriesMatch := true
		for _, category := range target.Categories {
			if !containsString(filter.Categories, category) {
				categoriesMatch = false
				break
			}
		}
		if !categoriesMatch {
			continue
		}
		if target.DataURI != "" && !manifestDataMatches(filter.Data, target.DataURI) {
			continue
		}
		return true
	}
	return false
}

func manifestDataMatches(specs []androidmanifest.DataSpec, rawURI string) bool {
	parsed, err := url.Parse(rawURI)
	if err != nil || parsed.Scheme == "" || len(specs) == 0 {
		return false
	}
	schemes := make([]string, 0)
	hosts := make([]string, 0)
	ports := make([]string, 0)
	paths := make([]string, 0)
	pathPrefixes := make([]string, 0)
	pathPatterns := make([]string, 0)
	for _, spec := range specs {
		schemes = appendUniqueString(schemes, spec.Scheme)
		hosts = appendUniqueString(hosts, spec.Host)
		ports = appendUniqueString(ports, spec.Port)
		paths = appendUniqueString(paths, spec.Path)
		pathPrefixes = appendUniqueString(pathPrefixes, spec.PathPrefix)
		pathPatterns = appendUniqueString(pathPatterns, spec.PathPattern)
	}
	if len(schemes) == 0 || !containsString(schemes, parsed.Scheme) {
		return false
	}
	if len(hosts) > 0 && !manifestHostMatches(hosts, parsed.Hostname()) {
		return false
	}
	if len(ports) > 0 && !containsString(ports, parsed.Port()) {
		return false
	}
	if len(paths)+len(pathPrefixes)+len(pathPatterns) == 0 {
		return true
	}
	for _, path := range paths {
		if parsed.EscapedPath() == path || parsed.Path == path {
			return true
		}
	}
	for _, prefix := range pathPrefixes {
		if strings.HasPrefix(parsed.Path, prefix) {
			return true
		}
	}
	for _, pattern := range pathPatterns {
		if manifestSimpleGlobMatch(pattern, parsed.Path) {
			return true
		}
	}
	return false
}

func manifestHostMatches(hosts []string, host string) bool {
	for _, candidate := range hosts {
		if strings.HasPrefix(candidate, "*") && strings.HasSuffix(strings.ToLower(host), strings.ToLower(candidate[1:])) {
			return true
		}
		if strings.EqualFold(candidate, host) {
			return true
		}
	}
	return false
}

func manifestSimpleGlobMatch(pattern, value string) bool {
	if pattern == value {
		return true
	}
	quoted := regexp.QuoteMeta(pattern)
	quoted = strings.ReplaceAll(quoted, `\.\*`, `.*`)
	quoted = strings.ReplaceAll(quoted, `\*`, `.*`)
	matched, err := regexp.MatchString("^"+quoted+"$", value)
	return err == nil && matched
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || containsString(values, value) {
		return values
	}
	return append(values, value)
}

func packageIntentFilters(filters []androidmanifest.IntentFilter) []PackageIntentFilter {
	result := make([]PackageIntentFilter, 0, len(filters))
	for _, filter := range filters {
		data := make([]string, 0, len(filter.Data))
		for _, spec := range filter.Data {
			parts := make([]string, 0, 7)
			for _, field := range []struct {
				name  string
				value string
			}{
				{name: "scheme", value: spec.Scheme},
				{name: "host", value: spec.Host},
				{name: "port", value: spec.Port},
				{name: "path", value: spec.Path},
				{name: "pathPrefix", value: spec.PathPrefix},
				{name: "pathPattern", value: spec.PathPattern},
				{name: "mimeType", value: spec.MIMEType},
			} {
				if field.value != "" {
					parts = append(parts, field.name+"="+field.value)
				}
			}
			if len(parts) > 0 {
				data = append(data, strings.Join(parts, ", "))
			}
		}
		result = append(result, PackageIntentFilter{
			Actions:    append([]string(nil), filter.Actions...),
			Categories: append([]string(nil), filter.Categories...),
			Data:       data,
		})
	}
	return result
}

func findRecommendedManifestCandidate(candidates []PackageComponentCandidate, preferred, packageName string) string {
	preferredIdentity := componentIdentity(preferred, packageName)
	for _, candidate := range candidates {
		if candidate.Group != "internal" && componentIdentity(candidate.Component, packageName) == preferredIdentity {
			return candidate.Component
		}
	}
	for _, candidate := range candidates {
		if candidate.Group == "intent" || candidate.Group == "external" {
			return candidate.Component
		}
	}
	return ""
}

func runPackageIntentQuery(serial, packageName, operation string, target PerfLaunchTarget) (string, error) {
	args := packageIntentQueryArgs(serial, packageName, operation, target)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := adb.CommandContext(ctx, append(args[:2], adb.ShellArgs(args[3:]...)...)...)
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func packageIntentQueryArgs(serial, packageName, operation string, target PerfLaunchTarget) []string {
	args := []string{"-s", serial, "shell", "cmd", "package", operation, "--brief", "--components"}
	if target.Action != "" {
		args = append(args, "-a", target.Action)
	}
	for _, category := range target.Categories {
		args = append(args, "-c", category)
	}
	if target.DataURI != "" {
		args = append(args, "-d", target.DataURI)
	}
	args = append(args, "-p", packageName)
	return args
}

func hasPerfIntentCriteria(target PerfLaunchTarget) bool {
	return target.Action != "" || len(target.Categories) > 0 || target.DataURI != ""
}

type packageComponentRanker struct {
	packageName string
	intentMode  bool
	items       map[string]PackageComponentCandidate
}

func newPackageComponentRanker(packageName string, intentMode bool) *packageComponentRanker {
	return &packageComponentRanker{
		packageName: packageName,
		intentMode:  intentMode,
		items:       make(map[string]PackageComponentCandidate),
	}
}

func (r *packageComponentRanker) add(component string, score int, reason string) {
	r.addGrouped(component, score, reason, "other")
}

func (r *packageComponentRanker) addGrouped(component string, score int, reason, group string) {
	r.merge(PackageComponentCandidate{
		Component:  component,
		Reason:     reason,
		Score:      score,
		Group:      group,
		Launchable: group == "intent" || group == "external",
	}, true)
}

func (r *packageComponentRanker) merge(candidate PackageComponentCandidate, addNamePreference bool) {
	component := strings.Trim(candidate.Component, " \t\r\n,;)")
	if validatePerfComponent(component) != nil || !strings.HasPrefix(component, r.packageName+"/") {
		return
	}
	candidate.Component = component
	if candidate.Group == "" {
		candidate.Group = "other"
	}
	if addNamePreference {
		candidate.Score += componentNamePreference(component, r.intentMode)
	}

	identity := componentIdentity(component, r.packageName)
	current, exists := r.items[identity]
	if !exists {
		r.items[identity] = candidate
		return
	}

	result := current
	if candidate.Score > current.Score {
		result.Component = candidate.Component
		result.Reason = candidate.Reason
		result.Score = candidate.Score
		result.Group = candidate.Group
		result.Launchable = candidate.Launchable
	}
	if candidate.Manifest {
		result.Manifest = true
		result.Exported = candidate.Exported
		result.ExportedKnown = candidate.ExportedKnown
		result.ExportedDeclared = candidate.ExportedDeclared
		result.Enabled = candidate.Enabled
		result.EnabledKnown = candidate.EnabledKnown
		result.EnabledDeclared = candidate.EnabledDeclared
		result.ActivityAlias = candidate.ActivityAlias
		result.TargetActivity = candidate.TargetActivity
		result.SourceAPK = candidate.SourceAPK
		result.IntentFilters = candidate.IntentFilters
		result.Launchable = candidate.Launchable
		if !candidate.Launchable {
			result.Reason = candidate.Reason
			result.Group = candidate.Group
		} else if result.Group == "other" {
			result.Group = candidate.Group
		}
	}
	r.items[identity] = result
}

func (r *packageComponentRanker) ranked() []PackageComponentCandidate {
	result := make([]PackageComponentCandidate, 0, len(r.items))
	for _, candidate := range r.items {
		result = append(result, candidate)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Score != result[j].Score {
			return result[i].Score > result[j].Score
		}
		return result[i].Component < result[j].Component
	})
	return result
}

func componentIdentity(component, packageName string) string {
	component = strings.TrimSpace(component)
	parts := strings.SplitN(component, "/", 2)
	if len(parts) != 2 {
		return component
	}
	className := strings.TrimSpace(parts[1])
	switch {
	case strings.HasPrefix(className, "."):
		className = packageName + className
	case !strings.Contains(className, "."):
		className = packageName + "." + className
	}
	return parts[0] + "/" + className
}

func componentNamePreference(component string, intentMode bool) int {
	lower := strings.ToLower(component[strings.LastIndex(component, "/")+1:])
	score := 0
	if intentMode {
		for _, keyword := range []string{"deeplink", "deep_link", "router", "scheme", "dispatch", "intent"} {
			if strings.Contains(lower, keyword) {
				score += 80
				break
			}
		}
	}
	for _, preference := range []struct {
		keyword string
		score   int
	}{
		{keyword: "splash", score: 45},
		{keyword: "launcher", score: 40},
		{keyword: "main", score: 35},
		{keyword: "home", score: 25},
		{keyword: "entry", score: 20},
		{keyword: "start", score: 15},
	} {
		if strings.Contains(lower, preference.keyword) {
			score += preference.score
			break
		}
	}
	return score
}

func validatePerfComponent(component string) error {
	component = strings.TrimSpace(component)
	slash := strings.Index(component, "/")
	if component == "" || slash <= 0 {
		return fmt.Errorf("请输入完整的 Component 名称（包名/Activity名）")
	}
	if slash == len(component)-1 {
		return fmt.Errorf("请输入完整的 Component 名称（包名/Activity名），当前缺少 Activity")
	}
	if !perfIntentIdentifierPattern.MatchString(component[:slash]) || !perfIntentIdentifierPattern.MatchString(component[slash+1:]) {
		return fmt.Errorf("Component 包名或 Activity 名称含有无效字符")
	}
	return nil
}

func normalizePerfLaunchTarget(target PerfLaunchTarget) (PerfLaunchTarget, error) {
	target.Component = strings.TrimSpace(target.Component)
	if err := validatePerfComponent(target.Component); err != nil {
		return PerfLaunchTarget{}, err
	}
	return normalizePerfIntentTarget(target)
}

func normalizePerfIntentTarget(target PerfLaunchTarget) (PerfLaunchTarget, error) {
	target.Component = strings.TrimSpace(target.Component)
	target.Action = strings.TrimSpace(target.Action)
	target.DataURI = strings.TrimSpace(target.DataURI)
	if target.Action != "" && !perfIntentIdentifierPattern.MatchString(target.Action) {
		return PerfLaunchTarget{}, fmt.Errorf("Intent Action 格式无效，例如 android.intent.action.VIEW")
	}

	categories := make([]string, 0, len(target.Categories))
	seen := make(map[string]struct{}, len(target.Categories))
	for _, raw := range target.Categories {
		category := strings.TrimSpace(raw)
		if category == "" {
			continue
		}
		if !perfIntentIdentifierPattern.MatchString(category) {
			return PerfLaunchTarget{}, fmt.Errorf("Intent Category 格式无效: %s", category)
		}
		if _, exists := seen[category]; exists {
			continue
		}
		seen[category] = struct{}{}
		categories = append(categories, category)
	}
	if len(categories) > 16 {
		return PerfLaunchTarget{}, fmt.Errorf("Intent Category 最多支持 16 项")
	}
	target.Categories = categories

	if target.DataURI != "" {
		if strings.IndexFunc(target.DataURI, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return PerfLaunchTarget{}, fmt.Errorf("Intent Data URI 不能包含控制字符")
		}
		parsed, err := url.Parse(target.DataURI)
		if err != nil || parsed.Scheme == "" {
			return PerfLaunchTarget{}, fmt.Errorf("Intent Data URI 格式无效，例如 aiquestion://open_page")
		}
	}
	return target, nil
}

func perfLaunchArgs(target PerfLaunchTarget) []string {
	args := []string{"shell", "am", "start", "-W", "-n", target.Component}
	if target.Action != "" {
		args = append(args, "-a", target.Action)
	}
	for _, category := range target.Categories {
		args = append(args, "-c", category)
	}
	if target.DataURI != "" {
		args = append(args, "-d", target.DataURI)
	}
	return args
}

func perfLaunchCommandText(serial string, target PerfLaunchTarget) string {
	args := append([]string{"adb", "-s", strings.TrimSpace(serial)}, adb.ShellArgs(perfLaunchArgs(target)[1:]...)...)
	parts := make([]string, 0, len(args))
	for index, arg := range args {
		alwaysQuote := index > 0 && args[index-1] == "-d"
		parts = append(parts, quotePerfCommandArg(arg, alwaysQuote))
	}
	return strings.Join(parts, " ")
}

func quotePerfCommandArg(value string, always bool) string {
	if !always && value != "" && !strings.ContainsAny(value, " \t\r\n\"'&|<>^") {
		return value
	}
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func newPerfLaunchCommand(serial string, target PerfLaunchTarget) *exec.Cmd {
	args := append([]string{"-s", serial}, adb.ShellArgs(perfLaunchArgs(target)[1:]...)...)
	return adb.Command(args...)
}

func newPerfLaunchCommandContext(ctx context.Context, serial string, target PerfLaunchTarget) *exec.Cmd {
	args := append([]string{"-s", serial}, adb.ShellArgs(perfLaunchArgs(target)[1:]...)...)
	cmd := adb.CommandContext(ctx, args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// VerifyPackageLaunch executes the configured public entry and reports the
// foreground Activity reached after the app has settled.
func (a *App) VerifyPackageLaunch(serial string, target PerfLaunchTarget, opts PackageLaunchVerificationOptions) PackageLaunchVerificationResult {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return PackageLaunchVerificationResult{Success: false, Message: "请先选择设备"}
	}
	normalized, err := normalizePerfLaunchTarget(target)
	if err != nil {
		return PackageLaunchVerificationResult{Success: false, Message: err.Error()}
	}
	release, err := a.acquireDeviceTasks([]string{serial}, "验证启动入口")
	if err != nil {
		return PackageLaunchVerificationResult{Message: err.Error()}
	}
	defer release()
	packageName := strings.SplitN(normalized.Component, "/", 2)[0]
	result := PackageLaunchVerificationResult{
		LaunchComponent: normalized.Component,
		LaunchCommand:   perfLaunchCommandText(serial, normalized),
	}

	if opts.ForceStop {
		forceOutput, forceErr := runManifestADB(20*time.Second, "-s", serial, "shell", "am", "force-stop", packageName)
		if forceErr != nil {
			result.Message = "验证前 force-stop 失败: " + adbFailureText(forceOutput, forceErr)
			result.Output = strings.TrimSpace(forceOutput)
			return result
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	launchArgs := append([]string{"-s", serial}, adb.ShellArgs(perfLaunchArgs(normalized)[1:]...)...)
	cmd := adb.CommandContext(ctx, launchArgs...)
	hideConsoleWindow(cmd)
	launchOutput, launchErr := cmd.CombinedOutput()
	result.Output = strings.TrimSpace(string(launchOutput))
	if launchErr != nil {
		if ctx.Err() == context.DeadlineExceeded {
			result.Message = "启动入口验证超时"
		} else {
			result.Message = "启动入口验证失败: " + adbFailureText(string(launchOutput), launchErr)
		}
		return result
	}

	waitMilliseconds := opts.WaitMilliseconds
	if waitMilliseconds <= 0 {
		waitMilliseconds = 1500
	}
	waitMilliseconds = max(300, min(waitMilliseconds, 10000))
	time.Sleep(time.Duration(waitMilliseconds) * time.Millisecond)

	finalActivity, evidence, queryErrors := readForegroundActivity(serial, packageName)
	result.FinalActivity = finalActivity
	result.Evidence = evidence
	if evidence != "" {
		result.Output = strings.TrimSpace(result.Output + "\n\n前台窗口证据:\n" + evidence)
	}
	if finalActivity == "" {
		result.Message = "启动命令已执行，但未读取到最终前台 Activity"
		if len(queryErrors) > 0 {
			result.Message += "：" + strings.Join(queryErrors, "；")
		}
		return result
	}

	result.Success = true
	result.SamePackage = strings.HasPrefix(finalActivity, packageName+"/")
	result.Message = fmt.Sprintf("启动入口 %s → 最终页面 %s", normalized.Component, finalActivity)
	if !result.SamePackage {
		result.Message += "（最终页面不属于目标包，请检查跳转或弹窗）"
	}
	return result
}

func readForegroundActivity(serial, packageName string) (string, string, []string) {
	queries := [][]string{
		{"-s", serial, "shell", "dumpsys", "activity", "activities"},
		{"-s", serial, "shell", "dumpsys", "window", "windows"},
		{"-s", serial, "shell", "dumpsys", "window"},
	}
	errors := make([]string, 0)
	for _, args := range queries {
		output, err := runManifestADB(20*time.Second, args...)
		if component, evidence := parseForegroundActivity(output, packageName); component != "" {
			return component, evidence, errors
		}
		if err != nil {
			errors = append(errors, adbFailureText(output, err))
		}
	}
	return "", "", errors
}

func parseForegroundActivity(output, packageName string) (string, string) {
	markers := []string{
		"mResumedActivity",
		"topResumedActivity",
		"ResumedActivity",
		"mCurrentFocus",
		"mFocusedApp",
	}
	componentPattern := regexp.MustCompile(`[A-Za-z0-9_.$]+/[A-Za-z0-9_.$]+`)
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	// Prefer the target package across every focus marker before falling back to
	// another package. Multi-display devices can report several resumed windows.
	for _, marker := range markers {
		for _, line := range lines {
			if !strings.Contains(line, marker) {
				continue
			}
			matches := componentPattern.FindAllString(line, -1)
			for _, component := range matches {
				if strings.HasPrefix(component, packageName+"/") {
					return component, strings.TrimSpace(line)
				}
			}
		}
	}
	for _, marker := range markers {
		for _, line := range lines {
			if !strings.Contains(line, marker) {
				continue
			}
			matches := componentPattern.FindAllString(line, -1)
			if len(matches) > 0 {
				return matches[len(matches)-1], strings.TrimSpace(line)
			}
		}
	}
	return "", ""
}

func parseComponentQueryOutput(output, packageName string) []string {
	packageName = strings.TrimSpace(packageName)
	if strings.TrimSpace(output) == "" || packageName == "" {
		return nil
	}
	componentRe := regexp.MustCompile(regexp.QuoteMeta(packageName) + `/[A-Za-z0-9_.$]+`)
	seen := make(map[string]struct{})
	components := make([]string, 0)
	for _, component := range componentRe.FindAllString(output, -1) {
		if _, exists := seen[component]; exists {
			continue
		}
		seen[component] = struct{}{}
		components = append(components, component)
	}
	return components
}

func parsePackageComponents(output, packageName string) []string {
	packageName = strings.TrimSpace(packageName)
	if strings.TrimSpace(output) == "" || packageName == "" {
		return nil
	}

	seen := map[string]bool{}
	add := func(component string) {
		component = strings.Trim(component, " \t\r\n,;)")
		if validatePerfComponent(component) != nil {
			return
		}
		if !strings.HasPrefix(component, packageName+"/") {
			return
		}
		seen[component] = true
	}

	componentRe := regexp.MustCompile(regexp.QuoteMeta(packageName) + `/[A-Za-z0-9_.$]+`)
	activityClassRe := regexp.MustCompile(regexp.QuoteMeta(packageName) + `\.[A-Za-z0-9_.$]+`)
	for _, match := range componentRe.FindAllString(output, -1) {
		className := match[strings.LastIndex(match, "/")+1:]
		if strings.HasSuffix(className, "Activity") {
			add(match)
		}
	}

	inActivityResolver := false
	inDeclaredActivities := false
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(line)
		switch {
		case strings.Contains(line, "Activity Resolver Table"):
			inActivityResolver = true
			inDeclaredActivities = false
			continue
		case strings.Contains(line, "Receiver Resolver Table") ||
			strings.Contains(line, "Service Resolver Table") ||
			strings.Contains(line, "Provider Resolver Table") ||
			strings.HasPrefix(trimmed, "Permissions:"):
			inActivityResolver = false
		case trimmed == "Activities:":
			inDeclaredActivities = true
			inActivityResolver = false
			continue
		case strings.HasPrefix(trimmed, "Receivers:") ||
			strings.HasPrefix(trimmed, "Services:") ||
			strings.HasPrefix(trimmed, "Providers:") ||
			strings.HasPrefix(trimmed, "Instrumentation:"):
			inDeclaredActivities = false
		}

		activityContext := inActivityResolver ||
			inDeclaredActivities ||
			strings.Contains(line, "Activity{") ||
			strings.Contains(line, "realActivity=") ||
			strings.Contains(line, "cmp="+packageName+"/")
		if !activityContext {
			continue
		}

		for _, match := range componentRe.FindAllString(line, -1) {
			add(match)
		}
		if strings.Contains(lower, "activ") {
			for _, match := range activityClassRe.FindAllString(line, -1) {
				add(packageName + "/" + match)
			}
		}
	}

	components := make([]string, 0, len(seen))
	for component := range seen {
		components = append(components, component)
	}
	sort.Strings(components)
	return components
}

func prependComponent(components []string, component string) []string {
	component = strings.TrimSpace(component)
	if component == "" {
		return components
	}
	result := []string{component}
	for _, item := range components {
		if item != component {
			result = append(result, item)
		}
	}
	return result
}

// PerfPrepColdStart 冷启动准备：force-stop + pm clear
func (a *App) PerfPrepColdStart(serial, packageName string) AdbResult {
	release, err := a.acquireDeviceTasks([]string{serial}, "准备冷启动")
	if err != nil {
		return AdbResult{Message: err.Error()}
	}
	defer release()
	// force-stop
	cmd1 := adb.Command("-s", serial, "shell", "am", "force-stop", packageName)
	hideConsoleWindow(cmd1)
	if out, err := cmd1.CombinedOutput(); err != nil {
		return AdbResult{Success: false, Message: fmt.Sprintf("force-stop 失败: %s %v", string(out), err)}
	}

	// pm clear
	cmd2 := adb.Command("-s", serial, "shell", "pm", "clear", packageName)
	hideConsoleWindow(cmd2)
	if out, err := cmd2.CombinedOutput(); err != nil {
		return AdbResult{Success: false, Message: fmt.Sprintf("pm clear 失败: %s %v", string(out), err)}
	}

	return AdbResult{Success: true, Message: "force-stop 和 pm clear 完成"}
}

// PerfForceStopAll 停止所有第三方应用（包括前台正在运行的）
func (a *App) PerfForceStopAll(serial string) AdbResult {
	release, err := a.acquireDeviceTasks([]string{serial}, "停止第三方应用")
	if err != nil {
		return AdbResult{Message: err.Error()}
	}
	defer release()
	// 获取所有第三方包并逐个 force-stop
	listCmd := adb.Command("-s", serial, "shell", "pm", "list", "packages", "-3")
	hideConsoleWindow(listCmd)
	listOutput, err := listCmd.Output()
	if err != nil {
		// 回退方案
		cmd2 := adb.Command("-s", serial, "shell", "am", "kill-all")
		hideConsoleWindow(cmd2)
		cmd2.CombinedOutput()
		return AdbResult{Success: true, Message: "已执行 am kill-all（获取第三方包列表失败）"}
	}

	stopped := 0
	lines := strings.Split(string(listOutput), "\n")
	for _, line := range lines {
		pkg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "package:"))
		if pkg == "" {
			continue
		}
		stopCmd := adb.Command("-s", serial, "shell", "am", "force-stop", pkg)
		hideConsoleWindow(stopCmd)
		stopCmd.Run()
		stopped++
	}

	return AdbResult{Success: true, Message: fmt.Sprintf("已 force-stop %d 个第三方应用", stopped)}
}

// PerfGoHome 模拟按两次返回键回到首页
func (a *App) PerfGoHome(serial string) AdbResult {
	release, err := a.acquireDeviceTasks([]string{serial}, "执行返回操作")
	if err != nil {
		return AdbResult{Message: err.Error()}
	}
	defer release()
	// 按两次返回键
	for i := 0; i < 2; i++ {
		cmd := adb.Command("-s", serial, "shell", "input", "keyevent", "KEYCODE_BACK")
		hideConsoleWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return AdbResult{Success: false, Message: fmt.Sprintf("第%d次返回键失败: %s %v", i+1, string(out), err)}
		}
		if i == 0 {
			time.Sleep(300 * time.Millisecond)
		}
	}
	return AdbResult{Success: true, Message: "已按两次返回键"}
}

// PerfControlCommands 应用控制命令选项。
type PerfControlCommands struct {
	ForceStop bool `json:"forceStop"`
	ClearData bool `json:"clearData"`
	Back      bool `json:"back"`
}

// PerfRunControlCommands 按选择顺序执行应用控制命令。
func (a *App) PerfRunControlCommands(serial, packageName string, opts PerfControlCommands) AdbResult {
	serial = strings.TrimSpace(serial)
	packageName = strings.TrimSpace(packageName)
	if serial == "" {
		return AdbResult{Success: false, Message: "请先选择设备"}
	}
	if (opts.ForceStop || opts.ClearData) && packageName == "" {
		return AdbResult{Success: false, Message: "请选择应用包名"}
	}
	if !opts.ForceStop && !opts.ClearData && !opts.Back {
		return AdbResult{Success: false, Message: "请至少选择一个命令"}
	}
	release, err := a.acquireDeviceTasks([]string{serial}, "执行应用控制")
	if err != nil {
		return AdbResult{Message: err.Error()}
	}
	defer release()

	var messages []string
	if opts.ForceStop {
		cmd := adb.Command("-s", serial, "shell", "am", "force-stop", packageName)
		hideConsoleWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return AdbResult{Success: false, Message: fmt.Sprintf("force-stop 失败: %s %v", string(out), err)}
		}
		messages = append(messages, fmt.Sprintf("force-stop %s 完成", packageName))
	}
	if opts.ClearData {
		cmd := adb.Command("-s", serial, "shell", "pm", "clear", packageName)
		hideConsoleWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return AdbResult{Success: false, Message: fmt.Sprintf("pm clear 失败: %s %v", string(out), err)}
		}
		messages = append(messages, fmt.Sprintf("pm clear %s 完成", packageName))
	}
	if opts.Back {
		for i := 0; i < 2; i++ {
			cmd := adb.Command("-s", serial, "shell", "input", "keyevent", "KEYCODE_BACK")
			hideConsoleWindow(cmd)
			if out, err := cmd.CombinedOutput(); err != nil {
				return AdbResult{Success: false, Message: fmt.Sprintf("back 第%d次失败: %s %v", i+1, string(out), err)}
			}
			if i == 0 {
				time.Sleep(300 * time.Millisecond)
			}
		}
		messages = append(messages, "back 完成")
	}

	return AdbResult{Success: true, Message: strings.Join(messages, "；")}
}

// PerfLaunchResult 性能启动结果
type PerfLaunchResult struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	Output        string `json:"output"`
	Timestamp     string `json:"timestamp"` // 启动命令发出时的精确时间
	ThisTimeMS    int    `json:"thisTimeMs"`
	TotalTimeMS   int    `json:"totalTimeMs"`
	WaitTimeMS    int    `json:"waitTimeMs"`
	ResultDir     string `json:"resultDir"`
	LaunchCommand string `json:"launchCommand"`
}

type PackageComponentsResult struct {
	Success               bool                        `json:"success"`
	Message               string                      `json:"message"`
	Components            []string                    `json:"components"`
	Candidates            []PackageComponentCandidate `json:"candidates"`
	Launcher              string                      `json:"launcher"`
	Recommended           string                      `json:"recommended"`
	DeepScanned           bool                        `json:"deepScanned"`
	CacheHit              bool                        `json:"cacheHit"`
	VersionCode           string                      `json:"versionCode"`
	ManifestActivityCount int                         `json:"manifestActivityCount"`
	APKCount              int                         `json:"apkCount"`
	Warnings              []string                    `json:"warnings"`
}

type PackageComponentCandidate struct {
	Component        string                `json:"component"`
	Reason           string                `json:"reason"`
	Score            int                   `json:"score"`
	Group            string                `json:"group"`
	Manifest         bool                  `json:"manifest"`
	Exported         bool                  `json:"exported"`
	ExportedKnown    bool                  `json:"exportedKnown"`
	ExportedDeclared bool                  `json:"exportedDeclared"`
	Enabled          bool                  `json:"enabled"`
	EnabledKnown     bool                  `json:"enabledKnown"`
	EnabledDeclared  bool                  `json:"enabledDeclared"`
	Launchable       bool                  `json:"launchable"`
	ActivityAlias    bool                  `json:"activityAlias"`
	TargetActivity   string                `json:"targetActivity"`
	SourceAPK        string                `json:"sourceApk"`
	IntentFilters    []PackageIntentFilter `json:"intentFilters"`
}

type PackageIntentFilter struct {
	Actions    []string `json:"actions"`
	Categories []string `json:"categories"`
	Data       []string `json:"data"`
}

// PerfLaunchTarget describes an explicit Activity launch and optional Intent data.
type PerfLaunchTarget struct {
	Component  string   `json:"component"`
	Action     string   `json:"action"`
	Categories []string `json:"categories"`
	DataURI    string   `json:"dataUri"`
}

type PackageLaunchVerificationOptions struct {
	ForceStop        bool `json:"forceStop"`
	WaitMilliseconds int  `json:"waitMilliseconds"`
}

type PackageLaunchVerificationResult struct {
	Success         bool   `json:"success"`
	Message         string `json:"message"`
	LaunchComponent string `json:"launchComponent"`
	FinalActivity   string `json:"finalActivity"`
	LaunchCommand   string `json:"launchCommand"`
	Output          string `json:"output"`
	Evidence        string `json:"evidence"`
	SamePackage     bool   `json:"samePackage"`
}

// PerfettoOptions 启动时间测试的 Perfetto 采集配置。
type PerfettoOptions struct {
	Enabled            bool `json:"enabled"`
	MaxDurationSeconds int  `json:"maxDurationSeconds"`
	BufferSizeMB       int  `json:"bufferSizeMB"`
	ForceStop          bool `json:"forceStop"`
}

type PerfBatchOptions struct {
	Count                    int             `json:"count"`
	IntervalSeconds          int             `json:"intervalSeconds"`
	PostLaunchCaptureSeconds int             `json:"postLaunchCaptureSeconds"`
	ClearData                bool            `json:"clearData"`
	ForceStop                bool            `json:"forceStop"`
	Perfetto                 PerfettoOptions `json:"perfetto"`
}

type PerfBatchResult struct {
	Success     bool                    `json:"success"`
	Canceled    bool                    `json:"canceled,omitempty"`
	Message     string                  `json:"message"`
	ResultDir   string                  `json:"resultDir"`
	Runs        []perfetto.LaunchResult `json:"runs"`
	Count       int                     `json:"count"`
	Successes   int                     `json:"successes"`
	MeanTotalMS float64                 `json:"meanTotalMs"`
	StdTotalMS  float64                 `json:"stdTotalMs"`
	MinTotalMS  int                     `json:"minTotalMs"`
	MaxTotalMS  int                     `json:"maxTotalMs"`
}

// PerfBatchProgressEvent 批量冷启动测试每轮进度与单轮结果事件。
type PerfBatchProgressEvent struct {
	Stage   string                 `json:"stage"`
	Round   int                    `json:"round"`
	Total   int                    `json:"total"`
	Message string                 `json:"message"`
	Run     *perfetto.LaunchResult `json:"run,omitempty"`
}

type PerfAggregateReportResult struct {
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	ReportFile string `json:"reportFile"`
	ResultDir  string `json:"resultDir"`
}

// OverallPerformanceRequest configures a foreground-only, multi-device performance run.
type OverallPerformanceRequest struct {
	Package            string                 `json:"package"`
	Devices            []string               `json:"devices"`
	Scenarios          []performance.Scenario `json:"scenarios"`
	Rounds             int                    `json:"rounds"`
	SettleMilliseconds int                    `json:"settleMilliseconds"`
	Thresholds         performance.Thresholds `json:"thresholds"`
	IncludeStartup     bool                   `json:"includeStartup"`
	StartupResultDirs  []string               `json:"startupResultDirs"`
}

type perfReportMetrics struct {
	includeTotal  bool
	includeManual bool
}

// PerfettoStartResult 启动计时结果。
type PerfettoStartResult struct {
	Success       bool                      `json:"success"`
	Message       string                    `json:"message"`
	Output        string                    `json:"output"`
	Timestamp     string                    `json:"timestamp"`
	ThisTimeMS    int                       `json:"thisTimeMs"`
	TotalTimeMS   int                       `json:"totalTimeMs"`
	WaitTimeMS    int                       `json:"waitTimeMs"`
	ResultDir     string                    `json:"resultDir"`
	TraceEnabled  bool                      `json:"traceEnabled"`
	LaunchCommand string                    `json:"launchCommand"`
	Capability    perfetto.CapabilityResult `json:"capability"`
}

// PerfettoStopResult 停止计时结果。
type PerfettoStopResult struct {
	Run             *perfetto.LaunchResult    `json:"run,omitempty"`
	Success         bool                      `json:"success"`
	Message         string                    `json:"message"`
	TraceFile       string                    `json:"traceFile"`
	LogcatFile      string                    `json:"logcatFile"`
	ReportFile      string                    `json:"reportFile"`
	TimelineFile    string                    `json:"timelineFile"`
	TraceSizeBytes  int64                     `json:"traceSizeBytes"`
	TraceAnalyzable bool                      `json:"traceAnalyzable"`
	TraceWarning    string                    `json:"traceWarning"`
	ResultDir       string                    `json:"resultDir"`
	Reason          string                    `json:"reason"`
	Capability      perfetto.CapabilityResult `json:"capability"`
}

const (
	perfForceStopTimeout  = 15 * time.Second
	perfClearDataTimeout  = 20 * time.Second
	perfSingleLaunchWait  = 60 * time.Second
	perfQuickLaunchWait   = 30 * time.Second
)

var perfBatchLaunchTimeout = 30 * time.Second

func (a *App) isManualRecordingDevice(serial string) bool {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return false
	}
	a.cmdMu.Lock()
	defer a.cmdMu.Unlock()
	return a.manualRecorder != nil && strings.EqualFold(strings.TrimSpace(a.manualRecordSerial), serial)
}

func (a *App) emitPerfBatchProgress(event PerfBatchProgressEvent) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "perf-batch-progress", event)
	}
}

func runPerfADBShellCommand(ctx context.Context, timeout time.Duration, serial string, shellArgs ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := append([]string{"-s", serial}, adb.ShellArgs(shellArgs...)...)
	cmd := adb.CommandContext(cmdCtx, args...)
	hideConsoleWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return string(output), ctx.Err()
		}
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return string(output), fmt.Errorf("命令执行超时（%s）: %w", timeout, context.DeadlineExceeded)
		}
	}
	return string(output), err
}

func perfSleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx == nil || ctx.Err() == nil
	}
	if ctx == nil {
		time.Sleep(d)
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// CancelPerfLaunchBatch 取消正在运行的批量冷启动测试。
func (a *App) CancelPerfLaunchBatch() bool {
	a.cmdMu.Lock()
	cancel := a.perfBatchCancel
	a.cmdMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// PerfLaunchActivity 启动 Activity 并返回 am start -W 的输出
func (a *App) PerfLaunchActivity(serial, component string) PerfLaunchResult {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return PerfLaunchResult{Success: false, Message: "请先选择设备"}
	}
	target, err := normalizePerfLaunchTarget(PerfLaunchTarget{Component: component})
	if err != nil {
		return PerfLaunchResult{Success: false, Message: err.Error()}
	}
	launchCommand := perfLaunchCommandText(serial, target)

	// 记录启动命令发出的精确时间
	startTime := time.Now()
	timestamp := startTime.Format("2006-01-02 15:04:05.000")

	launchCtx, cancel := context.WithTimeout(context.Background(), perfQuickLaunchWait)
	defer cancel()
	cmd := newPerfLaunchCommandContext(launchCtx, serial, target)
	hideConsoleWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		msg := fmt.Sprintf("启动失败: %v", err)
		if errors.Is(launchCtx.Err(), context.DeadlineExceeded) {
			msg = fmt.Sprintf("启动等待超时（%s）", perfQuickLaunchWait)
		}
		return PerfLaunchResult{
			Success:       false,
			Message:       msg,
			Output:        string(output),
			Timestamp:     timestamp,
			LaunchCommand: launchCommand,
		}
	}
	thisTime, totalTime, waitTime := perfetto.ParseAmStartOutput(string(output))

	return PerfLaunchResult{
		Success:       true,
		Message:       "启动成功",
		Output:        string(output),
		Timestamp:     timestamp,
		ThisTimeMS:    thisTime,
		TotalTimeMS:   totalTime,
		WaitTimeMS:    waitTime,
		LaunchCommand: launchCommand,
	}
}

func (a *App) PerfRunLaunchBatch(serial string, target PerfLaunchTarget, opts PerfBatchOptions) PerfBatchResult {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return PerfBatchResult{Success: false, Message: "请先选择设备"}
	}
	target, err := normalizePerfLaunchTarget(target)
	if err != nil {
		return PerfBatchResult{Success: false, Message: err.Error()}
	}

	if opts.Count <= 0 {
		opts.Count = 5
	}
	if opts.Count > 50 {
		opts.Count = 50
	}
	if opts.IntervalSeconds < 0 {
		opts.IntervalSeconds = 0
	}
	if opts.PostLaunchCaptureSeconds <= 0 {
		opts.PostLaunchCaptureSeconds = 5
	}
	if opts.PostLaunchCaptureSeconds > 60 {
		opts.PostLaunchCaptureSeconds = 60
	}

	release, err := a.beginStartupTask(serial, "批量启动测试")
	if err != nil {
		return PerfBatchResult{Message: err.Error()}
	}
	defer release()

	batchCtx, cancel := context.WithCancel(context.Background())
	a.cmdMu.Lock()
	a.perfBatchCancel = cancel
	a.cmdMu.Unlock()
	defer func() {
		cancel()
		a.cmdMu.Lock()
		a.perfBatchCancel = nil
		a.cmdMu.Unlock()
	}()

	batchDir := filepath.Join(a.resolvedOutputDir(), "perf", "batch-"+time.Now().Format("20060102-150405")+"-"+fmt.Sprint(time.Now().UnixNano()))
	if err := os.MkdirAll(batchDir, 0755); err != nil {
		return PerfBatchResult{Success: false, Message: fmt.Sprintf("创建批量结果目录失败: %v", err)}
	}

	packageName := perfetto.PackageNameFromComponent(target.Component)
	result := PerfBatchResult{
		Success:   true,
		Message:   "批量启动测试完成",
		ResultDir: batchDir,
		Count:     opts.Count,
		Runs:      make([]perfetto.LaunchResult, 0, opts.Count),
	}

	if a.isManualRecordingDevice(serial) {
		a.emitPerfBatchProgress(PerfBatchProgressEvent{
			Stage:   "info",
			Total:   opts.Count,
			Message: "检测到当前设备正在录屏，已自动启用录屏兼容模式（跳过 logcat -c 改用增量采集，并开启单轮超时保护）",
		})
	}

	for i := 1; i <= opts.Count; i++ {
		if batchCtx.Err() != nil {
			result.Canceled = true
			break
		}
		a.emitPerfBatchProgress(PerfBatchProgressEvent{
			Stage:   "round_start",
			Round:   i,
			Total:   opts.Count,
			Message: fmt.Sprintf("第 %d/%d 轮：准备环境并执行冷启动...", i, opts.Count),
		})
		runDir := filepath.Join(batchDir, fmt.Sprintf("run-%02d", i))
		run, canceled := a.runLaunchBatchOnce(batchCtx, serial, target, packageName, runDir, opts, i)
		if canceled {
			result.Canceled = true
			break
		}
		result.Runs = append(result.Runs, run)
		if run.Success {
			result.Successes++
		}
		runCopy := run
		a.emitPerfBatchProgress(PerfBatchProgressEvent{
			Stage:   "round_done",
			Round:   i,
			Total:   opts.Count,
			Message: run.Message,
			Run:     &runCopy,
		})
		if i < opts.Count && opts.IntervalSeconds > 0 {
			if !perfSleepContext(batchCtx, time.Duration(opts.IntervalSeconds)*time.Second) {
				result.Canceled = true
				break
			}
		}
	}

	fillBatchStats(&result)
	if result.Canceled {
		result.Success = false
		result.Message = fmt.Sprintf("批量启动测试已停止（已完成 %d/%d 轮，成功 %d 轮）", len(result.Runs), opts.Count, result.Successes)
	} else {
		result.Success = len(result.Runs) > 0 && result.Successes == len(result.Runs)
		if !result.Success {
			result.Message = fmt.Sprintf("批量启动测试完成，%d/%d 成功", result.Successes, len(result.Runs))
		}
	}
	_ = saveJSON(filepath.Join(batchDir, "summary.json"), result)
	return result
}

func (a *App) runLaunchBatchOnce(ctx context.Context, serial string, target PerfLaunchTarget, packageName, resultDir string, opts PerfBatchOptions, index int) (perfetto.LaunchResult, bool) {
	_ = os.MkdirAll(resultDir, 0755)
	startTime := time.Now()
	result := perfetto.LaunchResult{
		Success:          false,
		Serial:           serial,
		Component:        target.Component,
		PackageName:      packageName,
		LaunchAction:     target.Action,
		LaunchCategories: append([]string(nil), target.Categories...),
		LaunchDataURI:    target.DataURI,
		LaunchCommand:    perfLaunchCommandText(serial, target),
		ForceStopBefore:  opts.ForceStop || opts.ClearData,
		ClearDataBefore:  opts.ClearData,
		ResultDir:        resultDir,
		Timestamp:        startTime.Format("2006-01-02 15:04:05.000"),
		Message:          fmt.Sprintf("第 %d 轮启动测试", index),
	}

	var prep strings.Builder
	if opts.ForceStop || opts.ClearData {
		out, err := runPerfADBShellCommand(ctx, perfForceStopTimeout, serial, "am", "force-stop", packageName)
		fmt.Fprintf(&prep, "$ am force-stop %s\n%s\n", packageName, out)
		if err != nil {
			fmt.Fprintf(&prep, "force-stop error: %v\n", err)
			if ctx.Err() != nil {
				_ = os.WriteFile(filepath.Join(resultDir, "prep.txt"), []byte(prep.String()), 0644)
				return result, true
			}
		}
	}
	if opts.ClearData {
		out, err := runPerfADBShellCommand(ctx, perfClearDataTimeout, serial, "pm", "clear", packageName)
		fmt.Fprintf(&prep, "$ pm clear %s\n%s\n", packageName, out)
		if err != nil {
			fmt.Fprintf(&prep, "pm clear error: %v\n", err)
			if ctx.Err() != nil {
				_ = os.WriteFile(filepath.Join(resultDir, "prep.txt"), []byte(prep.String()), 0644)
				return result, true
			}
		}
	}
	if prep.Len() > 0 {
		_ = os.WriteFile(filepath.Join(resultDir, "prep.txt"), []byte(prep.String()), 0644)
	}

	recordingActive := a.isManualRecordingDevice(serial)
	logcatSession, logcatErr := perfetto.StartLogcatContext(ctx, serial, resultDir, perfetto.StartLogcatOptions{
		SkipClear: recordingActive,
	})
	if ctx.Err() != nil {
		if logcatSession != nil {
			_ = logcatSession.Stop()
		}
		return result, true
	}
	if logcatErr == nil {
		result.LogcatFile = logcatSession.LogFile
	} else {
		result.Message = fmt.Sprintf("启动 logcat 失败: %v", logcatErr)
	}

	var session *perfetto.Session
	if opts.Perfetto.Enabled {
		perfOpts := perfetto.NormalizeOptions(perfetto.Options{
			Enabled:            true,
			MaxDurationSeconds: opts.PostLaunchCaptureSeconds + 5,
			BufferSizeMB:       opts.Perfetto.BufferSizeMB,
		})
		var err error
		session, err = perfetto.Start(serial, packageName, resultDir, perfOpts)
		if err != nil {
			result.Capability = perfetto.DetectCapability(serial)
			result.TraceWarning = err.Error()
		} else {
			result.Capability = session.Capability
		}
	}

	if !(opts.ForceStop || opts.ClearData) {
		if running, checked := isPackageRunningBeforeLaunchContext(ctx, serial, packageName); checked && !running {
			result.ProcessNotRunningBefore = true
		}
		if ctx.Err() != nil {
			if logcatSession != nil {
				_ = logcatSession.Stop()
			}
			if session != nil {
				_, _ = session.StopAndPull()
			}
			return result, true
		}
	}

	launchTimeout := perfBatchLaunchTimeout
	if launchTimeout <= 0 {
		launchTimeout = 30 * time.Second
	}
	launchCtx, cancelLaunch := context.WithTimeout(ctx, launchTimeout)
	cmd := newPerfLaunchCommandContext(launchCtx, serial, target)
	hideConsoleWindow(cmd)
	startTime = time.Now()
	result.Timestamp = startTime.Format("2006-01-02 15:04:05.000")
	output, launchErr := cmd.CombinedOutput()
	launchTimedOut := errors.Is(launchCtx.Err(), context.DeadlineExceeded)
	cancelLaunch()

	if ctx.Err() != nil {
		if logcatSession != nil {
			_ = logcatSession.Stop()
		}
		if session != nil {
			_, _ = session.StopAndPull()
		}
		return result, true
	}

	rawOutput := string(output)
	result.RawOutput = rawOutput
	result.ThisTimeMS, result.TotalTimeMS, result.WaitTimeMS = perfetto.ParseAmStartOutput(rawOutput)
	result.LaunchState = perfetto.ParseAmStartLaunchState(rawOutput)
	_ = perfetto.SaveAmStartOutput(resultDir, rawOutput)

	captureWait := time.Duration(opts.PostLaunchCaptureSeconds) * time.Second
	if launchTimedOut && captureWait > 2*time.Second {
		captureWait = 2 * time.Second
	}
	if captureWait > 0 {
		if !perfSleepContext(ctx, captureWait) {
			if logcatSession != nil {
				_ = logcatSession.Stop()
			}
			if session != nil {
				_, _ = session.StopAndPull()
			}
			return result, true
		}
	}
	if logcatSession != nil {
		_ = logcatSession.Stop()
		result.LogcatFile = logcatSession.LogFile
		a.saveLogcatAnalysis(&result)
	}
	if session != nil {
		traceFile, err := session.StopAndPull()
		result.TraceFile = traceFile
		result.TraceSizeBytes = session.TraceSizeBytes
		result.TraceAnalyzable = session.TraceAnalyzable
		result.TraceWarning = session.TraceWarning
		result.Capability = session.Capability
		if err != nil {
			result.TraceWarning = fmt.Sprintf("停止 Perfetto 失败: %v", err)
		}
	}

	if launchErr != nil {
		result.Success = false
		if launchTimedOut {
			if recordingActive || a.isManualRecordingDevice(serial) {
				result.Message = fmt.Sprintf("启动等待超时（%s）：设备正在录屏可能导致 am start -W 阻塞", launchTimeout)
			} else {
				result.Message = fmt.Sprintf("启动等待超时（%s）", launchTimeout)
			}
		} else {
			result.Message = fmt.Sprintf("启动失败: %v", launchErr)
		}
	} else {
		result.Success = true
		result.Message = "启动成功"
	}
	result.StoppedAt = time.Now().Format("2006-01-02 15:04:05.000")
	result.StopReason = "batch"
	result.CaptureDurationMS = time.Since(startTime).Milliseconds()
	_ = perfetto.SaveMetadata(resultDir, result)
	return result, false
}

// isPackageRunningBeforeLaunch 在未勾选 force-stop 时检查目标包名进程是否在运行，用于识别手动清缓存/杀进程后的真实冷启动。
func isPackageRunningBeforeLaunch(serial, packageName string) (running bool, checked bool) {
	return isPackageRunningBeforeLaunchContext(context.Background(), serial, packageName)
}

func isPackageRunningBeforeLaunchContext(parent context.Context, serial, packageName string) (running bool, checked bool) {
	packageName = strings.TrimSpace(packageName)
	if serial == "" || packageName == "" {
		return false, false
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	cmd := adb.CommandContext(ctx, append([]string{"-s", serial}, adb.ShellArgs("pidof", packageName)...)...)
	hideConsoleWindow(cmd)
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return false, false
	}
	trimmed := strings.TrimSpace(string(output))
	if err == nil {
		return trimmed != "", true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && trimmed == "" {
		return false, true
	}
	return false, false
}

// PerfStartLaunchTrace 开始启动计时：可选启动 Perfetto，并执行 am start -W。
func (a *App) PerfStartLaunchTrace(serial string, target PerfLaunchTarget, opts PerfettoOptions) PerfettoStartResult {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return PerfettoStartResult{Success: false, Message: "请先选择设备"}
	}
	target, err := normalizePerfLaunchTarget(target)
	if err != nil {
		return PerfettoStartResult{Success: false, Message: err.Error()}
	}

	release, err := a.beginStartupTask(serial, "启动计时")
	if err != nil {
		return PerfettoStartResult{Message: err.Error()}
	}
	keepSession := false
	defer func() {
		if !keepSession {
			release()
		}
	}()

	resultDir, err := perfetto.CreateResultDir(a.resolvedOutputDir())
	if err != nil {
		return PerfettoStartResult{Success: false, Message: fmt.Sprintf("创建结果目录失败: %v", err)}
	}

	packageName := perfetto.PackageNameFromComponent(target.Component)
	startTime := time.Now()
	result := &perfetto.LaunchResult{
		Success:          false,
		Serial:           serial,
		Component:        target.Component,
		PackageName:      packageName,
		LaunchAction:     target.Action,
		LaunchCategories: append([]string(nil), target.Categories...),
		LaunchDataURI:    target.DataURI,
		LaunchCommand:    perfLaunchCommandText(serial, target),
		ForceStopBefore:  opts.ForceStop,
		ResultDir:        resultDir,
		Timestamp:        startTime.Format("2006-01-02 15:04:05.000"),
	}
	if opts.ForceStop {
		output, stopErr := runPerfADBShellCommand(context.Background(), perfForceStopTimeout, serial, "am", "force-stop", packageName)
		prep := fmt.Sprintf("$ adb -s %s shell am force-stop %s\n%s", serial, packageName, output)
		_ = os.WriteFile(filepath.Join(resultDir, "prep.txt"), []byte(prep), 0644)
		if stopErr != nil {
			result.RawOutput = output
			result.Message = fmt.Sprintf("启动前 force-stop 失败: %v", stopErr)
			_ = perfetto.SaveMetadata(resultDir, *result)
			return PerfettoStartResult{
				Success:       false,
				Message:       result.Message,
				Output:        output,
				Timestamp:     result.Timestamp,
				ResultDir:     resultDir,
				LaunchCommand: result.LaunchCommand,
			}
		}
	} else if running, checked := isPackageRunningBeforeLaunch(serial, packageName); checked && !running {
		result.ProcessNotRunningBefore = true
	}

	perfOpts := perfetto.NormalizeOptions(perfetto.Options{
		Enabled:            opts.Enabled,
		MaxDurationSeconds: opts.MaxDurationSeconds,
		BufferSizeMB:       opts.BufferSizeMB,
	})

	logcatSession, err := perfetto.StartLogcatContext(context.Background(), serial, resultDir, perfetto.StartLogcatOptions{
		SkipClear: a.isManualRecordingDevice(serial),
	})
	if err != nil {
		result.Message = err.Error()
		_ = perfetto.SaveMetadata(resultDir, *result)
		return PerfettoStartResult{Success: false, Message: err.Error(), ResultDir: resultDir, LaunchCommand: result.LaunchCommand}
	}
	result.LogcatFile = logcatSession.LogFile

	var session *perfetto.Session
	if perfOpts.Enabled {
		session, err = perfetto.Start(serial, packageName, resultDir, perfOpts)
		if err != nil {
			_ = logcatSession.Stop()
			result.LogcatFile = logcatSession.LogFile
			result.Capability = perfetto.DetectCapability(serial)
			result.Message = err.Error()
			_ = perfetto.SaveMetadata(resultDir, *result)
			return PerfettoStartResult{Success: false, Message: err.Error(), ResultDir: resultDir, TraceEnabled: true, LaunchCommand: result.LaunchCommand, Capability: result.Capability}
		}
		result.Capability = session.Capability
	}

	launchCtx, cancelLaunch := context.WithTimeout(context.Background(), perfSingleLaunchWait)
	defer cancelLaunch()
	cmd := newPerfLaunchCommandContext(launchCtx, serial, target)
	hideConsoleWindow(cmd)
	startTime = time.Now()
	result.Timestamp = startTime.Format("2006-01-02 15:04:05.000")
	output, launchErr := cmd.CombinedOutput()
	rawOutput := string(output)
	thisTime, totalTime, waitTime := perfetto.ParseAmStartOutput(rawOutput)

	result.RawOutput = rawOutput
	result.ThisTimeMS = thisTime
	result.TotalTimeMS = totalTime
	result.WaitTimeMS = waitTime
	result.LaunchState = perfetto.ParseAmStartLaunchState(rawOutput)
	_ = perfetto.SaveAmStartOutput(resultDir, rawOutput)

	if launchErr != nil {
		result.Success = false
		result.Message = fmt.Sprintf("启动失败: %v", launchErr)
		_ = logcatSession.Stop()
		a.saveLogcatAnalysis(result)
		if session != nil {
			traceFile, stopErr := session.StopAndPull()
			result.TraceFile = traceFile
			result.TraceSizeBytes = session.TraceSizeBytes
			result.TraceAnalyzable = session.TraceAnalyzable
			result.TraceWarning = session.TraceWarning
			if stopErr != nil {
				result.Message = fmt.Sprintf("%s；停止 Perfetto 失败: %v", result.Message, stopErr)
			}
		}
		_ = perfetto.SaveMetadata(resultDir, *result)
		a.cmdMu.Lock()
		if a.perfSession == session {
			a.perfSession = nil
		}
		if a.perfResult == result {
			a.perfResult = nil
		}
		if a.perfLogcat == logcatSession {
			a.perfLogcat = nil
		}
		if a.perfTimer != nil {
			a.perfTimer.Stop()
			a.perfTimer = nil
		}
		a.cmdMu.Unlock()
		return PerfettoStartResult{
			Success:       false,
			Message:       result.Message,
			Output:        rawOutput,
			Timestamp:     result.Timestamp,
			ThisTimeMS:    thisTime,
			TotalTimeMS:   totalTime,
			WaitTimeMS:    waitTime,
			ResultDir:     resultDir,
			TraceEnabled:  session != nil,
			LaunchCommand: result.LaunchCommand,
			Capability:    result.Capability,
		}
	}

	result.Success = true
	result.Message = "启动成功"
	_ = perfetto.SaveMetadata(resultDir, *result)
	startResult := PerfettoStartResult{
		Success:       true,
		Message:       "启动成功",
		Output:        rawOutput,
		Timestamp:     result.Timestamp,
		ThisTimeMS:    thisTime,
		TotalTimeMS:   totalTime,
		WaitTimeMS:    waitTime,
		ResultDir:     resultDir,
		TraceEnabled:  session != nil,
		LaunchCommand: result.LaunchCommand,
		Capability:    result.Capability,
	}
	a.cmdMu.Lock()
	a.perfSession = session
	a.perfLogcat = logcatSession
	a.perfResult = result
	a.perfStartedAt = startTime
	a.perfRelease = release
	keepSession = true
	remaining := time.Duration(perfOpts.MaxDurationSeconds)*time.Second - time.Since(startTime)
	a.perfTimer = time.AfterFunc(max(remaining, time.Millisecond), func() {
		stop := a.stopLaunchTraceFor(result, "timeout")
		if stop.Run != nil && a.ctx != nil {
			runtime.EventsEmit(a.ctx, "perfetto-timeout", stop)
		}
	})
	a.cmdMu.Unlock()
	return startResult
}

// PerfStopLaunchTrace 停止当前启动计时的 Perfetto 会话并拉取 trace。
func (a *App) PerfStopLaunchTrace() PerfettoStopResult {
	return a.stopLaunchTrace("manual")
}

func (a *App) stopLaunchTrace(reason string) PerfettoStopResult {
	return a.stopLaunchTraceFor(nil, reason)
}

func (a *App) stopLaunchTraceFor(expected *perfetto.LaunchResult, reason string) (stop PerfettoStopResult) {
	a.perfStopMu.Lock()
	defer a.perfStopMu.Unlock()
	a.cmdMu.Lock()
	if expected != nil && a.perfResult != expected {
		a.cmdMu.Unlock()
		return PerfettoStopResult{Message: "该计时会话已结束", Reason: reason}
	}
	session := a.perfSession
	logcatSession := a.perfLogcat
	result := a.perfResult
	timer := a.perfTimer
	startedAt := a.perfStartedAt
	release := a.perfRelease
	a.perfSession = nil
	a.perfLogcat = nil
	a.perfResult = nil
	a.perfTimer = nil
	a.perfRelease = nil
	a.cmdMu.Unlock()

	if timer != nil {
		timer.Stop()
	}
	if result == nil {
		a.cmdMu.Lock()
		lastStop := a.perfLastStop
		a.cmdMu.Unlock()
		if reason == "manual" && lastStop.Reason == "timeout" {
			return lastStop
		}
		return PerfettoStopResult{Success: false, Message: "当前没有运行中的启动时间测试", Reason: reason}
	}
	if release != nil {
		defer release()
	}
	defer func() {
		if err := perfetto.SaveMetadata(result.ResultDir, *result); err != nil {
			stop.Success = false
			stop.Message += fmt.Sprintf("；保存记录失败: %v", err)
		}
		record := *result
		stop.Run = &record
		a.cmdMu.Lock()
		a.perfLastStop = stop
		a.cmdMu.Unlock()
	}()

	now := time.Now()
	result.StoppedAt = now.Format("2006-01-02 15:04:05.000")
	result.StopReason = reason
	if startedAt.IsZero() {
		startedAt, _ = time.ParseInLocation("2006-01-02 15:04:05.000", result.Timestamp, time.Local)
	}
	result.ManualDurationMS = 0
	if !startedAt.IsZero() {
		result.CaptureDurationMS = now.Sub(startedAt).Milliseconds()
		if reason == "manual" && result.Success {
			result.ManualDurationMS = result.CaptureDurationMS
		}
	}
	if logcatSession != nil {
		_ = logcatSession.Stop()
		result.LogcatFile = logcatSession.LogFile
		a.saveLogcatAnalysis(result)
	}
	if session != nil {
		traceFile, err := session.StopAndPull()
		result.TraceFile = traceFile
		result.TraceSizeBytes = session.TraceSizeBytes
		result.TraceAnalyzable = session.TraceAnalyzable
		result.TraceWarning = session.TraceWarning
		result.Capability = session.Capability
		if err != nil {
			result.Success = false
			result.Message = fmt.Sprintf("停止 Perfetto 失败: %v", err)
			return PerfettoStopResult{
				Success:         false,
				Message:         result.Message,
				TraceFile:       traceFile,
				LogcatFile:      result.LogcatFile,
				ReportFile:      result.ReportFile,
				TimelineFile:    result.TimelineFile,
				TraceSizeBytes:  result.TraceSizeBytes,
				TraceAnalyzable: result.TraceAnalyzable,
				TraceWarning:    result.TraceWarning,
				ResultDir:       result.ResultDir,
				Reason:          reason,
				Capability:      result.Capability,
			}
		}
		if result.TraceAnalyzable {
			result.Message = "Perfetto trace 已保存"
		} else {
			result.Message = "Perfetto trace 已保存，但当前文件不可分析"
		}
	} else {
		result.Message = "启动时间测试已结束"
	}

	return PerfettoStopResult{
		Success:         true,
		Message:         result.Message,
		TraceFile:       result.TraceFile,
		LogcatFile:      result.LogcatFile,
		ReportFile:      result.ReportFile,
		TimelineFile:    result.TimelineFile,
		TraceSizeBytes:  result.TraceSizeBytes,
		TraceAnalyzable: result.TraceAnalyzable,
		TraceWarning:    result.TraceWarning,
		ResultDir:       result.ResultDir,
		Reason:          reason,
		Capability:      result.Capability,
	}
}

func (a *App) saveLogcatAnalysis(result *perfetto.LaunchResult) {
	if result == nil || strings.TrimSpace(result.LogcatFile) == "" {
		return
	}
	analysis, err := perfetto.AnalyzeLogcatFile(result.LogcatFile, result.PackageName, result.Component)
	if err != nil {
		return
	}
	result.LogcatAnalysis = analysis
	if timelineFile, err := perfetto.SaveTimeline(result.ResultDir, analysis); err == nil {
		result.TimelineFile = timelineFile
	}
	if reportFile, err := perfetto.SaveReport(result.ResultDir, analysis); err == nil {
		result.ReportFile = reportFile
	}
}

func fillBatchStats(result *PerfBatchResult) {
	if len(groupPerfRecords(result.Runs)) > 1 {
		return
	}
	var values []int
	for _, run := range result.Runs {
		if run.Success && run.TotalTimeMS > 0 {
			values = append(values, run.TotalTimeMS)
		}
	}
	if len(values) == 0 {
		return
	}
	result.MinTotalMS = values[0]
	result.MaxTotalMS = values[0]
	var sum int
	for _, value := range values {
		sum += value
		if value < result.MinTotalMS {
			result.MinTotalMS = value
		}
		if value > result.MaxTotalMS {
			result.MaxTotalMS = value
		}
	}
	result.MeanTotalMS = float64(sum) / float64(len(values))
	var variance float64
	for _, value := range values {
		diff := float64(value) - result.MeanTotalMS
		variance += diff * diff
	}
	result.StdTotalMS = variance / float64(len(values))
	if result.StdTotalMS > 0 {
		result.StdTotalMS = sqrt(result.StdTotalMS)
	}
}

func (a *App) GeneratePerfBatchReport(resultDir string) PerfAggregateReportResult {
	resultDir = strings.TrimSpace(resultDir)
	if resultDir == "" {
		return PerfAggregateReportResult{Success: false, Message: "请先完成一次批量启动测试，或打开已有批量结果目录"}
	}

	summaryPath := filepath.Join(resultDir, "summary.json")
	data, err := os.ReadFile(summaryPath)
	if err != nil {
		return PerfAggregateReportResult{Success: false, Message: fmt.Sprintf("读取批量 summary.json 失败: %v", err), ResultDir: resultDir}
	}

	var batch PerfBatchResult
	if err := json.Unmarshal(data, &batch); err != nil {
		return PerfAggregateReportResult{Success: false, Message: fmt.Sprintf("解析批量 summary.json 失败: %v", err), ResultDir: resultDir}
	}
	if len(batch.Runs) == 0 {
		return PerfAggregateReportResult{Success: false, Message: "summary.json 中没有测试轮次数据", ResultDir: resultDir}
	}
	if strings.TrimSpace(batch.ResultDir) == "" {
		batch.ResultDir = resultDir
	}
	fillBatchStats(&batch)
	return savePerfAggregateReport(batch, resultDir, perfReportMetrics{includeTotal: true, includeManual: true})
}

// GeneratePerfRecordsReport 根据当前测试记录目录生成聚合报告，兼容手动计时和批量测试记录。
func (a *App) GeneratePerfRecordsReport(resultDirs []string, includeTotal, includeManual bool) PerfAggregateReportResult {
	if len(resultDirs) == 0 {
		return PerfAggregateReportResult{Success: false, Message: "当前测试记录没有可用于生成报告的结果目录"}
	}
	if len(resultDirs) > 500 {
		return PerfAggregateReportResult{Success: false, Message: "单次最多聚合 500 条测试记录"}
	}
	if !includeTotal && !includeManual {
		return PerfAggregateReportResult{Success: false, Message: "请至少选择一个报告统计项"}
	}

	perfRoot := filepath.Join(a.resolvedOutputDir(), "perf")
	runs, err := loadPerfRecordMetadata(perfRoot, resultDirs)
	if err != nil {
		return PerfAggregateReportResult{Success: false, Message: err.Error()}
	}
	if len(runs) == 0 {
		return PerfAggregateReportResult{Success: false, Message: "没有读取到有效测试记录"}
	}

	resultDir := filepath.Join(perfRoot, "aggregate-"+time.Now().Format("20060102-150405")+"-"+fmt.Sprint(time.Now().UnixNano()))
	if err := os.MkdirAll(resultDir, 0755); err != nil {
		return PerfAggregateReportResult{Success: false, Message: fmt.Sprintf("创建聚合结果目录失败: %v", err)}
	}

	batch := PerfBatchResult{
		Success:   true,
		Message:   "测试记录聚合完成",
		ResultDir: resultDir,
		Runs:      runs,
		Count:     len(runs),
	}
	for _, run := range runs {
		if run.Success {
			batch.Successes++
		}
	}
	batch.Success = batch.Successes == len(runs)
	if !batch.Success {
		batch.Message = fmt.Sprintf("测试记录聚合完成，%d/%d 成功", batch.Successes, len(runs))
	}
	fillBatchStats(&batch)
	if err := saveJSON(filepath.Join(resultDir, "summary.json"), batch); err != nil {
		return PerfAggregateReportResult{Success: false, Message: fmt.Sprintf("写入聚合 summary.json 失败: %v", err), ResultDir: resultDir}
	}

	return savePerfAggregateReport(batch, resultDir, perfReportMetrics{includeTotal: includeTotal, includeManual: includeManual})
}

func loadPerfRecordMetadata(perfRoot string, resultDirs []string) ([]perfetto.LaunchResult, error) {
	rootAbs, err := filepath.Abs(perfRoot)
	if err != nil {
		return nil, fmt.Errorf("解析启动性能输出目录失败: %v", err)
	}

	runs := make([]perfetto.LaunchResult, 0, len(resultDirs))
	seen := make(map[string]struct{}, len(resultDirs))
	for index, resultDir := range resultDirs {
		resultDir = strings.TrimSpace(resultDir)
		if resultDir == "" {
			return nil, fmt.Errorf("第 %d 条测试记录缺少结果目录", index+1)
		}
		dirAbs, err := filepath.Abs(resultDir)
		if err != nil {
			return nil, fmt.Errorf("解析第 %d 条测试记录目录失败: %v", index+1, err)
		}
		if !pathWithinRoot(rootAbs, dirAbs) {
			return nil, fmt.Errorf("第 %d 条测试记录不在启动性能输出目录内", index+1)
		}

		key := filepath.Clean(dirAbs)
		if goruntime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}

		metadataPath := filepath.Join(dirAbs, "metadata.json")
		data, err := os.ReadFile(metadataPath)
		if err != nil {
			return nil, fmt.Errorf("读取第 %d 条测试记录 metadata.json 失败: %v", index+1, err)
		}
		var run perfetto.LaunchResult
		if err := json.Unmarshal(data, &run); err != nil {
			return nil, fmt.Errorf("解析第 %d 条测试记录 metadata.json 失败: %v", index+1, err)
		}
		run.ResultDir = dirAbs
		if run.ManualDurationMS <= 0 && run.StopReason == "manual" {
			run.ManualDurationMS = durationBetweenPerfTimestamps(run.Timestamp, run.StoppedAt)
		}
		run.ManualDurationMS = run.ValidManualDurationMS()
		runs = append(runs, run)
	}
	return runs, nil
}

func pathWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func durationBetweenPerfTimestamps(startValue, stopValue string) int64 {
	const layout = "2006-01-02 15:04:05.000"
	start, startErr := time.ParseInLocation(layout, strings.TrimSpace(startValue), time.Local)
	stop, stopErr := time.ParseInLocation(layout, strings.TrimSpace(stopValue), time.Local)
	if startErr != nil || stopErr != nil || stop.Before(start) {
		return 0
	}
	return stop.Sub(start).Milliseconds()
}

// RunOverallPerformanceTest runs a foreground-only performance test and emits progress events.
// The runner intentionally never starts, stops, or clears the target application.
func (a *App) RunOverallPerformanceTest(request OverallPerformanceRequest) performance.Result {
	release, err := a.acquireDeviceTasks(request.Devices, "综合性能测试")
	if err != nil {
		return performance.Result{Message: err.Error()}
	}
	defer release()
	a.overallPerfMu.Lock()
	if a.overallPerfCancel != nil {
		a.overallPerfMu.Unlock()
		return performance.Result{Message: "综合性能测试正在运行，请先停止当前测试"}
	}
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	runCtx, cancel := context.WithCancel(parent)
	a.overallPerfCancel = cancel
	a.overallPerfMu.Unlock()
	defer func() {
		cancel()
		a.overallPerfMu.Lock()
		a.overallPerfCancel = nil
		a.overallPerfMu.Unlock()
	}()

	a.cmdMu.Lock()
	startupTimerRunning := a.perfSession != nil || a.perfLogcat != nil
	a.cmdMu.Unlock()
	if startupTimerRunning {
		return performance.Result{Message: "启动计时正在运行，请先停止启动计时再开始综合性能测试"}
	}

	startupSamples := make([]performance.StartupSample, 0, len(request.StartupResultDirs))
	if request.IncludeStartup && len(request.StartupResultDirs) > 0 {
		perfRoot := filepath.Join(a.resolvedOutputDir(), "perf")
		runs, err := loadPerfRecordMetadata(perfRoot, request.StartupResultDirs)
		if err != nil {
			return performance.Result{Message: fmt.Sprintf("读取关联启动测试记录失败: %v", err)}
		}
		for _, run := range runs {
			if !run.Success || run.PackageName != request.Package || !containsString(request.Devices, run.Serial) {
				continue
			}
			startupSamples = append(startupSamples, performance.StartupSample{
				TotalTimeMS:      int64(run.TotalTimeMS),
				ManualDurationMS: run.ValidManualDurationMS(),
				Group:            perfRecordGroupKey(run),
				Label:            perfRecordGroupLabel(run),
			})
		}
	}

	options := performance.Options{
		Package:            request.Package,
		Devices:            request.Devices,
		Scenarios:          request.Scenarios,
		Rounds:             request.Rounds,
		SettleMilliseconds: request.SettleMilliseconds,
		Thresholds:         request.Thresholds,
		OutputRoot:         filepath.Join(a.resolvedOutputDir(), "performance"),
		StartupSamples:     startupSamples,
	}
	return performance.Run(runCtx, options, func(progress performance.Progress) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "overall-performance-progress", progress)
		}
	})
}

// StopOverallPerformanceTest requests cancellation and lets the runner save partial evidence.
func (a *App) StopOverallPerformanceTest() AdbResult {
	a.overallPerfMu.Lock()
	cancel := a.overallPerfCancel
	a.overallPerfMu.Unlock()
	if cancel == nil {
		return AdbResult{Success: false, Message: "当前没有正在运行的综合性能测试"}
	}
	cancel()
	return AdbResult{Success: true, Message: "正在停止综合性能测试并保存已采集数据"}
}

func savePerfAggregateReport(batch PerfBatchResult, resultDir string, metrics perfReportMetrics) PerfAggregateReportResult {
	batch.ResultDir = resultDir

	reportPath := filepath.Join(resultDir, "aggregate_report.txt")
	report := buildPerfAggregateReport(batch, reportPath, metrics)
	if err := os.WriteFile(reportPath, []byte(report), 0644); err != nil {
		return PerfAggregateReportResult{Success: false, Message: fmt.Sprintf("写入聚合报告失败: %v", err), ResultDir: resultDir}
	}

	return PerfAggregateReportResult{
		Success:    true,
		Message:    "聚合性能测试报告已生成",
		ReportFile: reportPath,
		ResultDir:  resultDir,
	}
}

func buildPerfGroupReport(batch PerfBatchResult, reportPath string, metrics perfReportMetrics) string {
	totalRuns := len(batch.Runs)
	successRuns := batch.Successes
	if successRuns == 0 {
		for _, run := range batch.Runs {
			if run.Success {
				successRuns++
			}
		}
	}
	failedRuns := totalRuns - successRuns
	successRate := 0.0
	if totalRuns > 0 {
		successRate = float64(successRuns) * 100 / float64(totalRuns)
	}

	var totalValues []int
	var waitValues []int
	var manualValues []int64
	if metrics.includeTotal {
		totalValues = collectPositiveTotals(batch.Runs)
		waitValues = collectPositiveWaits(batch.Runs)
	}
	if metrics.includeManual {
		manualValues = collectManualDurations(batch.Runs)
	}
	sort.Ints(totalValues)
	sort.Ints(waitValues)
	sort.Slice(manualValues, func(i, j int) bool { return manualValues[i] < manualValues[j] })

	meanTotal := meanInts(totalValues)
	stdTotal := stddevInts(totalValues, meanTotal)
	meanManual := meanInt64s(manualValues)
	stdManual := stddevInt64s(manualValues, meanManual)
	totalCV := 0.0
	if meanTotal > 0 {
		totalCV = stdTotal * 100 / meanTotal
	}
	manualCV := 0.0
	if meanManual > 0 {
		manualCV = stdManual * 100 / meanManual
	}

	firstRun := batch.Runs[0]
	var b strings.Builder
	fmt.Fprintf(&b, "启动性能测试聚合报告\n")
	fmt.Fprintf(&b, "============================================================\n\n")
	fmt.Fprintf(&b, "报告文件: %s\n", reportPath)
	fmt.Fprintf(&b, "生成时间: %s\n", time.Now().Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "结果目录: %s\n\n", batch.ResultDir)

	fmt.Fprintf(&b, "一、测试结论\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	if successRuns == totalRuns {
		switch {
		case len(manualValues) > 0:
			fmt.Fprintf(&b, "结论: 本次 %d 次启动全部成功，以手动(ms)作为本次启动耗时的主要结论；手动(ms)表示用户看到页面完全加载好并可以进行下一步操作所需的全部时间。\n", totalRuns)
			fmt.Fprintf(&b, "平均完整加载耗时约 %.0f ms，P90 约 %.0f ms，最快 %d ms，最慢 %d ms。\n", meanManual, percentileInt64(manualValues, 90), manualValues[0], manualValues[len(manualValues)-1])
			if len(manualValues) >= 2 {
				fmt.Fprintf(&b, "稳定性: 标准差 %.0f ms，波动系数 %.1f%%。%s\n", stdManual, manualCV, stabilityText(manualCV))
			}
			if len(totalValues) > 0 {
				fmt.Fprintf(&b, "TotalTime/WaitTime 作为 Activity 启动到首帧阶段的辅助指标，不替代手动(ms)的完整加载结论。\n")
			}
		case len(totalValues) > 0:
			fmt.Fprintf(&b, "结论: 本次 %d 次启动全部成功，可以使用 TotalTime 作为本次启动耗时的主要结论。\n", totalRuns)
			fmt.Fprintf(&b, "平均启动耗时约 %.0f ms，最快 %d ms，最慢 %d ms。\n", meanTotal, minInt(totalValues), maxInt(totalValues))
			if len(totalValues) >= 2 {
				fmt.Fprintf(&b, "稳定性: 标准差 %.0f ms，波动系数 %.1f%%。%s\n", stdTotal, totalCV, stabilityText(totalCV))
			}
		default:
			fmt.Fprintf(&b, "结论: 本次 %d 次测试均已完成，但没有可用于计算耗时的有效数据。\n", totalRuns)
		}
	} else if successRuns > 0 {
		fmt.Fprintf(&b, "结论: 本次 %d 次测试中 %d 次成功、%d 次失败，成功率 %.1f%%。启动链路存在不稳定或参数/环境问题，建议先处理失败轮次再比较性能。\n", totalRuns, successRuns, failedRuns, successRate)
		if len(manualValues) > 0 {
			fmt.Fprintf(&b, "本次耗时结论以有效手动(ms)数据为主，平均完整加载耗时约 %.0f ms，P90 约 %.0f ms。\n", meanManual, percentileInt64(manualValues, 90))
			if len(totalValues) > 0 {
				fmt.Fprintf(&b, "有效 TotalTime/WaitTime 仅作为 Activity 启动到首帧阶段的辅助指标。\n")
			}
		} else if len(totalValues) > 0 {
			fmt.Fprintf(&b, "有效 TotalTime 的平均启动耗时约 %.0f ms，最快 %d ms，最慢 %d ms。\n", meanTotal, minInt(totalValues), maxInt(totalValues))
		}
	} else {
		fmt.Fprintf(&b, "结论: 本次 %d 次启动全部失败，无法得出有效启动耗时结论。需要先解决启动失败原因，再重新测试。\n", totalRuns)
	}
	if failedRuns > 0 {
		fmt.Fprintf(&b, "主要失败信息: %s\n", topFailureMessage(batch.Runs))
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "二、本次测试对象和链路\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	fmt.Fprintf(&b, "设备: %s\n", emptyAsDash(firstRun.Serial))
	fmt.Fprintf(&b, "应用包名: %s\n", emptyAsDash(firstRun.PackageName))
	fmt.Fprintf(&b, "启动 Component: %s\n", emptyAsDash(firstRun.Component))
	fmt.Fprintf(&b, "启动命令: %s\n", perfRunLaunchCommand(firstRun))
	fmt.Fprintf(&b, "启动前 force-stop: %s\n", yesNo(firstRun.ForceStopBefore))
	fmt.Fprintf(&b, "测试轮数: %d\n", totalRuns)
	fmt.Fprintf(&b, "测试方式: %s\n", perfReportTestMethod(batch.Runs))
	fmt.Fprintf(&b, "数据来源: Android am start -W 输出、logcat 时间线、可选 Perfetto trace。\n")
	fmt.Fprintf(&b, "注意: TotalTime/WaitTime 主要衡量 Activity 启动到首帧相关耗时，不等于用户看到页面完全加载好所需的全部时间。\n")
	fmt.Fprintf(&b, "手动(ms)表示用户看到页面完全加载好并可以进行下一步操作所需的全部时间。\n")
	if metrics.includeTotal && metrics.includeManual && len(manualValues) > 0 {
		fmt.Fprintf(&b, "同时选择两类指标时，报告以手动(ms)作为本次启动耗时的主要结论，TotalTime/WaitTime 作为首帧阶段的辅助指标。\n")
	}
	fmt.Fprintf(&b, "手动(ms)仅统计成功启动后由用户主动停止的记录；批量采集、自动超时和失败记录不计入该指标。\n")
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "三、核心数据汇总\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	fmt.Fprintf(&b, "成功次数: %d/%d (%.1f%%)\n", successRuns, totalRuns, successRate)
	if metrics.includeManual {
		if len(manualValues) > 0 {
			fmt.Fprintf(&b, "手动(ms)平均值: %.2f ms\n", meanManual)
			fmt.Fprintf(&b, "手动(ms)中位数: %.0f ms\n", percentileInt64(manualValues, 50))
			fmt.Fprintf(&b, "手动(ms) P90: %.0f ms\n", percentileInt64(manualValues, 90))
			fmt.Fprintf(&b, "手动(ms)最小/最大: %d / %d ms\n", manualValues[0], manualValues[len(manualValues)-1])
			fmt.Fprintf(&b, "手动(ms)标准差: %.2f ms\n", stdManual)
			fmt.Fprintf(&b, "手动(ms)波动系数: %.1f%%\n", manualCV)
		} else {
			fmt.Fprintf(&b, "手动(ms): 无有效数据，请确认每轮均通过“执行停止计时”结束并保存记录。\n")
		}
	}
	if metrics.includeTotal && len(totalValues) > 0 {
		fmt.Fprintf(&b, "TotalTime 平均值: %.2f ms\n", meanTotal)
		fmt.Fprintf(&b, "TotalTime 中位数: %.0f ms\n", percentileInt(totalValues, 50))
		fmt.Fprintf(&b, "TotalTime P90: %.0f ms\n", percentileInt(totalValues, 90))
		fmt.Fprintf(&b, "TotalTime 最小/最大: %d / %d ms\n", minInt(totalValues), maxInt(totalValues))
		fmt.Fprintf(&b, "TotalTime 标准差: %.2f ms\n", stdTotal)
		fmt.Fprintf(&b, "TotalTime 波动系数: %.1f%%\n", totalCV)
	} else if metrics.includeTotal {
		fmt.Fprintf(&b, "TotalTime: 无有效数据，通常表示启动命令失败或 am start 未返回计时结果。\n")
	}
	if metrics.includeTotal && len(waitValues) > 0 {
		fmt.Fprintf(&b, "WaitTime 平均值: %.2f ms，P90: %.0f ms\n", meanInts(waitValues), percentileInt(waitValues, 90))
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "四、逐轮明细\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	fmt.Fprintf(&b, "轮次 | 结果 | TotalTime | WaitTime | ThisTime | 手动耗时 | 说明\n")
	for i, run := range batch.Runs {
		status := "失败"
		if run.Success {
			status = "成功"
		}
		fmt.Fprintf(&b, "%02d | %s | %s | %s | %s | %d ms | %s\n",
			i+1,
			status,
			msOrDash(run.TotalTimeMS),
			msOrDash(run.WaitTimeMS),
			msOrDash(run.ThisTimeMS),
			run.ValidManualDurationMS(),
			compactRunMessage(run),
		)
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "五、每轮产物位置\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	for i, run := range batch.Runs {
		fmt.Fprintf(&b, "第 %02d 轮:\n", i+1)
		fmt.Fprintf(&b, "  目录: %s\n", emptyAsDash(run.ResultDir))
		fmt.Fprintf(&b, "  am start 输出: %s\n", filepath.Join(run.ResultDir, "am_start.txt"))
		fmt.Fprintf(&b, "  logcat: %s\n", emptyAsDash(run.LogcatFile))
		fmt.Fprintf(&b, "  单轮报告: %s\n", emptyAsDash(run.ReportFile))
		if run.TraceFile != "" {
			fmt.Fprintf(&b, "  Perfetto trace: %s\n", run.TraceFile)
		}
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "六、异常和风险提示\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	if failedRuns == 0 {
		fmt.Fprintf(&b, "未发现启动失败轮次。\n")
	} else {
		for i, run := range batch.Runs {
			if run.Success {
				continue
			}
			fmt.Fprintf(&b, "第 %02d 轮失败: %s\n", i+1, compactRunMessage(run))
			if reason := inferFailureReason(run); reason != "" {
				fmt.Fprintf(&b, "  建议: %s\n", reason)
			}
		}
	}
	if hasTraceWarnings(batch.Runs) {
		fmt.Fprintf(&b, "Perfetto/Trace 提示:\n")
		for i, run := range batch.Runs {
			if strings.TrimSpace(run.TraceWarning) != "" {
				fmt.Fprintf(&b, "  第 %02d 轮: %s\n", i+1, strings.TrimSpace(run.TraceWarning))
			}
		}
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "七、名词解释\n")
	fmt.Fprintf(&b, "------------------------------------------------------------\n")
	fmt.Fprintf(&b, "TotalTime: Android am start -W 返回的总启动耗时，通常用来衡量 Activity 冷启动到首帧相关阶段的耗时。\n")
	fmt.Fprintf(&b, "WaitTime: am start 命令等待启动完成的时间，一般接近 TotalTime，但受系统调度影响可能不同。\n")
	fmt.Fprintf(&b, "ThisTime: 当前 Activity 自身启动耗时；如果启动过程中跳转了多个 Activity，它可能小于 TotalTime。\n")
	fmt.Fprintf(&b, "手动(ms): 表示用户看到页面完全加载好并可以进行下一步操作所需的全部时间；应在达到该状态时执行停止计时。\n")
	fmt.Fprintf(&b, "P90: 90%% 分位值。可理解为 10 次里大约 9 次不会超过这个耗时，比平均值更能反映偶发慢启动。\n")
	fmt.Fprintf(&b, "标准差: 数据波动大小。越小表示多次启动越稳定。\n")
	fmt.Fprintf(&b, "波动系数: 标准差 / 平均值。用于判断稳定性，通常低于 10%% 较稳定，10%%-20%% 有波动，高于 20%% 需要关注。\n")
	fmt.Fprintf(&b, "logcat: Android 系统日志，可用于还原启动过程中的关键事件和错误。\n")
	fmt.Fprintf(&b, "Perfetto trace: Android 性能追踪文件，可用于更深入分析线程、CPU、调度等问题；未启用 Perfetto 时不会生成。\n")
	return b.String()
}

func collectPositiveTotals(runs []perfetto.LaunchResult) []int {
	values := make([]int, 0, len(runs))
	for _, run := range runs {
		if run.Success && run.TotalTimeMS > 0 {
			values = append(values, run.TotalTimeMS)
		}
	}
	return values
}

func collectPositiveWaits(runs []perfetto.LaunchResult) []int {
	values := make([]int, 0, len(runs))
	for _, run := range runs {
		if run.Success && run.WaitTimeMS > 0 {
			values = append(values, run.WaitTimeMS)
		}
	}
	return values
}

func collectManualDurations(runs []perfetto.LaunchResult) []int64 {
	values := make([]int64, 0, len(runs))
	for _, run := range runs {
		if duration := run.ValidManualDurationMS(); duration > 0 {
			values = append(values, duration)
		}
	}
	return values
}

func meanInts(values []int) float64 {
	if len(values) == 0 {
		return 0
	}
	sum := 0
	for _, value := range values {
		sum += value
	}
	return float64(sum) / float64(len(values))
}

func meanInt64s(values []int64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum int64
	for _, value := range values {
		sum += value
	}
	return float64(sum) / float64(len(values))
}

func stddevInt64s(values []int64, mean float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var variance float64
	for _, value := range values {
		diff := float64(value) - mean
		variance += diff * diff
	}
	return sqrt(variance / float64(len(values)))
}

func perfReportTestMethod(runs []perfetto.LaunchResult) string {
	batchRuns := 0
	for _, run := range runs {
		if strings.EqualFold(strings.TrimSpace(run.StopReason), "batch") {
			batchRuns++
		}
	}
	switch {
	case batchRuns == len(runs):
		return "每一轮先按配置执行 force-stop / pm clear，然后采集 logcat，再按启动命令执行 Component 或 Intent / Deep Link。"
	case batchRuns == 0:
		return "通过“执行启动计时”开始测试，按配置的 Component 或 Intent / Deep Link 启动目标 Activity，再由“执行停止计时”或采集超时结束本轮测试。"
	default:
		return "当前报告包含手动启动计时和批量启动测试记录，各轮均采集 am start -W 输出及相应日志/Trace 产物。"
	}
}

func perfRunLaunchCommand(run perfetto.LaunchResult) string {
	if command := strings.TrimSpace(run.LaunchCommand); command != "" {
		return command
	}
	if strings.TrimSpace(run.Component) == "" {
		return "-"
	}
	return perfLaunchCommandText(run.Serial, PerfLaunchTarget{
		Component:  run.Component,
		Action:     run.LaunchAction,
		Categories: run.LaunchCategories,
		DataURI:    run.LaunchDataURI,
	})
}

func yesNo(value bool) string {
	if value {
		return "是"
	}
	return "否"
}

func stddevInts(values []int, mean float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var variance float64
	for _, value := range values {
		diff := float64(value) - mean
		variance += diff * diff
	}
	return sqrt(variance / float64(len(values)))
}

func percentileInt(sortedValues []int, percentile int) float64 {
	if len(sortedValues) == 0 {
		return 0
	}
	if len(sortedValues) == 1 {
		return float64(sortedValues[0])
	}
	if percentile <= 0 {
		return float64(sortedValues[0])
	}
	if percentile >= 100 {
		return float64(sortedValues[len(sortedValues)-1])
	}
	rank := float64(percentile) / 100 * float64(len(sortedValues)-1)
	lower := int(rank)
	upper := lower + 1
	if upper >= len(sortedValues) {
		return float64(sortedValues[lower])
	}
	weight := rank - float64(lower)
	return float64(sortedValues[lower])*(1-weight) + float64(sortedValues[upper])*weight
}

func percentileInt64(sortedValues []int64, percentile int) float64 {
	if len(sortedValues) == 0 {
		return 0
	}
	if len(sortedValues) == 1 {
		return float64(sortedValues[0])
	}
	if percentile <= 0 {
		return float64(sortedValues[0])
	}
	if percentile >= 100 {
		return float64(sortedValues[len(sortedValues)-1])
	}
	rank := float64(percentile) / 100 * float64(len(sortedValues)-1)
	lower := int(rank)
	upper := lower + 1
	if upper >= len(sortedValues) {
		return float64(sortedValues[lower])
	}
	weight := rank - float64(lower)
	return float64(sortedValues[lower])*(1-weight) + float64(sortedValues[upper])*weight
}

func minInt(values []int) int {
	if len(values) == 0 {
		return 0
	}
	return values[0]
}

func maxInt(values []int) int {
	if len(values) == 0 {
		return 0
	}
	return values[len(values)-1]
}

func stabilityText(cv float64) string {
	switch {
	case cv <= 0:
		return "当前样本波动不可判断。"
	case cv < 10:
		return "整体比较稳定。"
	case cv < 20:
		return "存在一定波动，建议结合逐轮日志查看是否有偶发干扰。"
	default:
		return "波动较大，建议排查设备负载、网络、缓存、广告或初始化任务等影响。"
	}
}

func topFailureMessage(runs []perfetto.LaunchResult) string {
	counts := map[string]int{}
	for _, run := range runs {
		if run.Success {
			continue
		}
		message := compactRunMessage(run)
		if message == "" {
			message = "未知失败"
		}
		counts[message]++
	}
	topMessage := ""
	topCount := 0
	for message, count := range counts {
		if count > topCount || (count == topCount && message < topMessage) {
			topMessage = message
			topCount = count
		}
	}
	if topMessage == "" {
		return "-"
	}
	return fmt.Sprintf("%s（出现 %d 次）", topMessage, topCount)
}

func compactRunMessage(run perfetto.LaunchResult) string {
	raw := strings.TrimSpace(run.RawOutput)
	if strings.Contains(raw, "Bad component name") {
		return firstMatchingLine(raw, "Bad component name")
	}
	if strings.Contains(raw, "Error type 3") || strings.Contains(raw, "Activity class") {
		return firstNonEmptyLine(raw)
	}
	if strings.TrimSpace(run.Message) != "" {
		return strings.TrimSpace(run.Message)
	}
	return firstNonEmptyLine(raw)
}

func inferFailureReason(run perfetto.LaunchResult) string {
	raw := strings.TrimSpace(run.RawOutput)
	switch {
	case strings.Contains(raw, "Bad component name"):
		return "Component 不完整或格式错误。请填写类似 com.example/.MainActivity 或 com.example/com.example.MainActivity 的完整值。"
	case strings.Contains(raw, "Error type 3") || strings.Contains(raw, "Activity class"):
		return "目标 Activity 不存在或未导出。请用 Component 下拉重新选择可启动 Activity。"
	case strings.Contains(strings.ToLower(raw), "permission"):
		return "可能存在权限限制。请确认目标 Activity 是否允许 adb shell 启动。"
	case strings.Contains(strings.ToLower(run.Message), "logcat"):
		return "logcat 采集启动失败。请确认设备连接稳定，adb 可正常执行 logcat。"
	default:
		return "请打开该轮 am_start.txt 和 logcat.txt 查看更详细错误。"
	}
}

func hasTraceWarnings(runs []perfetto.LaunchResult) bool {
	for _, run := range runs {
		if strings.TrimSpace(run.TraceWarning) != "" {
			return true
		}
	}
	return false
}

func msOrDash(value int) string {
	if value <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d ms", value)
}

func emptyAsDash(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "-"
	}
	return value
}

func firstMatchingLine(text, pattern string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, pattern) {
			return line
		}
	}
	return firstNonEmptyLine(text)
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

func sqrt(value float64) float64 {
	if value <= 0 {
		return 0
	}
	x := value
	for i := 0; i < 20; i++ {
		x = 0.5 * (x + value/x)
	}
	return x
}

func saveJSON(path string, value interface{}) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// legacyStopGenerate 保留旧版停止生成实现，供兼容路径使用。
func (a *App) legacyStopGenerate() error {
	a.cmdMu.Lock()
	cmd := a.generateCmd
	a.cmdMu.Unlock()

	if cmd != nil && cmd.Process != nil {
		err := cmd.Process.Kill()
		a.cmdMu.Lock()
		a.generateCmd = nil
		a.cmdMu.Unlock()
		if err != nil {
			return fmt.Errorf("停止失败: %w", err)
		}
		runtime.EventsEmit(a.ctx, "generate-output", map[string]interface{}{
			"type":    "done",
			"message": "已停止生成",
		})
	}
	return nil
}

var (
	generateCancel context.CancelFunc
	playCancel     context.CancelFunc
)

func (a *App) emitTaskEvent(topic, eventType, message string) {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, topic, map[string]interface{}{
		"type":    eventType,
		"message": message,
	})
}

func (a *App) emitGenerateOutput(message string) {
	a.emitTaskEvent("generate-output", "output", message)
}

func (a *App) emitGenerateError(message string) {
	a.emitTaskEvent("generate-output", "error", message)
}

func (a *App) emitGenerateDone(message string) {
	a.emitTaskEvent("generate-output", "done", message)
}

func (a *App) emitPlayOutput(message string) {
	a.emitTaskEvent("play-output", "output", message)
}

func (a *App) emitPlayError(message string) {
	a.emitTaskEvent("play-output", "error", message)
}

func (a *App) emitPlayDone(message string) {
	a.emitTaskEvent("play-output", "done", message)
}

func (a *App) beginGenerateTask(cancel context.CancelFunc) bool {
	a.cmdMu.Lock()
	defer a.cmdMu.Unlock()
	if generateCancel != nil {
		return false
	}
	generateCancel = cancel
	return true
}

func (a *App) finishGenerateTask() {
	a.cmdMu.Lock()
	generateCancel = nil
	a.cmdMu.Unlock()
}

func (a *App) beginPlayTask(cancel context.CancelFunc) bool {
	a.cmdMu.Lock()
	defer a.cmdMu.Unlock()
	if playCancel != nil {
		return false
	}
	playCancel = cancel
	return true
}

func (a *App) finishPlayTask() {
	a.cmdMu.Lock()
	playCancel = nil
	a.activePlayDevice = ""
	a.cmdMu.Unlock()
}

func resolveRelativeToExe(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	if exePath, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exePath), path)
	}
	return path
}

func (a *App) resolvedOutputDir() string {
	outputDir := a.GetConfig().OutputDir
	if outputDir == "" {
		outputDir = "output"
	}
	return resolveRelativeToExe(outputDir)
}

func (a *App) resolvedPlayDir() string {
	if a.playDir != "" {
		return resolveRelativeToExe(a.playDir)
	}
	return a.resolvedOutputDir()
}

func (a *App) resolvePlayDevice() (string, error) {
	a.cmdMu.Lock()
	serial := strings.TrimSpace(a.playDevice)
	a.cmdMu.Unlock()
	if serial != "" {
		return serial, nil
	}

	devices, err := a.GetConnectedDevices()
	if err != nil {
		return "", err
	}

	switch len(devices) {
	case 0:
		return "", fmt.Errorf("未检测到可用设备")
	case 1:
		a.SetPlayDevice(devices[0])
		return devices[0], nil
	default:
		return "", fmt.Errorf("检测到多台设备，请先选择目标设备")
	}
}

type playManifestEntry struct {
	Index   int    `json:"index"`
	Text    string `json:"text"`
	WavFile string `json:"wav_file"`
}

type playManifest struct {
	GeneratedAt string              `json:"generated_at"`
	Entries     []playManifestEntry `json:"entries"`
}

func writePlayManifest(outputDir string, entries []playManifestEntry) error {
	data, err := json.MarshalIndent(playManifest{
		GeneratedAt: time.Now().Format(time.RFC3339),
		Entries:     entries,
	}, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(outputDir, ".manifest-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(outputDir, "manifest.json"))
}

func readPlayManifest(wavDir string) (*playManifest, error) {
	data, err := os.ReadFile(filepath.Join(wavDir, "manifest.json"))
	if err != nil {
		return nil, err
	}

	var manifest playManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func loadPlayManifest(wavDir string) map[string]string {
	manifest, err := readPlayManifest(wavDir)
	if err != nil || manifest == nil {
		return nil
	}

	lookup := make(map[string]string, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		if strings.TrimSpace(entry.WavFile) == "" || strings.TrimSpace(entry.Text) == "" {
			continue
		}
		lookup[filepath.Join(wavDir, entry.WavFile)] = entry.Text
	}
	return lookup
}

func upsertPlayManifestEntry(outputDir string, entry playManifestEntry) error {
	manifest, err := readPlayManifest(outputDir)
	if err != nil || manifest == nil {
		manifest = &playManifest{}
	}

	replaced := false
	for i := range manifest.Entries {
		if manifest.Entries[i].WavFile == entry.WavFile {
			manifest.Entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		manifest.Entries = append(manifest.Entries, entry)
	}
	return writePlayManifest(outputDir, manifest.Entries)
}

func createPlaySessionDir(playDir string) (string, string, error) {
	sessionDir := filepath.Join(playDir, fmt.Sprintf("playtest-%s-%d", time.Now().Format("20060102-150405"), time.Now().UnixNano()))
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		return "", "", err
	}
	return sessionDir, filepath.Join(sessionDir, "test_report.txt"), nil
}

func latestPlayReportForDir(playDir string) string {
	entries, err := os.ReadDir(playDir)
	if err == nil {
		var latestPath string
		var latestTime time.Time
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "playtest-") {
				continue
			}
			reportPath := filepath.Join(playDir, entry.Name(), "test_report.txt")
			info, err := os.Stat(reportPath)
			if err != nil {
				continue
			}
			if latestPath == "" || info.ModTime().After(latestTime) {
				latestPath = reportPath
				latestTime = info.ModTime()
			}
		}
		if latestPath != "" {
			return latestPath
		}
	}

	legacyReport := filepath.Join(playDir, "test_report.txt")
	if _, err := os.Stat(legacyReport); err == nil {
		return legacyReport
	}
	return ""
}

func buildPlayPlan(texts []string, wavDir string, maxLen int) ([]string, map[string]string) {
	if manifest, err := readPlayManifest(wavDir); err == nil && manifest != nil && len(manifest.Entries) > 0 {
		wavFiles := make([]string, 0, len(manifest.Entries))
		lookup := make(map[string]string, len(manifest.Entries))
		for _, entry := range manifest.Entries {
			if strings.TrimSpace(entry.WavFile) == "" {
				continue
			}
			wavFile := filepath.Join(wavDir, entry.WavFile)
			if _, err := os.Stat(wavFile); err != nil {
				continue
			}
			wavFiles = append(wavFiles, wavFile)
			if strings.TrimSpace(entry.Text) != "" {
				lookup[wavFile] = entry.Text
			}
		}
		if len(wavFiles) > 0 {
			return wavFiles, lookup
		}
	}

	lookup := buildPlayTextLookup(texts, wavDir, maxLen)
	entries, err := os.ReadDir(wavDir)
	if err != nil {
		return nil, lookup
	}

	var wavFiles []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".wav") {
			continue
		}
		wavFiles = append(wavFiles, filepath.Join(wavDir, entry.Name()))
	}
	sort.Strings(wavFiles)
	return wavFiles, lookup
}

type playTestResult struct {
	Text       string
	LogFile    string
	PngFile    string
	WavFile    string
	Passed     bool
	AssertInfo string
}

func buildPlayTextLookup(texts []string, wavDir string, maxLen int) map[string]string {
	lookup := loadPlayManifest(wavDir)
	if lookup == nil {
		lookup = make(map[string]string)
	}
	for i, line := range texts {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\xef\xbb\xbf"))
		if line == "" {
			continue
		}
		safeName := sanitizeFileName(truncate(line, maxLen))
		wavPath := filepath.Join(wavDir, fmt.Sprintf("%04d%s.wav", i+1, safeName))
		if _, exists := lookup[wavPath]; !exists {
			lookup[wavPath] = line
		}
	}
	return lookup
}

func extractTextFromFileName(fileName string) string {
	base := strings.TrimSuffix(fileName, filepath.Ext(fileName))
	if len(base) > 4 {
		prefix := base[:4]
		allDigit := true
		for _, r := range prefix {
			if r < '0' || r > '9' {
				allDigit = false
				break
			}
		}
		if allDigit {
			return base[4:]
		}
	}
	return base
}

func assertLogContent(logFile, expectedQuery string) (bool, string) {
	return logassert.AssertLogContent(logFile, expectedQuery)
}

func trimLogBeforeMarker(logFile, marker string) error {
	if strings.TrimSpace(marker) == "" {
		return nil
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	start := -1
	for i, line := range lines {
		if strings.Contains(line, marker) {
			start = i + 1
			break
		}
	}
	if start == -1 {
		return fmt.Errorf("日志中未找到起始标记")
	}

	trimmed := strings.Join(lines[start:], "\n")
	return os.WriteFile(logFile, []byte(trimmed), 0644)
}

func savePlayTestReport(reportFile string, results []playTestResult, passCount, failCount int, complete bool) {
	var sb strings.Builder
	sb.WriteString("================== 测试执行报告 ==================\n")
	sb.WriteString(fmt.Sprintf("执行时间: %s\n", time.Now().Format("2006-01-02 15:04:05")))
	if complete {
		sb.WriteString("执行状态: 已完成\n")
	} else {
		sb.WriteString("执行状态: 执行中/已中断\n")
	}
	sb.WriteString(fmt.Sprintf("总计: %d, 通过: %d, 失败: %d\n\n", passCount+failCount, passCount, failCount))
	sb.WriteString("------------------ 详细结果 ------------------\n")

	for i, r := range results {
		status := "PASS"
		if !r.Passed {
			status = "FAIL"
		}
		sb.WriteString(fmt.Sprintf("\n[%d] %s\n", i+1, r.Text))
		sb.WriteString(fmt.Sprintf("    状态: %s\n", status))
		sb.WriteString(fmt.Sprintf("    断言: %s\n", r.AssertInfo))
		sb.WriteString(fmt.Sprintf("    日志: %s\n", filepath.Base(r.LogFile)))
		sb.WriteString(fmt.Sprintf("    截图: %s\n", filepath.Base(r.PngFile)))
	}

	sb.WriteString("\n==================================================\n")
	_ = os.WriteFile(reportFile, []byte(sb.String()), 0644)
}

func (a *App) playWithArtifacts(ctx context.Context, serial, wavFile, logFile, pngFile, mp4File string) error {
	duration, err := player.GetWAVDuration(wavFile)
	if err != nil {
		return fmt.Errorf("获取音频时长失败: %w", err)
	}

	logRecorder, err := adb.StartLogcatForDevice(serial, logFile)
	if err != nil {
		return fmt.Errorf("启动 logcat 失败: %w", err)
	}

	logMarker := fmt.Sprintf("voice-qa-play-%d", time.Now().UnixNano())
	trimLog := func() error { return nil }
	if err := adb.WriteLogMarker(serial, "voice-qa", logMarker); err != nil {
		a.emitPlayOutput(fmt.Sprintf("日志标记写入失败，将保留完整日志: %v", err))
	} else {
		trimLog = func() error {
			return trimLogBeforeMarker(logFile, logMarker)
		}
	}

	stopLogcat := func() error {
		if err := logRecorder.Stop(); err != nil {
			return err
		}
		if err := trimLog(); err != nil {
			if strings.Contains(err.Error(), "日志中未找到起始标记") {
				a.emitPlayOutput(fmt.Sprintf("日志起始标记未采集到，已保留完整日志: %v", err))
				return nil
			}
			return err
		}
		return nil
	}

	time.Sleep(500 * time.Millisecond)

	screenshotTime := duration - a.cfg.ScreenshotBeforeEnd
	if screenshotTime < 0 {
		screenshotTime = duration / 2
	}

	screenshotDone := make(chan struct{})
	go func() {
		defer close(screenshotDone)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(screenshotTime * float64(time.Second))):
		}

		if err := adb.ScreenshotForDevice(serial, pngFile); err != nil {
			a.emitPlayError(fmt.Sprintf("截图失败: %v", err))
			return
		}
		a.emitPlayOutput(fmt.Sprintf("截图完成: %s", filepath.Base(pngFile)))
	}()

	videoDone := make(chan struct{})
	if a.cfg.EnableVideoRecording {
		go func() {
			defer close(videoDone)

			recordingDuration := duration - a.cfg.RecordingStartDelay - a.cfg.RecordingEndBeforeEnd
			if recordingDuration <= 0 {
				a.emitPlayOutput("音频过短，已跳过视频录制")
				return
			}

			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(a.cfg.RecordingStartDelay * float64(time.Second))):
			}

			recorder, err := adb.StartVideoRecordingForDevice(serial, mp4File, int(recordingDuration)+5)
			if err != nil {
				a.emitPlayError(fmt.Sprintf("启动录制失败: %v", err))
				return
			}
			a.emitPlayOutput(fmt.Sprintf("开始录制: %s", filepath.Base(mp4File)))

			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(recordingDuration * float64(time.Second))):
			}

			if err := recorder.Stop(); err != nil {
				a.emitPlayError(fmt.Sprintf("停止录制失败: %v", err))
				return
			}
			a.emitPlayOutput(fmt.Sprintf("录制完成: %s", filepath.Base(mp4File)))
		}()
	} else {
		close(videoDone)
	}

	audioCmd, err := player.PlayAsync(wavFile)
	if err != nil {
		if stopErr := stopLogcat(); stopErr != nil {
			return fmt.Errorf("播放失败: %w；停止日志采集失败: %v", err, stopErr)
		}
		return fmt.Errorf("播放失败: %w", err)
	}

	waitAudio := make(chan error, 1)
	go func() {
		waitAudio <- audioCmd.Wait()
	}()

	select {
	case err = <-waitAudio:
		if err != nil {
			stopErr := stopLogcat()
			<-screenshotDone
			<-videoDone
			if stopErr != nil {
				return fmt.Errorf("播放失败: %w；停止日志采集失败: %v", err, stopErr)
			}
			return fmt.Errorf("播放失败: %w", err)
		}
	case <-ctx.Done():
		player.StopAllPlayback()
		adb.StopAllAdbProcessesForDevice(serial)
		<-waitAudio
		if stopErr := stopLogcat(); stopErr != nil {
			<-screenshotDone
			<-videoDone
			return fmt.Errorf("停止日志采集失败: %w", stopErr)
		}
		<-screenshotDone
		<-videoDone
		return ctx.Err()
	}

	<-screenshotDone
	<-videoDone

	select {
	case <-ctx.Done():
		if stopErr := stopLogcat(); stopErr != nil {
			return fmt.Errorf("停止日志采集失败: %w", stopErr)
		}
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}

	if err := stopLogcat(); err != nil {
		return fmt.Errorf("停止日志采集失败: %w", err)
	}
	return nil
}

// RunGenerate starts batch generation directly in the GUI process.
func (a *App) RunGenerate() {
	go a.runGenerateInBackground()
}

func (a *App) runGenerateInBackground() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !a.beginGenerateTask(cancel) {
		a.emitGenerateError("当前已有批量生成任务在运行")
		a.emitGenerateDone("批量生成未启动")
		return
	}
	defer a.finishGenerateTask()
	a.configMu.RLock()
	cfg, engine := cloneConfig(a.cfg), a.ttsEngine
	a.configMu.RUnlock()

	texts, err := readTextList(cfg.TextFile)
	if err != nil {
		a.emitGenerateError(fmt.Sprintf("读取文本失败: %v", err))
		a.emitGenerateDone("批量生成失败")
		return
	}
	if len(texts) == 0 {
		a.emitGenerateError("text.txt 中没有可生成的文本")
		a.emitGenerateDone("批量生成未启动")
		return
	}

	outputDir := cfg.OutputDir
	if outputDir == "" {
		outputDir = "output"
	}
	outputDir = resolveRelativeToExe(outputDir)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		a.emitGenerateError(fmt.Sprintf("创建输出目录失败: %v", err))
		a.emitGenerateDone("批量生成失败")
		return
	}

	a.emitTaskEvent("generate-output", "start", "开始批量生成语音...")
	a.emitGenerateOutput(fmt.Sprintf("共 %d 条文本，输出目录: %s", len(texts), outputDir))

	successCount := 0
	failCount := 0
	manifestEntries := make([]playManifestEntry, 0, len(texts))

	for i, text := range texts {
		if ctx.Err() != nil {
			a.emitGenerateDone("已停止生成")
			return
		}

		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}

		a.emitGenerateOutput(fmt.Sprintf("[%d/%d] %s", i+1, len(texts), truncate(text, 30)))
		safeName := sanitizeFileName(truncate(text, cfg.FileNameMaxLength))
		outputFile := filepath.Join(outputDir, fmt.Sprintf("%04d%s.wav", i+1, safeName))

		if err := generateFullAudioContext(ctx, cfg, engine, text, outputFile); err != nil {
			if ctx.Err() != nil {
				a.emitGenerateDone("已停止生成，已保留完成的语音及映射")
				return
			}
			failCount++
			a.emitGenerateError(fmt.Sprintf("生成失败: %s -> %v", filepath.Base(outputFile), err))
			continue
		}

		successCount++
		manifestEntries = append(manifestEntries, playManifestEntry{
			Index:   i + 1,
			Text:    text,
			WavFile: filepath.Base(outputFile),
		})
		if err := writePlayManifest(outputDir, manifestEntries); err != nil {
			a.emitGenerateError(fmt.Sprintf("保存已完成语音映射失败: %v", err))
			a.emitGenerateDone("生成已停止，请检查输出目录写权限")
			return
		}
		a.emitGenerateOutput(fmt.Sprintf("生成完成 -> %s", filepath.Base(outputFile)))
	}

	if ctx.Err() != nil {
		a.emitGenerateDone("已停止生成")
		return
	}

	a.emitGenerateDone(fmt.Sprintf("批量生成完成，成功 %d 条，失败 %d 条", successCount, failCount))
}

// RunPlay starts play mode directly in the GUI process.
func (a *App) RunPlay() {
	go a.runPlayInBackground()
}

func (a *App) runPlayInBackground() {
	ctx, cancel := context.WithCancel(context.Background())
	if !a.beginPlayTask(cancel) {
		a.emitPlayError("当前已有播放任务在运行")
		a.emitPlayDone("播放未启动")
		return
	}
	defer a.finishPlayTask()

	serial, err := a.resolvePlayDevice()
	if err != nil {
		a.emitPlayError(err.Error())
		a.emitPlayDone("播放未启动")
		return
	}
	a.cmdMu.Lock()
	a.activePlayDevice = serial
	a.cmdMu.Unlock()

	wavDir := a.resolvedPlayDir()
	texts, _ := a.GetTextList()
	wavFiles, textLookup := buildPlayPlan(texts, wavDir, a.cfg.FileNameMaxLength)
	if len(wavFiles) == 0 {
		a.emitPlayError("播放目录中没有可播放的 wav 文件")
		a.emitPlayDone("播放未启动")
		return
	}
	sessionDir, reportFile, err := createPlaySessionDir(wavDir)
	if err != nil {
		a.emitPlayError(fmt.Sprintf("创建播放结果目录失败: %v", err))
		a.emitPlayDone("播放失败")
		return
	}

	a.emitTaskEvent("play-output", "start", "开始播放模式...")
	a.emitPlayOutput(fmt.Sprintf("目标设备: %s", serial))
	a.emitPlayOutput(fmt.Sprintf("共 %d 个 wav 文件，目录: %s", len(wavFiles), wavDir))
	a.emitPlayOutput(fmt.Sprintf("结果目录: %s", sessionDir))

	results := make([]playTestResult, 0, len(wavFiles))
	passCount := 0
	failCount := 0

	for i, wavFile := range wavFiles {
		if ctx.Err() != nil {
			savePlayTestReport(reportFile, results, passCount, failCount, false)
			a.emitPlayDone("已停止播放")
			return
		}

		baseName := strings.TrimSuffix(filepath.Base(wavFile), ".wav")
		logFile := filepath.Join(sessionDir, baseName+".log")
		pngFile := filepath.Join(sessionDir, baseName+".png")
		mp4File := filepath.Join(sessionDir, baseName+".mp4")

		originalText := textLookup[wavFile]
		if originalText == "" {
			originalText = extractTextFromFileName(filepath.Base(wavFile))
		}

		result := playTestResult{
			Text:    originalText,
			LogFile: logFile,
			PngFile: pngFile,
			WavFile: wavFile,
		}

		a.emitPlayOutput(fmt.Sprintf("[%d/%d] %s", i+1, len(wavFiles), truncate(originalText, 30)))
		err := a.playWithArtifacts(ctx, serial, wavFile, logFile, pngFile, mp4File)
		if err != nil {
			if ctx.Err() != nil {
				savePlayTestReport(reportFile, results, passCount, failCount, false)
				a.emitPlayDone("已停止播放")
				return
			}

			result.Passed = false
			result.AssertInfo = fmt.Sprintf("播放失败: %v", err)
			results = append(results, result)
			failCount++
			savePlayTestReport(reportFile, results, passCount, failCount, false)
			a.emitPlayError(result.AssertInfo)
			continue
		}

		passed, assertInfo := assertLogContent(logFile, originalText)
		result.Passed = passed
		result.AssertInfo = assertInfo
		results = append(results, result)
		if passed {
			passCount++
			a.emitPlayOutput(fmt.Sprintf("断言通过: %s", filepath.Base(logFile)))
		} else {
			failCount++
			a.emitPlayError(fmt.Sprintf("断言失败: %s", assertInfo))
		}
		savePlayTestReport(reportFile, results, passCount, failCount, false)
	}

	savePlayTestReport(reportFile, results, passCount, failCount, true)
	a.emitPlayDone(fmt.Sprintf("播放模式完成，成功 %d 条，失败 %d 条", passCount, failCount))
}

func (a *App) StopPlay() error {
	a.cmdMu.Lock()
	cancel := playCancel
	serial := strings.TrimSpace(a.activePlayDevice)
	a.cmdMu.Unlock()

	if cancel != nil {
		a.emitPlayOutput("正在停止，等待资源清理...")
		cancel()
		player.StopAllPlayback()
		adb.StopAllAdbProcessesForDevice(serial)
	}
	return nil
}

func (a *App) StopGenerate() error {
	a.cmdMu.Lock()
	cancel := generateCancel
	a.cmdMu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}
