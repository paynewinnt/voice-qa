package adb

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseFFmpegProbeOutput(t *testing.T) {
	staticSample := `
Input #0, mov,mp4, from 'raw.mp4':
  Duration: 00:00:10.04, start: 0.000000, bitrate: 30 kb/s
  [Parsed_showinfo_0 @ 0x1] n:   0 pts:      0 pts_time:0       duration: 451663
  [Parsed_showinfo_0 @ 0x1] n:   1 pts: 451663 pts_time:5.018478 duration: 451663
frame=    2 fps=0.0 q=-0.0 Lsize=N/A time=00:00:10.03 bitrate=N/A
`
	probe := parseFFmpegProbeOutput(staticSample)
	if probe.Frames != 2 {
		t.Fatalf("expected 2 frames, got %d", probe.Frames)
	}
	if probe.Duration < 10*time.Second || probe.Duration > 10100*time.Millisecond {
		t.Fatalf("unexpected duration: %v", probe.Duration)
	}
	if probe.LastFramePTS < 5010*time.Millisecond || probe.LastFramePTS > 5030*time.Millisecond {
		t.Fatalf("unexpected lastFramePTS: %v", probe.LastFramePTS)
	}
}

func TestComputeRecordingTargetDuration(t *testing.T) {
	// 1. 15.7s static recording truncated by MPEG4Writer to 10.04s -> restore 15.7s
	got := computeRecordingTargetDuration(15700*time.Millisecond, 180, rawVideoProbe{
		Frames:       2,
		Duration:     10040 * time.Millisecond,
		LastFramePTS: 5018 * time.Millisecond,
	})
	if got != 15700*time.Millisecond {
		t.Fatalf("expected 15.7s, got %v", got)
	}

	// 2. 7s static recording inflated by MPEG4Writer to 10.08s (last frame at 5.04s) -> keep accurate 7s
	got = computeRecordingTargetDuration(7*time.Second, 180, rawVideoProbe{
		Frames:       2,
		Duration:     10080 * time.Millisecond,
		LastFramePTS: 5038 * time.Millisecond,
	})
	if got != 7*time.Second {
		t.Fatalf("expected 7s, got %v", got)
	}

	// 3. Dynamic recording where last real frame is at 18.75s -> never cut real frames
	got = computeRecordingTargetDuration(18500*time.Millisecond, 180, rawVideoProbe{
		Frames:       236,
		Duration:     18760 * time.Millisecond,
		LastFramePTS: 18746 * time.Millisecond,
	})
	if got != 18996*time.Millisecond {
		t.Fatalf("expected >= lastFramePTS+250ms (18.996s), got %v", got)
	}

	// 4. Short 2s single-frame static recording -> extend to 2s
	got = computeRecordingTargetDuration(2*time.Second, 180, rawVideoProbe{
		Frames:       1,
		Duration:     33 * time.Millisecond,
		LastFramePTS: 0,
	})
	if got != 2*time.Second {
		t.Fatalf("expected 2s, got %v", got)
	}
}

func TestParseDisplayOnFromPowerDump(t *testing.T) {
	if !parseDisplayOnFromPowerDump("  Display Power: state=ON\n  mWakefulness=Awake\n") {
		t.Fatal("expected awake display to report true")
	}
	if parseDisplayOnFromPowerDump("  Display Power: state=OFF\n  mWakefulness=Asleep\n  mScreenOn=false\n") {
		t.Fatal("expected sleeping display to report false")
	}
}

func TestIsOfflinePullError(t *testing.T) {
	if !isOfflinePullError("adb: error: failed to get feature set: device offline", nil) {
		t.Fatal("expected device offline to be detected")
	}
	if !isOfflinePullError("adb.exe: error: device '192.168.1.111:5555' not found", nil) {
		t.Fatal("expected device not found to be detected")
	}
	if isOfflinePullError("remote object '/sdcard/recording_tmp.mp4' does not exist", nil) {
		t.Fatal("missing remote file must not be treated as offline")
	}
}

func TestFinalizeScreenRecordingFallbackWhenFFmpegMissing(t *testing.T) {
	tmp := t.TempDir()
	raw := filepath.Join(tmp, "raw.mp4")
	norm := filepath.Join(tmp, "norm.mp4")
	if err := os.WriteFile(raw, []byte("raw-mp4-bytes"), 0644); err != nil {
		t.Fatal(err)
	}

	stats, finalPath := finalizeScreenRecording(filepath.Join(tmp, "nonexistent-ffmpeg"), raw, norm, 15*time.Second, 180)
	if stats.Normalized {
		t.Fatalf("expected Normalized=false when ffmpeg missing, got %+v", stats)
	}
	if finalPath != raw {
		t.Fatalf("expected fallback to raw path %q, got %q", raw, finalPath)
	}
	if stats.NormalizeWarning == "" {
		t.Fatal("expected NormalizeWarning when ffmpeg missing")
	}
}

