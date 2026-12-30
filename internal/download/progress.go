package download

import "time"

// transferMeter throttles progress events to one per second and database
// progress writes to one per five seconds. Samples cover a five-second
// sliding window for the displayed speed.
type transferMeter struct {
	e        *Engine
	c        candidate
	total    int64
	hasTotal bool
	etag     string
	lastMod  string
	lastEmit time.Time
	lastSave time.Time
	samples  []meterSample
}

type meterSample struct {
	at    time.Time
	bytes int64
}

func newTransferMeter(e *Engine, c candidate, done, total int64, hasTotal bool, etag, lastModified string) *transferMeter {
	now := e.now()
	return &transferMeter{e: e, c: c, total: total, hasTotal: hasTotal,
		etag: etag, lastMod: lastModified, lastEmit: now, lastSave: now,
		samples: []meterSample{{at: now, bytes: done}}}
}

func (m *transferMeter) update(done int64, force bool) {
	now := m.e.now()
	cutoff := now.Add(-5 * time.Second)
	first := 0
	// Keep one sample before the cutoff so the speed average includes the
	// portion of the window before the first retained sample.
	for first+1 < len(m.samples) && m.samples[first+1].at.Before(cutoff) {
		first++
	}
	if first > 0 {
		m.samples = append([]meterSample(nil), m.samples[first:]...)
	}
	if !force && now.Sub(m.lastEmit) < time.Second {
		if now.Sub(m.lastSave) >= 5*time.Second {
			m.e.saveProgress(m.c, done, m.total, m.hasTotal, m.etag, m.lastMod)
			m.lastSave = now
		}
		return
	}
	if len(m.samples) == 0 || !m.samples[len(m.samples)-1].at.Equal(now) {
		m.samples = append(m.samples, meterSample{at: now, bytes: done})
	} else {
		m.samples[len(m.samples)-1].bytes = done
	}
	oldest := m.samples[0]
	speed := float64(0)
	if elapsed := now.Sub(oldest.at); elapsed > 0 {
		speed = float64(done-oldest.bytes) / elapsed.Seconds()
	}
	remaining := time.Duration(-1)
	if m.hasTotal && speed > 0 && done < m.total {
		remaining = time.Duration(float64(m.total-done) / speed * float64(time.Second))
	}
	m.e.emit(Progress{JobID: m.c.id, State: "downloading", BytesDone: done,
		BytesTotal: m.total, HasTotal: m.hasTotal, Speed: speed,
		Remaining: remaining, UpdatedAt: now})
	m.lastEmit = now
	if force || now.Sub(m.lastSave) >= 5*time.Second {
		m.e.saveProgress(m.c, done, m.total, m.hasTotal, m.etag, m.lastMod)
		m.lastSave = now
	}
}

func (m *transferMeter) finish(done int64) { m.update(done, true) }
