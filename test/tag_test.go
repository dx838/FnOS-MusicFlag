package test

import (
	"reflect"
	"testing"

	"fnos-music-classifier/src/server"
)

func TestManagedGenreScope(t *testing.T) {
	for _, value := range []string{"中文", "其他乐器", "其他语言", "激昂动感", "强劲动感", "MC-旧标签", "MC-任意扩展"} {
		if !server.IsManagedGenre(value) {
			t.Errorf("IsManagedGenre(%q) = false, want true", value)
		}
	}
	for _, value := range []string{"流行", "电影", "mc-中文"} {
		if server.IsManagedGenre(value) {
			t.Errorf("IsManagedGenre(%q) = true, want false", value)
		}
	}

	scope := map[string]bool{}
	for _, value := range server.ManagedGenreValues() {
		scope[value] = true
	}
	for _, value := range []string{"中文", "其他语言", "强劲动感"} {
		if !scope[value] {
			t.Errorf("ManagedGenreValues() missing %q", value)
		}
	}
}

func TestOtherGenreValues(t *testing.T) {
	got := server.OtherGenreValues([]string{
		"流行; 中文", "MC-旧标签", "电影", "流行", " 其他语言 ", "强劲动感", " 现场 ", "",
	})
	want := []string{"流行", "电影", "现场"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OtherGenreValues() = %v, want %v", got, want)
	}
	if empty := server.OtherGenreValues(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("OtherGenreValues(nil) = %#v, want non-nil empty slice", empty)
	}
}

func TestGenreValuesWithoutPrefix(t *testing.T) {
	tests := []struct {
		name  string
		track server.Track
		want  []string
	}{
		{
			name:  "纯音乐",
			track: server.Track{MusicType: "instrumental", Instrument: "piano", Mood: "relaxed"},
			want:  []string{"纯音乐", "钢琴", "舒缓放松"},
		},
		{
			name:  "有声音乐",
			track: server.Track{MusicType: "vocal", Language: "zh", Rhythm: "energetic"},
			want:  []string{"有声音乐", "中文", "强劲动感"},
		},
		{
			name:  "其他语言",
			track: server.Track{MusicType: "vocal", Language: "other"},
			want:  []string{"有声音乐", "其他语言"},
		},
		{
			name:  "纯音乐全维度",
			track: server.Track{MusicType: "instrumental", Instrument: "piano", Mood: "relaxed", Rhythm: "slow"},
			want:  []string{"纯音乐", "钢琴", "舒缓放松", "舒缓抒情"},
		},
		{
			name:  "有声音乐全维度",
			track: server.Track{MusicType: "vocal", Instrument: "guitar", Mood: "happy", Language: "zh", Rhythm: "energetic"},
			want:  []string{"有声音乐", "中文", "吉他弹拨", "欢快", "强劲动感"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := server.GenreValues(tt.track); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("GenreValues() = %v, want %v", got, tt.want)
			}
		})
	}
}