func TestFinalizeScreenRecordingRealFFmpeg(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed in PATH on test host")
	}
	tmp := t.TempDir()
	raw := filepath.Join(tmp, "raw.mp4")
	norm := filepath.Join(tmp, "norm.mp4")

	// Synthesize a 2-frame ultra-low-fps (0.2 fps, 10s) video matching RK356x static screenrecord output
	gen := exec.Command(
		ffmpegBin, "-y", "-hide_banner",
		"-f", "lavfi", "-i", "color=c=blue:s=320x200:r=0.2:d=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		raw,
	)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("unable to synthesize fixture video with local ffmpeg: %v (%s)", err, string(out))
	}

	stats, finalPath := finalizeScreenRecording(ffmpegBin, raw, norm, 15500*time.Millisecond, 180)
	if !stats.Normalized || finalPath != norm {
		t.Fatalf("expected successful normalization, got stats=%+v path=%q", stats, finalPath)
	}
	if stats.RawFrames > 3 {
		t.Fatalf("expected fixture to have <=3 raw frames, got %d", stats.RawFrames)
	}
	if stats.FinalFrames < 440 || stats.FinalFrames > 490 {
		t.Fatalf("expected ~465 final frames for 15.5s@30fps, got %d", stats.FinalFrames)
	}

	// Re-probe normalized output to verify duration and frame count
	verifyOut, err := exec.Command(ffmpegBin, "-hide_banner", "-i", norm, "-vf", "showinfo", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to verify normalized MP4: %v (%s)", err, string(verifyOut))
	}
	verify := parseFFmpegProbeOutput(string(verifyOut))
	if verify.Frames < 440 || verify.Duration < 15*time.Second || verify.Duration > 16*time.Second {
		t.Fatalf("unexpected verified MP4 probe: %+v", verify)
	}
}

func TestMoveOrCopyFileAtomicUnicodePath(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "raw.mp4")
	dst := filepath.Join(tmp, "中文目录", "录屏测试-20261125.mp4")
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("sample-mp4-content")
	if err := os.WriteFile(src, payload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := moveOrCopyFileAtomic(src, dst); err != nil {
		t.Fatalf("moveOrCopyFileAtomic failed: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected destination content: %q err=%v", string(got), err)
	}
}

func TestLiveScreenrecordSmoke(t *testing.T) {
	target := strings.TrimSpace(os.Getenv("VOICE_QA_LIVE_RECORD_TARGET"))
	if target == "" {
		t.Skip("set VOICE_QA_LIVE_RECORD_TARGET to run live screenrecord smoke test")
	}

	outPath := filepath.Join(t.TempDir(), "中文测试录屏", "live-screenrecord.mp4")
	t0 := time.Now()
	recorder, err := StartVideoRecordingForDevice(target, outPath, 60)
	if err != nil {
		t.Fatalf("StartVideoRecordingForDevice(%s) failed: %v", target, err)
	}
	startElapsed := time.Since(t0)
	t.Logf("StartVideoRecordingForDevice took %v", startElapsed)

	// Record for 12s (the exact window where raw RK356x static screenrecord only writes 2 frames / 10.07s)
	time.Sleep(12 * time.Second)

	stopT0 := time.Now()
	if err := recorder.Stop(); err != nil {
		t.Fatalf("recorder.Stop() failed: %v", err)
	}
	stopElapsed := time.Since(stopT0)
	stats := recorder.Stats()
	t.Logf("Stop took %v, stats=%+v", stopElapsed, stats)

	if !stats.Normalized {
		t.Fatalf("expected CFR normalization to run, warning=%q", stats.NormalizeWarning)
	}
	if stats.FinalDuration < 11500*time.Millisecond || stats.FinalDuration > 13500*time.Millisecond {
		t.Fatalf("expected final duration ~12s, got %v", stats.FinalDuration)
	}
	if stats.FinalFrames < 330 {
		t.Fatalf("expected >=330 frames for ~12s@30fps, got %d", stats.FinalFrames)
	}

	info, err := os.Stat(outPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("saved video missing or empty: err=%v info=%v", err, info)
	}
	t.Logf("Saved normalized MP4: %s (%d bytes)", outPath, info.Size())

	verifyOut, err := exec.Command(findFFmpeg(), "-hide_banner", "-i", outPath, "-vf", "showinfo", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg verification failed: %v (%s)", err, string(verifyOut))
	}
	verified := parseFFmpegProbeOutput(string(verifyOut))
	t.Logf("Verified MP4 via ffmpeg: frames=%d duration=%v lastFramePTS=%v", verified.Frames, verified.Duration, verified.LastFramePTS)
	if verified.Frames < 330 || verified.Duration < 11500*time.Millisecond {
		t.Fatalf("verified MP4 still incomplete: %+v", verified)
	}
}
