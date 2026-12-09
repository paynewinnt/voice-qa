package main

import (
	"fmt"
	"sort"
	"strings"
)

const (
	defaultLogcatLines    = 300
	maxLogcatLines        = 500000
	maxLogcatContextLines = 200
	maxLogcatPreviewLines = 5000
)

// LogcatTagCount logcat 高频 Tag 统计，用于前端一键排除噪音日志。
type LogcatTagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// LogcatFilterRequest 对已缓存 logcat 快照执行二次筛选或保存的请求参数。
type LogcatFilterRequest struct {
	Keyword        string `json:"keyword"`
	ExcludeKeyword string `json:"excludeKeyword"`
	ContextBefore  int    `json:"contextBefore"`
	ContextAfter   int    `json:"contextAfter"`
}

type cachedLogcatSnapshot struct {
	Command        string
	Serial         string
	PackageName    string
	Pid            string
	UsedPid        bool
	RequirePackage bool
	RequestedLines int
	EffectiveLines int
	LinesClamped   bool
	TotalLines     int
	RawOutput      string
}

type logcatFilterOptions struct {
	PackageName    string
	Keyword        string
	ExcludeKeyword string
	ContextBefore  int
	ContextAfter   int
	RequirePackage bool
}

type logcatFilterResult struct {
	Output         string
	MatchedLines   int
	DisplayedLines int
	ExcludedLines  int
}

func normalizeLogcatLinesWithClamp(lines int) (int, bool) {
	if lines <= 0 {
		return defaultLogcatLines, false
	}
	if lines > maxLogcatLines {
		return maxLogcatLines, true
	}
	return lines, false
}

func normalizeLogcatContextLines(lines int) int {
	if lines < 0 {
		return 0
	}
	if lines > maxLogcatContextLines {
		return maxLogcatContextLines
	}
	return lines
}

func parseLogcatExcludeTerms(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', '，', ';', '；', '|', '\n', '\r':
			return true
		default:
			return false
		}
	})
	terms := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		term := strings.ToLower(strings.TrimSpace(part))
		if term == "" {
			continue
		}
		if _, exists := seen[term]; exists {
			continue
		}
		seen[term] = struct{}{}
		terms = append(terms, term)
	}
	return terms
}

func splitLogcatLines(raw string) []string {
	trimmed := strings.TrimRight(raw, "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func matchesAnyLowerTerm(lowerLine string, terms []string) bool {
	for _, term := range terms {
		if strings.Contains(lowerLine, term) {
			return true
		}
	}
	return false
}

func isLogcatLevelByte(b byte) bool {
	switch b {
	case 'V', 'D', 'I', 'W', 'E', 'F', 'S':
		return true
	default:
		return false
	}
}

func isLogcatSeparatorLine(line string) bool {
	return strings.HasPrefix(line, "-- 省略 ") && strings.HasSuffix(line, " 行 --")
}

// extractLogcatTag 解析 adb logcat -v time / brief 行中的级别与 Tag（无正则，适合几十万行快速扫描）。
func extractLogcatTag(line string) (byte, string, bool) {
	if len(line) < 6 {
		return 0, "", false
	}
	rest := line
	if !(isLogcatLevelByte(rest[0]) && rest[1] == '/') {
		// 跳过日期和时间两段，如 "12-09 14:17:40.094 E/ASR ( 3800): ..."
		i := 0
		for i < len(rest) && rest[i] != ' ' && rest[i] != '\t' {
			i++
		}
		if i == 0 || i >= len(rest) {
			return 0, "", false
		}
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		timeStart := i
		for i < len(rest) && rest[i] != ' ' && rest[i] != '\t' {
			i++
		}
		if i == timeStart || i >= len(rest) {
			return 0, "", false
		}
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		rest = rest[i:]
		if len(rest) < 6 || !isLogcatLevelByte(rest[0]) || rest[1] != '/' {
			return 0, "", false
		}
	}

	level := rest[0]
	afterSlash := rest[2:]
	openIdx := strings.IndexByte(afterSlash, '(')
	if openIdx <= 0 {
		return 0, "", false
	}
	closeIdx := strings.Index(afterSlash[openIdx+1:], "):")
	if closeIdx <= 0 {
		return 0, "", false
	}
	pidPart := strings.TrimSpace(afterSlash[openIdx+1 : openIdx+1+closeIdx])
	if pidPart == "" {
		return 0, "", false
	}
	for i := 0; i < len(pidPart); i++ {
		if pidPart[i] < '0' || pidPart[i] > '9' {
			return 0, "", false
		}
	}
	tag := strings.TrimSpace(afterSlash[:openIdx])
	if tag == "" {
		return 0, "", false
	}
	return level, tag, true
}

func collectTopLogcatTags(raw string, opts logcatFilterOptions) []LogcatTagCount {
	lines := splitLogcatLines(raw)
	if len(lines) == 0 {
		return nil
	}
	pkg := strings.ToLower(strings.TrimSpace(opts.PackageName))
	requirePkg := opts.RequirePackage && pkg != ""
	excludeTerms := parseLogcatExcludeTerms(opts.ExcludeKeyword)

	type tagCounter struct {
		tag   string
		count int
	}
	counts := make(map[string]*tagCounter, 64)
	for _, line := range lines {
		lower := ""
		if len(excludeTerms) > 0 || requirePkg {
			lower = strings.ToLower(line)
			if len(excludeTerms) > 0 && matchesAnyLowerTerm(lower, excludeTerms) {
				continue
			}
			if requirePkg && !strings.Contains(lower, pkg) {
				continue
			}
		}
		_, tag, ok := extractLogcatTag(line)
		if !ok {
			continue
		}
		key := strings.ToLower(tag)
		if entry, exists := counts[key]; exists {
			entry.count++
		} else {
			counts[key] = &tagCounter{tag: tag, count: 1}
		}
	}

	top := make([]LogcatTagCount, 0, len(counts))
	for _, entry := range counts {
		if entry.count >= 2 {
			top = append(top, LogcatTagCount{Tag: entry.tag, Count: entry.count})
		}
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].Count != top[j].Count {
			return top[i].Count > top[j].Count
		}
		return top[i].Tag < top[j].Tag
	})
	if len(top) > 8 {
		top = top[:8]
	}
	return top
}

