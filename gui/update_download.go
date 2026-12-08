package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxUpdateArchiveBytes       = int64(2 << 30)
	maxUpdateAutoResumeAttempts = 5
	defaultUpdateResumeBackoff  = time.Second
)

type updateDownloadState struct {
	URL            string `json:"url"`
	ExpectedSHA256 string `json:"expectedSha256,omitempty"`
	TotalSize      int64  `json:"totalSize,omitempty"`
	ETag           string `json:"etag,omitempty"`
	LastModified   string `json:"lastModified,omitempty"`
}

type updateDownloadOptions struct {
	idleTimeout       time.Duration
	maxAutoResumes    int
	retryBackoff      time.Duration
	maxArchiveBytes   int64
	progressEmitEvery time.Duration
}

func defaultUpdateDownloadOptions() updateDownloadOptions {
	return updateDownloadOptions{
		idleTimeout:       updateDownloadIdleTimeout,
		maxAutoResumes:    maxUpdateAutoResumeAttempts,
		retryBackoff:      defaultUpdateResumeBackoff,
		maxArchiveBytes:   maxUpdateArchiveBytes,
		progressEmitEvery: 200 * time.Millisecond,
	}
}

func safeUpdateFileName(rawPath string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	name := strings.TrimSpace(path.Base(normalized))
	if name == "" || name == "." || name == ".." || name == "/" {
		return "voice-qa-update.zip"
	}
	if strings.ContainsAny(name, "<>:\"|?*\x00/") || !strings.EqualFold(filepath.Ext(name), ".zip") {
		return "voice-qa-update.zip"
	}
	if err := validateUpdateArchiveSegment(name); err != nil {
		return "voice-qa-update.zip"
	}
	return name
}

func updateDownloadMetaPath(tmpPath string) string {
	return tmpPath + ".meta.json"
}

func removeUpdateDownloadTempFiles(tmpPath string) {
	_ = os.Remove(tmpPath)
	_ = os.Remove(updateDownloadMetaPath(tmpPath))
}

func saveUpdateDownloadState(metaPath string, state updateDownloadState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmpMeta := metaPath + ".tmp"
	if err := os.WriteFile(tmpMeta, data, 0644); err != nil {
		return err
	}
	if err := replaceUpdateArchive(tmpMeta, metaPath); err != nil {
		_ = os.Remove(tmpMeta)
		return err
	}
	return nil
}

func loadResumableUpdateState(tmpPath, updateURL, expectedSHA256 string, maxBytes int64) (int64, updateDownloadState, bool) {
	info, err := os.Stat(tmpPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return 0, updateDownloadState{}, false
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return 0, updateDownloadState{}, false
	}
	rawMeta, err := os.ReadFile(updateDownloadMetaPath(tmpPath))
	if err != nil {
		return 0, updateDownloadState{}, false
	}
	var state updateDownloadState
	if err := json.Unmarshal(rawMeta, &state); err != nil {
		return 0, updateDownloadState{}, false
	}
	if strings.TrimSpace(state.URL) != strings.TrimSpace(updateURL) {
		return 0, updateDownloadState{}, false
	}
	if strings.ToLower(strings.TrimSpace(state.ExpectedSHA256)) != strings.ToLower(strings.TrimSpace(expectedSHA256)) {
		return 0, updateDownloadState{}, false
	}
	if state.TotalSize > 0 && info.Size() > state.TotalSize {
		return 0, updateDownloadState{}, false
	}
	return info.Size(), state, true
}

func (a *App) inspectResumableUpdate(updateURL, expectedSHA256 string) (int64, int64) {
	parsed, err := parseHTTPURL(updateURL, "更新包 URL")
	if err != nil {
		return 0, 0
	}
	fileName := safeUpdateFileName(parsed.Path)
	expectedSHA256 = strings.ToLower(strings.TrimSpace(expectedSHA256))
	dirs := []string{a.updateDownloadDir(), filepath.Join(a.resolvedOutputDir(), "updates")}
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		tmpPath := filepath.Join(dir, fileName) + ".download"
		if offset, state, ok := loadResumableUpdateState(tmpPath, parsed.String(), expectedSHA256, maxUpdateArchiveBytes); ok {
			return offset, state.TotalSize
		}
	}
	return 0, 0
}

