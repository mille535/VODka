// Package xtream is a client for Xtream Codes panels. All API calls are
// GET {base}/player_api.php?username=U&password=P plus an optional
// action parameter (spec section 4.1). The client tolerates the
// inconsistent JSON that panels return; see flex.go.
package xtream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"vodka/internal/provider"
)

// ErrNotAuthenticated is returned when user_info.auth is not 1.
var ErrNotAuthenticated = errors.New("xtream: not authenticated")

// maxResponse is a generous cap so a broken panel cannot exhaust memory.
const maxResponse = 64 << 20 // 64 MB

// Client talks to one Xtream panel account.
type Client struct {
	apiURL    string
	username  string
	password  string
	userAgent string
	hc        *http.Client
}

// NewClient builds a client. baseURL may be given with or without a
// scheme, a trailing slash or a path; the port is kept.
func NewClient(baseURL, username, password, userAgent string) (*Client, error) {
	base, err := NormalizeBase(baseURL)
	if err != nil {
		return nil, err
	}
	return &Client{
		apiURL:    base + "/player_api.php",
		username:  username,
		password:  password,
		userAgent: userAgent,
		hc:        &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// NormalizeBase accepts a server URL with or without a scheme, trailing
// slash or path, and keeps the port. The result has no path or query.
func NormalizeBase(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty server URL")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid server URL: %w", err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q: no host", raw)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return "", fmt.Errorf("invalid server URL %q: scheme must be http or https", raw)
	}
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// Account is the result of the no-action API call.
type Account struct {
	Username         string
	Auth             int // 1 means the account is authenticated
	Status           string
	ExpDate          time.Time // zero when unknown
	MaxConnections   int       // 0 when unknown
	ActiveCons       int
	ProviderMaxKnown bool // MaxConnections came from the panel
}

type accountResponse struct {
	UserInfo struct {
		Username       flexString `json:"username"`
		Auth           flexInt    `json:"auth"`
		Status         flexString `json:"status"`
		ExpDate        flexTime   `json:"exp_date"`
		MaxConnections flexInt    `json:"max_connections"`
		ActiveCons     flexInt    `json:"active_cons"`
	} `json:"user_info"`
	ServerInfo struct {
		MaxConnections flexInt `json:"max_connections"`
		ActiveCons     flexInt `json:"active_cons"`
	} `json:"server_info"`
}

// Authenticate calls the API with no action and checks user_info.auth.
// It returns ErrNotAuthenticated when the panel rejects the credentials.
func (c *Client) Authenticate(ctx context.Context) (*Account, error) {
	body, err := c.call(ctx, "", nil)
	if err != nil {
		return nil, err
	}
	// Panels may send [] where an object is expected (section 4.1),
	// so decode the top level first and only decode object members.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, fmt.Errorf("xtream: decode account info: %w", err)
	}
	var ar accountResponse
	if raw, ok := top["user_info"]; ok && isJSONObject(raw) {
		if err := json.Unmarshal(raw, &ar.UserInfo); err != nil {
			return nil, fmt.Errorf("xtream: decode user_info: %w", err)
		}
	}
	if raw, ok := top["server_info"]; ok && isJSONObject(raw) {
		if err := json.Unmarshal(raw, &ar.ServerInfo); err != nil {
			return nil, fmt.Errorf("xtream: decode server_info: %w", err)
		}
	}
	acct := &Account{
		Username: ar.UserInfo.Username.V,
		Auth:     ar.UserInfo.Auth.V,
		Status:   ar.UserInfo.Status.V,
		ExpDate:  ar.UserInfo.ExpDate.V,
	}
	if ar.UserInfo.MaxConnections.Present && ar.UserInfo.MaxConnections.V > 0 {
		acct.MaxConnections = ar.UserInfo.MaxConnections.V
		acct.ProviderMaxKnown = true
	} else if ar.ServerInfo.MaxConnections.Present && ar.ServerInfo.MaxConnections.V > 0 {
		acct.MaxConnections = ar.ServerInfo.MaxConnections.V
		acct.ProviderMaxKnown = true
	}
	if ar.UserInfo.ActiveCons.Present {
		acct.ActiveCons = ar.UserInfo.ActiveCons.V
	}
	if acct.Auth != 1 {
		return nil, fmt.Errorf("%w: panel returned user_info.auth=%q; check the username, password and account status", ErrNotAuthenticated, strconv.Itoa(acct.Auth))
	}
	return acct, nil
}

// Category is one movie or series category.
type Category struct {
	ID   string
	Name string
}

type rawCategory struct {
	ID   flexString `json:"category_id"`
	Name flexString `json:"category_name"`
}

// MovieCategories returns the movie categories and the number of
// malformed entries that were skipped.
func (c *Client) MovieCategories(ctx context.Context) ([]Category, int, error) {
	body, err := c.call(ctx, "get_vod_categories", nil)
	if err != nil {
		return nil, 0, err
	}
	return decodeCategories(body)
}

// SeriesCategories returns the series categories and the number of
// malformed entries that were skipped.
func (c *Client) SeriesCategories(ctx context.Context) ([]Category, int, error) {
	body, err := c.call(ctx, "get_series_categories", nil)
	if err != nil {
		return nil, 0, err
	}
	return decodeCategories(body)
}

func decodeCategories(body []byte) ([]Category, int, error) {
	raws, skipped, err := decodeList[rawCategory](body)
	if err != nil {
		return nil, 0, fmt.Errorf("xtream: decode categories: %w", err)
	}
	cats := make([]Category, 0, len(raws))
	for _, r := range raws {
		cats = append(cats, Category{ID: r.ID.V, Name: r.Name.V})
	}
	return cats, skipped, nil
}

// Movie is one VOD stream.
type Movie struct {
	ID         string
	Name       string
	CategoryID string
	Rating     float64
	HasRating  bool
	Added      time.Time // zero when unknown
	Extension  string
	PosterURL  string
	Year       int
}

type rawMovie struct {
	StreamID           flexString `json:"stream_id"`
	Name               flexString `json:"name"`
	CategoryID         flexString `json:"category_id"`
	Rating             flexFloat  `json:"rating"`
	Added              flexTime   `json:"added"`
	ContainerExtension flexString `json:"container_extension"`
	StreamIcon         flexString `json:"stream_icon"`
	Year               flexInt    `json:"year"`
}

// Movies returns all movies and the number of malformed entries skipped.
func (c *Client) Movies(ctx context.Context) ([]Movie, int, error) {
	body, err := c.call(ctx, "get_vod_streams", nil)
	if err != nil {
		return nil, 0, err
	}
	raws, skipped, err := decodeList[rawMovie](body)
	if err != nil {
		return nil, 0, fmt.Errorf("xtream: decode movies: %w", err)
	}
	movies := make([]Movie, 0, len(raws))
	for _, r := range raws {
		movies = append(movies, Movie{
			ID:         r.StreamID.V,
			Name:       r.Name.V,
			CategoryID: r.CategoryID.V,
			Rating:     r.Rating.V,
			HasRating:  r.Rating.Present,
			Added:      r.Added.V,
			Extension:  r.ContainerExtension.V,
			PosterURL:  r.StreamIcon.V,
			Year:       r.Year.V,
		})
	}
	return movies, skipped, nil
}

// Item converts the movie to a shared provider item.
func (m Movie) Item() provider.Item {
	return provider.Item{
		Kind:               provider.KindMovie,
		ExternalKey:        m.ID,
		CategoryExternalID: m.CategoryID,
		Title:              m.Name,
		Year:               m.Year,
		Rating:             m.Rating,
		HasRating:          m.HasRating,
		AddedAt:            addedUnix(m.Added),
		Extension:          m.Extension,
		PosterURL:          m.PosterURL,
	}
}

// Series is one series (without episodes).
type Series struct {
	ID           string
	Name         string
	CategoryID   string
	Rating       float64
	HasRating    bool
	Added        time.Time
	EpisodeCount int
	PosterURL    string
	Year         int
}

type rawSeries struct {
	SeriesID   flexString `json:"series_id"`
	Name       flexString `json:"name"`
	CategoryID flexString `json:"category_id"`
	Rating     flexFloat  `json:"rating"`
	Added      flexTime   `json:"added"`
	EpisodeNum flexInt    `json:"episode_num"`
	Cover      flexString `json:"cover"`
	Year       flexInt    `json:"year"`
}

// SeriesList returns all series and the number of malformed entries
// skipped. Episodes are never crawled; they load on demand (section 4.1).
func (c *Client) SeriesList(ctx context.Context) ([]Series, int, error) {
	body, err := c.call(ctx, "get_series", nil)
	if err != nil {
		return nil, 0, err
	}
	raws, skipped, err := decodeList[rawSeries](body)
	if err != nil {
		return nil, 0, fmt.Errorf("xtream: decode series: %w", err)
	}
	out := make([]Series, 0, len(raws))
	for _, r := range raws {
		out = append(out, Series{
			ID:           r.SeriesID.V,
			Name:         r.Name.V,
			CategoryID:   r.CategoryID.V,
			Rating:       r.Rating.V,
			HasRating:    r.Rating.Present,
			Added:        r.Added.V,
			EpisodeCount: r.EpisodeNum.V,
			PosterURL:    r.Cover.V,
			Year:         r.Year.V,
		})
	}
	return out, skipped, nil
}

// Item converts the series to a shared provider item.
func (s Series) Item() provider.Item {
	return provider.Item{
		Kind:               provider.KindSeries,
		ExternalKey:        s.ID,
		CategoryExternalID: s.CategoryID,
		Title:              s.Name,
		Year:               s.Year,
		Rating:             s.Rating,
		HasRating:          s.HasRating,
		AddedAt:            addedUnix(s.Added),
		PosterURL:          s.PosterURL,
	}
}

func addedUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// isJSONObject reports whether raw holds a JSON object (not [], null
// or a scalar).
func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// Episode is one episode of a series.
type Episode struct {
	ID         string
	Title      string
	EpisodeNum int
	Season     int
	Extension  string
}

// SeriesInfo is the on-demand result of get_series_info.
type SeriesInfo struct {
	Plot     string
	Poster   string
	Rating   float64
	Episodes []Episode
	Skipped  int // malformed entries skipped, section 4.1
}

type rawEpisode struct {
	ID                 flexString `json:"id"`
	Title              flexString `json:"title"`
	EpisodeNum         flexInt    `json:"episode_num"`
	Season             flexInt    `json:"season"`
	ContainerExtension flexString `json:"container_extension"`
}

// SeriesInfo loads the seasons and episodes of one series.
func (c *Client) SeriesInfo(ctx context.Context, seriesID string) (*SeriesInfo, error) {
	v := url.Values{}
	v.Set("series_id", seriesID)
	body, err := c.call(ctx, "get_series_info", v)
	if err != nil {
		return nil, err
	}
	return parseSeriesInfo(body)
}

// parseSeriesInfo decodes a get_series_info response. The "info" object
// may be [] (section 4.1), and "episodes" may be an object keyed by
// season number or an array of arrays.
func parseSeriesInfo(data []byte) (*SeriesInfo, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("xtream: decode series info: %w", err)
	}
	si := &SeriesInfo{}

	if raw, ok := top["info"]; ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var info struct {
				Plot   flexString `json:"plot"`
				Poster flexString `json:"poster_url"`
				Rating flexFloat  `json:"rating"`
			}
			if err := json.Unmarshal(trimmed, &info); err == nil {
				si.Plot = info.Plot.V
				si.Poster = info.Poster.V
				si.Rating = info.Rating.V
			}
		}
		// [] where an object is expected: tolerate, leave the fields empty.
	}

	raw, ok := top["episodes"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return si, nil
	}
	trimmed := bytes.TrimSpace(raw)

	// Form 1: object keyed by season number.
	var bySeason map[string][]json.RawMessage
	if err := json.Unmarshal(trimmed, &bySeason); err == nil {
		keys := make([]string, 0, len(bySeason))
		for k := range bySeason {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			a, _ := strconv.Atoi(keys[i])
			b, _ := strconv.Atoi(keys[j])
			return a < b
		})
		for _, key := range keys {
			season, _ := strconv.Atoi(key)
			for _, el := range bySeason[key] {
				ep, ok := decodeEpisode(el, season)
				if !ok {
					si.Skipped++
					continue
				}
				si.Episodes = append(si.Episodes, ep)
			}
		}
		return si, nil
	}

	// Form 2: an array. Elements are either episode objects or arrays of
	// episode objects (arrays of arrays, section 4.1).
	var list []json.RawMessage
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return nil, fmt.Errorf("xtream: decode episodes: %w", err)
	}
	for _, el := range list {
		e := bytes.TrimSpace(el)
		if len(e) > 0 && e[0] == '[' {
			var arr []json.RawMessage
			if err := json.Unmarshal(e, &arr); err != nil {
				si.Skipped++
				continue
			}
			for _, inner := range arr {
				ep, ok := decodeEpisode(inner, 0)
				if !ok {
					si.Skipped++
					continue
				}
				si.Episodes = append(si.Episodes, ep)
			}
			continue
		}
		ep, ok := decodeEpisode(e, 0)
		if !ok {
			si.Skipped++
			continue
		}
		si.Episodes = append(si.Episodes, ep)
	}
	return si, nil
}

