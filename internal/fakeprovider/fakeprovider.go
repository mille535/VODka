// Package fakeprovider is an in-memory test double for IPTV providers:
// an Xtream Codes panel and (with a later milestone) an M3U host. It
// generates its own data, so tests never touch a real provider
// (spec section 11).
//
// Mode switches make the panel return each malformed JSON variation
// from spec section 4.1; FailAction and Override inject HTTP failures
// and arbitrary bodies.
package fakeprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Mode changes the shape of the generated JSON responses.
type Mode int

const (
	ModeNormal              Mode = iota
	ModeNumbersAsStrings         // every number sent as a string
	ModeStringsAsNumbers         // every numeric string sent as a number
	ModeNullsAndEmpty            // optional fields as null, "" or missing
	ModeEmptyArrayForObject      // [] where an object is expected (server_info, info)
	ModeEpisodesAsArray          // episodes as an array of arrays
	ModeDatesAsText              // dates as YYYY-MM-DD instead of Unix seconds
	ModeMalformedEntry           // one malformed entry in the first list returned
)

// Server is an in-memory Xtream Codes panel.
type Server struct {
	Username string
	Password string
	Movies   int // number of generated movies (default 3)
	Series   int // number of generated series (default 2)
	// MaxConnections is the account limit the panel reports; 0 means
	// the default of 3. Tests use it to check that a source follows the
	// provider's limit (code review item 22).
	MaxConnections int
	Mode           Mode
	Limit          int // max simultaneous connections; 0 means unlimited
	// Stall, when non-nil, makes every served request wait on this
	// channel before responding (the "stall" switch of section 11).
	Stall chan struct{}

	mu         sync.Mutex
	conns      int
	calls      map[string]int    // action -> number of served requests
	failStatus map[string]int    // action -> HTTP status to return
	overrides  map[string][]byte // action (" " for no action) -> raw body
}

// New returns a panel with fake credentials and a small catalog.
func New() *Server {
	return &Server{
		Username: "tester",
		Password: "s3cret",
		Movies:   3,
		Series:   2,
	}
}

// FailAction makes the named action return the given HTTP status.
func (s *Server) FailAction(action string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failStatus == nil {
		s.failStatus = map[string]int{}
	}
	s.failStatus[action] = status
}

// Override returns the given raw body for an action instead of the
// generated response. The empty action stands for the no-action call.
func (s *Server) Override(action string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overrides == nil {
		s.overrides = map[string][]byte{}
	}
	s.overrides[action] = body
}

// Connections returns how many requests are being served right now.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// ActionCalls returns how many requests with the given action have
// been served (the empty action is the no-action call). Tests use it
// to check caching behaviour (spec section 4.1).
func (s *Server) ActionCalls(action string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[action]
}

