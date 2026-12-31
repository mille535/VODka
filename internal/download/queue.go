package download

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"vodka/internal/naming"
)

// QueueItem adds one movie or episode to the persistent queue. Existing
// unfinished jobs are reported as already queued; a completed item requires
// the explicit downloadAgain flag.
func (e *Engine) QueueItem(ctx context.Context, itemID int64, downloadAgain bool) (int64, error) {
	var (
		id, sourceID    int64
		kind, title     string
		year, season    int
		episode         int
		extension, show string
	)
	err := e.db.QueryRowContext(ctx, `SELECT i.id, i.source_id, i.kind, i.title,
		COALESCE(i.year,0), COALESCE(i.season,0), COALESCE(i.episode,0),
		COALESCE(i.extension,''), COALESCE(parent.title,'')
		FROM items i JOIN sources s ON s.id=i.source_id
		LEFT JOIN items parent ON parent.id=i.parent_id WHERE i.id=?`, itemID).
		Scan(&id, &sourceID, &kind, &title, &year, &season, &episode, &extension, &show)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errors.New("item not found")
	}
	if err != nil {
		return 0, err
	}
	if kind != "movie" && kind != "episode" {
		return 0, ErrInvalidItem
	}
	pathItem := naming.Item{ID: id, Title: title, Show: show, Year: year,
		Season: season, Episode: episode, Extension: extension}
	var relativePath string
	movieTemplate, episodeTemplate := e.templates()
	if kind == "episode" {
		relativePath, err = naming.Render(episodeTemplate, pathItem)
	} else {
		relativePath, err = naming.Render(movieTemplate, pathItem)
	}
	if err != nil {
		return 0, err
	}

	unlock := e.db.WriteLock()
	defer unlock()
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRow(`SELECT state FROM jobs WHERE item_id=?
		AND state IN ('queued','downloading','paused')`, itemID).Scan(&state)
	if err == nil {
		return 0, ErrAlreadyQueued
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	// F23: downloaded_at is the permanent record.
	var downloadedAt sql.NullInt64
	if err := tx.QueryRow(`SELECT downloaded_at FROM items WHERE id=?`, itemID).Scan(&downloadedAt); err != nil {
		return 0, err
	}
	if !downloadAgain && downloadedAt.Valid {
		return 0, ErrAlreadyDownloaded
	}
	// F1: requeue a failed job instead of adding a second one.
	var failedID int64
	if err := tx.QueryRow(`SELECT id FROM jobs WHERE item_id=? AND state='failed' ORDER BY id LIMIT 1`, itemID).Scan(&failedID); err == nil {
		e.mu.Lock()
		_, active := e.active[failedID]
		e.mu.Unlock()
		if active {
			return 0, ErrAlreadyQueued
		}
		if _, werr := tx.Exec(`UPDATE jobs SET state='queued', attempts=0, next_attempt_at=NULL, error=NULL, finished_at=NULL WHERE id=?`, failedID); werr == nil {
			if err := tx.Commit(); err != nil {
				return 0, err
			}
			e.Wake()
			e.emitState(failedID, "queued")
			return failedID, nil
		}
	}
	var position int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(position),0)+1 FROM jobs`).Scan(&position); err != nil {
		return 0, err
	}
	// F1: choose a path no non-completed job uses (case-insensitive)
	// and where no file exists on disk.
	taken := map[string]bool{}
	rows, qerr := tx.Query(`SELECT relative_path FROM jobs WHERE state<>'completed'`)
	if qerr == nil {
		for rows.Next() {
			var rp string
			if rows.Scan(&rp) == nil {
				taken[strings.ToLower(rp)] = true
			}
		}
		rows.Close()
	}
	chosen := relativePath
	for n := 2; taken[strings.ToLower(chosen)] || e.fileExists(chosen) || e.fileExists(naming.PartPath(chosen)); n++ {
		chosen = naming.WithSuffix(relativePath, n)
	}
	if orphan := e.fileExists(naming.PartPath(chosen)) && !taken[strings.ToLower(chosen)]; orphan {
		// Orphan .part with no owner: delete, never continue it.
		_ = e.removePart(chosen)
	}
	result, err := tx.Exec(`INSERT INTO jobs
		(item_id,source_id,title,state,position,relative_path,created_at)
		VALUES (?,?,?,'queued',?,?,?)`, itemID, sourceID, title, position, chosen, e.now().Unix())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return 0, ErrAlreadyQueued
		}
		return 0, err
	}
	jobID, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	e.Wake()
	e.emitState(jobID, "queued")
	return jobID, nil
}

// Pause moves a queued or downloading job to paused. Active HTTP requests
// are cancelled; their .part files are retained for resume.
func (e *Engine) Pause(jobID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var state string
	if err := e.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, jobID).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		return err
	}
	if state != "queued" && state != "downloading" {
		return fmt.Errorf("cannot pause job in state %s", state)
	}
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET state='paused', finished_at=NULL WHERE id=?`, jobID)
	unlock()
	if err != nil {
		return err
	}
	if active, ok := e.active[jobID]; ok {
		active.cancel()
	}
	e.Wake()
	e.emitState(jobID, "paused")
	return nil
}

