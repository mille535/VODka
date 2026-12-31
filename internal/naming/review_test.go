package naming

import (
	"strings"
	"testing"
)

func TestF10BlankAndUselessTitles(t *testing.T) {
	cases := []struct {
		item  Item
		empty bool
	}{
		{Item{ID: 5, Title: "???", Extension: "mkv"}, false},
		{Item{ID: 5, Title: "", Extension: "mkv"}, false},
		{Item{ID: 5, Title: "???", Year: 2021, Extension: "mkv"}, false},
		{Item{ID: 6, Title: "***", Year: 2021, Extension: "mkv"}, false},
	}
	for _, c := range cases {
		p, err := MoviePath(c.item)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(p, "/ .") || strings.Contains(p, "/.mkv") || strings.HasPrefix(p, "Movies/ (") {
			t.Fatalf("blank component in %q", p)
		}
		if !strings.Contains(p, "Untitled 5") && !strings.Contains(p, "Untitled 6") {
			t.Fatalf("expected Untitled id in %q", p)
		}
	}
	// Distinct ids must not collide.
	a, _ := MoviePath(Item{ID: 5, Title: "???", Year: 2021, Extension: "mkv"})
	b, _ := MoviePath(Item{ID: 6, Title: "***", Year: 2021, Extension: "mkv"})
	if a == b {
		t.Fatalf("collision %q", a)
	}
	// Episode with useless title keeps S01E02 and no blank.
	p, err := EpisodePath(Item{ID: 9, Show: "Show", Title: "???", Season: 1, Episode: 2, Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p, "S01E02") || strings.Contains(p, " - .") {
		t.Fatalf("episode path %q", p)
	}
}

func TestF10LongTitleKeepsEpisodeMarker(t *testing.T) {
	long := strings.Repeat("Ж", 120) // Cyrillic, 240 bytes
	p, err := EpisodePath(Item{ID: 1, Show: long, Title: "Pilot", Season: 1, Episode: 2, Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(p, "/")
	for _, c := range parts {
		if len(c) > 180 {
			t.Fatalf("component too long: %d", len(c))
		}
	}
	if !strings.Contains(parts[len(parts)-1], "S01E02") {
		t.Fatalf("episode marker lost in %q", parts[len(parts)-1])
	}
}

func TestF39ReservedWindowsNames(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  string
	}{
		{"Con?", "Movies/_Con/_Con.mkv"},
		{"nul:", "Movies/_nul/_nul.mkv"},
		{"COM¹", "Movies/_COM¹/_COM¹.mkv"},
		{"COM²", "Movies/_COM²/_COM².mkv"},
		{"LPT³", "Movies/_LPT³/_LPT³.mkv"},
		{"Who?", "Movies/Who/Who.mkv"},
	} {
		p, err := MoviePath(Item{ID: 1, Title: tc.title, Extension: "mkv"})
		if err != nil {
			t.Fatal(err)
		}
		if p != tc.want {
			t.Errorf("%q => %q, want %q", tc.title, p, tc.want)
		}
	}
}
