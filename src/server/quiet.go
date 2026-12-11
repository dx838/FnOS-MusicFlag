package server

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// QuietRule mirrors one entry of the quiet_hours setting.
type QuietRule struct {
	Type     string `json:"type"`
	Weekdays []int  `json:"weekdays"`
	Start    string `json:"start"`
	End      string `json:"end"`
}

// IsQuietAt reports whether now falls into any rule. Weekday 0 is Sunday, matching time.Weekday.
func IsQuietAt(now time.Time, rulesJSON string) (bool, error) {
	if strings.TrimSpace(rulesJSON) == "" || strings.TrimSpace(rulesJSON) == "[]" {
		return false, nil
	}
	var rules []QuietRule
	if err := json.Unmarshal([]byte(rulesJSON), &rules); err != nil {
		return false, fmt.Errorf("解析 quiet_hours 失败: %w", err)
	}
	for _, rule := range rules {
		hit, err := ruleContains(rule, now)
		if err != nil {
			return false, err
		}
		if hit {
			return true, nil
		}
	}
	return false, nil
}

func ruleContains(rule QuietRule, now time.Time) (bool, error) {
	start, err := parseHHMM(rule.Start)
	if err != nil {
		return false, err
	}
	end, err := parseHHMM(rule.End)
	if err != nil {
		return false, err
	}
	cur := now.Hour()*60 + now.Minute()
	spansMidnight := start >= end && !(start == 0 && end == 1440)

	switch rule.Type {
	case "daily":
		if spansMidnight {
			return cur >= start || cur < end, nil
		}
		return cur >= start && cur < end, nil
	case "weekly":
		wd := int(now.Weekday())
		if spansMidnight {
			if containsInt(rule.Weekdays, wd) && cur >= start {
				return true, nil
			}
			if containsInt(rule.Weekdays, (wd+6)%7) && cur < end {
				return true, nil
			}
			return false, nil
		}
		return containsInt(rule.Weekdays, wd) && cur >= start && cur < end, nil
	default:
		return false, fmt.Errorf("未知静默规则类型: %s", rule.Type)
	}
}

func parseHHMM(s string) (int, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("无效时间: %s", s)
	}
	h, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, fmt.Errorf("无效时间: %s", s)
	}
	m, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, fmt.Errorf("无效时间: %s", s)
	}
	if h < 0 || h > 24 || m < 0 || m > 59 || (h == 24 && m != 0) {
		return 0, fmt.Errorf("无效时间: %s", s)
	}
	return h*60 + m, nil
}

// NextQuietEnd 在 now 处于静默期时按分钟粒度推算静默期的结束时刻。
// now 不在静默期内返回 ok=false；规则无效返回错误；24 小时内推算不出
// 结束点（如全天静默规则）同样返回 ok=false，调用方需自行安排兜底重查。
func NextQuietEnd(now time.Time, rulesJSON string) (time.Time, bool, error) {
	trimmed := strings.TrimSpace(rulesJSON)
	if trimmed == "" || trimmed == "[]" {
		return time.Time{}, false, nil
	}
	var rules []QuietRule
	if err := json.Unmarshal([]byte(rulesJSON), &rules); err != nil {
		return time.Time{}, false, fmt.Errorf("解析 quiet_hours 失败: %w", err)
	}
	// 先校验全部规则合法，保证后续分钟扫描中的错误可忽略
	for _, rule := range rules {
		if _, err := ruleContains(rule, now); err != nil {
			return time.Time{}, false, err
		}
	}
	quietAt := func(t time.Time) bool {
		for _, rule := range rules {
			if hit, _ := ruleContains(rule, t); hit {
				return true
			}
		}
		return false
	}
	if !quietAt(now) {
		return time.Time{}, false, nil
	}
	for i := 1; i <= 24*60; i++ {
		t := now.Add(time.Duration(i) * time.Minute)
		if !quietAt(t) {
			return t, true, nil
		}
	}
	return time.Time{}, false, nil
}

func containsInt(values []int, target int) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}