// buildLogcatPreview 截断超大筛选结果的页面预览（保留最新 maxLines 条真实日志行），避免前端 DOM 渲染卡顿。
func buildLogcatPreview(output string, displayedLines int, maxLines int) (preview string, previewLines int, truncated bool, startLineNo int) {
	if maxLines <= 0 || displayedLines <= maxLines || strings.TrimSpace(output) == "" {
		return output, displayedLines, false, 1
	}

	lines := splitLogcatLines(output)
	if len(lines) == 0 {
		return output, displayedLines, false, 1
	}

	keptLogLines := 0
	startIdx := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		startIdx = i
		if !isLogcatSeparatorLine(lines[i]) {
			keptLogLines++
			if keptLogLines >= maxLines {
				break
			}
		}
	}
	for startIdx < len(lines) && isLogcatSeparatorLine(lines[startIdx]) {
		startIdx++
	}
	if startIdx == 0 {
		return output, displayedLines, false, 1
	}

	skippedLogLines := 0
	for i := 0; i < startIdx; i++ {
		if !isLogcatSeparatorLine(lines[i]) {
			skippedLogLines++
		}
	}
	return strings.Join(lines[startIdx:], "\n"), keptLogLines, true, skippedLogLines + 1
}

func filterLogcatWithOptions(raw string, opts logcatFilterOptions) logcatFilterResult {
	lines := splitLogcatLines(raw)
	if len(lines) == 0 {
		return logcatFilterResult{}
	}

	pkg := strings.ToLower(strings.TrimSpace(opts.PackageName))
	keyword := strings.ToLower(strings.TrimSpace(opts.Keyword))
	requirePkg := opts.RequirePackage && pkg != ""
	excludeTerms := parseLogcatExcludeTerms(opts.ExcludeKeyword)
	before := normalizeLogcatContextLines(opts.ContextBefore)
	after := normalizeLogcatContextLines(opts.ContextAfter)

	type keptLine struct {
		text  string
		lower string
	}

	kept := make([]keptLine, 0, len(lines))
	excluded := 0
	for _, line := range lines {
		lower := strings.ToLower(line)
		if len(excludeTerms) > 0 && matchesAnyLowerTerm(lower, excludeTerms) {
			excluded++
			continue
		}
		kept = append(kept, keptLine{text: line, lower: lower})
	}
	if len(kept) == 0 {
		return logcatFilterResult{ExcludedLines: excluded}
	}

	// No keyword filter: return all non-excluded (and package-matched if required) lines.
	if keyword == "" {
		if !requirePkg {
			var b strings.Builder
			nonEmpty := 0
			for i, item := range kept {
				if i > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(item.text)
				if strings.TrimSpace(item.text) != "" {
					nonEmpty++
				}
			}
			return logcatFilterResult{
				Output:         b.String(),
				MatchedLines:   nonEmpty,
				DisplayedLines: nonEmpty,
				ExcludedLines:  excluded,
			}
		}

		var b strings.Builder
		matched := 0
		for _, item := range kept {
			if !strings.Contains(item.lower, pkg) {
				continue
			}
			if matched > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(item.text)
			matched++
		}
		return logcatFilterResult{
			Output:         b.String(),
			MatchedLines:   matched,
			DisplayedLines: matched,
			ExcludedLines:  excluded,
		}
	}

	hits := make([]int, 0)
	for i, item := range kept {
		if requirePkg && !strings.Contains(item.lower, pkg) {
			continue
		}
		if !strings.Contains(item.lower, keyword) {
			continue
		}
		hits = append(hits, i)
	}
	if len(hits) == 0 {
		return logcatFilterResult{ExcludedLines: excluded}
	}

	if before == 0 && after == 0 {
		var b strings.Builder
		for i, idx := range hits {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(kept[idx].text)
		}
		return logcatFilterResult{
			Output:         b.String(),
			MatchedLines:   len(hits),
			DisplayedLines: len(hits),
			ExcludedLines:  excluded,
		}
	}

	type lineInterval struct {
		start int
		end   int
	}
	intervals := make([]lineInterval, 0, len(hits))
	for _, h := range hits {
		start := h - before
		if start < 0 {
			start = 0
		}
		end := h + after
		if end >= len(kept) {
			end = len(kept) - 1
		}
		if len(intervals) > 0 && start <= intervals[len(intervals)-1].end+1 {
			if end > intervals[len(intervals)-1].end {
				intervals[len(intervals)-1].end = end
			}
		} else {
			intervals = append(intervals, lineInterval{start: start, end: end})
		}
	}

	var b strings.Builder
	displayed := 0
	for groupIdx, iv := range intervals {
		if groupIdx > 0 {
			omitted := iv.start - intervals[groupIdx-1].end - 1
			if omitted > 0 {
				b.WriteByte('\n')
				fmt.Fprintf(&b, "-- 省略 %d 行 --", omitted)
			}
		}
		for i := iv.start; i <= iv.end; i++ {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(kept[i].text)
			displayed++
		}
	}

	return logcatFilterResult{
		Output:         b.String(),
		MatchedLines:   len(hits),
		DisplayedLines: displayed,
		ExcludedLines:  excluded,
	}
}
