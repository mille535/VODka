package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"vodka/internal/download"
	"vodka/internal/library"
	"vodka/internal/naming"
)

// Queue and settings endpoints (spec sections 6 and 9). The engine
// owns the queue; the server expands series into episodes and turns
// filter requests into item IDs.

func (a *api) registerJobs(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/jobs", a.queueJobs)
	mux.HandleFunc("POST /api/jobs/actions", a.jobActions)
	mux.HandleFunc("GET /api/settings", a.getSettings)
	mux.HandleFunc("PATCH /api/settings", a.patchSettings)
	mux.HandleFunc("POST /api/settings/preview", a.previewSettings)
	mux.HandleFunc("GET /api/events", a.events)
}

func (a *api) requireEngine(w http.ResponseWriter) bool {
	if a.eng == nil {
		a.fail(w, http.StatusServiceUnavailable, "engine_unavailable", errors.New("download engine is not running"))
		return false
	}
	return true
}

// queueRequest is POST /api/jobs. Exactly one of item_ids, series_id
// or filter selects the items.
type queueRequest struct {
	ItemIDs       []int64      `json:"item_ids"`
	SeriesID      int64        `json:"series_id"`
	Season        *int         `json:"season"`
	DownloadAgain bool         `json:"download_again"`
	Filter        *queueFilter `json:"filter"`
	ExpectedCount *int         `json:"expected_count"`
}

type queueFilter struct {
	Kind       string   `json:"kind"`
	Q          string   `json:"q"`
	Sources    []int64  `json:"sources"`
	Categories []int64  `json:"categories"`
	YearFrom   int      `json:"yfrom"`
	YearTo     int      `json:"yto"`
	RatingMin  *float64 `json:"rmin"`
	Added      int      `json:"added"` // 0, 7, 30 or 90
	Ext        []string `json:"ext"`
	Status     string   `json:"status"`
	Sort       string   `json:"sort"`
	Order      string   `json:"order"`
}

func (a *api) queueJobs(w http.ResponseWriter, r *http.Request) {
	if !a.requireEngine(w) {
		return
	}
	var req queueRequest
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	var ids []int64
	switch {
	case req.SeriesID > 0:
		var err error
		ids, err = a.seriesEpisodeIDs(r, req.SeriesID, req.Season)
		if err != nil {
			a.fail(w, http.StatusBadRequest, "bad_request", errors.New("series not found or has no episodes"))
			return
		}
	case req.Filter != nil:
		if req.ExpectedCount == nil {
			a.fail(w, http.StatusBadRequest, "bad_request", errors.New("filter queueing requires expected_count"))
			return
		}
		q, err := filterQuery(req.Filter)
		if err != nil {
			a.fail(w, http.StatusBadRequest, "bad_request", err)
			return
		}
		var total int
		ids, total, err = a.lib.ItemIDs(*q)
		if err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		if req.ExpectedCount != nil && *req.ExpectedCount != total {
			a.fail(w, http.StatusConflict, "expected_count_mismatch",
				fmt.Errorf("expected %d matches but found %d", *req.ExpectedCount, total))
			return
		}
	case len(req.ItemIDs) > 0:
		// Expand series into their episodes on demand.
		for _, id := range req.ItemIDs {
			item, err := a.lib.GetItem(id)
			if err != nil {
				a.fail(w, http.StatusNotFound, "not_found", err)
				return
			}
			if item.Kind == "series" {
				eps, err := a.seriesEpisodeIDs(r, id, nil)
				if err != nil {
					a.fail(w, http.StatusBadRequest, "bad_request", err)
					return
				}
				ids = append(ids, eps...)
			} else {
				ids = append(ids, id)
			}
		}
	default:
		a.fail(w, http.StatusBadRequest, "bad_request", errors.New("item_ids, series_id or filter is required"))
		return
	}
	out := map[string]any{"job_ids": []int64{}, "already_queued": []int64{}, "already_downloaded": []int64{}, "errors": []map[string]any{}}
	queued := 0
	for _, id := range ids {
		jobID, err := a.eng.QueueItem(r.Context(), id, req.DownloadAgain)
		switch {
		case err == nil:
			out["job_ids"] = append(out["job_ids"].([]int64), jobID)
			queued++
		case errors.Is(err, download.ErrAlreadyQueued):
			out["already_queued"] = append(out["already_queued"].([]int64), id)
		case errors.Is(err, download.ErrAlreadyDownloaded):
			out["already_downloaded"] = append(out["already_downloaded"].([]int64), id)
		default:
			out["errors"] = append(out["errors"].([]map[string]any), map[string]any{"item_id": id, "error": a.red.Replace(err.Error())})
		}
	}
	out["queued"] = queued
	writeJSON(w, http.StatusOK, out)
}

