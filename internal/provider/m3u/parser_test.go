package m3u_test

// Tests for the M3U/M3U8 parser (spec section 4.2, milestone M3):
// commas in quotes, missing attributes, BOM, CRLF, invalid UTF-8,
// overlong lines, every classification rule and every episode marker.

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"vodka/internal/provider/m3u"
)

func parseAll(t *testing.T, playlist string) ([]m3u.Entry, m3u.Stats) {
	t.Helper()
	p := m3u.New(strings.NewReader(playlist))
	var entries []m3u.Entry
	for {
		e, err := p.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		entries = append(entries, e)
	}
	return entries, p.Stats
}

func TestSpecExample(t *testing.T) {
	playlist := "#EXTM3U\n" +
		`#EXTINF:-1 tvg-id="" tvg-name="Example Film (2021)" tvg-logo="http://host/a.jpg" group-title="Movies, Action",Example Film (2021)` + "\n" +
		"http://host:8080/movie/user/pass/1001.mkv\n"
	entries, stats := parseAll(t, playlist)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Kind != m3u.KindMovie {
		t.Errorf("kind = %q, want movie", e.Kind)
	}
	if e.Title != "Example Film" {
		t.Errorf("title = %q, want %q (year removed)", e.Title, "Example Film")
	}
	if e.Year != 2021 {
		t.Errorf("year = %d, want 2021", e.Year)
	}
	if e.Category != "Movies, Action" {
		t.Errorf("category = %q, want the quoted value with its comma", e.Category)
	}
	if e.PosterURL != "http://host/a.jpg" {
		t.Errorf("poster = %q", e.PosterURL)
	}
	if e.Extension != "mkv" {
		t.Errorf("extension = %q", e.Extension)
	}
	if e.ExternalKey != "1001.mkv" {
		t.Errorf("external key = %q, want the last path segment", e.ExternalKey)
	}
	if stats.Movies != 1 || stats.LiveSkipped != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestCommasInQuotedValues(t *testing.T) {
	playlist := "#EXTM3U\n" +
		`#EXTINF:-1 group-title="A, B, C" tvg-name="X",Title, With, Commas` + "\n" +
		"http://h/movie/u/p/1.mkv\n"
	entries, _ := parseAll(t, playlist)
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	if entries[0].Category != "A, B, C" {
		t.Errorf("category = %q", entries[0].Category)
	}
	if entries[0].Title != "Title, With, Commas" {
		t.Errorf("title = %q, want everything after the first comma outside quotes", entries[0].Title)
	}
}

func TestMissingAttributesAndFallbacks(t *testing.T) {
	playlist := "#EXTM3U\n" +
		// No attributes at all, only the positional title.
		"#EXTINF:-1,Just A Title\n" +
		"http://h/movie/u/p/1.mp4\n" +
		// Empty positional title: falls back to tvg-name.
		`#EXTINF:-1 tvg-name="Fallback Name",` + "\n" +
		"http://h/movie/u/p/2.mp4\n" +
		// Attributes in any order, unknown ones ignored.
		`#EXTINF:-1 weird-x="1" group-title="G" tvg-logo="http://h/l.jpg" tvg-name="Ordered" other="2"` + "\n" +
		"http://h/movie/u/p/3.mp4\n"
	entries, _ := parseAll(t, playlist)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if entries[0].Title != "Just A Title" || entries[0].Category != "" {
		t.Errorf("entry 0: title=%q category=%q", entries[0].Title, entries[0].Category)
	}
	if entries[1].Title != "Fallback Name" {
		t.Errorf("entry 1: title = %q, want tvg-name fallback", entries[1].Title)
	}
	if entries[2].Title != "Ordered" || entries[2].Category != "G" || entries[2].PosterURL != "http://h/l.jpg" {
		t.Errorf("entry 2: %+v", entries[2])
	}
}

func TestBOMAndCRLF(t *testing.T) {
	playlist := "\ufeff#EXTM3U\r\n" +
		`#EXTINF:-1 group-title="G",CRLF Movie` + "\r\n" +
		"http://h/movie/u/p/1.mkv\r\n"
	entries, _ := parseAll(t, playlist)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].Title != "CRLF Movie" {
		t.Errorf("title = %q (BOM or CR leaked)", entries[0].Title)
	}
	if entries[0].URL != "http://h/movie/u/p/1.mkv" {
		t.Errorf("url = %q", entries[0].URL)
	}
}

