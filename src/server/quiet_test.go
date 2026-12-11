package server

import (
	"testing"
	"time"
)

func quietTime(hour, min int) time.Time {
	return time.Date(2026, 12, 7, hour, min, 30, 0, time.Local)
}

func TestNextQuietEndDailyCrossMidnight(t *testing.T) {
	rules := `[{"type":"daily","start":"23:00","end":"07:00"}]`

	// 静默期内：结束时刻为次日 07:00
	end, ok, err := NextQuietEnd(quietTime(23, 30), rules)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want quiet end", ok, err)
	}
	want := time.Date(2026, 12, 8, 7, 0, 30, 0, time.Local)
	if !end.Equal(want) {
		t.Fatalf("end = %v, want %v", end, want)
	}

	// 跨午夜段的凌晨部分：同日 07:00 结束
	end, ok, err = NextQuietEnd(quietTime(2, 0), rules)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want quiet end", ok, err)
	}
	want = time.Date(2026, 12, 7, 7, 0, 30, 0, time.Local)
	if !end.Equal(want) {
		t.Fatalf("end = %v, want %v", end, want)
	}

	// 静默期外
	if _, ok, err := NextQuietEnd(quietTime(12, 0), rules); err != nil || ok {
		t.Fatalf("ok=%v err=%v, want not quiet", ok, err)
	}
}

func TestNextQuietEndSameDay(t *testing.T) {
	rules := `[{"type":"daily","start":"01:00","end":"05:00"}]`
	end, ok, err := NextQuietEnd(quietTime(3, 0), rules)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want quiet end", ok, err)
	}
	want := time.Date(2026, 12, 7, 5, 0, 30, 0, time.Local)
	if !end.Equal(want) {
		t.Fatalf("end = %v, want %v", end, want)
	}
}

func TestNextQuietEndWeekly(t *testing.T) {
	// 2026-12-04 是周五、12-05 是周六、12-09 是周三
	// 规则：每周五 23:00 到周六 06:00
	rules := `[{"type":"weekly","weekdays":[5],"start":"23:00","end":"06:00"}]`
	// 周六 01:00 仍在静默期（沿用周五的开始），06:00 结束
	satMorning := time.Date(2026, 12, 5, 1, 0, 30, 0, time.Local)
	end, ok, err := NextQuietEnd(satMorning, rules)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want quiet end", ok, err)
	}
	want := time.Date(2026, 12, 5, 6, 0, 30, 0, time.Local)
	if !end.Equal(want) {
		t.Fatalf("end = %v, want %v", end, want)
	}
	// 周三不在静默期
	wedMorning := time.Date(2026, 12, 9, 1, 0, 30, 0, time.Local)
	if _, ok, err := NextQuietEnd(wedMorning, rules); err != nil {
		t.Fatalf("err=%v", err)
	} else if ok {
		t.Fatalf("Wednesday 01:00 should not be quiet for Friday-only rule")
	}
}

func TestNextQuietEndInvalidAndEmpty(t *testing.T) {
	if _, _, err := NextQuietEnd(quietTime(1, 0), "not-json"); err == nil {
		t.Fatal("invalid JSON should return error")
	}
	if _, _, err := NextQuietEnd(quietTime(1, 0), `[{"type":"daily","start":"25:00","end":"07:00"}]`); err == nil {
		t.Fatal("invalid HH:MM should return error")
	}
	if _, ok, err := NextQuietEnd(quietTime(1, 0), "[]"); err != nil || ok {
		t.Fatalf("empty rules: ok=%v err=%v, want false,nil", ok, err)
	}
}