// seriesEpisodeIDs loads a series' episodes (on demand) and returns
// their IDs, optionally limited to one season.
func (a *api) seriesEpisodeIDs(r *http.Request, seriesID int64, season *int) ([]int64, error) {
	res, err := a.lib.Episodes(r.Context(), seriesID, false)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, ep := range res.Episodes {
		if season != nil && ep.Season != *season {
			continue
		}
		ids = append(ids, ep.ID)
	}
	if len(ids) == 0 {
		return nil, errors.New("series has no episodes")
	}
	return ids, nil
}

func filterQuery(f *queueFilter) (*library.ItemQuery, error) {
	if f.Kind != "" && f.Kind != "movie" {
		return nil, errors.New("filter queueing only supports movies")
	}
	q := &library.ItemQuery{
		Kind: "movie", Search: f.Q, SourceIDs: f.Sources,
		CategoryIDs: f.Categories, YearFrom: f.YearFrom, YearTo: f.YearTo,
		AddedDays: f.Added, Extensions: f.Ext, Status: f.Status,
		Sort: f.Sort, Page: 1,
	}
	if f.Sort == "" {
		q.Sort = "title"
	}
	switch q.Sort {
	case "title", "added", "year", "rating":
	default:
		return nil, errors.New("sort must be title, added, year or rating")
	}
	q.Desc = strings.EqualFold(f.Order, "desc")
	if f.RatingMin != nil {
		if *f.RatingMin < 0 || *f.RatingMin > 10 {
			return nil, errors.New("rmin must be between 0 and 10")
		}
		q.RatingMin = *f.RatingMin
		q.HasRatingMin = true
	}
	if f.Added != 0 && f.Added != 7 && f.Added != 30 && f.Added != 90 {
		return nil, errors.New("added must be 0, 7, 30 or 90")
	}
	return q, nil
}

// jobActions applies one action to a list of job IDs, or to all jobs.
func (a *api) jobActions(w http.ResponseWriter, r *http.Request) {
	if !a.requireEngine(w) {
		return
	}
	var req struct {
		Action string  `json:"action"`
		JobIDs []int64 `json:"job_ids"`
		All    bool    `json:"all"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	switch req.Action {
	case "pause_all":
		if err := a.eng.PauseAll(); err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"action": req.Action, "ok": true})
		return
	case "resume_all":
		if err := a.eng.ResumeAll(); err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"action": req.Action, "ok": true})
		return
	case "clear_completed":
		if err := a.eng.ClearCompleted(); err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"action": req.Action, "ok": true})
		return
	}
	// Single-job actions.
	ids := req.JobIDs
	if req.All {
		jobs, err := a.lib.ListJobs()
		if err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		ids = nil
		for _, j := range jobs {
			ids = append(ids, j.ID)
		}
	}
	if len(ids) == 0 {
		a.fail(w, http.StatusBadRequest, "bad_request", errors.New("job_ids or all is required"))
		return
	}
	results := []map[string]any{}
	for _, id := range ids {
		var err error
		switch req.Action {
		case "pause":
			err = a.eng.Pause(id)
		case "resume":
			err = a.eng.ResumeItem(id)
		case "cancel":
			err = a.eng.Cancel(id)
		case "retry":
			err = a.eng.Retry(id)
		case "remove":
			err = a.eng.Remove(id)
		case "move_top":
			err = a.eng.Move(id, "top")
		case "move_up":
			err = a.eng.Move(id, "up")
		case "move_down":
			err = a.eng.Move(id, "down")
		default:
			a.fail(w, http.StatusBadRequest, "bad_request", fmt.Errorf("unknown action %q", req.Action))
			return
		}
		res := map[string]any{"job_id": id, "ok": err == nil}
		if err != nil {
			res["error"] = a.red.Replace(err.Error())
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": req.Action, "results": results})
}

// Settings endpoints. Only known keys are accepted; templates are
// validated by rendering a sample path.
func (a *api) getSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := a.lib.GetSettings()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, "internal", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings})
}

func (a *api) patchSettings(w http.ResponseWriter, r *http.Request) {
	var req map[string]string
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	for key, value := range req {
		switch key {
		case library.SettingPlayfulMessages:
			if value != "true" && value != "false" {
				a.fail(w, http.StatusBadRequest, "bad_request", errors.New("playful_messages must be true or false"))
				return
			}
		case library.SettingMovieTemplate:
			if err := naming.ValidateTemplate(value); err != nil {
				a.fail(w, http.StatusBadRequest, "bad_request", err)
				return
			}
			if _, err := naming.Render(value, naming.Item{ID: 1, Title: "x", Year: 2000, Extension: "mkv"}); err != nil {
				a.fail(w, http.StatusBadRequest, "bad_request", err)
				return
			}
		case library.SettingEpisodeTemplate:
			if err := naming.ValidateTemplate(value); err != nil {
				a.fail(w, http.StatusBadRequest, "bad_request", err)
				return
			}
			if _, err := naming.Render(value, naming.Item{ID: 1, Title: "x", Show: "Show", Season: 1, Episode: 2, Extension: "mkv"}); err != nil {
				a.fail(w, http.StatusBadRequest, "bad_request", err)
				return
			}
		case library.SettingGlobalMax:
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 10 {
				a.fail(w, http.StatusBadRequest, "bad_request", errors.New("global_max must be between 1 and 10"))
				return
			}
		case library.SettingDownloadDir:
			if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) {
				a.fail(w, http.StatusBadRequest, "bad_request", errors.New("download_dir must be an absolute path"))
				return
			}
			if h, _, err := net.SplitHostPort(a.listen); err == nil && !isLoopback(h) {
				a.fail(w, http.StatusBadRequest, "bad_request", errors.New("download_dir can only be changed through the API on a loopback address; set VODKA_DOWNLOAD_DIR instead"))
				return
			}
		default:
			a.fail(w, http.StatusBadRequest, "bad_request", fmt.Errorf("unknown setting %q", key))
			return
		}
		if err := a.lib.SetSetting(key, value); err != nil {
			a.fail(w, http.StatusInternalServerError, "internal", err)
			return
		}
		if key == library.SettingGlobalMax && a.eng != nil {
			if n, err := strconv.Atoi(value); err == nil {
				a.eng.SetGlobalMax(n)
			}
		}
	}
	settings, err := a.lib.GetSettings()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, "internal", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings})
}

// previewSettings renders a template against a sample item so the
// Settings page can show a live preview.
func (a *api) previewSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind     string `json:"kind"`
		Template string `json:"template"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	var path string
	var err error
	if err := naming.ValidateTemplate(req.Template); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	switch req.Kind {
	case "movie":
		path, err = naming.Render(req.Template, naming.Item{ID: 1, Title: "Example Film", Year: 2021, Extension: "mkv"})
	case "episode":
		path, err = naming.Render(req.Template, naming.Item{ID: 1, Title: "Pilot", Show: "Example Show", Season: 1, Episode: 2, Extension: "mkv"})
	default:
		a.fail(w, http.StatusBadRequest, "bad_request", errors.New("kind must be movie or episode"))
		return
	}
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path})
}

