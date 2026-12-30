package library

// Read-only job listing for the queue view (spec section 9, GET
// /api/jobs). Queueing and job actions arrive with the download
// engine (M5/M6).

import "time"

// nowUnix is a variable so tests can freeze time if needed.
var nowUnix = time.Now

// Job is one queue entry. Credentials never appear here: the job
// stores an item reference and a relative path only.
type Job struct {
	ID            int64
	ItemID        int64 // 0 = none (item removed)
	SourceID      int64 // 0 = none
	Title         string
	State         string
	Position      int64
	BytesDone     int64
	BytesTotal    int64
	HasTotal      bool
	SizeVerified  bool
	Attempts      int
	Error         string
	CreatedAt     int64
	FinishedAt    int64 // 0 = not finished
	RelativePath  string
	NextAttemptAt int64 // 0 = not scheduled
}

// ListJobs returns all jobs: unfinished ones in queue order, finished
// ones most recently finished first.
func (l *Library) ListJobs() ([]Job, error) {
	rows, err := l.db.Query(`SELECT id, COALESCE(item_id,0), COALESCE(source_id,0),
		title, state, position, bytes_done, bytes_total, size_verified,
		attempts, COALESCE(error,''), created_at, COALESCE(finished_at,0),
		relative_path, COALESCE(next_attempt_at,0)
		FROM jobs
		ORDER BY CASE state
			WHEN 'downloading' THEN 0
			WHEN 'queued' THEN 1
			WHEN 'paused' THEN 2
			WHEN 'failed' THEN 3
			WHEN 'cancelled' THEN 4
			ELSE 5 END,
		position, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var (
			j     Job
			total *int64
			verif int
		)
		if err := rows.Scan(&j.ID, &j.ItemID, &j.SourceID, &j.Title, &j.State,
			&j.Position, &j.BytesDone, &total, &verif, &j.Attempts, &j.Error,
			&j.CreatedAt, &j.FinishedAt, &j.RelativePath, &j.NextAttemptAt); err != nil {
			return nil, err
		}
		j.HasTotal = total != nil
		if total != nil {
			j.BytesTotal = *total
		}
		j.SizeVerified = verif == 1
		out = append(out, j)
	}
	return out, rows.Err()
}