// Resume moves a paused job back to queued.
func (e *Engine) ResumeItem(jobID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.diskFull {
		return fmt.Errorf("%w: resume all after freeing space", ErrDiskFull)
	}
	unlock := e.db.WriteLock()
	res, err := e.db.Exec(`UPDATE jobs SET state='queued', next_attempt_at=NULL,
		error=NULL, finished_at=NULL WHERE id=? AND state='paused'`, jobID)
	unlock()
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrJobNotFound
	}
	e.Wake()
	e.emitState(jobID, "queued")
	return nil
}

// Cancel cancels an unfinished job and arranges for its .part file to be
// deleted after an active transfer has closed the file.
func (e *Engine) Cancel(jobID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var state, relativePath string
	if err := e.db.QueryRow(`SELECT state, relative_path FROM jobs WHERE id=?`, jobID).Scan(&state, &relativePath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		return err
	}
	if state != "queued" && state != "downloading" && state != "paused" {
		return fmt.Errorf("cannot cancel job in state %s", state)
	}
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET state='cancelled', finished_at=? WHERE id=?`, e.now().Unix(), jobID)
	unlock()
	if err != nil {
		return err
	}
	if active, ok := e.active[jobID]; ok {
		active.cancel()
		// The row stays as 'cancelled' until the transfer ends;
		// finish() then deletes it, so a live transfer cannot
		// resurrect a deleted job.
	} else {
		if err := e.removePart(relativePath); err != nil {
			return err
		}
		// Queued/paused jobs clear immediately instead of lingering
		// as cancelled rows. Re-queueing from the library still works:
		// the job is gone, so the one-unfinished-job check passes.
		unlock2 := e.db.WriteLock()
		_, derr := e.db.Exec(`DELETE FROM jobs WHERE id=? AND state='cancelled'`, jobID)
		unlock2()
		if derr != nil {
			return derr
		}
	}
	e.Wake()
	e.emitState(jobID, "cancelled")
	return nil
}

// Retry requeues a failed or cancelled job with a fresh retry counter. A
// partial .part file is retained and resumed when the job starts.
func (e *Engine) Retry(jobID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	unlock := e.db.WriteLock()
	res, err := e.db.Exec(`UPDATE jobs SET state='queued', attempts=0, size_verified=0,
		next_attempt_at=NULL, error=NULL, finished_at=NULL
		WHERE id=? AND state IN ('failed','cancelled')`, jobID)
	unlock()
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrJobNotFound
	}
	e.Wake()
	e.emitState(jobID, "queued")
	return nil
}

// PauseAll pauses every unfinished job without deleting any files.
func (e *Engine) PauseAll() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET state='paused', finished_at=NULL
		WHERE state IN ('queued','downloading')`)
	unlock()
	if err != nil {
		return err
	}
	for _, active := range e.active {
		active.cancel()
	}
	e.Wake()
	return nil
}

