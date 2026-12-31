// Package naming turns provider metadata into safe, Jellyfin/Plex-friendly
// relative paths. Provider text is data, never path syntax: every component
// is sanitised before it is joined to the download folder.
package naming

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MovieTemplate and EpisodeTemplate are the defaults in spec section 7.
	MovieTemplate          = "Movies/{title} ({year})/{title} ({year}).{ext}"
	MovieNoYearTemplate    = "Movies/{title}/{title}.{ext}"
	EpisodeTemplate        = "TV/{show}/Season {season:02}/{show} - S{season:02}E{episode:02} - {title}.{ext}"
	EpisodeNoTitleTemplate = "TV/{show}/Season {season:02}/{show} - S{season:02}E{episode:02}.{ext}"
)

// Item contains the metadata needed by the path templates. Show is the
// parent series title for an episode; Title is the episode title.
type Item struct {
	ID        int64
	Title     string
	Show      string
	Year      int
	Season    int
	Episode   int
	Extension string
}

// CleanExtension applies the extension allow-list from section 7. A leading
// dot is accepted because some panels include it; anything other than one to
// five ASCII letters/digits (after that dot) falls back to mp4.
func CleanExtension(ext string) string {
	ext = strings.TrimPrefix(strings.TrimSpace(ext), ".")
	if len(ext) == 0 || len(ext) > 5 {
		return "mp4"
	}
	for _, r := range ext {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "mp4"
		}
	}
	return strings.ToLower(ext)
}

// SanitizeComponent applies all cross-platform filename rules to one path
// component. It returns a valid UTF-8 string of at most 180 bytes, preserving
// a final extension where possible. An empty result becomes "Untitled <id>".
func SanitizeComponent(value string, id int64) string {
	value = strings.ToValidUTF8(value, "�")
	var b strings.Builder
	space := false
	for _, r := range value {
		if r == '<' || r == '>' || r == ':' || r == '"' || r == '/' || r == '\\' || r == '|' || r == '?' || r == '*' || unicode.IsControl(r) || unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	s := strings.Trim(strings.ReplaceAll(b.String(), " .", "."), " .\t\n\r")
	if s == "" {
		s = fmt.Sprintf("Untitled %d", id)
	}
	if reserved(s) {
		s = "_" + s
	}
	s = limitComponent(s)
	s = strings.TrimRight(s, " .")
	if s == "" {
		s = fmt.Sprintf("Untitled %d", id)
	}
	return s
}

// limitComponent truncates without splitting a UTF-8 encoding. The suffix
// after the last dot is treated as an extension and kept when it fits.
func limitComponent(s string) string {
	if len(s) <= 180 {
		return s
	}
	ext := ""
	if i := strings.LastIndex(s, "."); i > 0 && i < len(s)-1 {
		ext = s[i:]
	}
	if len(ext) >= 180 {
		ext = ""
	}
	base := s[:len(s)-len(ext)]
	base = limitUTF8(base, 180-len(ext))
	return base + ext
}

func limitUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		return ""
	}
	return s[:cut]
}

// reserved reports Windows device names, with or without an extension.
func reserved(s string) bool {
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.Trim(base, " .")
	// Superscript digits count as digits for reserved names (F39).
	base = strings.NewReplacer("¹", "1", "²", "2", "³", "3").Replace(base)
	upper := strings.ToUpper(base)
	if upper == "CON" || upper == "PRN" || upper == "AUX" || upper == "NUL" {
		return true
	}
	for _, prefix := range []string{"COM", "LPT"} {
		if len(upper) == len(prefix)+1 && strings.HasPrefix(upper, prefix) && upper[len(prefix)] >= '1' && upper[len(prefix)] <= '9' {
			return true
		}
	}
	return false
}

// ValidateTemplate reports whether a template ends in .{ext} (F32), so a
// fixed file name without placeholders cannot be used to write elsewhere.
func ValidateTemplate(template string) error {
	parts := strings.Split(template, "/")
	if len(parts) == 0 || !strings.HasSuffix(parts[len(parts)-1], ".{ext}") {
		return fmt.Errorf("template must end in .{ext}")
	}
	return nil
}