func ifRangeValidator(state updateDownloadState) string {
	etag := strings.TrimSpace(state.ETag)
	if etag != "" && !strings.HasPrefix(strings.ToUpper(etag), "W/") {
		return etag
	}
	return strings.TrimSpace(state.LastModified)
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(header), "bytes ") {
		return 0, 0, -1, false
	}
	spec := strings.TrimSpace(header[len("bytes "):])
	rangePart, totalPart, found := strings.Cut(spec, "/")
	if !found {
		return 0, 0, -1, false
	}
	startText, endText, found := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !found {
		return 0, 0, -1, false
	}
	startVal, err1 := strconv.ParseInt(strings.TrimSpace(startText), 10, 64)
	endVal, err2 := strconv.ParseInt(strings.TrimSpace(endText), 10, 64)
	if err1 != nil || err2 != nil || startVal < 0 || endVal < startVal {
		return 0, 0, -1, false
	}
	totalPart = strings.TrimSpace(totalPart)
	if totalPart == "*" {
		return startVal, endVal, -1, true
	}
	totalVal, err3 := strconv.ParseInt(totalPart, 10, 64)
	if err3 != nil || totalVal <= endVal {
		return 0, 0, -1, false
	}
	return startVal, endVal, totalVal, true
}

func parseUnsatisfiedContentRange(header string) (int64, bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(header), "bytes ") {
		return 0, false
	}
	spec := strings.TrimSpace(header[len("bytes "):])
	rangePart, totalPart, found := strings.Cut(spec, "/")
	if !found || strings.TrimSpace(rangePart) != "*" {
		return 0, false
	}
	total, err := strconv.ParseInt(strings.TrimSpace(totalPart), 10, 64)
	if err != nil || total < 0 {
		return 0, false
	}
	return total, true
}