// ResumeAll resumes all paused jobs and clears a disk-full scheduler hold.
func (e *Engine) ResumeAll() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.diskFull = false
	e.diskNeeded = 0
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET state='queued', next_attempt_at=NULL,
		error=NULL, finished_at=NULL WHERE state='paused'`)
	unlock()
	if err != nil {
		return err
	}
	e.Wake()
	return nil
}

// ClearCompleted removes completed queue history without deleting files.
func (e *Engine) ClearCompleted() error {
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`DELETE FROM jobs WHERE state='completed'`)
	unlock()
	return err
}

// PurgeStaleJobs ages finished jobs out of the queue: completed
// jobs after completedRetention and cancelled jobs after
// cancelledRetention. Files on disk are never touched. This is a
// safety net; cancellation already deletes queued/paused jobs
// immediately and finish() deletes cancelled rows as transfers end.
func (e *Engine) PurgeStaleJobs() error {
	now := e.now().Unix()
	unlock := e.db.WriteLock()
	defer unlock()
	if _, err := e.db.Exec(`DELETE FROM jobs WHERE state='completed' AND finished_at IS NOT NULL AND finished_at<?`, now-int64(completedRetention.Seconds())); err != nil {
		return err
	}
	rows, err := e.db.Query(`SELECT id, relative_path FROM jobs WHERE state='cancelled' AND finished_at IS NOT NULL AND finished_at<?`, now-int64(cancelledRetention.Seconds()))
	if err != nil {
		return err
	}
	type cj struct {
		id  int64
		rel string
	}
	var list []cj
	for rows.Next() {
		var c cj
		if rows.Scan(&c.id, &c.rel) == nil {
			list = append(list, c)
		}
	}
	rows.Close()
	for _, c := range list {
		e.mu.Lock()
		_, active := e.active[c.id]
		e.mu.Unlock()
		if active {
			continue
		}
		if err := e.removePart(c.rel); err != nil {
			continue // keep row, retry next time (F9)
		}
		_, _ = e.db.Exec(`DELETE FROM jobs WHERE id=?`, c.id)
	}
	return nil
}

// templates returns the naming templates saved in Settings, falling
// back to the section 7 defaults when unset or invalid.
func (e *Engine) templates() (string, string) {
	movie, episode := naming.MovieTemplate, naming.EpisodeTemplate
	var value string
	if err := e.db.QueryRow(`SELECT value FROM settings WHERE key='movie_template'`).Scan(&value); err == nil && value != "" {
		if err := naming.ValidateTemplate(value); err == nil {
			if _, err := naming.Render(value, naming.Item{ID: 1, Title: "x", Year: 2000, Extension: "mkv"}); err == nil {
				movie = value
			}
		}
	}
	if err := e.db.QueryRow(`SELECT value FROM settings WHERE key='episode_template'`).Scan(&value); err == nil && value != "" {
		if err := naming.ValidateTemplate(value); err == nil {
			if _, err := naming.Render(value, naming.Item{ID: 1, Title: "x", Show: "Show", Season: 1, Episode: 2, Extension: "mkv"}); err == nil {
				episode = value
			}
		}
	}
	return movie, episode
}

// Move reorders one unfinished job: "top", "up" or "down". Positions
// of unfinished jobs are renumbered contiguously, so queue order is
// stable after the move.
func (e *Engine) Move(jobID int64, where string) error {
	if where != "top" && where != "up" && where != "down" {
		return fmt.Errorf("unknown move: %q", where)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var state string
	if err := e.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, jobID).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		return err
	}
	if state != "queued" && state != "downloading" && state != "paused" {
		return fmt.Errorf("cannot move job in state %s", state)
	}
	rows, err := e.db.Query(`SELECT id FROM jobs WHERE state IN ('queued','downloading','paused') ORDER BY position, id`)
	if err != nil {
		return err
	}
	var order []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		order = append(order, id)
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	idx := -1
	for i, id := range order {
		if id == jobID {
			idx = i
		}
	}
	if idx < 0 {
		return ErrJobNotFound
	}
	switch where {
	case "top":
		if idx == 0 {
			return nil
		}
		order = append([]int64{jobID}, append(order[:idx], order[idx+1:]...)...)
	case "up":
		if idx == 0 {
			return nil
		}
		order[idx-1], order[idx] = order[idx], order[idx-1]
	case "down":
		if idx == len(order)-1 {
			return nil
		}
		order[idx], order[idx+1] = order[idx+1], order[idx]
	}
	unlock := e.db.WriteLock()
	defer unlock()
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for pos, id := range order {
		var cur int64
		if err := tx.QueryRow(`SELECT position FROM jobs WHERE id=?`, id).Scan(&cur); err != nil {
			return err
		}
		if cur == int64(pos+1) {
			continue
		}
		if _, err := tx.Exec(`UPDATE jobs SET position=? WHERE id=?`, int64(pos+1), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Remove deletes a job from the list. Unfinished jobs are cancelled
// first and their .part file is deleted; completed jobs never lose
// their finished file.
func (e *Engine) Remove(jobID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var state, relativePath string
	if err := e.db.QueryRow(`SELECT state, relative_path FROM jobs WHERE id=?`, jobID).Scan(&state, &relativePath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		return err
	}
	if _, isActive := e.active[jobID]; state == "downloading" && isActive {
		// F8/F24: leave the row until the worker ends (finish deletes it).
		if _, ok := e.active[jobID]; ok {
			e.active[jobID].cancel()
		}
		unlock := e.db.WriteLock()
		_, err := e.db.Exec(`UPDATE jobs SET state='cancelled', finished_at=? WHERE id=?`, e.now().Unix(), jobID)
		unlock()
		e.Wake()
		return err
	}
	if state == "queued" || state == "paused" || state == "failed" {
		if err := e.removePart(relativePath); err != nil {
			return err // keep the row so the .part file stays recorded (F9)
		}
	}
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`DELETE FROM jobs WHERE id=?`, jobID)
	unlock()
	return err
}

// fileExists reports whether a path exists under the download root.
func (e *Engine) fileExists(rel string) bool {
	_, err := e.root.Stat(rootPath(rel))
	return err == nil
}
