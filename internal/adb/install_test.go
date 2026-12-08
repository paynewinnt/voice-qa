package adb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func fastTestAPKInstallConfig() apkInstallConfig {
	return apkInstallConfig{
		connectionTimeout:     2 * time.Second,
		sessionCmdTimeout:     2 * time.Second,
		streamStallTimeout:    80 * time.Millisecond,
		streamResponseTimeout: 80 * time.Millisecond,
		streamTransferTimeout: 2 * time.Second,
		pushStallTimeout:      120 * time.Millisecond,
		pushTransferTimeout:   2 * time.Second,
		commitTimeout:         2 * time.Second,
		streamProgressTick:    time.Millisecond,
		pollInterval:          15 * time.Millisecond,
		healthProbeInterval:   time.Hour, // Disabled by default unless a test enables it.
		healthProbeTimeout:    200 * time.Millisecond,
	}
}

type installFake struct {
	t *testing.T

	mu sync.Mutex

	states     []string
	calls      []string
	dir        string
	remotePath string

	createOutput string
	createErr    error

	streamOutput string
	streamErr    error
	streamHook   func(ctx context.Context, size int64, onProgress func(int64)) (string, error)

	commitOutput string
	commitErr    error
	commitHook   func(ctx context.Context) (string, error)

	abandonErr error
	cleanupErr error
	rmTempErr  error
	shellTrue  error

	pushOutput    string
	pushErr       error
	pushHook      func(ctx context.Context) (string, error)
	remoteSizes   []int64
	pmInstallOut  string
	pmInstallErr  error
	pmInstallHook func(ctx context.Context) (string, error)

	cancelOnStream context.CancelFunc
	cancelOnPush   context.CancelFunc
	cancelOnCommit context.CancelFunc

	allowFallbackCommands bool
}

