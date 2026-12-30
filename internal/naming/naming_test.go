package naming

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestDefaultPaths(t *testing.T) {
	movie, err := MoviePath(Item{ID: 7, Title: "Film", Year: 2020, Extension: "MKV"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Movies/Film (2020)/Film (2020).mkv"; movie != want {
		t.Fatalf("movie path = %q, want %q", movie, want)
	}
	withoutYear, err := MoviePath(Item{ID: 7, Title: "Film", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Movies/Film/Film.mkv"; withoutYear != want {
		t.Errorf("movie without year = %q, want %q", withoutYear, want)
	}
	episode, err := EpisodePath(Item{ID: 8, Show: "Show", Title: "Pilot", Season: 1, Episode: 2, Extension: "mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "TV/Show/Season 01/Show - S01E02 - Pilot.mp4"; episode != want {
		t.Errorf("episode = %q, want %q", episode, want)
	}
	untitledEpisode, err := EpisodePath(Item{ID: 7, Title: "", Show: "Show", Season: 0, Episode: 0, Extension: "mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "TV/Show/Season 00/Show - S00E00.mp4"; untitledEpisode != want {
		t.Errorf("episode without title = %q, want %q", untitledEpisode, want)
	}
}

func TestSanitizeEveryCharacterRule(t *testing.T) {
	got := SanitizeComponent(`  <a>:"/\\|?*_\x00  `, 12)
	for _, r := range got {
		if strings.ContainsRune(`<>:"/\|?*`, r) || unicode.IsControl(r) {
			t.Errorf("unsanitized rune %q in %q", r, got)
		}
	}
	if strings.Contains(got, "  ") || strings.HasSuffix(got, ".") || strings.HasSuffix(got, " ") {
		t.Errorf("component was not collapsed/trimmed: %q", got)
	}
	for _, name := range []string{"CON", "con.txt", "PRN", "AUX", "NUL", "COM1", "com9.mp4", "LPT1", "lPt9"} {
		if got := SanitizeComponent(name, 1); !strings.HasPrefix(got, "_") {
			t.Errorf("reserved name %q became %q", name, got)
		}
	}
	if got := SanitizeComponent("COM0", 1); got != "COM0" {
		t.Errorf("COM0 should not be reserved, got %q", got)
	}
}

func TestUTF8LengthAndExtension(t *testing.T) {
	got := SanitizeComponent(strings.Repeat("é", 200)+".mkv", 1)
	if len(got) > 180 || !utf8.ValidString(got) || !strings.HasSuffix(got, ".mkv") {
		t.Fatalf("invalid truncated component: len=%d valid=%v value=%q", len(got), utf8.ValidString(got), got)
	}
	for input, want := range map[string]string{"mkv": "mkv", ".MP4": "mp4", "a/b": "mp4", "abcdef": "mp4", "": "mp4"} {
		if got := CleanExtension(input); got != want {
			t.Errorf("CleanExtension(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestFallbackAndProviderTraversal(t *testing.T) {
	if got := SanitizeComponent("...", 42); got != "Untitled 42" {
		t.Errorf("fallback = %q", got)
	}
	root := t.TempDir()
	relative, err := Render("Movies/{title}/{title}.{ext}", Item{ID: 9, Title: "../outside: name", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	target, err := Resolve(root, relative)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("provider text escaped root: %q (%v)", rel, err)
	}
	if _, err := Render("../{title}", Item{Title: "x"}); err == nil {
		t.Error("template traversal was accepted")
	}
}

func TestResolveRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	for _, relative := range []string{"../escape", "/tmp/escape", `..\escape`, "Movies/../../escape", "C:/escape", ""} {
		if _, err := Resolve(root, relative); err == nil {
			t.Errorf("unsafe path %q was accepted", relative)
		}
	}
	valid := filepath.Join("Movies", "Film.mkv")
	if _, err := Resolve(root, filepath.ToSlash(valid)); err != nil {
		t.Errorf("valid path rejected: %v", err)
	}
}

func TestOptionalMetadataRemovesPunctuation(t *testing.T) {
	movie, err := Render(MovieTemplate, Item{ID: 1, Title: "Film", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Movies/Film/Film.mkv"; movie != want {
		t.Errorf("movie without year = %q, want %q", movie, want)
	}
	episode, err := Render(EpisodeTemplate, Item{ID: 2, Show: "Show", Season: 1, Episode: 2, Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "TV/Show/Season 01/Show - S01E02.mkv"; episode != want {
		t.Errorf("episode without title = %q, want %q", episode, want)
	}
}

func TestControlCharactersAndEveryReservedName(t *testing.T) {
	if got := SanitizeComponent("a\x00b\nc", 1); got != "a b c" {
		t.Errorf("control characters were not replaced: %q", got)
	}
	for _, prefix := range []string{"COM", "LPT"} {
		for n := 1; n <= 9; n++ {
			for _, suffix := range []string{"", ".mkv"} {
				name := prefix + string(rune('0'+n)) + suffix
				if got := SanitizeComponent(name, 1); !strings.HasPrefix(got, "_") {
					t.Errorf("reserved name %q became %q", name, got)
				}
			}
		}
	}
}

func TestEveryRenderedComponentObeysLimits(t *testing.T) {
	got, err := Render(EpisodeTemplate, Item{
		ID: 3, Show: strings.Repeat("界", 200), Title: strings.Repeat("é", 200),
		Season: 1, Episode: 2, Extension: "mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range strings.Split(got, "/") {
		if len(component) > 180 || !utf8.ValidString(component) {
			t.Errorf("invalid component length/UTF-8: len=%d valid=%v", len(component), utf8.ValidString(component))
		}
		if strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") {
			t.Errorf("untrimmed component %q", component)
		}
	}
}

func TestSuffixKeepsComponentWithinLimit(t *testing.T) {
	relative := "Movies/" + strings.Repeat("a", 180) + ".mkv"
	got := WithSuffix(relative, 2)
	component := strings.Split(got, "/")[1]
	if len(component) > 180 || !utf8.ValidString(component) {
		t.Fatalf("suffix made component invalid: len=%d", len(component))
	}
	if !strings.HasSuffix(component, " (2).mkv") {
		t.Errorf("suffix was not preserved: %q", component)
	}
}

func TestRootRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	opened, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if err := validRootWriteFile(opened, "link/escape"); err == nil {
		t.Error("os.Root allowed a symlink to escape the download folder")
	}
	if _, err := os.Stat(filepath.Join(outside, "escape")); !os.IsNotExist(err) {
		t.Fatalf("outside file was created: %v", err)
	}
}

func validRootWriteFile(root *os.Root, name string) error {
	return root.WriteFile(name, []byte("not outside"), 0o600)
}
