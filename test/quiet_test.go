package test

import (
	"testing"
	"time"

	"fnos-music-classifier/src/server"
)

func at(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func TestQuietDailyCrossMidnight(t *testing.T) {
	rules := `[{"type":"daily","start":"22:00","end":"08:00"}]`
	cases := []struct {
		name string
		ts   time.Time
		want bool
	}{
		{"evening", at(2026, 11, 30, 23, 30), true},
		{"morning", at(2026, 11, 30, 7, 59), true},
		{"end boundary", at(2026, 11, 30, 8, 0), false},
		{"outside", at(2026, 11, 30, 12, 0), false},
	}
	for _, tc := range cases {
		got, err := server.IsQuietAt(tc.ts, rules)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestQuietWeeklyCrossMidnight(t *testing.T) {
	rules := `[{"type":"weekly","weekdays":[6],"start":"22:00","end":"02:00"}]`
	cases := []struct {
		name string
		ts   time.Time
		want bool
	}{
		{"saturday night", at(2026, 11, 28, 23, 0), true},
		{"sunday early", at(2026, 11, 29, 1, 0), true},
		{"sunday late", at(2026, 11, 29, 3, 0), false},
		{"friday night", at(2026, 11, 27, 23, 0), false},
		{"monday early", at(2026, 11, 30, 1, 0), false},
	}
	for _, tc := range cases {
		got, err := server.IsQuietAt(tc.ts, rules)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestQuietFullDay(t *testing.T) {
	rules := `[{"type":"daily","start":"00:00","end":"24:00"}]`
	got, err := server.IsQuietAt(at(2026, 11, 30, 12, 0), rules)
	if err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Error("full-day rule should be quiet at noon")
	}
}