func (f *installFake) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *installFake) snapshotCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return nil
	}
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *installFake) run(ctx context.Context, dir string, args ...string) (string, error) {
	f.t.Helper()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > apkInstallTimeout {
		f.t.Error("ADB call lacks a bounded deadline")
		return "", errors.New("unbounded ADB command")
	}
	joined := strings.Join(args, " ")
	for _, forbidden := range []string{"uninstall", "kill-server", "pm clear", "'clear'", "'install' '-d'", "sha256sum"} {
		if strings.Contains(joined, forbidden) {
			f.t.Errorf("forbidden command: %s", joined)
			return "", errors.New("forbidden command")
		}
	}
	if !f.allowFallbackCommands {
		for _, forbidden := range []string{"push", "'pm' 'install'"} {
			if strings.Contains(joined, forbidden) {
				f.t.Errorf("unexpected fallback command: %s", joined)
				return "", errors.New("unexpected fallback command")
			}
		}
	}
	if len(args) == 0 {
		f.t.Error("empty ADB command")
		return "", errors.New("empty command")
	}
	if args[0] == "disconnect" || args[0] == "connect" {
		if len(args) != 2 || args[1] != "192.0.2.1:5555" {
			f.t.Errorf("wrong reconnect target: %q", args)
			return "", errors.New("wrong target")
		}
		f.record(args[0])
		return "connected", nil
	}
	if len(args) < 3 || args[0] != "-s" {
		f.t.Errorf("missing explicit target: %q", args)
		return "", errors.New("missing target")
	}
	switch args[2] {
	case "get-state":
		f.record("state")
		f.mu.Lock()
		state := "device"
		if len(f.states) > 0 {
			state = f.states[0]
			f.states = f.states[1:]
		}
		f.mu.Unlock()
		if state != "device" {
			return state, errors.New("exit status 1")
		}
		return state, nil
	case "wait-for-device":
		f.record("wait")
		return "", nil
	case "push":
		f.record("push")
		if len(args) != 5 || args[3] != "package.apk" || !strings.HasPrefix(args[4], "/data/local/tmp/voice-qa-apk-") {
			f.t.Errorf("unexpected push args: %q", args)
			return "", errors.New("unexpected push args")
		}
		f.mu.Lock()
		f.dir = dir
		f.remotePath = args[4]
		f.mu.Unlock()
		if f.cancelOnPush != nil {
			f.cancelOnPush()
			return "", context.Canceled
		}
		if f.pushHook != nil {
			return f.pushHook(ctx)
		}
		return f.pushOutput, f.pushErr
	case "shell":
		if reflect.DeepEqual(args[2:], ShellArgs("rm", "-f", legacyAPKCache)) {
			f.record("cleanup-legacy")
			if ctx.Err() != nil {
				f.t.Error("legacy cleanup inherited canceled context")
				return "", ctx.Err()
			}
			return "", f.cleanupErr
		}
		if reflect.DeepEqual(args[2:], ShellArgs("true")) {
			f.record("shell-true")
			return "", f.shellTrue
		}
		if len(args) == 4 && strings.Contains(args[3], "'cmd' 'package' 'install-create'") {
			f.record("install-create")
			if f.createOutput == "" && f.createErr == nil {
				return "Success: created install session [4242]", nil
			}
			return f.createOutput, f.createErr
		}
		if len(args) == 4 && strings.Contains(args[3], "'cmd' 'package' 'install-abandon'") {
			f.record("install-abandon")
			return "Success", f.abandonErr
		}
		if len(args) == 4 && strings.Contains(args[3], "'cmd' 'package' 'install-commit'") {
			f.record("install-commit")
			if f.cancelOnCommit != nil {
				f.cancelOnCommit()
				return "", context.Canceled
			}
			if f.commitHook != nil {
				return f.commitHook(ctx)
			}
			return f.commitOutput, f.commitErr
		}
		if len(args) == 4 && strings.Contains(args[3], "'pm' 'install' '-r'") {
			f.record("pm-install")
			if f.pmInstallHook != nil {
				return f.pmInstallHook(ctx)
			}
			return f.pmInstallOut, f.pmInstallErr
		}
		if len(args) == 4 && strings.Contains(args[3], "'rm' '-f' '/data/local/tmp/voice-qa-apk-") {
			f.record("rm-temp")
			if ctx.Err() != nil {
				f.t.Error("temp cleanup inherited canceled context")
				return "", ctx.Err()
			}
			return "", f.rmTempErr
		}
		if len(args) == 4 && (strings.Contains(args[3], "'stat' '-c' '%s'") || strings.Contains(args[3], "'ls' '-ln'")) {
			f.mu.Lock()
			var sz int64
			hasSize := len(f.remoteSizes) > 0
			if hasSize {
				sz = f.remoteSizes[0]
				if len(f.remoteSizes) > 1 {
					f.remoteSizes = f.remoteSizes[1:]
				}
			}
			f.mu.Unlock()
			if !hasSize {
				return "No such file or directory", errors.New("exit status 1")
			}
			return strconv.FormatInt(sz, 10), nil
		}
	}
	f.t.Errorf("unexpected command: %q", args)
	return "", errors.New("unexpected command")
}

func (f *installFake) stream(ctx context.Context, serial, sessionID, localPath string, size int64, cfg apkInstallConfig, onProgress func(int64)) (string, error) {
	f.t.Helper()
	f.record("install-write")
	f.mu.Lock()
	f.dir = filepath.Dir(localPath)
	f.mu.Unlock()
	content, err := os.ReadFile(localPath)
	if err != nil || string(content) != "apk fixture" {
		f.t.Errorf("bad local APK copy: %s %v", content, err)
		return "", errors.New("invalid local copy")
	}
	if f.cancelOnStream != nil {
		f.cancelOnStream()
		return "", context.Canceled
	}
	if f.streamHook != nil {
		return f.streamHook(ctx, size, onProgress)
	}
	if onProgress != nil {
		onProgress(size / 2)
		onProgress(size)
	}
	if f.streamOutput == "" && f.streamErr == nil {
		return fmt.Sprintf("Success: streamed %d bytes", size), nil
	}
	return f.streamOutput, f.streamErr
}

func installFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "同版本 带空格_signed.apk")
	if err := os.WriteFile(path, []byte("apk fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertInstallCalls(t *testing.T, f *installFake, want []string) {
	t.Helper()
	got := f.snapshotCalls()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("calls=%v want=%v", got, want)
	}
	f.mu.Lock()
	dir := f.dir
	f.mu.Unlock()
	if dir != "" {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("local staging not cleaned: %v", err)
		}
	}
}

