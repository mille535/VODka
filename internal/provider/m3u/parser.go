// Package m3u is a streaming parser for M3U/M3U8 playlists (spec
// section 4.2). Playlists can exceed 100 MB, so the parser reads line
// by line and never holds the whole file; lines longer than 1 MB are
// skipped and counted.
package m3u

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// MaxLineSize is the maximum line length in bytes. Longer lines are
// skipped and counted, never buffered without limit (spec section 4.2).
const MaxLineSize = 1 << 20 // 1 MB

// Entry kinds produced by the classifier. The first two are stored by
// the library refresh; the last two are counted and skipped.
const (
	KindMovie        = "movie"
	KindEpisode      = "episode"
	KindLive         = "live"
	KindUnrecognized = "unrecognized"
)

// Entry is one playlist element: one #EXTINF line plus its URL.
type Entry struct {
	Kind string
	// Title is the cleaned title: the trailing bracketed year removed,
	// and for episodes the part after the episode marker (falling back
	// to the whole title when nothing follows the marker).
	Title string
	// ShowName is the text before the episode marker in its original
	// spelling; NormalizedShow is the grouping key (lowercase, collapsed
	// spaces) used as the external key of the series. Both are empty
	// for movies.
	ShowName       string
	NormalizedShow string
	Season         int
	Episode        int
	Year           int // 0 = unknown or outside 1900..next year
	Extension      string
	Category       string // group-title, or #EXTGRP when it is missing
	PosterURL      string
	URL            string // the raw URL as it appears in the playlist
	ExternalKey    string // stable across refreshes (spec section 4.3)
}

// Stats counts what the parser saw.
type Stats struct {
	Movies              int
	Episodes            int
	LiveSkipped         int
	UnrecognizedSkipped int
	OverlongLines       int
	InvalidURLs         int
	StrayURLs           int // URL lines without a preceding #EXTINF
}

type pending struct {
	active  bool
	title   string
	tvgName string
	group   string
	logo    string
}

// Parser reads a playlist from an io.Reader one line at a time.
type Parser struct {
	r      *bufio.Reader
	first  bool
	pend   pending
	extgrp string
	Stats  Stats
}

// New builds a Parser over r.
func New(r io.Reader) *Parser {
	return &Parser{r: bufio.NewReaderSize(r, 64*1024)}
}

// Next returns the next entry. It returns io.EOF at the end of the
// playlist. Entries classified as live or unrecognized are returned
// too (with their kind) so callers and tests can see every
// classification; the library refresh skips them and uses Stats.
func (p *Parser) Next() (Entry, error) {
	for {
		line, ok, err := p.readLine()
		if err != nil {
			return Entry{}, err
		}
		if !ok {
			return Entry{}, io.EOF
		}
		if !p.first {
			p.first = true
			line = strings.TrimPrefix(line, "\ufeff") // UTF-8 byte order mark
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "#EXTINF:"):
				p.pend = parseExtinf(trimmed[len("#EXTINF:"):])
				p.pend.active = true
			case strings.HasPrefix(upper, "#EXTGRP:"):
				p.extgrp = strings.TrimSpace(trimmed[len("#EXTGRP:"):])
			}
			// Unknown # lines between #EXTINF and the URL are ignored
			// (spec section 4.2); #EXTM3U is one of them.
			continue
		}
		if !p.pend.active {
			p.Stats.StrayURLs++
			continue
		}
		entry := p.buildEntry(trimmed)
		p.pend = pending{}
		p.extgrp = ""
		return entry, nil
	}
}

// readLine returns the next line without its newline. ok is false at
// the end of the input. Lines longer than MaxLineSize are dropped and
// counted; invalid UTF-8 passes through untouched (Go strings hold any
// bytes) and never stops the parse.
func (p *Parser) readLine() (string, bool, error) {
	var sb strings.Builder
	overlong := false
	for {
		chunk, err := p.r.ReadSlice('\n')
		if len(chunk) > 0 {
			if overlong {
				// Drain the rest of an overlong line.
			} else if sb.Len()+len(chunk) > MaxLineSize+1 {
				overlong = true
				sb.Reset()
			} else {
				sb.Write(chunk)
			}
		}
		if err == nil {
			break
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if sb.Len() == 0 && !overlong {
				return "", false, nil
			}
			break
		}
		return "", false, err
	}
	if overlong {
		p.Stats.OverlongLines++
		return "", true, nil
	}
	s := sb.String()
	s = strings.TrimSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\r") // CRLF line endings
	return s, true, nil
}

