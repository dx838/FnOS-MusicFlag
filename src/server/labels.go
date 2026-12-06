package server

import (
	"sort"
	"strings"
)

// LabelDisplays maps封闭字典 code 到 Genre 展示值。
var LabelDisplays = map[string]string{
	"instrumental": "纯音乐",
	"vocal":        "有声音乐",

	"piano":      "钢琴",
	"strings":    "弦乐",
	"guitar":     "吉他弹拨",
	"wind":       "管乐",
	"flute":      "笛",
	"electronic": "电子合成",
	"percussion": "打击乐",
	"orchestra":  "管弦合奏",
	"other":      "其他乐器",

	"relaxed":   "舒缓放松",
	"neutral":   "平静中性",
	"happy":     "欢快",
	"sad":       "忧伤",
	"energetic": "激昂动感",

	"zh":  "中文",
	"yue": "粤语",
	"en":  "英语",
	"ja":  "日语",
	"ko":  "韩语",

	"slow":   "舒缓抒情",
	"mid":    "平稳中速",
	"upbeat": "明快节奏",
}

// GenreValues returns the Genre values for one track, preserving native genres separately.
func GenreValues(t Track) []string {
	values := make([]string, 0, 6)
	switch t.MusicType {
	case "instrumental":
		values = append(values, "纯音乐")
	case "vocal":
		values = append(values, "有声音乐")
		if t.Language != "" {
			if t.Language == "other" {
				values = append(values, "其他语言")
			} else {
				values = append(values, genreDisplay(t.Language))
			}
		}
	default:
		return values
	}
	// 乐器、情绪、节奏为两类通用标签；语言只在上方有声分支写入。
	if t.Instrument != "" {
		values = append(values, instrumentDisplay(t.Instrument))
	}
	if t.Mood != "" {
		values = append(values, genreDisplay(t.Mood))
	}
	if t.Rhythm != "" {
		values = append(values, rhythmDisplay(t.Rhythm))
	}
	return values
}

// genreDisplay 把封闭字典 code 转成 Genre 展示值；未知 code 原样保留。
func genreDisplay(code string) string {
	if v, ok := LabelDisplays[code]; ok {
		return v
	}
	return code
}

// rhythmDisplay 节奏维度的 energetic 展示值（强劲动感）与情绪维度不同，需单独映射。
func rhythmDisplay(code string) string {
	if code == "energetic" {
		return "强劲动感"
	}
	return genreDisplay(code)
}

func instrumentDisplay(code string) string {
	return genreDisplay(code)
}

var managedGenreSet = func() map[string]struct{} {
	values := make(map[string]struct{}, len(LabelDisplays)+2)
	for _, value := range LabelDisplays {
		values[value] = struct{}{}
	}
	// other 在乐器、语言维度分别展示；energetic 在节奏维度使用不同文案。
	values["其他语言"] = struct{}{}
	values["强劲动感"] = struct{}{}
	return values
}()

// ManagedGenreValues 返回所有由程序管理的无前缀 Genre 展示值。
func ManagedGenreValues() []string {
	values := make([]string, 0, len(managedGenreSet))
	for value := range managedGenreSet {
		values = append(values, value)
	}
	return values
}

// IsManagedGenre 判断封闭字典标签；旧 MC- 标签也始终属于管理范围。
func IsManagedGenre(value string) bool {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "MC-") {
		return true
	}
	_, ok := managedGenreSet[value]
	return ok
}

// OtherGenreValues 拆分并筛选非程序管理标签，结果可安全作为改判时的其它标签。
func OtherGenreValues(genres []string) []string {
	other := []string{}
	seen := map[string]struct{}{}
	for _, raw := range genres {
		for _, value := range strings.Split(raw, ";") {
			value = strings.TrimSpace(value)
			if value == "" || IsManagedGenre(value) {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			other = append(other, value)
		}
	}
	return other
}

// NormalizeGenres 把文件或库中的 Genre 值归一化为可比较的有序集合：
// 按 ";" 拆分、去空白、去除遗留的 "MC-" 前缀、去重、排序。
func NormalizeGenres(values []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		for _, part := range strings.Split(raw, ";") {
			g := strings.TrimSpace(part)
			g = strings.TrimPrefix(g, "MC-")
			if g == "" {
				continue
			}
			if _, ok := seen[g]; ok {
				continue
			}
			seen[g] = struct{}{}
			out = append(out, g)
		}
	}
	sort.Strings(out)
	return out
}

// EqualGenreSet 判断两组 Genre 归一化后是否完全相等（集合相等）。
func EqualGenreSet(a, b []string) bool {
	na := NormalizeGenres(a)
	nb := NormalizeGenres(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return false
		}
	}
	return true
}