// Render expands a template one component at a time. Consequently a slash in
// {title} or {show} is replaced by a space, not interpreted as a new folder.
// Supported placeholders are {id}, {title}, {show}, {year}, {season},
// {season:02}, {episode}, {episode:02}, and {ext}.
func Render(template string, item Item) (string, error) {
	if strings.TrimSpace(template) == "" {
		return "", fmt.Errorf("naming template is empty")
	}
	if filepath.IsAbs(template) || strings.HasPrefix(template, "/") || strings.Contains(template, `\`) {
		return "", fmt.Errorf("naming template must be a relative slash-separated path")
	}
	for _, component := range strings.Split(template, "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("naming template contains an unsafe path component")
		}
	}
	// Optional default-template fields disappear together with their
	// punctuation when metadata is missing, including for custom templates.
	// A title/show with no usable characters (only ? * etc.) counts as missing (F10).
	if item.Year <= 0 {
		template = strings.ReplaceAll(template, " ({year})", "")
		template = strings.ReplaceAll(template, "({year})", "")
	}
	titleMissing := !hasUsable(item.Title)
	showMissing := !hasUsable(item.Show)
	if titleMissing {
		template = strings.ReplaceAll(template, " - {title}", "")
		template = strings.ReplaceAll(template, " -{title}", "")
	}
	ext := CleanExtension(item.Extension)
	show := item.Show
	if showMissing || show == "" {
		show = item.Title
	}
	if !hasUsable(show) {
		show = fmt.Sprintf("Untitled %d", item.ID)
	}
	if titleMissing {
		item.Title = fmt.Sprintf("Untitled %d", item.ID)
	}
	year := ""
	if item.Year > 0 {
		year = fmt.Sprintf("%d", item.Year)
	}
	// Shorten title/show first when a component would exceed 180 bytes, so
	// season/episode and year survive (F10); only as a last resort does
	// SanitizeComponent truncate the end.
	curTitle, curShow := item.Title, show
	for {
		r := strings.NewReplacer(
			"{season:02}", fmt.Sprintf("%02d", item.Season),
			"{episode:02}", fmt.Sprintf("%02d", item.Episode),
			"{title}", curTitle, "{show}", curShow, "{year}", year,
			"{season}", fmt.Sprintf("%d", item.Season),
			"{episode}", fmt.Sprintf("%d", item.Episode),
			"{ext}", ext, "{id}", fmt.Sprintf("%d", item.ID),
		)
		parts := strings.Split(template, "/")
		tooLong := false
		for i := range parts {
			raw := r.Replace(parts[i])
			if len(raw) > 180 {
				tooLong = true
			}
			parts[i] = SanitizeComponent(raw, item.ID)
		}
		if !tooLong {
			return strings.Join(parts, "/"), nil
		}
		if len(curTitle) <= 1 && len(curShow) <= 1 {
			return strings.Join(parts, "/"), nil
		}
		curTitle = limitUTF8(curTitle, max(1, len(curTitle)*3/4))
		curShow = limitUTF8(curShow, max(1, len(curShow)*3/4))
	}
}

// hasUsable reports whether s contains a character that survives sanitisation.
func hasUsable(s string) bool {
	for _, r := range s {
		if r == '<' || r == '>' || r == ':' || r == '"' || r == '/' || r == '\\' || r == '|' || r == '?' || r == '*' || r == '.' || unicode.IsControl(r) || unicode.IsSpace(r) {
			continue
		}
		return true
	}
	return false
}

// MoviePath returns the default movie path, omitting the year when unknown.
func MoviePath(item Item) (string, error) {
	template := MovieTemplate
	if item.Year <= 0 {
		template = MovieNoYearTemplate
	}
	return Render(template, item)
}

// EpisodePath returns the default TV path, omitting a missing episode title.
func EpisodePath(item Item) (string, error) {
	if !hasUsable(item.Title) {
		return Render(EpisodeNoTitleTemplate, item)
	}
	return Render(EpisodeTemplate, item)
}

// Resolve joins a validated relative path to root and checks containment.
// The lexical checks are deliberately strict on both Windows and Linux;
// download.engine also uses os.Root to keep symlink resolution inside root.
func Resolve(root, relative string) (string, error) {
	if relative == "" || filepath.IsAbs(relative) || strings.Contains(relative, `\`) || hasDrivePrefix(relative) || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("unsafe download path %q", relative)
	}
	for _, component := range strings.Split(relative, "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("naming template contains an unsafe path component")
		}
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(rootAbs, filepath.FromSlash(relative))
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path escapes the download folder")
	}
	return target, nil
}

func hasDrivePrefix(relative string) bool {
	return len(relative) >= 2 && relative[1] == ':' &&
		((relative[0] >= 'a' && relative[0] <= 'z') || (relative[0] >= 'A' && relative[0] <= 'Z'))
}

// PartPath returns the required .part name for a final relative path.
func PartPath(relative string) string { return relative + ".part" }

// WithSuffix adds " (2)", " (3)", ... before the final extension.
func WithSuffix(relative string, n int) string {
	if n < 2 {
		return relative
	}
	// Queue paths always use slash separators, on every host OS. Keep the
	// suffix and extension while truncating the basename so the final component
	// still obeys the 180-byte limit.
	dir, file := path.Split(relative)
	ext := path.Ext(file)
	base := strings.TrimSuffix(file, ext)
	suffix := fmt.Sprintf(" (%d)", n)
	maxBase := 180 - len(ext) - len(suffix)
	if maxBase < 0 {
		maxBase = 0
	}
	base = limitUTF8(base, maxBase)
	return dir + base + suffix + ext
}