func TestInvalidUTF8AndOverlongLines(t *testing.T) {
	// Invalid UTF-8 in a title must not stop the parse.
	bad := "#EXTM3U\n#EXTINF:-1,Bad \xff\xfe Title\nhttp://h/movie/u/p/1.mkv\n"
	entries, _ := parseAll(t, bad)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if !strings.Contains(entries[0].Title, "Bad") {
		t.Errorf("title = %q", entries[0].Title)
	}

	// A line longer than 1 MB is skipped and counted; parsing
	// continues with the next entry. The overlong line sits between
	// the #EXTINF and the URL, where unknown lines are ignored.
	long := "#EXTM3U\n#EXTINF:-1,Good Movie\n#" + strings.Repeat("x", m3u.MaxLineSize+100) + "\n" +
		"http://h/movie/u/p/2.mkv\n"
	entries, stats := parseAll(t, long)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].ExternalKey != "2.mkv" {
		t.Errorf("the entry after the overlong line was lost: %+v", entries[0])
	}
	if stats.OverlongLines != 1 {
		t.Errorf("overlong lines = %d, want 1", stats.OverlongLines)
	}
}

func TestClassificationRules(t *testing.T) {
	cases := []struct {
		name  string
		url   string
		title string
		kind  string
	}{
		{"rule1 series path", "http://h/series/u/p/5001.mp4", "Some Title", m3u.KindEpisode},
		{"rule2 movie path", "http://h/movie/u/p/1001.mkv", "Some Title", m3u.KindMovie},
		{"rule3 live path", "http://h/live/u/p/1.ts", "Live Channel", m3u.KindLive},
		{"rule3 ts extension", "http://h/vod/u/p/1.ts", "Live Channel", m3u.KindLive},
		{"rule3 m3u8 extension", "http://h/stream/u/p/1.m3u8", "Live Channel", m3u.KindLive},
		{"rule3 no extension", "http://h/stream/u/p/1", "Live Channel", m3u.KindLive},
		{"rule4 mp4 without marker", "http://h/dl/u/p/1.mp4", "Some Title", m3u.KindMovie},
		{"rule4 mkv", "http://h/dl/u/p/1.mkv", "Some Title", m3u.KindMovie},
		{"rule4 avi", "http://h/dl/u/p/1.avi", "Some Title", m3u.KindMovie},
		{"rule4 mov", "http://h/dl/u/p/1.mov", "Some Title", m3u.KindMovie},
		{"rule4 wmv", "http://h/dl/u/p/1.wmv", "Some Title", m3u.KindMovie},
		{"rule4 flv", "http://h/dl/u/p/1.flv", "Some Title", m3u.KindMovie},
		{"rule4 m4v", "http://h/dl/u/p/1.m4v", "Some Title", m3u.KindMovie},
		{"rule4 mpg", "http://h/dl/u/p/1.mpg", "Some Title", m3u.KindMovie},
		{"rule4 mpeg", "http://h/dl/u/p/1.mpeg", "Some Title", m3u.KindMovie},
		{"rule4 webm", "http://h/dl/u/p/1.webm", "Some Title", m3u.KindMovie},
		{"rule4 with marker is episode", "http://h/dl/u/p/1.mp4", "Some Title S01E02", m3u.KindEpisode},
		{"rule5 unknown extension", "http://h/dl/u/p/1.xyz", "Some Title", m3u.KindUnrecognized},
		{"unparseable URL", "http://%zz", "Some Title", m3u.KindUnrecognized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playlist := "#EXTM3U\n#EXTINF:-1," + tc.title + "\n" + tc.url + "\n"
			entries, _ := parseAll(t, playlist)
			if len(entries) != 1 {
				t.Fatalf("entries = %d", len(entries))
			}
			if entries[0].Kind != tc.kind {
				t.Errorf("kind = %q, want %q", entries[0].Kind, tc.kind)
			}
		})
	}
}