// parseExtinf parses the payload of an #EXTINF line. Attribute values
// are quoted and may contain commas; the title begins after the first
// comma that is outside quotes (spec section 4.2). Attributes may be
// missing or in any order; an empty title falls back to tvg-name.
func parseExtinf(payload string) pending {
	var p pending
	p.active = true
	n := len(payload)
	i := 0
	skipSpace := func() {
		for i < n && (payload[i] == ' ' || payload[i] == '\t') {
			i++
		}
	}
	// The duration token comes first; skip it.
	for i < n && payload[i] != ' ' && payload[i] != '\t' && payload[i] != ',' {
		i++
	}
	for {
		skipSpace()
		if i >= n {
			break
		}
		if payload[i] == ',' {
			p.title = strings.TrimSpace(payload[i+1:])
			break
		}
		start := i
		for i < n && payload[i] != '=' {
			i++
		}
		if i >= n || payload[i] != '=' {
			// Garbage where an attribute was expected: stop parsing
			// attributes; everything left is treated as the title.
			p.title = strings.TrimSpace(payload[start:])
			break
		}
		name := strings.ToLower(strings.TrimSpace(payload[start:i]))
		i++ // skip '='
		var val string
		if i < n && payload[i] == '"' {
			i++
			vs := i
			for i < n && payload[i] != '"' {
				i++
			}
			val = payload[vs:i]
			if i < n {
				i++ // skip the closing quote
			}
		} else {
			// Unquoted value: up to whitespace or a comma.
			vs := i
			for i < n && payload[i] != ' ' && payload[i] != '\t' && payload[i] != ',' {
				i++
			}
			val = payload[vs:i]
		}
		switch name {
		case "tvg-name":
			p.tvgName = strings.TrimSpace(val)
		case "group-title":
			p.group = val
		case "tvg-logo":
			p.logo = val
		}
	}
	if p.title == "" {
		p.title = p.tvgName
	}
	return p
}

// videoExts are the extensions of rule 4 of the classifier.
var videoExts = map[string]bool{
	"mp4": true, "mkv": true, "avi": true, "mov": true, "wmv": true,
	"flv": true, "m4v": true, "mpg": true, "mpeg": true, "webm": true,
}

// buildEntry classifies one entry and enriches movies and episodes.
func (p *Parser) buildEntry(rawURL string) Entry {
	e := Entry{URL: rawURL, PosterURL: p.pend.logo}
	e.Category = p.pend.group
	if e.Category == "" {
		e.Category = p.extgrp // #EXTGRP is used when group-title is missing
	}
	title := strings.TrimSpace(p.pend.title)

	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		p.Stats.InvalidURLs++
		e.Kind = KindUnrecognized
		return e
	}
	path := strings.ToLower(u.Path)
	ext := extension(path)

	// Classification: the first rule that matches wins (section 4.2).
	var kind string
	switch {
	case strings.Contains(path, "/series/"):
		kind = KindEpisode
	case strings.Contains(path, "/movie/"):
		kind = KindMovie
	case strings.Contains(path, "/live/") || ext == "ts" || ext == "m3u8" || ext == "":
		kind = KindLive
	case videoExts[ext]:
		if markerRe.MatchString(title) {
			kind = KindEpisode
		} else {
			kind = KindMovie
		}
	default:
		kind = KindUnrecognized
	}
	e.Kind = kind

	if kind == KindLive {
		p.Stats.LiveSkipped++
	} else if kind == KindUnrecognized {
		p.Stats.UnrecognizedSkipped++
	}

	// Clean the title: bracketed year at the end, then the episode
	// marker.
	base, year := splitYear(title)
	e.Year = year
	e.Extension = safeExt(ext)
	switch kind {
	case KindMovie:
		p.Stats.Movies++
		e.Title = base
		e.ExternalKey = externalKey(rawURL, u)
	case KindEpisode:
		p.Stats.Episodes++
		if show, epTitle, season, num, ok := splitMarker(base); ok {
			e.ShowName = show
			e.NormalizedShow = NormalizeShow(show)
			e.Season, e.Episode = season, num
			e.Title = epTitle
			if e.Title == "" {
				e.Title = base
			}
		} else {
			// No marker: season 0 under the full title, and the show
			// name is the title itself (each such episode forms its
			// own series; see PROGRESS.md).
			e.Title = base
			e.ShowName = base
			e.NormalizedShow = NormalizeShow(base)
			e.Season, e.Episode = 0, 0
		}
		e.ExternalKey = externalKey(rawURL, u)
	}
	return e
}