func hashFileSHA256(filePath string) (string, int64, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	size, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%x", hasher.Sum(nil)), size, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func downloadUpdateArchive(
	ctx context.Context,
	client *http.Client,
	updateURL, expectedSHA256, updateDir, fileName string,
	opts updateDownloadOptions,
	emitProgress func(downloaded, total int64, resumed bool),
) UpdateDownloadResult {
	expectedSHA256 = strings.ToLower(strings.TrimSpace(expectedSHA256))
	targetPath := filepath.Join(updateDir, fileName)
	tmpPath := targetPath + ".download"
	metaPath := updateDownloadMetaPath(tmpPath)
	maxBytes := opts.maxArchiveBytes
	if maxBytes <= 0 {
		maxBytes = maxUpdateArchiveBytes
	}

	offset, state, hasResume := loadResumableUpdateState(tmpPath, updateURL, expectedSHA256, maxBytes)
	if !hasResume {
		removeUpdateDownloadTempFiles(tmpPath)
		offset = 0
		state = updateDownloadState{URL: updateURL, ExpectedSHA256: expectedSHA256}
	}
	resumedAny := hasResume && offset > 0
	totalSize := state.TotalSize
	alreadyComplete := false
	if hasResume && expectedSHA256 != "" && state.TotalSize > 0 && offset == state.TotalSize {
		if existingSHA, _, hashErr := hashFileSHA256(tmpPath); hashErr == nil && existingSHA == expectedSHA256 {
			alreadyComplete = true
		} else {
			removeUpdateDownloadTempFiles(tmpPath)
			offset = 0
			totalSize = 0
			resumedAny = false
			state = updateDownloadState{URL: updateURL, ExpectedSHA256: expectedSHA256}
		}
	}

	if emitProgress != nil {
		emitProgress(offset, totalSize, resumedAny)
	}

	restartedFromZero := false
	autoResumeCount := 0
	for !alreadyComplete {
		if err := ctx.Err(); err != nil {
			return UpdateDownloadResult{
				Success:    false,
				Canceled:   true,
				Resumable:  offset > 0,
				Downloaded: offset,
				Total:      totalSize,
				Resumed:    resumedAny,
				Dir:        updateDir,
				Message:    formatPausedUpdateMessage(offset, totalSize),
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateURL, nil)
		if err != nil {
			return UpdateDownloadResult{
				Success:    false,
				Resumable:  offset > 0,
				Downloaded: offset,
				Total:      totalSize,
				Dir:        updateDir,
				Message:    fmt.Sprintf("创建下载请求失败: %v", err),
			}
		}
		requestingRange := offset > 0
		if requestingRange {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			if validator := ifRangeValidator(state); validator != "" {
				req.Header.Set("If-Range", validator)
			}
		}

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return UpdateDownloadResult{
					Success:    false,
					Canceled:   true,
					Resumable:  offset > 0,
					Downloaded: offset,
					Total:      totalSize,
					Resumed:    resumedAny,
					Dir:        updateDir,
					Message:    formatPausedUpdateMessage(offset, totalSize),
				}
			}
			if autoResumeCount < opts.maxAutoResumes {
				autoResumeCount++
				if sleepErr := sleepWithContext(ctx, opts.retryBackoff*time.Duration(autoResumeCount)); sleepErr != nil {
					return UpdateDownloadResult{
						Success:    false,
						Canceled:   true,
						Resumable:  offset > 0,
						Downloaded: offset,
						Total:      totalSize,
						Resumed:    resumedAny,
						Dir:        updateDir,
						Message:    formatPausedUpdateMessage(offset, totalSize),
					}
				}
				continue
			}
			return UpdateDownloadResult{
				Success:    false,
				Resumable:  offset > 0,
				Downloaded: offset,
				Total:      totalSize,
				Resumed:    resumedAny,
				Dir:        updateDir,
				Message:    formatInterruptedUpdateMessage("下载失败", err, offset, totalSize),
			}
		}

		if requestingRange && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			contentRange := resp.Header.Get("Content-Range")
			_ = resp.Body.Close()
			if remoteTotal, ok := parseUnsatisfiedContentRange(contentRange); ok && remoteTotal > 0 && offset == remoteTotal {
				totalSize = remoteTotal
				alreadyComplete = true
				break
			}
			removeUpdateDownloadTempFiles(tmpPath)
			offset = 0
			totalSize = 0
			resumedAny = false
			state = updateDownloadState{URL: updateURL, ExpectedSHA256: expectedSHA256}
			if !restartedFromZero {
				restartedFromZero = true
				continue
			}
			return UpdateDownloadResult{
				Success: false,
				Dir:     updateDir,
				Message: "下载失败: HTTP 416（服务端范围校验失败）",
			}
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			statusCode := resp.StatusCode
			_ = resp.Body.Close()
			if statusCode >= 500 && autoResumeCount < opts.maxAutoResumes {
				autoResumeCount++
				if sleepErr := sleepWithContext(ctx, opts.retryBackoff*time.Duration(autoResumeCount)); sleepErr != nil {
					return UpdateDownloadResult{
						Success:    false,
						Canceled:   true,
						Resumable:  offset > 0,
						Downloaded: offset,
						Total:      totalSize,
						Resumed:    resumedAny,
						Dir:        updateDir,
						Message:    formatPausedUpdateMessage(offset, totalSize),
					}
				}
				continue
			}
			return UpdateDownloadResult{
				Success:    false,
				Resumable:  offset > 0,
				Downloaded: offset,
				Total:      totalSize,
				Resumed:    resumedAny,
				Dir:        updateDir,
				Message:    fmt.Sprintf("下载失败: HTTP %d", statusCode),
			}
		}

		var (
			expectedPartBytes int64 = -1
			file              *os.File
		)
		if requestingRange && resp.StatusCode == http.StatusPartialContent {
			start, end, parsedTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
			if !ok || start != offset || (state.TotalSize > 0 && parsedTotal > 0 && parsedTotal != state.TotalSize) ||
				(resp.ContentLength >= 0 && resp.ContentLength != end-start+1) {
				_ = resp.Body.Close()
				removeUpdateDownloadTempFiles(tmpPath)
				offset = 0
				totalSize = 0
				resumedAny = false
				state = updateDownloadState{URL: updateURL, ExpectedSHA256: expectedSHA256}
				if !restartedFromZero {
					restartedFromZero = true
					continue
				}
				return UpdateDownloadResult{
					Success: false,
					Dir:     updateDir,
					Message: "下载失败: 服务端返回的断点续传范围无效",
				}
			}
			if parsedTotal > maxBytes {
				_ = resp.Body.Close()
				removeUpdateDownloadTempFiles(tmpPath)
				return UpdateDownloadResult{Success: false, Dir: updateDir, Message: "更新包体积超过安全限制"}
			}
			if parsedTotal > 0 {
				totalSize = parsedTotal
			}
			expectedPartBytes = end - start + 1
			resumedAny = true

			file, err = os.OpenFile(tmpPath, os.O_WRONLY, 0644)
			if err == nil {
				if truncErr := file.Truncate(offset); truncErr != nil {
					_ = file.Close()
					err = truncErr
				} else if _, seekErr := file.Seek(offset, io.SeekStart); seekErr != nil {
					_ = file.Close()
					err = seekErr
				}
			}
			if err != nil {
				_ = resp.Body.Close()
				return UpdateDownloadResult{
					Success:    false,
					Resumable:  offset > 0,
					Downloaded: offset,
					Total:      totalSize,
					Dir:        updateDir,
					Message:    fmt.Sprintf("打开断点续传文件失败: %v", err),
				}
			}
			state.TotalSize = totalSize
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				state.ETag = etag
			}
			if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
				state.LastModified = lm
			}
			_ = saveUpdateDownloadState(metaPath, state)
		} else {
			// Full download (HTTP 200 OK): either first download or server ignored Range / file changed.
			if resp.ContentLength > maxBytes {
				_ = resp.Body.Close()
				removeUpdateDownloadTempFiles(tmpPath)
				return UpdateDownloadResult{Success: false, Dir: updateDir, Message: "更新包体积超过安全限制"}
			}
			offset = 0
			resumedAny = false
			totalSize = resp.ContentLength
			expectedPartBytes = resp.ContentLength
			file, err = os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
			if err != nil {
				_ = resp.Body.Close()
				return UpdateDownloadResult{
					Success: false,
					Dir:     updateDir,
					Message: fmt.Sprintf("创建文件失败: %v", err),
				}
			}
			state = updateDownloadState{
				URL:            updateURL,
				ExpectedSHA256: expectedSHA256,
				TotalSize:      maxInt64(0, totalSize),
				ETag:           strings.TrimSpace(resp.Header.Get("ETag")),
				LastModified:   strings.TrimSpace(resp.Header.Get("Last-Modified")),
			}
			_ = saveUpdateDownloadState(metaPath, state)
		}

		if emitProgress != nil {
			emitProgress(offset, totalSize, resumedAny)
		}

		remainingCap := maxBytes - offset
		if remainingCap < 0 {
			_ = file.Close()
			_ = resp.Body.Close()
			removeUpdateDownloadTempFiles(tmpPath)
			return UpdateDownloadResult{Success: false, Dir: updateDir, Message: "更新包体积超过安全限制"}
		}
		limitedBody := &limitedReadCloser{
			Reader: io.LimitReader(resp.Body, remainingCap+1),
			Closer: resp.Body,
		}

		lastProgressEmit := time.Time{}
		baseOffset := offset
		copied, copyErr := copyUpdateBodyWithProgress(file, limitedBody, opts.idleTimeout, func(chunkDownloaded int64) {
			if emitProgress == nil {
				return
			}
			current := baseOffset + chunkDownloaded
			now := time.Now()
			if !lastProgressEmit.IsZero() && opts.progressEmitEvery > 0 && now.Sub(lastProgressEmit) < opts.progressEmitEvery && (totalSize <= 0 || current < totalSize) {
				return
			}
			lastProgressEmit = now
			emitProgress(current, totalSize, resumedAny)
		})
		syncErr := file.Sync()
		closeErr := file.Close()
		_ = resp.Body.Close()

		offset = baseOffset + copied
		if offset > maxBytes {
			removeUpdateDownloadTempFiles(tmpPath)
			return UpdateDownloadResult{Success: false, Dir: updateDir, Message: "更新包体积超过安全限制"}
		}

		if copyErr == nil && expectedPartBytes >= 0 && copied != expectedPartBytes {
			copyErr = fmt.Errorf("响应数据不完整: 预期 %d 字节，实际 %d 字节", expectedPartBytes, copied)
		}
		if copyErr == nil && syncErr != nil {
			copyErr = fmt.Errorf("同步文件失败: %w", syncErr)
		}
		if copyErr == nil && closeErr != nil {
			copyErr = fmt.Errorf("关闭文件失败: %w", closeErr)
		}

		if copyErr == nil {
			if totalSize <= 0 {
				totalSize = offset
			}
			alreadyComplete = true
			break
		}

		if ctx.Err() != nil {
			return UpdateDownloadResult{
				Success:    false,
				Canceled:   true,
				Resumable:  offset > 0,
				Downloaded: offset,
				Total:      totalSize,
				Resumed:    resumedAny,
				Dir:        updateDir,
				Message:    formatPausedUpdateMessage(offset, totalSize),
			}
		}

		// Keep partial file and metadata intact; auto-resume on transient drops up to maxAutoResumes.
		if offset > 0 && autoResumeCount < opts.maxAutoResumes {
			autoResumeCount++
			if sleepErr := sleepWithContext(ctx, opts.retryBackoff*time.Duration(autoResumeCount)); sleepErr != nil {
				return UpdateDownloadResult{
					Success:    false,
					Canceled:   true,
					Resumable:  offset > 0,
					Downloaded: offset,
					Total:      totalSize,
					Resumed:    resumedAny,
					Dir:        updateDir,
					Message:    formatPausedUpdateMessage(offset, totalSize),
				}
			}
			continue
		}

		label := "下载中断"
		if errors.Is(copyErr, errUpdateDownloadIdleTimeout) {
			label = "下载超时"
		}
		return UpdateDownloadResult{
			Success:    false,
			Resumable:  offset > 0,
			Downloaded: offset,
			Total:      totalSize,
			Resumed:    resumedAny,
			Dir:        updateDir,
			Message:    formatInterruptedUpdateMessage(label, copyErr, offset, totalSize),
		}
	}

	actualSHA256, finalSize, err := hashFileSHA256(tmpPath)
	if err != nil {
		return UpdateDownloadResult{
			Success:    false,
			Resumable:  offset > 0,
			Downloaded: offset,
			Total:      totalSize,
			Dir:        updateDir,
			Message:    fmt.Sprintf("校验更新包失败: %v", err),
		}
	}
	if expectedSHA256 != "" && expectedSHA256 != actualSHA256 {
		removeUpdateDownloadTempFiles(tmpPath)
		return UpdateDownloadResult{
			Success: false,
			Dir:     updateDir,
			Size:    finalSize,
			SHA256:  actualSHA256,
			Message: fmt.Sprintf("SHA256 校验失败: 期望 %s，实际 %s（已清理损坏的临时文件，请重新下载）", expectedSHA256, actualSHA256),
		}
	}
	if err := replaceUpdateArchive(tmpPath, targetPath); err != nil {
		return UpdateDownloadResult{
			Success:    false,
			Resumable:  true,
			Downloaded: finalSize,
			Total:      finalSize,
			Dir:        updateDir,
			Size:       finalSize,
			SHA256:     actualSHA256,
			Message:    fmt.Sprintf("保存更新包失败: %v", err),
		}
	}
	_ = os.Remove(metaPath)
	if emitProgress != nil {
		emitProgress(finalSize, finalSize, resumedAny)
	}

	msg := "更新包下载完成"
	if resumedAny {
		msg = "更新包断点续传完成"
	}
	return UpdateDownloadResult{
		Success:    true,
		Message:    msg,
		FilePath:   targetPath,
		Dir:        updateDir,
		Size:       finalSize,
		Downloaded: finalSize,
		Total:      finalSize,
		SHA256:     actualSHA256,
		Resumed:    resumedAny,
	}
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func formatUpdateByteSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	if bytes < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(bytes)/1024)
	}
	if bytes < 1024*1024*1024 {
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
	}
	return fmt.Sprintf("%.2f GB", float64(bytes)/(1024*1024*1024))
}

func formatPausedUpdateMessage(downloaded, total int64) string {
	if downloaded > 0 && total > 0 {
		return fmt.Sprintf("下载已暂停（已保留 %s / %s，下次点击将自动断点续传）", formatUpdateByteSize(downloaded), formatUpdateByteSize(total))
	}
	if downloaded > 0 {
		return fmt.Sprintf("下载已暂停（已保留 %s，下次点击将自动断点续传）", formatUpdateByteSize(downloaded))
	}
	return "下载已取消"
}

func formatInterruptedUpdateMessage(label string, err error, downloaded, total int64) string {
	if downloaded > 0 && total > 0 {
		return fmt.Sprintf("%s: %v（已保留 %s / %s，点击继续下载可断点续传）", label, err, formatUpdateByteSize(downloaded), formatUpdateByteSize(total))
	}
	if downloaded > 0 {
		return fmt.Sprintf("%s: %v（已保留 %s，点击继续下载可断点续传）", label, err, formatUpdateByteSize(downloaded))
	}
	return fmt.Sprintf("%s: %v，请检查网络后重试", label, err)
}