// events is the SSE endpoint (spec section 9): it sends the current
// jobs snapshot, then streams progress, state and disk-full events.
func (a *api) events(w http.ResponseWriter, r *http.Request) {
	if a.hub == nil {
		a.fail(w, http.StatusServiceUnavailable, "events_unavailable", errors.New("event hub is not running"))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		a.fail(w, http.StatusInternalServerError, "internal", errors.New("streaming is not supported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	sub := a.hub.subscribe()
	defer a.hub.unsubscribe(sub)
	if jobs, err := a.lib.ListJobs(); err == nil {
		fmt.Fprintf(w, "event: jobs\ndata: %s\n\n", mustJSON(jobsJSON(jobs)))
		flusher.Flush()
	}
	if a.eng != nil && a.eng.DiskFull() {
		fmt.Fprintf(w, "event: disk_full\ndata: %s\n\n",
			mustJSON(map[string]any{"needed": a.eng.DiskFullNeeded()}))
		flusher.Flush()
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			flusher.Flush()
		case ev := <-sub:
			switch ev.Kind {
			case "progress":
				fmt.Fprintf(w, "event: progress\ndata: %s\n\n", mustJSON(progressJSON(ev.Progress)))
			case "state":
				fmt.Fprintf(w, "event: state\ndata: %s\n\n",
					mustJSON(map[string]any{"job_id": ev.JobID, "state": ev.State}))
			case "disk_full":
				fmt.Fprintf(w, "event: disk_full\ndata: %s\n\n",
					mustJSON(map[string]any{"needed": ev.Needed, "message": ev.Message}))
			}
			flusher.Flush()
		}
	}
}

func jobsJSON(jobs []library.Job) []map[string]any {
	out := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		m := map[string]any{
			"id": j.ID, "item_id": nilIfZero64(j.ItemID), "source_id": nilIfZero64(j.SourceID),
			"title": j.Title, "state": j.State, "position": j.Position,
			"bytes_done": j.BytesDone, "size_verified": j.SizeVerified,
			"attempts": j.Attempts, "error": j.Error, "created_at": j.CreatedAt,
			"finished_at": nilIfZero64(j.FinishedAt), "relative_path": j.RelativePath,
			"next_attempt_at": nilIfZero64(j.NextAttemptAt),
		}
		if j.HasTotal {
			m["bytes_total"] = j.BytesTotal
		}
		out = append(out, m)
	}
	return out
}

func progressJSON(p download.Progress) map[string]any {
	return map[string]any{
		"job_id": p.JobID, "state": p.State, "bytes_done": p.BytesDone,
		"bytes_total": p.BytesTotal, "has_total": p.HasTotal,
		"speed": p.Speed, "remaining_ms": p.Remaining.Milliseconds(),
		"updated_at": p.UpdatedAt.Unix(),
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
