package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voice-qa/internal/config"
)

func TestParseLogcatExcludeTerms(t *testing.T) {
	got := parseLogcatExcludeTerms(" SurfaceFlinger, chatty；AudioFlinger | Binder Proxy ， surfaceflinger ;\nHeartbeat \r\n ")
	want := []string{"surfaceflinger", "chatty", "audioflinger", "binder proxy", "heartbeat"}
	if len(got) != len(want) {
		t.Fatalf("parseLogcatExcludeTerms() len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parseLogcatExcludeTerms()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if empty := parseLogcatExcludeTerms(" , ; | \n "); len(empty) != 0 {
		t.Fatalf("parseLogcatExcludeTerms(empty) = %v, want empty", empty)
	}
}

func TestNormalizeLogcatContextLines(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{-5, 0},
		{0, 0},
		{5, 5},
		{maxLogcatContextLines, maxLogcatContextLines},
		{maxLogcatContextLines + 99, maxLogcatContextLines},
	}
	for _, tc := range cases {
		if got := normalizeLogcatContextLines(tc.in); got != tc.want {
			t.Fatalf("normalizeLogcatContextLines(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestFilterLogcatWithOptions_ContextMergeAndSeparators(t *testing.T) {
	raw := strings.Join([]string{
		"12-09 14:00:00.001 D/App(100): line-1",
		"12-09 14:00:00.002 D/App(100): line-2",
		"12-09 14:00:00.003 E/App(100): FATAL EXCEPTION one",
		"12-09 14:00:00.004 D/App(100): line-4",
		"12-09 14:00:00.005 E/App(100): FATAL EXCEPTION two",
		"12-09 14:00:00.006 D/App(100): line-6",
		"12-09 14:00:00.007 D/App(100): line-7",
		"12-09 14:00:00.008 D/App(100): line-8",
		"12-09 14:00:00.009 D/App(100): line-9",
		"12-09 14:00:00.010 E/App(100): FATAL EXCEPTION three",
		"12-09 14:00:00.011 D/App(100): line-11",
	}, "\r\n") + "\r\n"

	// Hit indices: 2, 4, 9. With before=1, after=1:
	// [1..3] and [3..5] merge to [1..5]; [8..10] is disjoint with omitted indices 6,7 (2 lines).
	got := filterLogcatWithOptions(raw, logcatFilterOptions{
		Keyword:       "fatal exception",
		ContextBefore: 1,
		ContextAfter:  1,
	})
	if got.MatchedLines != 3 {
		t.Fatalf("MatchedLines = %d, want 3", got.MatchedLines)
	}
	if got.DisplayedLines != 8 {
		t.Fatalf("DisplayedLines = %d, want 8", got.DisplayedLines)
	}
	if got.ExcludedLines != 0 {
		t.Fatalf("ExcludedLines = %d, want 0", got.ExcludedLines)
	}
	wantLines := []string{
		"12-09 14:00:00.002 D/App(100): line-2",
		"12-09 14:00:00.003 E/App(100): FATAL EXCEPTION one",
		"12-09 14:00:00.004 D/App(100): line-4",
		"12-09 14:00:00.005 E/App(100): FATAL EXCEPTION two",
		"12-09 14:00:00.006 D/App(100): line-6",
		"-- 省略 2 行 --",
		"12-09 14:00:00.009 D/App(100): line-9",
		"12-09 14:00:00.010 E/App(100): FATAL EXCEPTION three",
		"12-09 14:00:00.011 D/App(100): line-11",
	}
	if got.Output != strings.Join(wantLines, "\n") {
		t.Fatalf("Output mismatch:\ngot:\n%s\nwant:\n%s", got.Output, strings.Join(wantLines, "\n"))
	}

	// Adjacent intervals (before=2, after=2 on hits 2, 4, 9):
	// [0..6] and [7..10] touch with 0 omitted lines -> no separator emitted.
	touching := filterLogcatWithOptions(raw, logcatFilterOptions{
		Keyword:       "FATAL EXCEPTION",
		ContextBefore: 2,
		ContextAfter:  2,
	})
	if strings.Contains(touching.Output, "-- 省略") {
		t.Fatalf("unexpected separator for touching intervals:\n%s", touching.Output)
	}
	if touching.DisplayedLines != 11 {
		t.Fatalf("touching DisplayedLines = %d, want 11", touching.DisplayedLines)
	}
}

func TestFilterLogcatWithOptions_ExcludeBeforeKeywordAndContext(t *testing.T) {
	raw := strings.Join([]string{
		"12-09 14:00:00.001 D/SurfaceFlinger(10): noise 1",
		"12-09 14:00:00.002 D/MyApp(100): before trigger",
		"12-09 14:00:00.003 I/chatty(10): identical 3 lines",
		"12-09 14:00:00.004 E/MyApp(100): real error occurred",
		"12-09 14:00:00.005 D/SurfaceFlinger(10): noise 2",
		"12-09 14:00:00.006 E/MyApp(100):     at com.example.Main.run(Main.java:42)",
		"12-09 14:00:00.007 D/MyApp(100): HarmlessError ignored",
		"12-09 14:00:00.008 D/MyApp(100): after ignored entry",
	}, "\n")

	// Excluding SurfaceFlinger, chatty, and HarmlessError first ensures:
	// 1. No excluded line appears in context or consumes context line budget.
	// 2. HarmlessError does not match "error" and does not pull in line-8 as context.
	got := filterLogcatWithOptions(raw, logcatFilterOptions{
		Keyword:        "error",
		ExcludeKeyword: "SurfaceFlinger, chatty | HarmlessError",
		ContextBefore:  1,
		ContextAfter:   1,
	})
	if got.ExcludedLines != 4 {
		t.Fatalf("ExcludedLines = %d, want 4", got.ExcludedLines)
	}
	if got.MatchedLines != 1 {
		t.Fatalf("MatchedLines = %d, want 1", got.MatchedLines)
	}
	if got.DisplayedLines != 3 {
		t.Fatalf("DisplayedLines = %d, want 3", got.DisplayedLines)
	}
	want := strings.Join([]string{
		"12-09 14:00:00.002 D/MyApp(100): before trigger",
		"12-09 14:00:00.004 E/MyApp(100): real error occurred",
		"12-09 14:00:00.006 E/MyApp(100):     at com.example.Main.run(Main.java:42)",
	}, "\n")
	if got.Output != want {
		t.Fatalf("Output mismatch:\ngot:\n%s\nwant:\n%s", got.Output, want)
	}

	// Exclude-only (no keyword) drops unwanted lines cleanly.
	excludeOnly := filterLogcatWithOptions(raw, logcatFilterOptions{
		ExcludeKeyword: "SurfaceFlinger；chatty",
	})
	if excludeOnly.ExcludedLines != 3 || excludeOnly.MatchedLines != 5 || excludeOnly.DisplayedLines != 5 {
		t.Fatalf("excludeOnly stats = %+v, want excluded=3 matched=5 displayed=5", excludeOnly)
	}
	if strings.Contains(excludeOnly.Output, "SurfaceFlinger") || strings.Contains(excludeOnly.Output, "chatty") {
		t.Fatalf("excludeOnly leaked excluded terms:\n%s", excludeOnly.Output)
	}

	// Everything excluded returns empty output.
	allExcluded := filterLogcatWithOptions(raw, logcatFilterOptions{
		ExcludeKeyword: "12-09",
	})
	if allExcluded.Output != "" || allExcluded.MatchedLines != 0 || allExcluded.DisplayedLines != 0 || allExcluded.ExcludedLines != 8 {
		t.Fatalf("allExcluded = %+v, want empty output and excluded=8", allExcluded)
	}
}

func TestFilterLogcatWithOptions_RequirePackageFallback(t *testing.T) {
	raw := strings.Join([]string{
		"12-09 14:00:00.001 E/AndroidRuntime(100): FATAL EXCEPTION: main",
		"12-09 14:00:00.002 E/AndroidRuntime(100): Process: com.example.app, PID: 100",
		"12-09 14:00:00.003 E/AndroidRuntime(100): java.lang.NullPointerException",
		"12-09 14:00:00.004 D/Other(200): unrelated line",
	}, "\n")

	// Without keyword, RequirePackage ignores context lines so unrelated lines are not leaked.
	pkgOnly := filterLogcatWithOptions(raw, logcatFilterOptions{
		PackageName:    "com.example.app",
		RequirePackage: true,
		ContextBefore:  2,
		ContextAfter:   2,
	})
	if pkgOnly.MatchedLines != 1 || pkgOnly.DisplayedLines != 1 {
		t.Fatalf("pkgOnly stats = %+v, want matched=1 displayed=1", pkgOnly)
	}
	if pkgOnly.Output != "12-09 14:00:00.002 E/AndroidRuntime(100): Process: com.example.app, PID: 100" {
		t.Fatalf("pkgOnly Output = %q", pkgOnly.Output)
	}

	// With keyword + context, surrounding stack lines around the package+keyword hit are included.
	pkgWithCtx := filterLogcatWithOptions(raw, logcatFilterOptions{
		PackageName:    "com.example.app",
		Keyword:        "Process:",
		RequirePackage: true,
		ContextBefore:  1,
		ContextAfter:   1,
	})
	if pkgWithCtx.MatchedLines != 1 || pkgWithCtx.DisplayedLines != 3 {
		t.Fatalf("pkgWithCtx stats = %+v, want matched=1 displayed=3", pkgWithCtx)
	}
	if !strings.Contains(pkgWithCtx.Output, "FATAL EXCEPTION: main") || !strings.Contains(pkgWithCtx.Output, "NullPointerException") {
		t.Fatalf("pkgWithCtx missing surrounding crash lines:\n%s", pkgWithCtx.Output)
	}
}

func TestSaveLogcatResultWritesFilterMetadata(t *testing.T) {
	tmpDir := t.TempDir()
	app := &App{
		cfg: &config.Config{OutputDir: filepath.Join(tmpDir, "output")},
	}

	emptyRes := app.SaveLogcatResult(LogcatQueryResult{Output: "   "})
	if emptyRes.Success {
		t.Fatalf("SaveLogcatResult(empty) succeeded unexpectedly")
	}

	saved := app.SaveLogcatResult(LogcatQueryResult{
		Command:        "adb -s dev1 logcat -d -v time -b all -t 300",
		Serial:         "dev1",
		PackageName:    "com.example.app",
		Pid:            "4321",
		UsedPid:        true,
		Keyword:        "FATAL EXCEPTION",
		ExcludeKeyword: "SurfaceFlinger, chatty",
		ContextBefore:  2,
		ContextAfter:   5,
		TotalLines:     300,
		MatchedLines:   2,
		DisplayedLines: 12,
		ExcludedLines:  45,
		Output:         "line A\nline B",
	})
	if !saved.Success {
		t.Fatalf("SaveLogcatResult() failed: %s", saved.Message)
	}
	if !strings.HasPrefix(saved.FilePath, filepath.Join(tmpDir, "output", "logcat")) {
		t.Fatalf("FilePath = %q, want under output/logcat", saved.FilePath)
	}
	data, err := os.ReadFile(saved.FilePath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", saved.FilePath, err)
	}
	text := string(data)
	for _, want := range []string{
		"keyword: FATAL EXCEPTION",
		"context: before=2 after=5",
		"exclude_keyword: SurfaceFlinger, chatty",
		"matched_lines: 2 (displayed: 12 / total: 300, excluded: 45)",
		"line A\nline B\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("saved file missing %q:\n%s", want, text)
		}
	}
}

func TestNormalizeLogcatLinesWithClamp(t *testing.T) {
	cases := []struct {
		in      int
		want    int
		clamped bool
	}{
		{-10, defaultLogcatLines, false},
		{0, defaultLogcatLines, false},
		{5000, 5000, false},
		{100000, 100000, false},
		{500000, 500000, false},
		{600000, maxLogcatLines, true},
	}
	for _, tc := range cases {
		got, clamped := normalizeLogcatLinesWithClamp(tc.in)
		if got != tc.want || clamped != tc.clamped {
			t.Fatalf("normalizeLogcatLinesWithClamp(%d) = (%d, %v), want (%d, %v)", tc.in, got, clamped, tc.want, tc.clamped)
		}
	}
}

func TestExtractLogcatTagAndCollectTopTags(t *testing.T) {
	raw := strings.Join([]string{
		"--------- beginning of main",
		"12-09 14:17:40.094 E/ASR     ( 3800): sent audio..., len=80",
		"12-09 14:17:40.116 D/OpusConverter( 3800): 检测到有声音帧",
		"12-09 14:17:40.123 D/OpusConverter( 3800): encodedBytes has voice, len=81",
		"12-09 14:17:40.125 E/ASR     ( 3800): sent audio..., len=81",
		"12-09 14:17:40.153 D/OpusConverter( 3800): 检测到有声音帧",
		"    at com.example.App.run(App.java:10)",
	}, "\n")

	top := collectTopLogcatTags(raw, logcatFilterOptions{})
	if len(top) != 2 {
		t.Fatalf("collectTopLogcatTags() = %+v, want 2 tags", top)
	}
	if top[0].Tag != "OpusConverter" || top[0].Count != 3 {
		t.Fatalf("top[0] = %+v, want OpusConverter(3)", top[0])
	}
	if top[1].Tag != "ASR" || top[1].Count != 2 {
		t.Fatalf("top[1] = %+v, want ASR(2)", top[1])
	}

	afterExclude := collectTopLogcatTags(raw, logcatFilterOptions{ExcludeKeyword: "OpusConverter"})
	if len(afterExclude) != 1 || afterExclude[0].Tag != "ASR" {
		t.Fatalf("afterExclude = %+v, want only ASR", afterExclude)
	}
}

func TestCachedLargeLogcatPreviewAndFullExport(t *testing.T) {
	tmpDir := t.TempDir()
	var b strings.Builder
	const total = 6200
	for i := 1; i <= total; i++ {
		if i > 1 {
			b.WriteByte('\n')
		}
		if i%100 == 0 {
			b.WriteString("12-09 14:17:40.000 E/BizCore( 3800): critical event #" + strings.Repeat("x", 1))
		} else if i%2 == 0 {
			b.WriteString("12-09 14:17:40.000 D/OpusConverter( 3800): encodedBytes has voice")
		} else {
			b.WriteString("12-09 14:17:40.000 E/ASR     ( 3800): sent audio...")
		}
	}
	raw := b.String()

	app := &App{
		cfg: &config.Config{OutputDir: filepath.Join(tmpDir, "output")},
		lastLogcat: &cachedLogcatSnapshot{
			Command:        "adb -s dev1 logcat -d -v time -b all -t 100000 --pid 3800",
			Serial:         "dev1",
			PackageName:    "com.zjdx.neuralnexus",
			Pid:            "3800",
			UsedPid:        true,
			RequestedLines: 100000,
			EffectiveLines: 100000,
			TotalLines:     total,
			RawOutput:      raw,
		},
	}

	// Unfiltered large snapshot returns capped preview (5000 lines) while preserving full total/displayed counts.
	previewRes := app.FilterCachedLogcat(LogcatFilterRequest{})
	if !previewRes.Success {
		t.Fatalf("FilterCachedLogcat() failed: %s", previewRes.Message)
	}
	if !previewRes.Truncated || previewRes.PreviewLines != maxLogcatPreviewLines || previewRes.DisplayedLines != total {
		t.Fatalf("preview stats = truncated:%v preview:%d displayed:%d, want true/%d/%d", previewRes.Truncated, previewRes.PreviewLines, previewRes.DisplayedLines, maxLogcatPreviewLines, total)
	}
	if previewRes.PreviewStartNo != total-maxLogcatPreviewLines+1 {
		t.Fatalf("PreviewStartNo = %d, want %d", previewRes.PreviewStartNo, total-maxLogcatPreviewLines+1)
	}
	if previewRes.RawOutput != "" {
		t.Fatalf("expected large snapshot to omit RawOutput in GUI payload")
	}
	if len(splitLogcatLines(previewRes.Output)) != maxLogcatPreviewLines {
		t.Fatalf("preview Output line count = %d, want %d", len(splitLogcatLines(previewRes.Output)), maxLogcatPreviewLines)
	}

	// SaveCachedLogcat MUST export ALL 6200 lines, never truncated to 5000.
	savedFull := app.SaveCachedLogcat(LogcatFilterRequest{})
	if !savedFull.Success {
		t.Fatalf("SaveCachedLogcat(full) failed: %s", savedFull.Message)
	}
	fullBytes, err := os.ReadFile(savedFull.FilePath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", savedFull.FilePath, err)
	}
	fullText := string(fullBytes)
	if !strings.Contains(fullText, "requested_lines: 100000\n") {
		t.Fatalf("saved full log missing requested_lines header")
	}
	bodyIdx := strings.Index(fullText, "\n\n")
	if bodyIdx < 0 {
		t.Fatalf("saved full log missing header/body separator")
	}
	exportedBodyLines := splitLogcatLines(fullText[bodyIdx+2:])
	if len(exportedBodyLines) != total {
		t.Fatalf("exported body lines = %d, want all %d lines", len(exportedBodyLines), total)
	}

	// Excluding OpusConverter & ASR reduces 6200 lines down to 62 BizCore lines (no longer truncated).
	filteredRes := app.FilterCachedLogcat(LogcatFilterRequest{
		ExcludeKeyword: "OpusConverter, ASR",
	})
	if !filteredRes.Success || filteredRes.Truncated {
		t.Fatalf("filteredRes = success:%v truncated:%v, want true/false", filteredRes.Success, filteredRes.Truncated)
	}
	if filteredRes.DisplayedLines != 62 || filteredRes.ExcludedLines != total-62 {
		t.Fatalf("filteredRes displayed=%d excluded=%d, want 62/%d", filteredRes.DisplayedLines, filteredRes.ExcludedLines, total-62)
	}
}
