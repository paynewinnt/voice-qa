package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testUpdateDownloadOptions() updateDownloadOptions {
	return updateDownloadOptions{
		idleTimeout:       2 * time.Second,
		maxAutoResumes:    0, // Disabled unless explicitly tested.
		retryBackoff:      5 * time.Millisecond,
		maxArchiveBytes:   16 * 1024 * 1024,
		progressEmitEvery: 0,
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

func serveRangePayload(w http.ResponseWriter, r *http.Request, payload []byte, etag string, cutAfter int) {
	w.Header().Set("Accept-Ranges", "bytes")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	rangeHeader := strings.TrimSpace(r.Header.Get("Range"))
	ifRange := strings.TrimSpace(r.Header.Get("If-Range"))
	if rangeHeader != "" && (ifRange == "" || ifRange == etag) {
		if strings.HasPrefix(rangeHeader, "bytes=") && strings.HasSuffix(rangeHeader, "-") {
			startStr := strings.TrimSuffix(strings.TrimPrefix(rangeHeader, "bytes="), "-")
			start, err := strconv.Atoi(startStr)
			if err == nil && start >= 0 {
				if start >= len(payload) {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(payload)))
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				part := payload[start:]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
				w.Header().Set("Content-Length", strconv.Itoa(len(part)))
				w.WriteHeader(http.StatusPartialContent)
				if cutAfter > 0 && cutAfter < len(part) {
					_, _ = w.Write(part[:cutAfter])
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
						}
					}
					return
				}
				_, _ = w.Write(part)
				return
			}
		}
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if cutAfter > 0 && cutAfter < len(payload) {
		_, _ = w.Write(payload[:cutAfter])
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
		return
	}
	_, _ = w.Write(payload)
}

func TestDownloadUpdateArchiveManualResumeWithRangeAndIfRange(t *testing.T) {
	payload := bytes.Repeat([]byte("voice-qa-update-chunk-"), 4096)
	expectedSHA := sha256Hex(payload)
	etag := `"v1-strong-etag"`
	firstCut := 32 * 1024

	var mu sync.Mutex
	var seenRanges []string
	var seenIfRanges []string
	var reqCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqCount++
		count := reqCount
		seenRanges = append(seenRanges, r.Header.Get("Range"))
		seenIfRanges = append(seenIfRanges, r.Header.Get("If-Range"))
		mu.Unlock()
		cut := 0
		if count == 1 {
			cut = firstCut
		}
		serveRangePayload(w, r, payload, etag, cut)
	}))
	defer server.Close()

	dir := t.TempDir()
	url := server.URL + "/tts-gui-windows-amd64-v2026.1123.zip"
	opts := testUpdateDownloadOptions()

	// Attempt 1: connection abruptly closed after firstCut bytes -> keeps partial file.
	res1 := downloadUpdateArchive(context.Background(), server.Client(), url, expectedSHA, dir, "tts-gui-windows-amd64-v2026.1123.zip", opts, nil)
	if res1.Success || !res1.Resumable || res1.Downloaded != int64(firstCut) || res1.Total != int64(len(payload)) {
		t.Fatalf("first download result = %+v, want resumable partial at %d/%d", res1, firstCut, len(payload))
	}
	tmpPath := filepath.Join(dir, "tts-gui-windows-amd64-v2026.1123.zip.download")
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("expected partial file retained: %v", err)
	}
	if _, err := os.Stat(updateDownloadMetaPath(tmpPath)); err != nil {
		t.Fatalf("expected meta sidecar retained: %v", err)
	}

	// Attempt 2: resumes with Range + If-Range and finishes with valid SHA256.
	var progressHistory []int64
	res2 := downloadUpdateArchive(context.Background(), server.Client(), url, expectedSHA, dir, "tts-gui-windows-amd64-v2026.1123.zip", opts, func(downloaded, total int64, resumed bool) {
		progressHistory = append(progressHistory, downloaded)
	})
	if !res2.Success || !res2.Resumed || res2.SHA256 != expectedSHA || res2.Size != int64(len(payload)) {
		t.Fatalf("resumed download result = %+v, want success+resumed", res2)
	}
	gotBytes, err := os.ReadFile(res2.FilePath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("final file content mismatch (err=%v, len=%d)", err, len(gotBytes))
	}
	if _, err := os.Stat(updateDownloadMetaPath(tmpPath)); !os.IsNotExist(err) {
		t.Fatalf("expected meta sidecar removed after success, got %v", err)
	}
	if len(seenRanges) != 2 || seenRanges[0] != "" || seenRanges[1] != fmt.Sprintf("bytes=%d-", firstCut) {
		t.Fatalf("unexpected Range headers: %v", seenRanges)
	}
	if seenIfRanges[1] != etag {
		t.Fatalf("If-Range = %q, want %q", seenIfRanges[1], etag)
	}
	if len(progressHistory) == 0 || progressHistory[0] != int64(firstCut) || progressHistory[len(progressHistory)-1] != int64(len(payload)) {
		t.Fatalf("unexpected progress history: first=%v last=%v", progressHistory[0], progressHistory[len(progressHistory)-1])
	}
}

