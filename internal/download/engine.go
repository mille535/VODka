// Package download implements the persistent queue and transfer workers.
// The database is the queue record; .part files are the byte-level source of
// truth when a process stops or a connection fails.
package download

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"vodka/internal/httpcli"
	"vodka/internal/naming"
	"vodka/internal/redact"
	"vodka/internal/store"
)

// Completed jobs age out of the queue after this long; cancelled
// jobs are removed as soon as their transfer ends (and queued or
// paused jobs are deleted at cancel time). The purge below is the
// safety net for anything that slipped through.
const (
	completedRetention = 24 * time.Hour
	cancelledRetention = 10 * time.Minute
	DefaultGlobalLimit = 3
	MaxRetry           = 5
	LargeTransferReset = int64(10 << 20)
	diskSpaceReserve   = uint64(1 << 30)
)

var (
	ErrAlreadyQueued     = errors.New("item is already queued")
	ErrAlreadyDownloaded = errors.New("item was already downloaded; use download again")
	ErrInvalidItem       = errors.New("only movies and episodes can be queued")
	ErrJobNotFound       = errors.New("job not found")
	ErrDiskFull          = errors.New("not enough disk space")
)

// Options configures an Engine. Zero values select the specification defaults.
type Options struct {
	DB          *store.DB
	DownloadDir string
	Redactor    *redact.Redactor
	Logger      *slog.Logger
	HTTP        httpcli.Options
	GlobalMax   int
	// RetryDelays defaults to 10s, 30s, 2m, 5m and 15m. An explicitly empty
	// non-nil slice makes retries immediate, which is useful in tests.
	RetryDelays     []time.Duration
	Now             func() time.Time
	FreeSpace       func(string) (uint64, error)
	ProgressHandler func(Progress)
	// EventHandler receives state and disk-full events. It must not
	// call back into the engine synchronously.
	EventHandler func(Event)
}

// Progress is a throttled queue progress snapshot. Remaining is -1 when the
// total or speed is unknown.
type Progress struct {
	JobID      int64
	State      string
	BytesDone  int64
	BytesTotal int64
	HasTotal   bool
	Speed      float64
	Remaining  time.Duration
	UpdatedAt  time.Time
}

// Event is a notification for the SSE endpoint (spec section 9,
// GET /api/events). Kind is "progress", "state" or "disk_full".
type Event struct {
	Kind     string
	JobID    int64
	State    string
	Message  string
	Needed   int64
	Progress Progress
}

type activeJob struct {
	cancel   context.CancelFunc
	sourceID int64
}

// Engine owns queue scheduling and active transfers.
type Engine struct {
	db   *store.DB
	dir  string
	red  *redact.Redactor
	log  *slog.Logger
	hc   *httpcli.Client
	root *os.Root

	globalMax int
	delays    []time.Duration
	now       func() time.Time
	freeSpace func(string) (uint64, error)
	progress  func(Progress)
	events    func(Event)

	mu           sync.Mutex
	active       map[int64]activeJob
	sourceActive map[int64]int
	globalActive int
	started      bool
	stopping     bool
	diskFull     bool
	diskNeeded   int64
	wake         chan struct{}
	lastPurge    time.Time
	workers      sync.WaitGroup
	closeOnce    sync.Once
}

