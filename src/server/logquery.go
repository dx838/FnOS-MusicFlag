package server

import (
	"bufio"
	"bytes"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	logTimeLayout = "2006/01/02 15:04:05"
	// 二分收敛后回退的字节窗口：远大于单条日志长度，保证不漏掉时间窗起点所在的行
	logBackoff = 64 << 10
	// 判断文件首尾时间范围时读取末尾的块大小
	logTailSize = 8 << 10
)

// TaskLogLine 是一条任务失败日志的解析结果。
type TaskLogLine struct {
	TS    string `json:"ts"`
	Seq   int    `json:"seq"`
	Path  string `json:"path"`
	Error string `json:"error"`
	Raw   string `json:"raw,omitempty"`
}

// TaskLogResult 是按任务查询失败日志的返回结构。
type TaskLogResult struct {
	TaskID    int64         `json:"task_id"`
	Start     int64         `json:"start"`
	End       int64         `json:"end"`
	Count     int           `json:"count"`
	Truncated bool          `json:"truncated"`
	HasMore   bool          `json:"has_more"`
	Files     []string      `json:"files"`
	Lines     []TaskLogLine `json:"lines"`
}

// 与 scanner.go 中 errorLogger 的输出格式保持一致：
// 2026/12/05 09:20:53 scan task 1 item 0 failed: path="/vol1/a.flac" error=exit status 234
var taskLogLineRe = regexp.MustCompile(
	`^(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}) scan task (\d+) item (\d+) failed: path=("(?:[^"\\]|\\.)*") error=(.*)$`)

// QueryTaskLog 读取轮转文件与当前文件，分页返回指定任务时间窗内的失败日志。
// 轮转文件（.1）在前、当前文件在后，拼接后天然保持时间正序；offset 从最新记录向前计算。
func QueryTaskLog(logPath string, taskID, start, end int64, limit, offset int) TaskLogResult {
	if end <= 0 {
		end = time.Now().Unix()
	}
	if start < 0 {
		start = 0
	}
	if limit <= 0 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	res := TaskLogResult{
		TaskID: taskID,
		Start:  start,
		End:    end,
		Files:  []string{},
		Lines:  []TaskLogLine{},
	}
	startAt, endAt := time.Unix(start, 0), time.Unix(end, 0)
	for i, path := range []string{logPath + ".1", logPath} {
		f, err := os.Open(path)
		if err != nil {
			// .1 不存在属正常（尚未轮转）；当前文件启动时即创建，打不开要留痕，
			// 避免日志缺失被当成「没有失败记录」
			if i == 1 {
				log.Printf("query task log: %v", err)
			}
			continue
		}
		lines := scanTaskLogFile(f, taskID, startAt, endAt)
		_ = f.Close()
		res.Files = append(res.Files, filepath.Base(path))
		res.Lines = append(res.Lines, lines...)
	}
	res.Count = len(res.Lines)
	if offset >= res.Count {
		res.Lines = []TaskLogLine{}
		res.Truncated = res.Count > 0
		return res
	}
	pageEnd := res.Count - offset
	pageStart := 0
	if limit < pageEnd {
		pageStart = pageEnd - limit
	}
	res.Lines = res.Lines[pageStart:pageEnd]
	res.HasMore = pageStart > 0
	res.Truncated = len(res.Lines) < res.Count
	return res
}

// scanTaskLogFile 从一个日志文件中取出任务在时间窗内的失败行。
func scanTaskLogFile(f *os.File, taskID int64, start, end time.Time) []TaskLogLine {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	size := info.Size()
	// 第一层：用首尾行判断时间窗是否可能落在文件内，无交集直接跳过
	if first, last, ok := fileTimeRange(f, size); ok {
		if end.Before(first) || start.After(last) {
			return nil
		}
	}
	// 第二层：二分定位时间窗起点，再线性读到时间窗结束
	offset := findStartOffset(f, size, start)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	r := bufio.NewReaderSize(f, 64<<10)
	if offset > 0 {
		// 丢弃 offset 所在行的剩余部分，从下一条完整行开始
		if _, err := r.ReadString('\n'); err != nil {
			return nil
		}
	}
	var out []TaskLogLine
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			trimmed := strings.TrimRight(line, "\r\n")
			if ts, ok := parseLogTime(trimmed); ok {
				switch {
				case ts.Before(start):
					// 回退窗口内、时间窗之前的行，跳过
				case ts.After(end):
					return out
				default:
					if rec, ok := parseTaskLogLine(trimmed, taskID); ok {
						out = append(out, rec)
					}
				}
			}
		}
		if err != nil {
			return out
		}
	}
}

