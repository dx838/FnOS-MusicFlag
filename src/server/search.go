package server

import (
	"math"
	"strings"
)

// 曲目页结构化搜索（GUI规范.md §6.3 v1.61）。
// 计算模型：最终命中 = 关键字 AND (标签条件 AND ...) AND (分类条件 AND ...)；
// 标签条件组内全部 AND、每个条件可取反；分类条件组内全部 AND。
// 前端把三框 chip 状态序列化为本结构，后端与前端共用同一套语义口径。

// SearchRequest 是 POST api/tracks/search 的请求体。
type SearchRequest struct {
	Keyword    string          `json:"keyword"`
	Tags       []SearchTagCond `json:"tags"`
	Categories []SearchCatCond `json:"categories"`
}

// SearchTagCond 是一个标签条件：Name 为系统标签展示值（或 code）或其它标签文本。
// 系统标签为存在性判断（对应维度当前标签等值即为真）；其它标签只有存在 / 不存在。
type SearchTagCond struct {
	Name   string `json:"name"`
	Negate bool   `json:"negate"`
}

// SearchCatCond 是一个分类置信度比较条件：Op 仅支持 < = >，Value 为 -100–100 的整数百分比。
// Value ≥ 0 时按换算后的展示值比较（语言维度负值先按 1+v 换算）；
// Value < 0 时按语言维度原值（负数）直接比较，用于检索「无歌词」记录。
type SearchCatCond struct {
	Field string  `json:"field"` // type / instrument / mood / language / rhythm / confidence
	Op    string  `json:"op"`
	Value float64 `json:"value"`
}

var opValid = map[string]bool{"<": true, "=": true, ">": true}

// Valid 校验请求体的合法性（比较符种类与数值范围），非法时返回错误信息。
func (req SearchRequest) Valid() string {
	for _, c := range req.Categories {
		if !opValid[c.Op] {
			return "分类比较符仅支持 < = >"
		}
		if c.Value < -100 || c.Value > 100 {
			return "分类数值范围为 -100–100"
		}
	}
	return ""
}

// tagRef 是一个系统标签在曲目结构上的取值位置。
type tagRef struct {
	field string // music_type / instrument / mood / language / rhythm
	code  string
}

// tagFieldByCode 把封闭字典 code 映射到维度字段。
// 注意歧义码的处理：energetic 默认归情绪（展示「激昂动感」），
// 节奏维度的「强劲动感」与语言的「其他语言」由下方显式覆盖；
// other 默认归乐器（展示「其他乐器」）。
var tagFieldByCode = map[string]string{
	"instrumental": "music_type", "vocal": "music_type",
	"piano": "instrument", "strings": "instrument", "guitar": "instrument",
	"wind": "instrument", "flute": "instrument", "electronic": "instrument",
	"percussion": "instrument", "orchestra": "instrument", "other": "instrument",
	"relaxed": "mood", "neutral": "mood", "happy": "mood", "sad": "mood", "energetic": "mood",
	"zh": "language", "yue": "language", "en": "language", "ja": "language", "ko": "language",
	"slow": "rhythm", "mid": "rhythm", "upbeat": "rhythm",
}

// tagByDisplay 把标签展示值（与 code）映射到维度取值位置，构建一次、只读。
var tagByDisplay = func() map[string]tagRef {
	m := make(map[string]tagRef, len(LabelDisplays)*2+2)
	for code, display := range LabelDisplays {
		field := tagFieldByCode[code]
		if field == "" {
			continue
		}
		m[display] = tagRef{field, code}
		m[code] = tagRef{field, code}
	}
	// 节奏维度 energetic 的展示值与情绪维度不同；语言 other 的展示值单独命名。
	m["强劲动感"] = tagRef{"rhythm", "energetic"}
	m["其他语言"] = tagRef{"language", "other"}
	return m
}()

// tagPresent 判断曲目是否带有某标签：命中系统标签按对应维度等值判断，
// 否则按其它标签（other_genre）包含判断（忽略首尾空白与大小写）。
func tagPresent(t *Track, name string) bool {
	name = strings.TrimSpace(name)
	if ref, ok := tagByDisplay[name]; ok {
		switch ref.field {
		case "music_type":
			return t.MusicType == ref.code
		case "instrument":
			return t.Instrument == ref.code
		case "mood":
			return t.Mood == ref.code
		case "language":
			return t.Language == ref.code
		case "rhythm":
			return t.Rhythm == ref.code
		}
		return false
	}
	for _, v := range t.OtherGenre {
		if strings.EqualFold(strings.TrimSpace(v), name) {
			return true
		}
	}
	return false
}

// dimConfidence 返回分类对应的置信度（0–1 小数）；字段缺失返回 false。
// 语言维度负值表示无歌词，正值条件参与比较前按 1+v 换算（与前端展示口径一致）。
func dimConfidence(t *Track, field string) (float64, bool) {
	v, ok := dimConfRaw(t, field)
	if !ok || field != "language" || v >= 0 {
		return v, ok
	}
	return 1 + v, true
}

// dimConfRaw 返回分类对应的置信度原值（语言维度负值不换算）；字段缺失返回 false。
func dimConfRaw(t *Track, field string) (float64, bool) {
	switch field {
	case "type":
		if t.DCType == nil {
			return 0, false
		}
		return *t.DCType, true
	case "instrument":
		if t.DCInstrument == nil {
			return 0, false
		}
		return *t.DCInstrument, true
	case "mood":
		if t.DCMood == nil {
			return 0, false
		}
		return *t.DCMood, true
	case "rhythm":
		if t.DCRhythm == nil {
			return 0, false
		}
		return *t.DCRhythm, true
	case "language":
		if t.DCLanguage == nil {
			return 0, false
		}
		return *t.DCLanguage, true
	case "confidence":
		return t.Confidence, true
	}
	return 0, false
}

// compareConf 按 < = > 比较；等值比较带 5e-4 容差（百分数整数与缩放存储换算的浮点误差）。
func compareConf(v float64, op string, value float64) bool {
	switch op {
	case "<":
		return v < value
	case ">":
		return v > value
	case "=":
		return math.Abs(v-value) <= 5e-4
	}
	return false
}

// searchBaseName 取路径末段并去掉扩展名，与前端 baseName 口径一致，结果转小写。
func searchBaseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	if i := strings.LastIndex(p, "."); i > 0 {
		p = p[:i]
	}
	return strings.ToLower(p)
}

// Match 对单条曲目求值。paths 为该曲目（file_id）的全部副本路径，
// 关键字按任一副本的 basename 模糊匹配，与前端即时过滤口径一致。
func (req SearchRequest) Match(t *Track, paths []string) bool {
	if kw := strings.TrimSpace(req.Keyword); kw != "" {
		hits := false
		for _, p := range paths {
			base := searchBaseName(p)
			ok := true
			for _, part := range strings.Fields(kw) {
				if !strings.Contains(base, strings.ToLower(part)) {
					ok = false
					break
				}
			}
			if ok {
				hits = true
				break
			}
		}
		if !hits {
			return false
		}
	}
	for _, c := range req.Tags {
		if tagPresent(t, c.Name) == c.Negate {
			return false
		}
	}
	for _, c := range req.Categories {
		// 正值/零按换算后的展示值比较；负值按语言维度原值直接比较（检索无歌词记录）
		var v float64
		var ok bool
		if c.Value < 0 {
			v, ok = dimConfRaw(t, c.Field)
		} else {
			v, ok = dimConfidence(t, c.Field)
		}
		if !ok || !compareConf(v, c.Op, c.Value/100) {
			return false
		}
	}
	return true
}
