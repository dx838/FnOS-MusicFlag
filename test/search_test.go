package test

import (
	"strings"
	"testing"

	"fnos-music-classifier/src/server"
)

func searchTrack() server.Track {
	v := func(f float64) *float64 { return &f }
	return server.Track{
		FileID:       "f1",
		FilePath:     "/music/晴天/周杰伦晴天演唱会.flac",
		MusicType:    "vocal",
		Instrument:   "piano",
		Mood:         "happy",
		Language:     "zh",
		Rhythm:       "energetic",
		Confidence:   0.832,
		DCType:       v(0.9),
		DCInstrument: v(0.83),
		DCMood:       v(0.7),
		DCRhythm:     v(0.6),
		DCLanguage:   v(0.75),
		OtherGenre:   []string{"流行", " 中文流行 "},
	}
}

func neg(n string) server.SearchTagCond { return server.SearchTagCond{Name: n, Negate: true} }
func pos(n string) server.SearchTagCond { return server.SearchTagCond{Name: n} }
func cat(field, op string, v float64) server.SearchCatCond {
	return server.SearchCatCond{Field: field, Op: op, Value: v}
}

func TestSearchMatchTag(t *testing.T) {
	tr := searchTrack()
	m := func(req server.SearchRequest) bool { return req.Match(&tr, []string{tr.FilePath}) }

	if !m(server.SearchRequest{Tags: []server.SearchTagCond{pos("钢琴")}}) {
		t.Fatal("系统标签展示值应命中")
	}
	if !m(server.SearchRequest{Tags: []server.SearchTagCond{pos("piano")}}) {
		t.Fatal("系统标签 code 应命中")
	}
	if !m(server.SearchRequest{Tags: []server.SearchTagCond{pos("强劲动感"), pos("欢快")}}) {
		t.Fatal("节奏/情绪展示值应命中")
	}
	if m(server.SearchRequest{Tags: []server.SearchTagCond{pos("钢琴"), neg("欢快")}}) {
		t.Fatal("非条件应排除命中曲目")
	}
	if !m(server.SearchRequest{Tags: []server.SearchTagCond{neg("打击乐")}}) {
		t.Fatal("不存在的标签取反应命中")
	}
	if !m(server.SearchRequest{Tags: []server.SearchTagCond{pos("流行")}}) {
		t.Fatal("其它标签应按 other_genre 包含判断")
	}
	if !m(server.SearchRequest{Tags: []server.SearchTagCond{pos("中文流行")}}) {
		t.Fatal("其它标签比较应忽略首尾空白与大小写")
	}
	if m(server.SearchRequest{Tags: []server.SearchTagCond{pos("摇滚")}}) {
		t.Fatal("不存在的其它标签不应命中")
	}
	// 纯音乐/有声音乐走 music_type 维度
	if !m(server.SearchRequest{Tags: []server.SearchTagCond{pos("有声音乐")}}) {
		t.Fatal("类型标签应命中")
	}
}

func TestSearchMatchCategory(t *testing.T) {
	tr := searchTrack()
	m := func(req server.SearchRequest) bool { return req.Match(&tr, []string{tr.FilePath}) }

	if !m(server.SearchRequest{Categories: []server.SearchCatCond{cat("instrument", ">", 80)}}) {
		t.Fatal("乐器置信度 83 > 80 应命中")
	}
	if m(server.SearchRequest{Categories: []server.SearchCatCond{cat("instrument", ">", 85)}}) {
		t.Fatal("乐器置信度 83 > 85 不应命中")
	}
	if !m(server.SearchRequest{Categories: []server.SearchCatCond{cat("mood", "=", 70)}}) {
		t.Fatal("等值比较应带容差命中")
	}
	if !m(server.SearchRequest{Categories: []server.SearchCatCond{cat("confidence", "<", 84)}}) {
		t.Fatal("综合置信度 83.2 < 84 应命中")
	}
	if m(server.SearchRequest{Categories: []server.SearchCatCond{cat("language", "<", 50)}}) {
		t.Fatal("语言正置信度不应小于 50")
	}
	// 语言负值（无歌词）按 1+v 换算
	none := searchTrack()
	nv := -0.3
	none.DCLanguage = &nv
	if !(server.SearchRequest{Categories: []server.SearchCatCond{cat("language", ">", 60)}}).Match(&none, []string{none.FilePath}) {
		t.Fatal("语言 -30% 应换算为 70% 参与 > 60 比较")
	}
	// 缺失维度视为不命中
	missing := searchTrack()
	missing.DCRhythm = nil
	if (server.SearchRequest{Categories: []server.SearchCatCond{cat("rhythm", "<", 100)}}).Match(&missing, []string{missing.FilePath}) {
		t.Fatal("缺失维度的比较条件不应命中")
	}
}