func TestEpisodeMarkers(t *testing.T) {
	cases := []struct {
		title         string
		show          string
		epTitle       string
		season, epNum int
	}{
		{"Show Name S01E02 The Title", "Show Name", "The Title", 1, 2},
		{"Show Name S01 E02 The Title", "Show Name", "The Title", 1, 2},
		{"show name s1e2 the title", "show name", "the title", 1, 2},
		{"Show Name 1x02 The Title", "Show Name", "The Title", 1, 2},
		{"Show Name S01E02", "Show Name", "Show Name S01E02", 1, 2}, // nothing after the marker
	}
	playlist := "#EXTM3U\n"
	for _, c := range cases {
		playlist += "#EXTINF:-1," + c.title + "\nhttp://h/series/u/p/x.mkv\n"
	}
	entries, _ := parseAll(t, playlist)
	if len(entries) != len(cases) {
		t.Fatalf("entries = %d, want %d", len(entries), len(cases))
	}
	for i, c := range cases {
		e := entries[i]
		if e.Kind != m3u.KindEpisode {
			t.Errorf("%q: kind = %q, want episode", c.title, e.Kind)
		}
		if e.ShowName != c.show {
			t.Errorf("%q: show = %q, want %q", c.title, e.ShowName, c.show)
		}
		if e.Season != c.season || e.Episode != c.epNum {
			t.Errorf("%q: season/episode = %d/%d, want %d/%d", c.title, e.Season, e.Episode, c.season, c.epNum)
		}
		if e.Title != c.epTitle {
			t.Errorf("%q: episode title = %q, want %q", c.title, e.Title, c.epTitle)
		}
	}

	// A title starting with the marker has an empty show name; the
	// episode still parses.
	entries, _ = parseAll(t, "#EXTM3U\n#EXTINF:-1,S01E02 Cold Open\nhttp://h/series/u/p/x.mkv\n")
	if len(entries) != 1 || entries[0].Season != 1 || entries[0].Episode != 2 {
		t.Errorf("leading marker: %+v", entries)
	}

	// No marker: season 0 under the full title.
	entries, _ = parseAll(t, "#EXTM3U\n#EXTINF:-1,Ordinary Episode\nhttp://h/series/u/p/x.mkv\n")
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	e := entries[0]
	if e.Season != 0 || e.Episode != 0 || e.Title != "Ordinary Episode" || e.Kind != m3u.KindEpisode {
		t.Errorf("unmarked episode: %+v", e)
	}
}

func TestYearExtraction(t *testing.T) {
	cases := []struct {
		title  string
		year   int
		stored string // stored title after the year is removed
	}{
		{"Movie (2021)", 2021, "Movie"},
		{"Movie (1899)", 0, "Movie (1899)"},             // too old: not a year
		{"Movie (9999)", 0, "Movie (9999)"},             // too far in the future
		{"Movie", 0, "Movie"},                           // no year
		{"Movie (2021) Extra", 0, "Movie (2021) Extra"}, // not at the end
	}
	playlist := "#EXTM3U\n"
	for _, c := range cases {
		playlist += "#EXTINF:-1," + c.title + "\nhttp://h/movie/u/p/x.mkv\n"
	}
	entries, _ := parseAll(t, playlist)
	if len(entries) != len(cases) {
		t.Fatalf("entries = %d", len(entries))
	}
	for i, c := range cases {
		if entries[i].Year != c.year {
			t.Errorf("%q: year = %d, want %d", c.title, entries[i].Year, c.year)
		}
		if entries[i].Title != c.stored {
			t.Errorf("%q: stored title = %q, want %q", c.title, entries[i].Title, c.stored)
		}
	}
	// Next year is a valid year.
	next := "Movie (" + strconv.Itoa(time.Now().Year()+1) + ")"
	entries, _ = parseAll(t, "#EXTM3U\n#EXTINF:-1,"+next+"\nhttp://h/movie/u/p/x.mkv\n")
	if entries[0].Year != time.Now().Year()+1 {
		t.Errorf("next year: %+v", entries[0])
	}
}