// decodeEpisode decodes one episode entry. season is the season number
// from the enclosing key (0 when unknown); an explicit "season" field
// on the episode wins.
func decodeEpisode(el json.RawMessage, season int) (Episode, bool) {
	var r rawEpisode
	if err := json.Unmarshal(el, &r); err != nil {
		return Episode{}, false
	}
	if r.Season.Present && r.Season.V != 0 {
		season = r.Season.V
	}
	return Episode{
		ID:         r.ID.V,
		Title:      r.Title.V,
		EpisodeNum: r.EpisodeNum.V,
		Season:     season,
		Extension:  r.ContainerExtension.V,
	}, true
}

// decodeList decodes a JSON array, skipping entries that do not decode
// into T and counting them (section 4.1: skip, count, keep the rest).
func decodeList[T any](body []byte) ([]T, int, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, 0, nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmed, &arr); err != nil {
		return nil, 0, err
	}
	out := make([]T, 0, len(arr))
	skipped := 0
	for _, el := range arr {
		var v T
		if err := json.Unmarshal(el, &v); err != nil {
			skipped++
			continue
		}
		out = append(out, v)
	}
	return out, skipped, nil
}

// call performs one player_api.php request. Action may be empty.
func (c *Client) call(ctx context.Context, action string, extra url.Values) ([]byte, error) {
	q := url.Values{}
	q.Set("username", c.username)
	q.Set("password", c.password)
	if action != "" {
		q.Set("action", action)
	}
	for k, vs := range extra {
		for _, v := range vs {
			q.Set(k, v)
		}
	}
	reqURL := c.apiURL + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("xtream: build request: %w", err)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// The wrapped error usually contains the URL, including the
		// credentials. Callers must pass the error through the redactor.
		return nil, fmt.Errorf("xtream: request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, fmt.Errorf("xtream: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("xtream: unexpected HTTP status %d", resp.StatusCode)
	}
	return body, nil
}
