package server

// The library, category, episode, poster and job endpoints of spec
// section 9 that the M4 interface uses. Item responses never contain
// stream URLs, poster URLs or external keys: the browser learns the
// provider's addresses only through the poster proxy (spec sections
// 8 and 10).

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"vodka/internal/library"
)

func (a *api) registerItems(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/items", a.listItems)
	mux.HandleFunc("GET /api/items/{id}/episodes", a.itemEpisodes)
	mux.HandleFunc("GET /api/items/{id}/poster", a.itemPoster)
	mux.HandleFunc("GET /api/categories", a.listCategories)
	mux.HandleFunc("GET /api/countries", a.listCountries)
	mux.HandleFunc("GET /api/jobs", a.listJobs)
}

// listItems serves the library table: search, filter, sort and page,
// all in SQL (spec section 5). With ids=1 it returns only the
// matching IDs, for "select all N matching".
func (a *api) listItems(w http.ResponseWriter, r *http.Request) {
	q, err := parseItemQuery(r)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	idsOnly := r.URL.Query().Get("ids") == "1"
	if idsOnly {
		ids, total, err := a.lib.ItemIDs(*q)
		if err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		if ids == nil {
			ids = []int64{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ids": ids, "total": total})
		return
	}
	items, total, err := a.lib.QueryItems(*q)
	if err != nil {
		a.fail(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, itemJSON(it))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     out,
		"total":     total,
		"page":      q.Page,
		"page_size": library.PageSize,
	})
}

// itemJSON is the public shape of an item. No stream URL, no poster
// URL, no external key (spec sections 8 and 9).
func itemJSON(it library.ItemRow) map[string]any {
	m := map[string]any{
		"id":          it.ID,
		"source_id":   it.SourceID,
		"kind":        it.Kind,
		"title":       it.Title,
		"poster":      it.HasPoster,
		"available":   it.Available,
		"parent_id":   nilIfZero64(it.ParentID),
		"category_id": nilIfZero64(it.CategoryID),
	}
	if it.HasYear {
		m["year"] = it.Year
	}
	if it.HasRating {
		m["rating"] = it.Rating
	}
	if it.HasAdded {
		m["added_at"] = it.AddedAt
	}
	if it.HasSeason {
		m["season"] = it.Season
	}
	if it.HasEpisode {
		m["episode"] = it.Episode
	}
	if it.Extension != "" {
		m["extension"] = it.Extension
	}
	if it.Country != "" {
		m["country"] = it.Country
	}
	return m
}

func nilIfZero64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// parseItemQuery validates the query parameters and builds the
// library query. Unknown parameters are ignored; wrong values for
// known ones are a 400.
func parseItemQuery(r *http.Request) (*library.ItemQuery, error) {
	v := r.URL.Query()
	q := &library.ItemQuery{
		Kind:               firstParam(v, "kind", "movie"),
		Search:             v.Get("q"),
		Status:             v.Get("status"),
		IncludeUnavailable: v.Get("include_unavailable") == "1",
	}
	if len(q.Search) > 500 {
		return nil, errors.New("q must be at most 500 characters")
	}
	switch q.Kind {
	case "movie", "series", "episode":
	default:
		return nil, errors.New("kind must be movie, series or episode")
	}
	if q.Status != "" {
		switch q.Status {
		case "any", "not_downloaded", "queued", "downloaded", "failed":
			if q.Status == "any" {
				q.Status = ""
			}
		default:
			return nil, errors.New("status must be any, not_downloaded, queued, downloaded or failed")
		}
	}
	ids, err := intList(v, "sources", "src")
	if err != nil {
		return nil, err
	}
	q.SourceIDs = ids
	if ids, err := intList(v, "categories", "cat"); err != nil {
		return nil, err
	} else {
		q.CategoryIDs = ids
	}
	if q.YearFrom, err = intParam(v, "yfrom"); err != nil {
		return nil, err
	}
	if q.YearTo, err = intParam(v, "yto"); err != nil {
		return nil, err
	}
	if (q.YearFrom > 0 && q.YearTo > 0 && q.YearFrom > q.YearTo) ||
		(q.YearFrom > 0 && q.YearFrom > nextYear()) ||
		(q.YearTo > 0 && q.YearTo > nextYear()) {
		return nil, errors.New("year range is not usable")
	}
	if s := v.Get("rmin"); s != "" {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f < 0 || f > 10 {
			return nil, errors.New("rmin must be a number between 0 and 10")
		}
		q.RatingMin = f
		q.HasRatingMin = true
	}
	if s := v.Get("added"); s != "" && s != "any" {
		n, err := strconv.Atoi(s)
		if err != nil || (n != 7 && n != 30 && n != 90) {
			return nil, errors.New("added must be 7, 30, 90 or any")
		}
		q.AddedDays = n
	}
	if s := v.Get("country"); s != "" {
		for _, c := range strings.Split(s, ",") {
			c = strings.ToUpper(strings.TrimSpace(c))
			if c == "" {
				continue
			}
			if len(c) != 2 || !isAlnum(c) || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
				return nil, errors.New("country must be two letters")
			}
			q.Countries = append(q.Countries, c)
		}
	}
	if s := v.Get("ext"); s != "" {
		for _, e := range strings.Split(s, ",") {
			e = strings.ToLower(strings.TrimSpace(e))
			e = strings.TrimPrefix(e, ".")
			if e == "" {
				continue
			}
			if len(e) > 5 || !isAlnum(e) {
				return nil, errors.New("ext values must be at most 5 letters")
			}
			q.Extensions = append(q.Extensions, e)
		}
	}
	q.Sort = firstParam(v, "sort", "title")
	switch q.Sort {
	case "title", "added", "year", "rating":
	default:
		return nil, errors.New("sort must be title, added, year or rating")
	}
	q.Desc = false
	if order := strings.ToLower(v.Get("order")); order != "" {
		switch order {
		case "asc":
		case "desc":
			q.Desc = true
		default:
			return nil, errors.New("order must be asc or desc")
		}
	}
	if q.Page, err = intParam(v, "page"); err != nil {
		return nil, err
	}
	if q.Page < 0 || q.Page > 1000000 {
		return nil, errors.New("page is out of range")
	}
	if q.Page == 0 {
		q.Page = 1
	}
	return q, nil
}