// markerRe recognizes S01E02, "S01 E02", s1e2 and 1x02. The word
// boundary keeps it from matching inside longer words.
var markerRe = regexp.MustCompile(`(?i)\b(?:s(\d{1,2}) ?e(\d{1,3})|(\d{1,2})x(\d{1,3}))\b`)

// splitMarker splits a title at the first episode marker. It returns
// the show name (text before the marker), the episode title (text
// after the marker, which may be empty), the season and the episode
// number.
func splitMarker(title string) (show, epTitle string, season, episode int, ok bool) {
	m := markerRe.FindStringSubmatchIndex(title)
	if m == nil {
		return "", "", 0, 0, false
	}
	show = strings.TrimRight(strings.TrimSpace(title[:m[0]]), " -")
	rest := strings.TrimSpace(title[m[1]:])
	rest = strings.TrimLeft(rest, " -_:")
	epTitle = strings.TrimSpace(rest)
	if m[2] >= 0 { // SxxExx form
		season, _ = strconv.Atoi(title[m[2]:m[3]])
		episode, _ = strconv.Atoi(title[m[4]:m[5]])
	} else { // NxxNx form
		season, _ = strconv.Atoi(title[m[6]:m[7]])
		episode, _ = strconv.Atoi(title[m[8]:m[9]])
	}
	return show, epTitle, season, episode, true
}

// yearRe matches a four-digit year in brackets at the end of a title.
var yearRe = regexp.MustCompile(`\((\d{4})\)\s*$`)

// splitYear removes a bracketed year at the end of the title and
// returns it. Years outside 1900..next year are not a year (section
// 4.2) and are left in the title.
func splitYear(title string) (string, int) {
	m := yearRe.FindStringIndex(title)
	if m == nil {
		return title, 0
	}
	y, err := strconv.Atoi(title[m[0]+1 : m[0]+5])
	if err != nil {
		return title, 0
	}
	if y < 1900 || y > time.Now().Year()+1 {
		return title, 0
	}
	return strings.TrimSpace(title[:m[0]]), y
}

// extension returns the lowercase extension of the last path segment,
// or "" when the segment has no dot.
func extension(path string) string {
	seg := path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		seg = path[i+1:]
	}
	i := strings.LastIndexByte(seg, '.')
	if i < 0 || i == len(seg)-1 {
		return ""
	}
	return seg[i+1:]
}

// safeExt keeps an extension usable for storage and file names:
// lowercase letters and digits, at most 5 characters; anything else
// becomes "" (spec section 7 treats extensions as untrusted).
func safeExt(ext string) string {
	if ext == "" || len(ext) > 5 {
		return ""
	}
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return ""
		}
	}
	return ext
}

// externalKey identifies an item across refreshes (spec section 4.3):
// the last path segment of the URL when the path contains /movie/ or
// /series/, otherwise a SHA-256 of the URL.
func externalKey(rawURL string, u *url.URL) string {
	if strings.Contains(u.Path, "/movie/") || strings.Contains(u.Path, "/series/") {
		seg := strings.TrimRight(u.Path, "/")
		if i := strings.LastIndexByte(seg, '/'); i >= 0 {
			if s := seg[i+1:]; s != "" {
				return s
			}
		}
	}
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])
}

// NormalizeShow produces the grouping key of a show name: lowercase
// with runs of whitespace collapsed to single spaces (spec section
// 4.2: group episodes ignoring case and extra spaces).
func NormalizeShow(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), " ")
}
