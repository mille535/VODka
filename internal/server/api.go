package server

// The JSON API under /api (spec section 9). No response ever contains a
// password, playlist URL or stream URL; a saved password is shown only
// as "password_set": true. Every error message passes through the
// redactor, because Go HTTP errors include the request URL with the
// credentials.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"vodka/internal/download"
	"vodka/internal/library"
	"vodka/internal/redact"
)

type api struct {
	lib    *library.Library
	red    *redact.Redactor
	log    *slog.Logger
	eng    *download.Engine
	hub    *eventHub
	listen string
}

func (a *api) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sources", a.listSources)
	mux.HandleFunc("POST /api/sources", a.addSource)
	mux.HandleFunc("POST /api/sources/test", a.testSource)
	mux.HandleFunc("PATCH /api/sources/{id}", a.updateSource)
	mux.HandleFunc("DELETE /api/sources/{id}", a.deleteSource)
	mux.HandleFunc("POST /api/sources/{id}/refresh", a.refreshSource)
	a.registerItems(mux)
	a.registerJobs(mux)
}

// sourceJSON is the public shape of a source. It deliberately omits
// password, playlist_url and any stream URL.
func sourceJSON(s library.Source, refreshing bool) map[string]any {
	m := map[string]any{
		"id":              s.ID,
		"name":            s.Name,
		"kind":            s.Kind,
		"base_url":        s.BaseURL,
		"username":        s.Username,
		"password_set":    s.Password != "",
		"max_parallel":    s.MaxParallel,
		"expires_at":      s.ExpiresAt,
		"last_refresh_at": s.LastRefreshAt,
		"last_error":      nil,
		"refreshing":      refreshing,
	}
	if s.ProviderMaxConnections > 0 {
		m["provider_max_connections"] = s.ProviderMaxConnections
	}
	if s.LastError != "" {
		m["last_error"] = s.LastError
	}
	if s.LastRefreshStats != "" {
		var stats any
		if err := json.Unmarshal([]byte(s.LastRefreshStats), &stats); err == nil {
			m["last_refresh_stats"] = stats
		} else {
			m["last_refresh_stats"] = nil
		}
	}
	return m
}

func accountJSON(info library.AccountInfo) map[string]any {
	return map[string]any{
		"username":        info.Username,
		"status":          info.Status,
		"expires_at":      info.ExpiresAt,
		"max_connections": info.MaxConnections,
		"active_cons":     info.ActiveCons,
	}
}

func (a *api) listSources(w http.ResponseWriter, r *http.Request) {
	sources, err := a.lib.ListSources()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(sources))
	for _, s := range sources {
		out = append(out, sourceJSON(s, a.lib.IsRefreshing(s.ID)))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

type addSourceRequest struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	BaseURL     string `json:"base_url"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	UserAgent   string `json:"user_agent"`
	PlaylistURL string `json:"playlist_url"`
}

func (a *api) addSource(w http.ResponseWriter, r *http.Request) {
	var req addSourceRequest
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	src, info, err := a.lib.AddSource(r.Context(), library.SourceInput{
		Name:        req.Name,
		Kind:        req.Kind,
		BaseURL:     req.BaseURL,
		Username:    req.Username,
		Password:    req.Password,
		UserAgent:   req.UserAgent,
		PlaylistURL: req.PlaylistURL,
	})
	if err != nil {
		a.failSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"source":  sourceJSON(src, false),
		"account": accountJSON(info),
	})
}

func (a *api) testSource(w http.ResponseWriter, r *http.Request) {
	var req addSourceRequest
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	info, err := a.lib.TestSource(r.Context(), library.SourceInput{
		Kind:        req.Kind,
		BaseURL:     req.BaseURL,
		Username:    req.Username,
		Password:    req.Password,
		UserAgent:   req.UserAgent,
		PlaylistURL: req.PlaylistURL,
	})
	if err != nil {
		a.failSourceError(w, err)
		return
	}
	out := accountJSON(info.Account)
	// An M3U playlist URL that turns out to be a working Xtream
	// get.php URL is reported as a suggestion (spec section 4.2); the
	// credentials themselves are never sent back. The field belongs to
	// M3U URL sources only (code review item 13).
	kind := req.Kind
	if kind == "" && req.PlaylistURL != "" {
		kind = "m3u_url"
	}
	if kind == "m3u_url" {
		out["xtream_suggestion"] = info.SuggestXtream
		if info.SuggestXtream {
			out["suggested_base_url"] = info.SuggestedBaseURL
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) updateSource(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	var req struct {
		Name        *string `json:"name"`
		BaseURL     *string `json:"base_url"`
		Username    *string `json:"username"`
		Password    *string `json:"password"`
		UserAgent   *string `json:"user_agent"`
		MaxParallel *int    `json:"max_parallel"`
		// PlaylistURL edits an M3U URL source (code review item 8).
		PlaylistURL *string `json:"playlist_url"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	src, err := a.lib.UpdateSource(r.Context(), id, library.UpdateInput{
		Name:        req.Name,
		BaseURL:     req.BaseURL,
		Username:    req.Username,
		Password:    req.Password,
		UserAgent:   req.UserAgent,
		MaxParallel: req.MaxParallel,
		PlaylistURL: req.PlaylistURL,
	})
	if err != nil {
		a.failSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": sourceJSON(src, a.lib.IsRefreshing(id))})
}

func (a *api) deleteSource(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	if a.eng != nil {
		_ = a.eng.StopSource(id)
	}
	if err := a.lib.DeleteSource(id); err != nil {
		if errors.Is(err, library.ErrSourceNotFound) {
			a.fail(w, http.StatusNotFound, "not_found", err)
			return
		}
		a.fail(w, http.StatusInternalServerError, "internal", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func (a *api) refreshSource(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	// The refresh runs in its own goroutine with a cancellable context
	// (StartRefresh marks the source and returns ErrRefreshInProgress
	// when one is already running), so DeleteSource can stop it.
	if err := a.lib.StartRefresh(id); err != nil {
		switch {
		case errors.Is(err, library.ErrSourceNotFound):
			a.fail(w, http.StatusNotFound, "not_found", err)
		case errors.Is(err, library.ErrRefreshInProgress), errors.Is(err, library.ErrSourceDeleting):
			a.fail(w, http.StatusConflict, "refresh_in_progress", err)
		default:
			a.fail(w, http.StatusInternalServerError, "internal", err)
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "refresh_started"})
}

// failSourceError maps library errors to status codes. The message is
// redacted by fail.
func (a *api) failSourceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, library.ErrSourceNotFound):
		a.fail(w, http.StatusNotFound, "not_found", err)
	case errors.Is(err, library.ErrRefreshInProgress), errors.Is(err, library.ErrSourceDeleting):
		a.fail(w, http.StatusConflict, "refresh_in_progress", err)
	case errors.Is(err, library.ErrEmptyRefresh):
		a.fail(w, http.StatusConflict, "empty_refresh", err)
	default:
		a.fail(w, http.StatusBadRequest, "source_error", err)
	}
}

func (a *api) fail(w http.ResponseWriter, status int, code string, err error) {
	msg := a.red.Replace(err.Error())
	a.log.Error("api error", "code", code, "status", status, "error", msg)
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": msg},
	})
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, errors.New("invalid source id")
	}
	return id, nil
}

// maxRequestBody caps JSON request bodies; source inputs are small.
const maxRequestBody = 1 << 20 // 1 MB

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