func TestInstallAPKStreamsSuccessfullyWithoutDeviceCache(t *testing.T) {
	f := &installFake{t: t, commitOutput: "Success\r\n"}
	source := installFixture(t)
	var stages []string
	message, err := installAPK(context.Background(), "192.0.2.1:5555", source, func(s string) { stages = append(stages, s) }, fastTestAPKInstallConfig(), f.run, f.stream)
	if err != nil || !strings.Contains(message, "直接流式覆盖") || !strings.Contains(message, "保留应用数据") {
		t.Fatalf("install: %s %v", message, err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-commit"})
	joined := strings.Join(stages, "\n")
	if !strings.Contains(joined, "正在直接流式传输：") || !strings.Contains(joined, "100.0%") {
		t.Fatalf("missing real streaming progress: %v", stages)
	}
	if data, err := os.ReadFile(source); err != nil || string(data) != "apk fixture" {
		t.Fatal("original APK modified")
	}
}

func TestInstallAPKReconnectsOnlyOfflineNetworkTarget(t *testing.T) {
	f := &installFake{t: t, states: []string{"offline", "offline", "device"}, commitOutput: "Success"}
	_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if err != nil {
		t.Fatal(err)
	}
	assertInstallCalls(t, f, []string{"state", "disconnect", "connect", "state", "wait", "state", "cleanup-legacy", "install-create", "install-write", "install-commit"})
}

func TestInstallAPKDoesNotReconnectUnauthorizedOrUSBDevice(t *testing.T) {
	for _, state := range []string{"unauthorized", "offline"} {
		t.Run(state, func(t *testing.T) {
			serial := "usb-device"
			if state == "unauthorized" {
				serial = "192.0.2.1:5555"
			}
			f := &installFake{t: t, states: []string{state}}
			if _, err := installAPK(context.Background(), serial, installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream); err == nil {
				t.Fatal("invalid device accepted")
			}
			assertInstallCalls(t, f, []string{"state"})
		})
	}
}

func TestInstallAPKFallbacksToPushAndDeletesTempFileWhenStreamStalls(t *testing.T) {
	f := &installFake{
		t:                     t,
		allowFallbackCommands: true,
		streamErr:             fmt.Errorf("%w（连续 60s 无数据写入）", errAPKStreamStalled),
		shellTrue:             errors.New("transport wedged"),
		pushOutput:            "1 file pushed",
		pmInstallOut:          "Success",
	}
	var stages []string
	msg, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), func(s string) { stages = append(stages, s) }, fastTestAPKInstallConfig(), f.run, f.stream)
	if err != nil || !strings.Contains(msg, "临时传输覆盖安装") || !strings.Contains(msg, "已清理设备临时文件") {
		t.Fatalf("fallback install failed: %q %v", msg, err)
	}
	assertInstallCalls(t, f, []string{
		"state", "cleanup-legacy",
		"install-create", "install-write", "install-abandon",
		"state", "shell-true", "disconnect", "connect", "state",
		"push", "pm-install", "rm-temp",
	})
	if !strings.Contains(strings.Join(stages, "\n"), "自动切换为临时传输覆盖安装") {
		t.Fatalf("missing fallback progress notice: %v", stages)
	}
}

func TestInstallAPKRetriesAbandonAfterReconnectWhenTransportWedged(t *testing.T) {
	f := &installFake{
		t:                     t,
		allowFallbackCommands: true,
		streamErr:             fmt.Errorf("%w", errAPKStreamStalled),
		abandonErr:            errors.New("socket timeout"),
		shellTrue:             errors.New("socket timeout"),
		pushOutput:            "1 file pushed",
		pmInstallOut:          "Success",
	}
	_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if err != nil {
		t.Fatal(err)
	}
	assertInstallCalls(t, f, []string{
		"state", "cleanup-legacy",
		"install-create", "install-write", "install-abandon",
		"state", "shell-true", "disconnect", "connect", "state",
		"install-abandon",
		"push", "pm-install", "rm-temp",
	})
}

func TestInstallAPKFallbacksWhenInstallCreateUnsupported(t *testing.T) {
	f := &installFake{
		t:                     t,
		allowFallbackCommands: true,
		createOutput:          "/system/bin/sh: cmd: not found",
		createErr:             errors.New("exit status 127"),
		pushOutput:            "1 file pushed",
		pmInstallOut:          "Success",
	}
	msg, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if err != nil || !strings.Contains(msg, "临时传输覆盖安装") {
		t.Fatalf("expected fallback install success: %q %v", msg, err)
	}
	assertInstallCalls(t, f, []string{
		"state", "cleanup-legacy", "install-create",
		"state", "shell-true", "push", "pm-install", "rm-temp",
	})
}