// New builds an Engine and opens the download root. os.Root is used for all
// final file operations so symlink resolution cannot escape DownloadDir.
func New(opts Options) (*Engine, error) {
	if opts.DB == nil {
		return nil, errors.New("download database is required")
	}
	if opts.DownloadDir == "" {
		return nil, errors.New("download directory is required")
	}
	if err := os.MkdirAll(opts.DownloadDir, 0o700); err != nil {
		return nil, fmt.Errorf("create download directory: %w", err)
	}
	root, err := os.OpenRoot(opts.DownloadDir)
	if err != nil {
		return nil, fmt.Errorf("open download directory: %w", err)
	}
	if opts.Redactor == nil {
		opts.Redactor = redact.New()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if opts.GlobalMax <= 0 {
		opts.GlobalMax = DefaultGlobalLimit
	}
	if opts.RetryDelays == nil {
		opts.RetryDelays = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.FreeSpace == nil {
		opts.FreeSpace = systemFreeSpace
	}
	httpOpts := opts.HTTP
	// Video downloads have no arbitrary 1 GiB cap. Connect, response-header
	// and no-data timeouts still apply.
	httpOpts.MaxBytes = -1
	e := &Engine{
		db: opts.DB, dir: opts.DownloadDir, red: opts.Redactor, log: opts.Logger,
		hc: httpcli.New(httpOpts), root: root, globalMax: opts.GlobalMax,
		delays: append([]time.Duration(nil), opts.RetryDelays...), now: opts.Now,
		freeSpace: opts.FreeSpace, progress: opts.ProgressHandler, events: opts.EventHandler,
		active: make(map[int64]activeJob), sourceActive: make(map[int64]int),
		wake: make(chan struct{}, 1),
	}
	if e.progress == nil {
		e.progress = func(Progress) {}
	}
	if e.events == nil {
		e.events = func(Event) {}
	}
	return e, nil
}

// Start recovers interrupted downloads and starts the scheduler. Any job left
// in downloading by a crash is queued again before work is dispatched.
func (e *Engine) Start() error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	if e.stopping {
		e.mu.Unlock()
		return errors.New("download engine is closed")
	}
	e.mu.Unlock()

	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET state='queued', next_attempt_at=NULL,
		error=NULL, finished_at=NULL WHERE state='downloading'`)
	unlock()
	if err != nil {
		return fmt.Errorf("recover interrupted downloads: %w", err)
	}
	if err := e.PurgeStaleJobs(); err != nil {
		e.log.Warn("purge stale jobs", "error", err)
	}

	e.mu.Lock()
	if e.stopping {
		e.mu.Unlock()
		return errors.New("download engine is closed")
	}
	e.started = true
	e.mu.Unlock()
	go e.schedule()
	e.Wake()
	return nil
}

// Wake asks the scheduler to reconsider queued jobs. With an injected clock,
// advance the clock and call Wake to make a retry due.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Close stops taking jobs, cancels active requests and waits for files to be
// closed and progress saved. It returns ctx.Err if the grace period expires.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if !e.started {
		e.stopping = true
		e.mu.Unlock()
		e.closeOnce.Do(func() {
			_ = e.root.Close()
		})
		return nil
	}
	e.stopping = true
	for _, a := range e.active {
		a.cancel()
	}
	e.mu.Unlock()
	e.Wake()

	waited := make(chan struct{})
	go func() {
		e.workers.Wait()
		close(waited)
	}()
	select {
	case <-waited:
		e.closeOnce.Do(func() { _ = e.root.Close() })
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitIdle waits until no transfer is active and no queued job is currently
// due. Future retries do not keep the wait open.
func (e *Engine) WaitIdle(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		e.mu.Lock()
		active := len(e.active)
		e.mu.Unlock()
		var due int
		err := e.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE state='queued'
			AND (next_attempt_at IS NULL OR next_attempt_at<=?)`, e.now().Unix()).Scan(&due)
		if err != nil {
			return err
		}
		if active == 0 && due == 0 {
			return nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// candidate is the queue/source/item data needed to dispatch one job.
type candidate struct {
	id, itemID, sourceID         int64
	title, relativePath          string
	bytesDone, bytesTotal        int64
	hasTotal                     bool
	attempts                     int
	etag, lastModified           string
	kind, externalKey, extension string
	streamURL, show              string
	sourceKind, baseURL          string
	username, password           string
	playlistURL, userAgent       string
	maxParallel, providerMax     int
}

func (e *Engine) schedule() {
	for {
		e.mu.Lock()
		stopping, diskFull := e.stopping, e.diskFull
		full := e.globalActive >= e.globalMax
		e.mu.Unlock()
		if stopping {
			return
		}
		if !diskFull && !full {
			if e.now().Sub(e.lastPurge) > time.Minute {
				if err := e.PurgeStaleJobs(); err == nil {
					e.lastPurge = e.now()
				}
			}
			started, err := e.dispatchOne()
			if err != nil {
				e.log.Error("queue dispatch", "error", e.red.Replace(err.Error()))
			}
			if started {
				continue
			}
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-e.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

// dispatchOne starts at most one job. It skips jobs whose source is at its
// limit, so a busy source does not block other sources behind it.
func (e *Engine) dispatchOne() (bool, error) {
	rows, err := e.db.Query(`SELECT j.id, COALESCE(j.item_id,0), COALESCE(j.source_id,0),
		j.title, j.relative_path, j.bytes_done, j.bytes_total, j.attempts,
		COALESCE(j.etag,''), COALESCE(j.last_modified,''),
		COALESCE(i.kind,''), COALESCE(i.external_key,''), COALESCE(i.extension,''),
		COALESCE(i.stream_url,''), COALESCE(parent.title,''),
		COALESCE(s.kind,''), COALESCE(s.base_url,''), COALESCE(s.username,''),
		COALESCE(s.password,''), COALESCE(s.playlist_url,''), COALESCE(s.user_agent,''),
		COALESCE(s.max_parallel,1), COALESCE(s.provider_max_connections,0)
		FROM jobs j
		LEFT JOIN items i ON i.id=j.item_id
		LEFT JOIN items parent ON parent.id=i.parent_id
		LEFT JOIN sources s ON s.id=j.source_id
		WHERE j.state='queued' AND (j.next_attempt_at IS NULL OR j.next_attempt_at<=?)
		ORDER BY j.position, j.id`, e.now().Unix())
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var c candidate
		var total sql.NullInt64
		if err := rows.Scan(&c.id, &c.itemID, &c.sourceID, &c.title, &c.relativePath,
			&c.bytesDone, &total, &c.attempts, &c.etag, &c.lastModified,
			&c.kind, &c.externalKey, &c.extension, &c.streamURL, &c.show,
			&c.sourceKind, &c.baseURL, &c.username, &c.password, &c.playlistURL,
			&c.userAgent, &c.maxParallel, &c.providerMax); err != nil {
			return false, err
		}
		if total.Valid {
			c.bytesTotal = total.Int64
			c.hasTotal = true
		}
		started, err := e.startCandidate(&c)
		if err != nil {
			return false, err
		}
		if started {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (e *Engine) startCandidate(c *candidate) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopping || e.diskFull || e.globalActive >= e.globalMax {
		return false, nil
	}
	if _, ok := e.active[c.id]; ok {
		return false, nil
	}
	limit := c.maxParallel
	if limit < 1 {
		limit = 1
	}
	if c.providerMax > 0 && limit > c.providerMax {
		limit = c.providerMax
	}
	if e.sourceActive[c.sourceID] >= limit {
		return false, nil
	}
	if c.sourceKind == "" || c.kind == "" {
		unlock := e.db.WriteLock()
		_, err := e.db.Exec(`UPDATE jobs SET state='failed', error=?, finished_at=?
			WHERE id=? AND state='queued'`, "item or source no longer exists", e.now().Unix(), c.id)
		unlock()
		return false, err
	}
	if err := e.ensureDiskSpace(c); err != nil {
		if errors.Is(err, ErrDiskFull) {
			e.pauseAllLocked(err)
			return false, nil
		}
		return false, err
	}
	unlock := e.db.WriteLock()
	res, err := e.db.Exec(`UPDATE jobs SET state='downloading', attempts=attempts+1,
		next_attempt_at=NULL, error=NULL, finished_at=NULL WHERE id=? AND state='queued'`, c.id)
	unlock()
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.active[c.id] = activeJob{cancel: cancel, sourceID: c.sourceID}
	e.sourceActive[c.sourceID]++
	e.globalActive++
	e.workers.Add(1)
	go e.run(*c, ctx, cancel)
	return true, nil
}

func (e *Engine) run(c candidate, ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	result := e.transfer(ctx, c)
	e.finish(c, result)
}

// finish records the final state and releases the source/global slots.
func (e *Engine) finish(c candidate, result transferResult) {
	e.mu.Lock()
	defer e.mu.Unlock()

	var state string
	var attempts int
	err := e.db.QueryRow(`SELECT state, attempts FROM jobs WHERE id=?`, c.id).Scan(&state, &attempts)
	if err != nil {
		e.releaseActive(c.id)
		e.workers.Done()
		e.Wake()
		return
	}
	if state != "downloading" && state != "paused" && state != "cancelled" {
		// A resume action may have changed the state while this worker was
		// finishing. Never let the stale result overwrite the newer queue state.
		e.releaseActive(c.id)
		e.workers.Done()
		e.Wake()
		return
	}
	if result.err == nil {
		unlock := e.db.WriteLock()
		_, writeErr := e.db.Exec(`UPDATE jobs SET state='completed', relative_path=?,
			bytes_done=?, bytes_total=?, size_verified=?, etag=?, last_modified=?,
			error=NULL, next_attempt_at=NULL, finished_at=? WHERE id=?`,
			result.finalPath, result.bytesDone, nullInt(result.bytesTotal, result.hasTotal),
			boolInt(result.sizeVerified), nullString(result.etag), nullString(result.lastModified),
			e.now().Unix(), c.id)
		unlock()
		if writeErr != nil {
			e.log.Error("complete job", "job_id", c.id, "error", writeErr)
		}
		e.emit(Progress{JobID: c.id, State: "completed", BytesDone: result.bytesDone,
			BytesTotal: result.bytesTotal, HasTotal: result.hasTotal, UpdatedAt: e.now()})
	} else if state == "paused" || state == "cancelled" {
		if state == "cancelled" {
			_ = e.removePart(c.relativePath)
			unlock := e.db.WriteLock()
			_, _ = e.db.Exec(`DELETE FROM jobs WHERE id=? AND state='cancelled'`, c.id)
			unlock()
		}
		e.emit(Progress{JobID: c.id, State: state, BytesDone: result.bytesDone,
			BytesTotal: c.bytesTotal, HasTotal: c.hasTotal, UpdatedAt: e.now()})
	} else if e.stopping {
		// Every active request is cancelled during shutdown, including requests
		// which happened to return another transport error at the same time.
		unlock := e.db.WriteLock()
		_, writeErr := e.db.Exec(`UPDATE jobs SET state='queued', next_attempt_at=NULL,
			error=NULL, finished_at=NULL WHERE id=?`, c.id)
		unlock()
		if writeErr != nil {
			e.log.Error("save interrupted job", "job_id", c.id, "error", writeErr)
		}
	} else if result.diskFull {
		e.pauseAllLocked(result.err)
	} else if result.permanent {
		unlock := e.db.WriteLock()
		_, writeErr := e.db.Exec(`UPDATE jobs SET state='failed', error=?, finished_at=?
			WHERE id=?`, e.red.Replace(result.err.Error()), e.now().Unix(), c.id)
		unlock()
		if writeErr != nil {
			e.log.Error("complete failed job", "job_id", c.id, "error", writeErr)
		}
	} else {
		if result.transferred > LargeTransferReset {
			attempts = 0
		}
		if attempts >= MaxRetry+1 {
			unlock := e.db.WriteLock()
			_, writeErr := e.db.Exec(`UPDATE jobs SET state='failed', error=?, finished_at=?
				WHERE id=?`, e.red.Replace(result.err.Error()), e.now().Unix(), c.id)
			unlock()
			if writeErr != nil {
				e.log.Error("complete failed job", "job_id", c.id, "error", writeErr)
			}
		} else {
			delay := e.retryDelay(attempts)
			if result.retryAfter >= 0 {
				delay = result.retryAfter
			}
			next := e.now().Add(delay).Unix()
			unlock := e.db.WriteLock()
			_, writeErr := e.db.Exec(`UPDATE jobs SET state='queued', bytes_done=?, attempts=?,
				next_attempt_at=?, error=? WHERE id=?`, result.bytesDone, attempts, next,
				e.red.Replace(result.err.Error()), c.id)
			unlock()
			if writeErr != nil {
				e.log.Error("queue retry", "job_id", c.id, "error", writeErr)
			}
		}
	}
	e.releaseActive(c.id)
	e.workers.Done()
	e.Wake()
}

// releaseActive is called with e.mu held.
func (e *Engine) releaseActive(id int64) {
	if a, ok := e.active[id]; ok {
		delete(e.active, id)
		e.sourceActive[a.sourceID]--
		e.globalActive--
		a.cancel()
	}
}

// pauseAllLocked pauses every unfinished job and cancels active requests.
// The caller holds e.mu.
func (e *Engine) pauseAllLocked(cause error) {
	e.diskFull = true
	var needed int64
	if _, err := fmt.Sscanf(cause.Error(), "not enough disk space: free up %d bytes to continue", &needed); err != nil {
		needed = 0
	}
	e.diskNeeded = needed
	message := e.red.Replace(cause.Error())
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET state='paused', error=?, finished_at=NULL
		WHERE state IN ('queued','downloading')`, message)
	unlock()
	if err != nil {
		e.log.Error("pause queue for disk", "error", err)
	}
	for _, a := range e.active {
		a.cancel()
	}
	if e.events != nil {
		e.events(Event{Kind: "disk_full", Message: message, Needed: needed})
	}
	e.Wake()
}

func (e *Engine) retryDelay(attempts int) time.Duration {
	if len(e.delays) == 0 {
		return 0
	}
	index := attempts - 1
	if index < 0 {
		index = 0
	}
	if index >= len(e.delays) {
		index = len(e.delays) - 1
	}
	return e.delays[index]
}

// emit sends a progress snapshot. Progress handlers must not call back into
// the engine synchronously.
func (e *Engine) emit(p Progress) {
	if e.progress != nil {
		e.progress(p)
	}
	if e.events != nil {
		e.events(Event{Kind: "progress", Progress: p})
	}
}

// emitState notifies listeners of a job state change.
func (e *Engine) emitState(jobID int64, state string) {
	if e.events != nil {
		e.events(Event{Kind: "state", JobID: jobID, State: state})
	}
}

// DiskFull reports whether the queue is paused for lack of disk space.
func (e *Engine) DiskFull() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.diskFull
}

// DiskFullNeeded returns the bytes the message asks the user to free.
func (e *Engine) DiskFullNeeded() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.diskNeeded
}

func (e *Engine) ensureDiskSpace(c *candidate) error {
	partSize := int64(0)
	info, err := e.root.Stat(rootPath(naming.PartPath(c.relativePath)))
	if err == nil {
		partSize = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	remaining := int64(0)
	if c.hasTotal && c.bytesTotal > partSize {
		remaining = c.bytesTotal - partSize
	}
	needed := uint64(remaining) + diskSpaceReserve
	free, err := e.freeSpace(e.dir)
	if err != nil {
		return err
	}
	if free < needed {
		return fmt.Errorf("%w: free up %d bytes to continue", ErrDiskFull, needed)
	}
	return nil
}

func (e *Engine) removePart(relative string) error {
	if relative == "" {
		return nil
	}
	err := e.root.Remove(rootPath(naming.PartPath(relative)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func rootPath(relative string) string { return filepath.FromSlash(relative) }

func nullInt(v int64, ok bool) any {
	if !ok {
		return nil
	}
	return v
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(v bool) any {
	if v {
		return 1
	}
	return 0
}