func TestSearchMatchKeyword(t *testing.T) {
	tr := searchTrack()
	m := func(req server.SearchRequest) bool { return req.Match(&tr, []string{tr.FilePath}) }

	if !m(server.SearchRequest{Keyword: "晴天"}) {
		t.Fatal("文件名关键字应命中")
	}
	if !m(server.SearchRequest{Keyword: "周杰伦 晴天"}) {
		t.Fatal("空格分词应为 AND 关系并同时命中")
	}
	if m(server.SearchRequest{Keyword: "周杰伦 雨天"}) {
		t.Fatal("任一分词未命中即不应命中")
	}
}

func TestSearchValid(t *testing.T) {
	if msg := (server.SearchRequest{Categories: []server.SearchCatCond{cat("mood", ">=", 50)}}).Valid(); msg == "" {
		t.Fatal("不支持的比较符应校验失败")
	}
	if msg := (server.SearchRequest{Categories: []server.SearchCatCond{cat("mood", ">", 101)}}).Valid(); msg == "" {
		t.Fatal("数值超范围应校验失败")
	}
	if msg := (server.SearchRequest{Categories: []server.SearchCatCond{cat("mood", "<", -101)}}).Valid(); msg == "" {
		t.Fatal("负数值超范围应校验失败")
	}
	if msg := (server.SearchRequest{Categories: []server.SearchCatCond{cat("mood", ">", 100)}}).Valid(); msg != "" {
		t.Fatalf("边界值 100 不应报错: %s", msg)
	}
	if msg := (server.SearchRequest{Categories: []server.SearchCatCond{cat("language", "=", -100)}}).Valid(); msg != "" {
		t.Fatalf("边界值 -100 不应报错: %s", msg)
	}
	if !strings.Contains((server.SearchRequest{Categories: []server.SearchCatCond{cat("mood", "~", 50)}}).Valid(), "比较符") {
		t.Fatal("错误信息应说明比较符限制")
	}
}

func TestSearchNegativeValue(t *testing.T) {
	nv := -0.3
	tr := searchTrack()
	tr.DCLanguage = &nv
	m := func(req server.SearchRequest) bool { return req.Match(&tr, []string{tr.FilePath}) }

	if !m(server.SearchRequest{Categories: []server.SearchCatCond{cat("language", "=", -30)}}) {
		t.Fatal("负数值条件应按语言原值 -30% 比较")
	}
	if m(server.SearchRequest{Categories: []server.SearchCatCond{cat("language", ">", -30)}}) {
		t.Fatal("原值 -0.30 不应大于 -0.30")
	}
	if !m(server.SearchRequest{Categories: []server.SearchCatCond{cat("language", "<", -20)}}) {
		t.Fatal("原值 -0.30 应小于 -0.20")
	}
	// 同一曲目正值条件按换算后展示值（1+v=0.7）比较
	if !m(server.SearchRequest{Categories: []server.SearchCatCond{cat("language", "=", 70)}}) {
		t.Fatal("正值条件应按换算后 70% 比较")
	}
}