func TestExtGRPAndUnknownLines(t *testing.T) {
	playlist := "#EXTM3U\n" +
		"#EXTGRP:News\n" + // before the #EXTINF
		`#EXTINF:-1 tvg-name="Channel One"` + "\n" +
		"#SOME-UNKNOWN-LINE:value\n" + // ignored between #EXTINF and the URL
		"http://h/movie/u/p/1.mkv\n" +
		// group-title wins over #EXTGRP.
		"#EXTGRP:Other\n" +
		`#EXTINF:-1 group-title="Wins" tvg-name="x"` + "\n" +
		"http://h/movie/u/p/2.mkv\n"
	entries, _ := parseAll(t, playlist)
	if len(entries) != 2 {
		t.Fatalf("entries = %d", len(entries))
	}
	if entries[0].Category != "News" {
		t.Errorf("category = %q, want News from #EXTGRP", entries[0].Category)
	}
	if entries[1].Category != "Wins" {
		t.Errorf("category = %q, want group-title to win", entries[1].Category)
	}
}

func TestExternalKeys(t *testing.T) {
	playlist := "#EXTM3U\n" +
		"#EXTINF:-1,Movie One\nhttp://h/movie/u/p/1001.mkv\n" +
		"#EXTINF:-1,Episode One\nhttp://h/series/u/p/2001.mp4\n" +
		"#EXTINF:-1,Odd Movie\nhttp://h/dl/u/p/3001.mkv\n"
	entries, _ := parseAll(t, playlist)
	if len(entries) != 3 {
		t.Fatalf("entries = %d", len(entries))
	}
	if entries[0].ExternalKey != "1001.mkv" {
		t.Errorf("movie key = %q", entries[0].ExternalKey)
	}
	if entries[1].ExternalKey != "2001.mp4" {
		t.Errorf("episode key = %q", entries[1].ExternalKey)
	}
	// Rule 4 movie: no /movie/ or /series/ in the path, so the key is
	// the SHA-256 of the URL.
	sum := sha256.Sum256([]byte("http://h/dl/u/p/3001.mkv"))
	if want := hex.EncodeToString(sum[:]); entries[2].ExternalKey != want {
		t.Errorf("rule-4 movie key = %q, want sha256 %q", entries[2].ExternalKey, want)
	}
}

func TestStrayURLIgnored(t *testing.T) {
	playlist := "#EXTM3U\nhttp://h/movie/u/p/1.mkv\n" + // no #EXTINF before it
		"#EXTINF:-1,Real\nhttp://h/movie/u/p/2.mkv\n"
	entries, stats := parseAll(t, playlist)
	if len(entries) != 1 || entries[0].ExternalKey != "2.mkv" {
		t.Fatalf("entries = %+v", entries)
	}
	if stats.StrayURLs != 1 {
		t.Errorf("stray URLs = %d, want 1", stats.StrayURLs)
	}
}

func TestNormalizeShow(t *testing.T) {
	cases := map[string]string{
		"Show Name":       "show name",
		"  SHOW   NAME  ": "show name",
		"Show\nName":      "show name",
	}
	for in, want := range cases {
		if got := m3u.NormalizeShow(in); got != want {
			t.Errorf("NormalizeShow(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGetPhPCredentials(t *testing.T) {
	base, user, pass, ok := m3u.GetPhPCredentials("http://host:8080/get.php?username=u1&password=p1")
	if !ok || base != "http://host:8080" || user != "u1" || pass != "p1" {
		t.Errorf("get.php: ok=%v base=%q user=%q pass=%q", ok, base, user, pass)
	}
	// A path before get.php is fine.
	if b, _, _, ok := m3u.GetPhPCredentials("https://host/player/get.php?username=u&password=p"); !ok || b != "https://host" {
		t.Errorf("get.php with a path prefix: ok=%v base=%q", ok, b)
	}
	// Everything else: no suggestion.
	for _, raw := range []string{
		"http://host/playlist.m3u",
		"http://host/get.php?username=u",           // no password
		"http://host/get.php?password=p",           // no username
		"ftp://host/get.php?username=u&password=p", // wrong scheme
		"not a url at all",
	} {
		if _, _, _, ok := m3u.GetPhPCredentials(raw); ok {
			t.Errorf("GetPhPCredentials(%q) = ok, want false", raw)
		}
	}
}