func TestDownloadUpdateArchiveAutoResumesWithinSingleCall(t *testing.T) {
	payload := bytes.Repeat([]byte("auto-resume-payload-"), 5000)
	expectedSHA := sha256Hex(payload)
	var reqs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqs.Add(1)
		cut := 0
		if n <= 2 {
			cut = 25 * 1024
		}
		serveRangePayload(w, r, payload, `"auto-etag"`, cut)
	}))
	defer server.Close()

	opts := testUpdateDownloadOptions()
	opts.maxAutoResumes = 4
	res := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/pkg.zip", expectedSHA, t.TempDir(), "pkg.zip", opts, nil)
	if !res.Success || !res.Resumed || res.SHA256 != expectedSHA || res.Size != int64(len(payload)) {
		t.Fatalf("auto-resume failed: %+v", res)
	}
	if reqs.Load() != 3 {
		t.Fatalf("expected 3 HTTP requests (2 drops + final resume), got %d", reqs.Load())
	}
}

func TestDownloadUpdateArchiveHandlesServer200FallbackAndETagChange(t *testing.T) {
	oldPayload := bytes.Repeat([]byte("old-release-"), 4000)
	newPayload := bytes.Repeat([]byte("new-release-"), 4200)
	newSHA := sha256Hex(newPayload)

	var currentPayload = oldPayload
	var currentETag = `"etag-v1"`
	var mu sync.Mutex
	var reqCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqCount++
		c := reqCount
		p := currentPayload
		et := currentETag
		mu.Unlock()
		cut := 0
		if c == 1 {
			cut = 16 * 1024
		}
		serveRangePayload(w, r, p, et, cut)
	}))
	defer server.Close()

	dir := t.TempDir()
	url := server.URL + "/latest.zip"
	opts := testUpdateDownloadOptions()

	// Start downloading oldPayload (no expected SHA so If-Range is tested directly).
	res1 := downloadUpdateArchive(context.Background(), server.Client(), url, "", dir, "latest.zip", opts, nil)
	if res1.Success || !res1.Resumable {
		t.Fatalf("expected partial failure on req 1, got %+v", res1)
	}

	// Replace payload & ETag on server; If-Range mismatch makes server return 200 OK with full newPayload.
	mu.Lock()
	currentPayload = newPayload
	currentETag = `"etag-v2"`
	mu.Unlock()

	res2 := downloadUpdateArchive(context.Background(), server.Client(), url, "", dir, "latest.zip", opts, nil)
	if !res2.Success || res2.Resumed || res2.SHA256 != newSHA || res2.Size != int64(len(newPayload)) {
		t.Fatalf("expected clean 200 restart on ETag change, got %+v", res2)
	}
	got, err := os.ReadFile(res2.FilePath)
	if err != nil || !bytes.Equal(got, newPayload) {
		t.Fatalf("restarted file mismatch: err=%v len=%d", err, len(got))
	}
}

func TestDownloadUpdateArchiveHandles416AlreadyCompleteAndOversize(t *testing.T) {
	payload := bytes.Repeat([]byte("range-416-test-"), 1024)
	expectedSHA := sha256Hex(payload)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, payload, `"etag-416"`, 0)
	}))
	defer server.Close()

	// Case 1: Pre-existing partial file already has exact full size (without expectedSHA so server returns 416 bytes */N).
	dir1 := t.TempDir()
	tmp1 := filepath.Join(dir1, "pkg.zip.download")
	if err := os.WriteFile(tmp1, payload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := saveUpdateDownloadState(updateDownloadMetaPath(tmp1), updateDownloadState{
		URL:       server.URL + "/pkg.zip",
		TotalSize: int64(len(payload)),
		ETag:      `"etag-416"`,
	}); err != nil {
		t.Fatal(err)
	}
	res1 := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/pkg.zip", "", dir1, "pkg.zip", testUpdateDownloadOptions(), nil)
	if !res1.Success || res1.SHA256 != expectedSHA || res1.Size != int64(len(payload)) {
		t.Fatalf("416 exact-complete failed: %+v", res1)
	}

	// Case 2: Stale partial file larger than remote size (with larger cached TotalSize) -> 416 triggers clean restart from 0.
	dir2 := t.TempDir()
	tmp2 := filepath.Join(dir2, "pkg.zip.download")
	if err := os.WriteFile(tmp2, append(append([]byte(nil), payload...), []byte("extra-stale")...), 0644); err != nil {
		t.Fatal(err)
	}
	if err := saveUpdateDownloadState(updateDownloadMetaPath(tmp2), updateDownloadState{
		URL:            server.URL + "/pkg.zip",
		ExpectedSHA256: expectedSHA,
		TotalSize:      int64(len(payload) + 100),
		ETag:           `"etag-416"`,
	}); err != nil {
		t.Fatal(err)
	}
	res2 := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/pkg.zip", expectedSHA, dir2, "pkg.zip", testUpdateDownloadOptions(), nil)
	if !res2.Success || res2.SHA256 != expectedSHA || res2.Size != int64(len(payload)) {
		t.Fatalf("416 oversize restart failed: %+v", res2)
	}
}