// findStartOffset 返回一个不晚于「首条时间 >= target 的行」的字节偏移。
// 先二分把区间收缩到 4KiB 内，再回退固定窗口，由调用方线性扫描。
func findStartOffset(f *os.File, size int64, target time.Time) int64 {
	if size <= logBackoff {
		return 0
	}
	lo, hi := int64(0), size
	for hi-lo > 4096 {
		mid := lo + (hi-lo)/2
		ts, ok := firstTimestampAtOrAfter(f, mid)
		if !ok {
			hi = mid
			continue
		}
		if ts.Before(target) {
			lo = mid
		} else {
			hi = mid
		}
	}
	if lo <= logBackoff {
		return 0
	}
	return lo - logBackoff
}

// firstTimestampAtOrAfter 从 pos 之后的第一条完整行读取时间戳。
func firstTimestampAtOrAfter(f *os.File, pos int64) (time.Time, bool) {
	if _, err := f.Seek(pos, io.SeekStart); err != nil {
		return time.Time{}, false
	}
	r := bufio.NewReaderSize(f, 4096)
	if pos > 0 {
		if _, err := r.ReadString('\n'); err != nil {
			return time.Time{}, false
		}
	}
	line, err := r.ReadString('\n')
	if line == "" && err != nil {
		return time.Time{}, false
	}
	return parseLogTime(strings.TrimRight(line, "\r\n"))
}

// fileTimeRange 读取文件第一行与最后一行的日志时间。
func fileTimeRange(f *os.File, size int64) (time.Time, time.Time, bool) {
	first, ok := readFirstLogTime(f)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	last, ok := readLastLogTime(f, size)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return first, last, true
}

func readFirstLogTime(f *os.File) (time.Time, bool) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return time.Time{}, false
	}
	line, err := bufio.NewReaderSize(f, 4096).ReadString('\n')
	if line == "" && err != nil {
		return time.Time{}, false
	}
	return parseLogTime(strings.TrimRight(line, "\r\n"))
}

func readLastLogTime(f *os.File, size int64) (time.Time, bool) {
	n := int64(logTailSize)
	if n > size {
		n = size
	}
	if _, err := f.Seek(size-n, io.SeekStart); err != nil {
		return time.Time{}, false
	}
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return time.Time{}, false
	}
	parts := bytes.Split(buf[:read], []byte("\n"))
	for i := len(parts) - 1; i >= 0; i-- {
		if len(bytes.TrimSpace(parts[i])) == 0 {
			continue
		}
		return parseLogTime(string(bytes.TrimSpace(parts[i])))
	}
	return time.Time{}, false
}

func parseLogTime(line string) (time.Time, bool) {
	if len(line) < len(logTimeLayout) {
		return time.Time{}, false
	}
	ts, err := time.ParseInLocation(logTimeLayout, line[:len(logTimeLayout)], time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

func parseTaskLogLine(line string, taskID int64) (TaskLogLine, bool) {
	m := taskLogLineRe.FindStringSubmatch(line)
	if m == nil {
		return TaskLogLine{}, false
	}
	id, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil || id != taskID {
		return TaskLogLine{}, false
	}
	seq, _ := strconv.Atoi(m[3])
	path, err := strconv.Unquote(m[4])
	if err != nil {
		path = strings.Trim(m[4], `"`)
	}
	return TaskLogLine{TS: m[1], Seq: seq, Path: path, Error: m[5]}, true
}