// Handler returns the HTTP handler implementing player_api.php.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serve)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/player_api.php" {
		http.NotFound(w, r)
		return
	}

	s.mu.Lock()
	s.conns++
	if s.Limit > 0 && s.conns > s.Limit {
		s.conns--
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"status":"connection limit reached"}`)
		return
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.conns--
		s.mu.Unlock()
	}()

	if s.Stall != nil {
		select {
		case <-s.Stall:
		case <-r.Context().Done():
			return
		}
	}

	q := r.URL.Query()
	if q.Get("username") != s.Username || q.Get("password") != s.Password {
		// Wrong credentials: the panel reports auth 0.
		writeJSON(w, map[string]any{
			"user_info": map[string]any{"auth": 0, "message": "invalid credentials"},
		})
		return
	}

	action := q.Get("action")

	s.mu.Lock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[action]++
	fail := s.failStatus[action]
	override, hasOverride := s.overrides[action]
	s.mu.Unlock()
	if fail != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fail)
		fmt.Fprintf(w, `{"error":"fake failure for %q"}`, action)
		return
	}
	if hasOverride {
		w.Header().Set("Content-Type", "application/json")
		w.Write(override)
		return
	}

	writeJSON(w, applyMode(s.build(action, q), s.Mode))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// build returns the generated response for one action.
func (s *Server) build(action string, q url.Values) any {
	switch action {
	case "":
		maxConn := s.MaxConnections
		if maxConn <= 0 {
			maxConn = 3
		}
		return map[string]any{
			"user_info": map[string]any{
				"username":        s.Username,
				"auth":            1,
				"status":          "Active",
				"exp_date":        1893456000, // 2030-01-01T00:00:00Z
				"max_connections": maxConn,
				"active_cons":     1,
			},
			"server_info": map[string]any{
				"url":             "fake.local",
				"port":            8080,
				"server_name":     "VODka fake panel",
				"server_protocol": "http",
				"timezone":        "UTC",
			},
		}
	case "get_vod_categories":
		return []any{
			map[string]any{"category_id": 1, "category_name": "Movies"},
			map[string]any{"category_id": 2, "category_name": "Action"},
		}
	case "get_series_categories":
		return []any{
			map[string]any{"category_id": 10, "category_name": "Drama"},
		}
	case "get_vod_streams":
		out := make([]any, 0, s.Movies)
		for i := 0; i < s.Movies; i++ {
			id := 101 + i
			out = append(out, map[string]any{
				"num":                 i + 1,
				"name":                fmt.Sprintf("Movie %d", i+1),
				"stream_id":           id,
				"category_id":         1 + i%2,
				"rating":              5.0 + float64(i),
				"added":               1600000000 + int64(i)*86400,
				"container_extension": "mkv",
				"stream_icon":         fmt.Sprintf("http://fake.example/%d.jpg", id),
				"year":                2019 + i,
			})
		}
		return out
	case "get_series":
		out := make([]any, 0, s.Series)
		for i := 0; i < s.Series; i++ {
			id := 201 + i
			// Real panels differ in the field names they use for the
			// series date, year and poster (code review item 26); the
			// fake provider sends both spellings so the client tolerance
			// is exercised. The user should verify against their own panel.
			out = append(out, map[string]any{
				"num":           i + 1,
				"name":          fmt.Sprintf("Series %d", i+1),
				"series_id":     id,
				"category_id":   10,
				"rating":        8.0,
				"added":         1600000000 + int64(i)*86400,
				"last_modified": 1600000000 + int64(i)*86400,
				"episode_num":   3,
				"cover":         fmt.Sprintf("http://fake.example/cover%d.jpg", id),
				"year":          2020 + i,
				"releaseDate":   fmt.Sprintf("%d-01-15", 2020+i),
			})
		}
		return out
	case "get_series_info":
		return s.seriesInfo(q.Get("series_id"))
	default:
		return nil
	}
}

func (s *Server) seriesInfo(id string) any {
	seriesID, err := strconv.Atoi(id)
	if err != nil || seriesID < 201 || seriesID >= 201+s.Series {
		return map[string]any{
			"info":     map[string]any{},
			"episodes": map[string]any{},
		}
	}
	ep := func(num int, title string) map[string]any {
		return map[string]any{
			"id":                  seriesID*100 + num,
			"episode_num":         num,
			"title":               title,
			"container_extension": "mp4",
		}
	}
	return map[string]any{
		"info": map[string]any{
			"plot":       fmt.Sprintf("The story of series %d.", seriesID),
			"poster_url": fmt.Sprintf("http://fake.example/cover%d.jpg", seriesID),
			"cover":      fmt.Sprintf("http://fake.example/cover%d.jpg", seriesID),
			"rating":     "8.0",
		},
		"seasons": []any{
			map[string]any{"season_number": 1, "name": "Season 1"},
			map[string]any{"season_number": 2, "name": "Season 2"},
		},
		"episodes": map[string]any{
			"1": []any{ep(1, "Pilot"), ep(2, "Second")},
			"2": []any{ep(3, "Third")},
		},
	}
}

// applyMode reshapes the generated response according to the mode.
func applyMode(v any, mode Mode) any {
	switch mode {
	case ModeNumbersAsStrings:
		return numbersToStrings(v)
	case ModeStringsAsNumbers:
		return stringsToNumbers(v)
	case ModeNullsAndEmpty:
		return nullify(v)
	case ModeEmptyArrayForObject:
		return emptyArrayForObject(v)
	case ModeEpisodesAsArray:
		return episodesToArray(v)
	case ModeDatesAsText:
		return datesToText(v)
	case ModeMalformedEntry:
		return injectMalformed(v)
	default:
		return v
	}
}

func numbersToStrings(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			t[k] = numbersToStrings(val)
		}
	case []any:
		for i, val := range t {
			t[i] = numbersToStrings(val)
		}
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	}
	return v
}

func stringsToNumbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			t[k] = stringsToNumbers(val)
		}
	case []any:
		for i, val := range t {
			t[i] = stringsToNumbers(val)
		}
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return t
		}
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return json.Number(s)
		}
	}
	return v
}

// optionalKeys are the fields that may legitimately be null, "" or
// missing (section 4.1).
var optionalKeys = map[string]bool{
	"rating": true, "added": true, "stream_icon": true, "category_id": true,
	"container_extension": true, "exp_date": true, "cover": true,
	"plot": true, "poster_url": true, "episode_num": true,
	"max_connections": true, "active_cons": true, "year": true,
	"last_modified": true, "releaseDate": true,
}

// nullify walks the response and turns every optional field into null,
// "" or a missing key, in rotation.
func nullify(v any) any {
	counter := 0
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, val := range t {
				if optionalKeys[k] {
					counter++
					switch counter % 3 {
					case 0:
						continue // missing key
					case 1:
						out[k] = nil // null
						continue
					}
					out[k] = "" // empty string
					continue
				}
				out[k] = walk(val)
			}
			return out
		case []any:
			for i, val := range t {
				t[i] = walk(val)
			}
			return t
		}
		return x
	}
	return walk(v)
}

func emptyArrayForObject(v any) any {
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for _, key := range []string{"server_info", "info"} {
				if _, ok := t[key]; ok {
					t[key] = []any{}
				}
			}
			for k, val := range t {
				t[k] = walk(val)
			}
		case []any:
			for i, val := range t {
				t[i] = walk(val)
			}
		}
		return x
	}
	return walk(v)
}

// episodesToArray turns {"1": [...], "2": [...]} into [[...], [...]].
func episodesToArray(v any) any {
	top, ok := v.(map[string]any)
	if !ok {
		return v
	}
	eps, ok := top["episodes"].(map[string]any)
	if !ok {
		return v
	}
	keys := make([]string, 0, len(eps))
	for k := range eps {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, _ := strconv.Atoi(keys[i])
		b, _ := strconv.Atoi(keys[j])
		return a < b
	})
	arr := make([]any, 0, len(keys))
	for _, k := range keys {
		arr = append(arr, eps[k])
	}
	top["episodes"] = arr
	return top
}

func datesToText(v any) any {
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if k == "added" || k == "exp_date" {
					if n, ok := toInt64(val); ok {
						t[k] = time.Unix(n, 0).UTC().Format("2006-01-02")
						continue
					}
				}
				t[k] = walk(val)
			}
		case []any:
			for i, val := range t {
				t[i] = walk(val)
			}
		}
		return x
	}
	return walk(v)
}

func toInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int:
		return int64(t), true
	case int64:
		return t, true
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

// injectMalformed appends a non-object entry to the first array found,
// so list decoding must skip it, count it and keep the rest.
func injectMalformed(v any) any {
	injected := false
	var walk func(x any) any
	walk = func(x any) any {
		if injected {
			return x
		}
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				t[k] = walk(val)
				if injected {
					return x
				}
			}
		case []any:
			injected = true
			return append(t, "this is not an entry")
		}
		return x
	}
	return walk(v)
}
