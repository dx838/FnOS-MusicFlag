package server

import (
	"reflect"
	"testing"
)

func TestNormalizeGenres(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, []string{}},
		{"split and trim", []string{"中文; 平稳中速 ;  纯音乐"}, []string{"中文", "平稳中速", "纯音乐"}},
		{"strip legacy MC- prefix", []string{"MC-纯音乐", "中文"}, []string{"中文", "纯音乐"}},
		{"dedupe and sort", []string{"b", "a", "a", "c"}, []string{"a", "b", "c"}},
		{"drop empty", []string{"", ";", "  "}, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := NormalizeGenres(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %#v, want %#v", got, c.want)
			}
		})
	}
}

func TestEqualGenreSet(t *testing.T) {
	// 期望 = 程序管理标签 + 用户其它标签（数据库存储的全部标签）
	expected := []string{"有声音乐", "中文", "平稳中速", "用户自定义"}

	cases := []struct {
		name string
		file []string
		want bool
	}{
		{
			name: "flac 列表完全一致",
			file: []string{"有声音乐", "中文", "平稳中速", "用户自定义"},
			want: true,
		},
		{
			name: "id3 拼接为单字符串仍判一致",
			file: []string{"有声音乐; 中文; 平稳中速; 用户自定义"},
			want: true,
		},
		{
			name: "遗留 MC- 前缀归一化后一致",
			file: []string{"有声音乐", "MC-中文", "平稳中速", "用户自定义"},
			want: true,
		},
		{
			name: "外部删除了一个管理标签 → 不一致",
			file: []string{"有声音乐", "中文", "用户自定义"},
			want: false,
		},
		{
			name: "外部改了用户标签 → 不一致",
			file: []string{"有声音乐", "中文", "平稳中速", "被改掉的标签"},
			want: false,
		},
		{
			name: "外部多加了标签 → 不一致",
			file: []string{"有声音乐", "中文", "平稳中速", "用户自定义", "额外标签"},
			want: false,
		},
		{
			name: "顺序不同但集合相同 → 一致",
			file: []string{"用户自定义", "平稳中速", "中文", "有声音乐"},
			want: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EqualGenreSet(expected, c.file); got != c.want {
				t.Fatalf("EqualGenreSet(%v, %v) = %v, want %v", expected, c.file, got, c.want)
			}
		})
	}
}