func TestInstallAPKDoesNotFallbackOnDeterministicPMError(t *testing.T) {
	f := &installFake{
		t:            t,
		streamOutput: "Failure [INSTALL_FAILED_INSUFFICIENT_STORAGE]",
		streamErr:    errors.New("exit status 1"),
	}
	_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if err == nil || !strings.Contains(err.Error(), "存储空间") {
		t.Fatalf("expected storage error without fallback: %v", err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-abandon"})
}

func TestInstallAPKPreservesPackageManagerDiagnosticsOnCommit(t *testing.T) {
	for _, tc := range []struct{ output, hint string }{
		{"Failure [INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match]", "签名"},
		{"Failure [INSTALL_FAILED_VERSION_DOWNGRADE]", "versionCode"},
		{"Failure [INSTALL_FAILED_INSUFFICIENT_STORAGE]", "存储空间"},
		{"Failure [INSTALL_FAILED_NO_MATCHING_ABIS]", "CPU 架构"},
		{"Failure [INSTALL_PARSE_FAILED_NO_CERTIFICATES]", "签名无效"},
		{"Failure [INSTALL_FAILED_USER_RESTRICTED]", "安装授权"},
		{"Failure [INSTALL_FAILED_ALREADY_EXISTS]", "已使用 -r"},
		{"vendor-specific install failure", "vendor-specific"},
	} {
		t.Run(tc.output, func(t *testing.T) {
			f := &installFake{t: t, commitOutput: tc.output}
			_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
			if err == nil || !strings.Contains(err.Error(), tc.hint) || !strings.Contains(err.Error(), tc.output) {
				t.Fatalf("lost diagnosis: %v", err)
			}
			want := []string{"state", "cleanup-legacy", "install-create", "install-write", "install-commit"}
			if apkDeterministicPMError(tc.output) {
				want = append(want, "install-abandon")
			}
			assertInstallCalls(t, f, want)
		})
	}
}

func TestInstallAPKDoesNotRetryOrFallbackOnUncertainCommit(t *testing.T) {
	for _, err := range []error{context.DeadlineExceeded, errors.New("exit status 1")} {
		f := &installFake{t: t, commitErr: err, commitOutput: "error: closed; connection closed"}
		_, got := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
		if got == nil || !strings.Contains(got.Error(), "结果尚不确定") {
			t.Fatalf("uncertain commit: %v", got)
		}
		assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-commit"})
	}
}

func TestInstallAPKCancellationDuringStreamAbandonsWithoutFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &installFake{t: t, cancelOnStream: cancel}
	_, err := installAPK(ctx, "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "原应用未受影响") {
		t.Fatalf("cancellation: %v", err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-abandon"})
}

func TestInstallAPKCancellationDuringPushCleansTempRemoteAndSkipsPMInstall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &installFake{
		t:                     t,
		allowFallbackCommands: true,
		streamErr:             errAPKStreamStalled,
		cancelOnPush:          cancel,
	}
	_, err := installAPK(ctx, "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "已清理设备临时文件") {
		t.Fatalf("push cancel: %v", err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-abandon", "state", "shell-true", "push", "rm-temp"})
}

func TestInstallAPKPushStallAbortsAndCleansRemoteFile(t *testing.T) {
	cfg := fastTestAPKInstallConfig()
	cfg.pollInterval = 15 * time.Millisecond
	cfg.pushStallTimeout = 50 * time.Millisecond
	f := &installFake{
		t:                     t,
		allowFallbackCommands: true,
		streamErr:             errAPKStreamStalled,
		remoteSizes:           []int64{4},
		pushHook: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, cfg, f.run, f.stream)
	if !errors.Is(err, errAPKPushStalled) {
		t.Fatalf("expected push stall error, got: %v", err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-abandon", "state", "shell-true", "push", "rm-temp"})
}

func TestInstallAPKHealthMonitorDetectsOfflineMidCommit(t *testing.T) {
	cfg := fastTestAPKInstallConfig()
	cfg.healthProbeInterval = 15 * time.Millisecond
	cfg.commitTimeout = 5 * time.Second
	f := &installFake{
		t:      t,
		states: []string{"device", "offline"},
		commitHook: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	start := time.Now()
	_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, cfg, f.run, f.stream)
	if err == nil || !errors.Is(err, errAPKDeviceOffline) || !strings.Contains(err.Error(), "结果尚不确定") {
		t.Fatalf("expected offline mid-commit error, got: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("health monitor did not abort promptly: %s", time.Since(start))
	}
}

func TestInstallAPKCleanupFailureDoesNotHideSuccessfulInstall(t *testing.T) {
	f := &installFake{t: t, commitOutput: "Success", cleanupErr: errors.New("offline")}
	message, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if err != nil || !strings.Contains(message, "安装成功") || !strings.Contains(message, "清理失败") {
		t.Fatalf("cleanup status: %s %v", message, err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-commit"})
}

func TestInstallAPKCleanupFailurePreservesInstallError(t *testing.T) {
	commitErr := errors.New("install rejected")
	f := &installFake{t: t, commitErr: commitErr, commitOutput: "Failure [INSTALL_FAILED_USER_RESTRICTED]", cleanupErr: errors.New("offline")}
	_, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if !errors.Is(err, commitErr) || !strings.Contains(err.Error(), "清理失败") || !strings.Contains(err.Error(), "安装授权") {
		t.Fatalf("lost original error or cleanup warning: %v", err)
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-commit", "install-abandon"})
}

func TestInstallAPKCanceledBeforeStartDoesNotTouchDevice(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &installFake{t: t}
	_, err := installAPK(ctx, "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	assertInstallCalls(t, f, nil)
}

func TestInstallAPKDoesNotAcceptSuccessOnNonzeroExit(t *testing.T) {
	f := &installFake{t: t, commitOutput: "Success", commitErr: errors.New("exit status 1")}
	if _, err := installAPK(context.Background(), "192.0.2.1:5555", installFixture(t), nil, fastTestAPKInstallConfig(), f.run, f.stream); err == nil {
		t.Fatal("accepted Success with a failed command")
	}
	assertInstallCalls(t, f, []string{"state", "cleanup-legacy", "install-create", "install-write", "install-commit"})
}

func TestInstallAPKLocalCopyRejectsInvalidFiles(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.apk")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{empty, filepath.Dir(empty), empty + ".missing"} {
		f := &installFake{t: t}
		if _, err := installAPK(context.Background(), "192.0.2.1:5555", source, nil, fastTestAPKInstallConfig(), f.run, f.stream); err == nil {
			t.Fatal("invalid APK accepted")
		}
		assertInstallCalls(t, f, []string{"state"})
	}
}

func readADBProtocolMessage(conn net.Conn) (string, error) {
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(conn, lenBuf); err != nil {
		return "", err
	}
	n, err := strconv.ParseInt(string(lenBuf), 16, 32)
	if err != nil {
		return "", err
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return "", err
	}
	return string(payload), nil
}

func TestStreamAPKToADBSessionProtocolSuccessAndStall(t *testing.T) {
	payload := strings.Repeat("A", 128*1024+17)
	apkPath := filepath.Join(t.TempDir(), "package.apk")
	if err := os.WriteFile(apkPath, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("success", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var gotTransport, gotExec string
		var received []byte
		serverErr := make(chan error, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				serverErr <- err
				return
			}
			defer conn.Close()
			gotTransport, err = readADBProtocolMessage(conn)
			if err != nil {
				serverErr <- err
				return
			}
			_, _ = io.WriteString(conn, "OKAY")
			gotExec, err = readADBProtocolMessage(conn)
			if err != nil {
				serverErr <- err
				return
			}
			_, _ = io.WriteString(conn, "OKAY")
			received = make([]byte, len(payload))
			if _, err := io.ReadFull(conn, received); err != nil {
				serverErr <- err
				return
			}
			_, _ = fmt.Fprintf(conn, "Success: streamed %d bytes\n", len(payload))
			serverErr <- nil
		}()

		var progressPoints []int64
		out, err := streamAPKToADBSessionAt(context.Background(), ln.Addr().String(), "192.0.2.1:5555", "9988", apkPath, int64(len(payload)), fastTestAPKInstallConfig(), func(sent int64) {
			progressPoints = append(progressPoints, sent)
		})
		if err != nil {
			t.Fatalf("stream failed: %v (output=%q)", err, out)
		}
		if err := <-serverErr; err != nil {
			t.Fatalf("mock adb server error: %v", err)
		}
		if gotTransport != "host:transport:192.0.2.1:5555" {
			t.Fatalf("transport=%q", gotTransport)
		}
		wantExec := fmt.Sprintf("exec:cmd package install-write -S %d 9988 base.apk -", len(payload))
		if gotExec != wantExec {
			t.Fatalf("exec=%q want=%q", gotExec, wantExec)
		}
		if string(received) != payload {
			t.Fatal("streamed bytes mismatch")
		}
		if !apkStreamWriteSucceeded(out, int64(len(payload))) {
			t.Fatalf("unexpected write output: %q", out)
		}
		if len(progressPoints) == 0 || progressPoints[len(progressPoints)-1] != int64(len(payload)) {
			t.Fatalf("missing progress updates: %v", progressPoints)
		}
	})

	t.Run("response stall aborts promptly", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		releaseServer := make(chan struct{})
		defer close(releaseServer)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = readADBProtocolMessage(conn)
			_, _ = io.WriteString(conn, "OKAY")
			_, _ = readADBProtocolMessage(conn)
			_, _ = io.WriteString(conn, "OKAY")
			_, _ = io.CopyN(io.Discard, conn, int64(len(payload)))
			<-releaseServer
		}()

		cfg := fastTestAPKInstallConfig()
		cfg.streamResponseTimeout = 60 * time.Millisecond
		start := time.Now()
		_, err = streamAPKToADBSessionAt(context.Background(), ln.Addr().String(), "192.0.2.1:5555", "9988", apkPath, int64(len(payload)), cfg, nil)
		if !errors.Is(err, errAPKStreamStalled) {
			t.Fatalf("expected stall error, got %v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("stall timeout took too long: %s", time.Since(start))
		}
	})

	t.Run("adb FAIL returns error immediately", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = readADBProtocolMessage(conn)
			_, _ = io.WriteString(conn, "OKAY")
			_, _ = readADBProtocolMessage(conn)
			msg := "closed"
			_, _ = fmt.Fprintf(conn, "FAIL%04x%s", len(msg), msg)
		}()

		_, err = streamAPKToADBSessionAt(context.Background(), ln.Addr().String(), "192.0.2.1:5555", "9988", apkPath, int64(len(payload)), fastTestAPKInstallConfig(), nil)
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("expected FAIL rejection, got %v", err)
		}
	})
}

func TestInstallAPKRequiresUnambiguousSuccess(t *testing.T) {
	for _, output := range []string{"", "no Success marker", "Failure [Success]", "Success\nFailure [INSTALL_FAILED_INVALID_APK]"} {
		if apkInstallSucceeded(output) {
			t.Fatalf("false success: %q", output)
		}
	}
}

func TestDeviceStateIgnoresDaemonStartupMessages(t *testing.T) {
	if got := apkDeviceState("* daemon not running; starting now at tcp:5037\n* daemon started successfully\ndevice\n"); got != "device" {
		t.Fatalf("state=%q", got)
	}
	if got := apkDeviceState("error: device 'fake' not found"); got != "" {
		t.Fatalf("false online state: %q", got)
	}
}

func TestRunAPKCommandUsesWorkingDirectoryAndHonorsDeadline(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	oldPath := adbPath
	adbPath = executable
	t.Cleanup(func() { adbPath = oldPath })
	t.Setenv("VOICE_QA_APK_COMMAND_HELPER", "1")
	dir := filepath.Join(t.TempDir(), "中文 临时目录")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.apk"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := runAPKCommand(ctx, dir, "-test.run=^TestAPKCommandHelper$", "--", "package.apk")
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Contents string
		Args     []string
	}
	if err := json.Unmarshal([]byte(output), &data); err != nil {
		t.Fatal(err)
	}
	if data.Contents != "data" || !reflect.DeepEqual(data.Args, []string{"package.apk"}) {
		t.Fatalf("working directory/arguments not preserved: %s", output)
	}
	shortCtx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	start := time.Now()
	_, err = runAPKCommand(shortCtx, dir, "-test.run=^TestAPKCommandHelper$", "--", "block")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("timeout failed: %v (%s)", err, time.Since(start))
	}
}

func TestAPKCommandHelper(t *testing.T) {
	if os.Getenv("VOICE_QA_APK_COMMAND_HELPER") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 1 && args[0] == "block" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	content, err := os.ReadFile(args[0])
	if err != nil {
		os.Exit(2)
	}
	_ = json.NewEncoder(os.Stdout).Encode(struct {
		Contents string
		Args     []string
	}{string(content), args})
	os.Exit(0)
}