func TestDownloadUpdateArchiveCleansCorruptedPartialOnSHA256Mismatch(t *testing.T) {
	payload := bytes.Repeat([]byte("good-bytes-"), 2000)
	expectedSHA := sha256Hex(payload)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, payload, `"etag-corrupt"`, 0)
	}))
	defer server.Close()

	dir := t.TempDir()
	tmpPath := filepath.Join(dir, "pkg.zip.download")
	corruptPrefix := bytes.Repeat([]byte("BAD!"), 2000)
	if err := os.WriteFile(tmpPath, corruptPrefix, 0644); err != nil {
		t.Fatal(err)
	}
	if err := saveUpdateDownloadState(updateDownloadMetaPath(tmpPath), updateDownloadState{
		URL:            server.URL + "/pkg.zip",
		ExpectedSHA256: expectedSHA,
		TotalSize:      int64(len(payload)),
		ETag:           `"etag-corrupt"`,
	}); err != nil {
		t.Fatal(err)
	}

	res := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/pkg.zip", expectedSHA, dir, "pkg.zip", testUpdateDownloadOptions(), nil)
	if res.Success || res.Resumable || !strings.Contains(res.Message, "SHA256 校验失败") {
		t.Fatalf("expected non-resumable SHA256 failure, got %+v", res)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("corrupted .download should be removed, err=%v", err)
	}
	if _, err := os.Stat(updateDownloadMetaPath(tmpPath)); !os.IsNotExist(err) {
		t.Fatalf("corrupted .meta.json should be removed, err=%v", err)
	}
}

func TestDownloadUpdateArchiveCancelPreservesPartialProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("pause-test-"), 8192)
	expectedSHA := sha256Hex(payload)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"etag-pause"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload[:16*1024])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	dir := t.TempDir()
	res := downloadUpdateArchive(ctx, server.Client(), server.URL+"/pkg.zip", expectedSHA, dir, "pkg.zip", testUpdateDownloadOptions(), func(downloaded, total int64, resumed bool) {
		if downloaded >= 16*1024 {
			cancel()
		}
	})
	if res.Success || !res.Canceled || !res.Resumable || res.Downloaded < 16*1024 {
		t.Fatalf("expected canceled resumable result, got %+v", res)
	}
	tmpPath := filepath.Join(dir, "pkg.zip.download")
	if info, err := os.Stat(tmpPath); err != nil || info.Size() < 16*1024 {
		t.Fatalf("expected partial file preserved on pause, err=%v", err)
	}
}

func TestSafeUpdateFileNameAndCancelUpdateDownload(t *testing.T) {
	for raw, want := range map[string]string{
		"/voice-qa/tts-gui-v1.zip": "tts-gui-v1.zip",
		"/voice-qa/..":             "voice-qa-update.zip",
		"/voice-qa/evil.exe":       "voice-qa-update.zip",
		"/voice-qa/CON.zip":        "voice-qa-update.zip",
		"/":                        "voice-qa-update.zip",
	} {
		if got := safeUpdateFileName(raw); got != want {
			t.Fatalf("safeUpdateFileName(%q) = %q, want %q", raw, got, want)
		}
	}

	app := NewApp()
	if res := app.CancelUpdateDownload(); res.Success {
		t.Fatalf("expected idle CancelUpdateDownload to fail, got %+v", res)
	}
	canceled := false
	app.updateMu.Lock()
	app.updateDownloadCancel = func() { canceled = true }
	app.updateMu.Unlock()
	if res := app.CancelUpdateDownload(); !res.Success || !canceled {
		t.Fatalf("CancelUpdateDownload() = %+v, canceled=%v", res, canceled)
	}
}
