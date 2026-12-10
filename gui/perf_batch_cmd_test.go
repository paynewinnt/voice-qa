package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"voice-qa/internal/adb"
)

func TestAdbOutputStreamerEmitsLinesAndCapsBytes(t *testing.T) {
	var mu sync.Mutex
	var emitted []string
	streamer := newAdbOutputStreamer(32, func(line string) {
		mu.Lock()
		emitted = append(emitted, line)
		mu.Unlock()
	})

	_, _ = streamer.Write([]byte("line-1\r\nline-2\npart"))
	_, _ = streamer.Write([]byte("-3\nfinal-no-newline"))
	streamer.Flush()

	mu.Lock()
	gotLines := append([]string(nil), emitted...)
	mu.Unlock()

	wantLines := []string{"line-1", "line-2", "part-3", "final-no-newline"}
	if strings.Join(gotLines, "|") != strings.Join(wantLines, "|") {
		t.Fatalf("emitted lines = %v, want %v", gotLines, wantLines)
	}
	if streamer.EmittedCount() != 4 {
		t.Fatalf("EmittedCount = %d, want 4", streamer.EmittedCount())
	}
	if !strings.Contains(streamer.String(), "已截断") {
		t.Fatalf("expected truncated marker in %q", streamer.String())
	}
}

func TestIsManualRecordingDeviceAndCancelGuards(t *testing.T) {
	app := NewApp()
	if app.isManualRecordingDevice("192.168.31.76:5555") {
		t.Fatal("expected false when no recorder active")
	}
	app.cmdMu.Lock()
	app.manualRecorder = &adb.VideoRecorder{}
	app.manualRecordSerial = "192.168.31.76:5555"
	app.cmdMu.Unlock()

	if !app.isManualRecordingDevice("192.168.31.76:5555") {
		t.Fatal("expected true for active recording serial")
	}
	if app.isManualRecordingDevice("192.168.31.80:5555") {
		t.Fatal("expected false for different serial")
	}

	if app.CancelAdbCommand() {
		t.Fatal("CancelAdbCommand should return false when idle")
	}
	if app.CancelPerfLaunchBatch() {
		t.Fatal("CancelPerfLaunchBatch should return false when idle")
	}

	ctx, cancel := context.WithCancel(context.Background())
	app.adbCmdMu.Lock()
	app.adbCmdCancel = cancel
	app.adbCmdMu.Unlock()
	if !app.CancelAdbCommand() {
		t.Fatal("CancelAdbCommand should return true when active")
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected adb command context to be canceled")
	}

	batchCtx, batchCancel := context.WithCancel(context.Background())
	app.cmdMu.Lock()
	app.perfBatchCancel = batchCancel
	app.cmdMu.Unlock()
	if !app.CancelPerfLaunchBatch() {
		t.Fatal("CancelPerfLaunchBatch should return true when active")
	}
	select {
	case <-batchCtx.Done():
	default:
		t.Fatal("expected batch context to be canceled")
	}
}

func TestSleepWithContextExitsImmediatelyOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	if perfSleepContext(ctx, 5*time.Second) {
		t.Fatal("expected perfSleepContext to return false when canceled")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("perfSleepContext took too long after cancel: %v", elapsed)
	}
}
