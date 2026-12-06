package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ScheduledScan 是设置页保存的定时任务配置（settings 表中的 scheduled_scan），
// 扫描部分与任务页的 ScanOptions 一致，另外增加触发周期。
type ScheduledScan struct {
	Enabled  bool     `json:"enabled"`
	Type     string   `json:"type"`     // daily | weekly | monthly | once
	Time     string   `json:"time"`     // HH:MM
	Weekdays []int    `json:"weekdays"` // 0=周日，1-6=周一至周六；负数从周末倒数（-1=周六，-6=周一）
	Days     []int    `json:"days"`     // 每月几号：0/1 为月初第 1 日，1-31 或 -31 至 -1（倒数，-1=最后一天）
	Date     string   `json:"date"`     // once 模式下的日期 YYYY-MM-DD
	Dirs     []string `json:"dirs"`
	Keywords []string `json:"keywords"`
	Mode     string   `json:"mode"`     // incremental | full
	SyncTag  bool     `json:"sync_tag"` // 本次定时任务是否回写 Genre，独立于全局设置
}

// ParseScheduledScan 解析设置值；空值视为未配置。
func ParseScheduledScan(raw string) (ScheduledScan, error) {
	var cfg ScheduledScan
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, fmt.Errorf("解析 scheduled_scan 失败: %w", err)
	}
	if cfg.Mode != "full" {
		cfg.Mode = "incremental"
	}
	return cfg, nil
}

// NextRun 返回严格晚于 now 的下一次触发时间；配置无效或已无后续触发时 ok=false。
func (cfg ScheduledScan) NextRun(now time.Time) (time.Time, bool) {
	minutes, err := parseHHMM(cfg.Time)
	if err != nil || minutes >= 24*60 {
		return time.Time{}, false
	}
	hour, minute := minutes/60, minutes%60
	at := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, hour, minute, 0, 0, now.Location())
	}

	switch cfg.Type {
	case "daily":
		next := at(now.Year(), now.Month(), now.Day())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		return next, true
	case "weekly":
		weekdays := map[int]bool{}
		for _, w := range cfg.Weekdays {
			if wd, ok := normalizeWeekday(w); ok {
				weekdays[wd] = true
			}
		}
		if len(weekdays) == 0 {
			return time.Time{}, false
		}
		for i := 0; i <= 7; i++ {
			day := now.AddDate(0, 0, i)
			if !weekdays[int(day.Weekday())] {
				continue
			}
			next := at(day.Year(), day.Month(), day.Day())
			if next.After(now) {
				return next, true
			}
		}
		return time.Time{}, false
	case "monthly":
		if len(cfg.Days) == 0 {
			return time.Time{}, false
		}
		for i := 0; i < 24; i++ {
			month := time.Date(now.Year(), now.Month()+time.Month(i), 1, 0, 0, 0, 0, now.Location())
			daysInMonth := month.AddDate(0, 1, -1).Day()
			var resolved []int
			for _, d := range cfg.Days {
				if day, ok := resolveMonthDay(d, daysInMonth); ok {
					resolved = append(resolved, day)
				}
			}
			sort.Ints(resolved)
			for _, d := range resolved {
				next := at(month.Year(), month.Month(), d)
				if next.After(now) {
					return next, true
				}
			}
		}
		return time.Time{}, false
	case "once":
		date, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(cfg.Date), now.Location())
		if err != nil {
			return time.Time{}, false
		}
		next := at(date.Year(), date.Month(), date.Day())
		if next.After(now) {
			return next, true
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

// normalizeWeekday 把每周执行日换算为 time.Weekday：0=周日，1-6=周一至周六；
// 负数从周末倒数，-1=周六、-2=周五…-6=周一。超出 -6..6 的值忽略。
func normalizeWeekday(n int) (int, bool) {
	switch {
	case n >= 0 && n <= 6:
		return n, true
	case n >= -6 && n < 0:
		return 7 + n, true
	default:
		return 0, false
	}
}

// resolveMonthDay 把每月执行日换算为当月实际日期：正数为第几天（0 与 1 相同，表示月初第 1 日），
// 负数为倒数第几天（-1 为最后一天）；超出当月天数的日期（含 2 月的 31 号、-31 等）跳过。
func resolveMonthDay(d, daysInMonth int) (int, bool) {
	if d > 31 || d < -31 {
		return 0, false
	}
	day := d
	if d == 0 {
		day = 1
	} else if d < 0 {
		day = daysInMonth + d + 1
	}
	if day < 1 || day > daysInMonth {
		return 0, false
	}
	return day, true
}