// itemEpisodes serves the episodes of a series. Xtream episodes are
// loaded from the panel on demand and cached for 24 hours; reload=1
// skips the cache (spec section 4.1).
func (a *api) itemEpisodes(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-VODka") != "1" {
		a.fail(w, http.StatusForbidden, "missing_client_header", errors.New("episodes require the X-VODka header"))
		return
	}
	id, err := itemPathID(r)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	res, err := a.lib.Episodes(r.Context(), id, r.URL.Query().Get("reload") == "1")
	if err != nil {
		a.failItemError(w, r, err)
		return
	}
	eps := make([]map[string]any, 0, len(res.Episodes))
	for _, e := range res.Episodes {
		m := map[string]any{
			"id":    e.ID,
			"title": e.Title,
		}
		if e.HasSeason {
			m["season"] = e.Season
		}
		if e.Episode > 0 {
			m["episode"] = e.Episode
		}
		if e.Extension != "" {
			m["extension"] = e.Extension
		}
		eps = append(eps, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"series":   itemJSON(res.Series),
		"plot":     res.Plot,
		"cached":   res.Cached,
		"skipped":  res.Skipped,
		"episodes": eps,
	})
}

// itemPoster proxies a poster image (spec sections 5 and 10). Only
// the URL stored for the item is fetched; the provider's address is
// never sent to the browser.
func (a *api) itemPoster(w http.ResponseWriter, r *http.Request) {
	id, err := itemPathID(r)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	ct, body, err := a.lib.Poster(r.Context(), id)
	if err != nil {
		a.failItemError(w, r, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if _, err := io.Copy(w, body); err != nil {
		a.log.Error("write poster", "item_id", id, "error", err)
	}
}

func (a *api) failItemError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, library.ErrPosterBadURL):
		a.fail(w, http.StatusBadRequest, "poster_error", errors.New("the poster URL is invalid"))
	case errors.Is(err, library.ErrPosterBadType), errors.Is(err, library.ErrPosterTooLarge):
		a.fail(w, http.StatusBadGateway, "poster_error", err)
	case errors.Is(err, library.ErrItemNotFound):
		a.fail(w, http.StatusNotFound, "not_found", err)
	case errors.Is(err, library.ErrNoPoster):
		a.fail(w, http.StatusNotFound, "no_poster", err)
	case errors.Is(err, library.ErrNotSeries):
		a.fail(w, http.StatusConflict, "not_a_series", err)
	default:
		// F38: never expose the provider address to the browser.
		a.log.Error("poster failed", "item_id", itemIDOf(r), "error", a.red.Replace(err.Error()))
		a.fail(w, http.StatusBadGateway, "poster_error", errors.New("the poster could not be loaded"))
	}
}

func itemIDOf(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

// listCategories returns the categories with their item counts
// (spec section 9).
func (a *api) listCategories(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	cats, err := a.lib.Categories(kind)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	out := make([]map[string]any, 0, len(cats))
	for _, c := range cats {
		out = append(out, map[string]any{
			"id":    c.ID,
			"kind":  c.Kind,
			"name":  c.Name,
			"count": c.Count,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": out})
}

// listJobs returns the queue (read-only in M4; queueing and job
// actions arrive with the download engine).
func (a *api) listJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := a.lib.ListJobs()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, "internal", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobsJSON(jobs)})
}

func (a *api) listCountries(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	rows, err := a.lib.Countries(kind)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, c := range rows {
		out = append(out, map[string]any{"code": c.Code, "count": c.Count})
	}
	writeJSON(w, http.StatusOK, map[string]any{"countries": out})
}

func itemPathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, errors.New("invalid item id")
	}
	return id, nil
}

// firstParam returns the first of the named parameters that is set.
func firstParam(v url.Values, name, def string) string {
	if s := v.Get(name); s != "" {
		return s
	}
	return def
}

// intList reads a comma-separated list of positive IDs. The two names
// let the interface use short and long parameter names.
func intList(v url.Values, names ...string) ([]int64, error) {
	var out []int64
	for _, name := range names {
		s := v.Get(name)
		if s == "" {
			continue
		}
		for _, part := range strings.Split(s, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			n, err := strconv.ParseInt(part, 10, 64)
			if err != nil || n < 1 {
				return nil, errors.New(name + " must be a comma-separated list of IDs")
			}
			out = append(out, n)
		}
	}
	return out, nil
}

// intParam reads an optional non-negative integer parameter.
func intParam(v url.Values, name string) (int, error) {
	s := v.Get(name)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, errors.New(name + " must be a non-negative integer")
	}
	return n, nil
}

func isAlnum(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return len(s) > 0
}

// nextYear is the largest year the interface accepts (spec section
// 4.2: up to next year).
func nextYear() int {
	return time.Now().Year() + 1
}
