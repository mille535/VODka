# VODka manual checklist

Work through this against your **real** provider before relying on
VODka. Everything here needs a human and a browser; the automated tests
use the fake provider only (never real credentials in tests).

Preparations: a working IPTV subscription, its Xtream Codes details
(server URL, username, password) and/or an M3U playlist URL, and about
an hour. Use a download folder you are willing to fill up.

## 1. First start

- [ ] Start VODka; the browser opens at `http://127.0.0.1:8787`.
- [ ] A second copy started against the same data folder exits with a
      clear "already running" message.
- [ ] Ctrl+C (or SIGTERM) stops it cleanly within 10 seconds; restarting
      immediately works.

## 2. Adding sources

- [ ] Add your Xtream source with correct details: it is accepted, and
      the account status, expiry date, `max_connections` and current
      connections are shown.
- [ ] Add it again with a wrong password: rejected with a clear message,
      nothing saved.
- [ ] If your panel's URL works as `/get.php?username=...&password=...`,
      adding it as M3U suggests switching to Xtream; the suggestion
      appears and the M3U option still works.
- [ ] Add an M3U playlist URL: it is accepted; the playlist URL never
      appears in the source list.

## 3. Refreshing the library

- [ ] Refresh the Xtream source: it completes and the counts (movies,
      series, episodes, live skipped, unrecognized skipped) are shown.
- [ ] Refresh again: item IDs stay stable (a queued item still points at
      the same row), and nothing is duplicated.
- [ ] Remove or rename an item on the panel side, then refresh: the item
      is marked unavailable and hidden by default, not deleted
      (`include_unavailable=1` shows it).
- [ ] Point a source at a dead URL and refresh: the error is shown and
      the existing library is unchanged.
- [ ] Refresh a large source (tens of thousands of items): the import
      finishes and the table stays responsive.

## 4. Browsing

- [ ] Search a word, then two words: results contain every word, case
      and accent differences ignored; typing waits a moment before
      searching.
- [ ] Filter by source, category (with its search box), year range,
      minimum rating, added window, file type and download status, alone
      and combined; the match count updates.
- [ ] Sort by title, year, rating and date added, ascending and
      descending; items without a value go last in both directions;
      paging through several pages shows every item exactly once.
- [ ] Titles starting with "The", "A" or "An" sort under their next
      word.
- [ ] Reload the page and press browser Back: filters, sort and page are
      restored from the URL.
- [ ] Turn posters on: images load lazily through the server; turn them
      off again: no image requests.

## 5. Episodes

- [ ] Open a series: seasons and episodes appear; reopening it does not
      refetch (cache), and "reload" refetches.
- [ ] Queue one episode, then a whole season, then the whole series:
      each lands in the queue once; queueing the same item again reports
      "already queued".

## 6. Queueing and downloading

- [ ] Select a few movies and queue them; the confirmation shows the
      right count. "Select all N matching" asks before queueing N items.
- [ ] Selection survives changing pages and clears when filters change;
      Shift-click selects a range.
- [ ] A download starts: progress shows percentage, speed and time left
      and updates about once a second.
- [ ] With two sources both having downloads, one download runs per
      source by default; raise the per-source setting and watch it stay
      at or below the panel's connection limit.
- [ ] Pause, resume, cancel, retry, remove, move to top/up/down on one
      job and on several; pause all, resume all and clear completed.
      Cancelling deletes the `.part` file; removing a completed job
      keeps the finished file.
- [ ] A re-download of an already-downloaded item requires the explicit
      "download again" action.

## 7. Resilience

- [ ] Kill the process (or pull the cable / stop the panel's server)
      mid-download; restart: the job resumes from the `.part` file and
      the finished file is complete (compare size or hash with a
      download from another client if you can).
- [ ] Restart while jobs are queued: the queue is exactly as you left
      it, and downloading continues.
- [ ] If your panel rate-limits or drops connections, the job retries
      with growing waits and ends in a clear error only after the
      retries are used up. (You may need to provoke this; otherwise mark
      as untested.)

## 8. File names

- [ ] Movies land in `Movies/{title} ({year})/{title} ({year}).{ext}`
      and series in `TV/{show}/Season NN/{show} - SxxExx - {title}.{ext}`.
- [ ] Items without a year or episode title have no empty brackets or
      dangling dashes.
- [ ] Point Jellyfin/Plex (or their scan) at the download folder: the
      library recognises the items.
- [ ] Edit a naming template in Settings with the live preview, queue a
      new item and confirm the new template is used; invalid templates
      are rejected.

## 9. Settings and messages

- [ ] Change the global download limit and the download folder; new
      jobs follow.
- [ ] Turn playful messages off: headlines disappear everywhere and only
      the plain explanations remain; turn them back on.
- [ ] Failed jobs, login problems and expired accounts show only the
      plain explanation, never a joke.

## 10. Credentials and security

- [ ] Check the data folder: on Linux `ls -ld` shows `drwx------` for
      the folder and `-rw-------` for `vodka.db`. Remember the
      credentials are stored **unencrypted** inside it.
- [ ] Grep the log output for your password and username: neither
      appears, even after a failed request.
- [ ] In the browser's developer tools, no API response contains a
      password, playlist URL or stream URL.
- [ ] With `VODKA_PASSWORD` unset, starting on `0.0.0.0` is refused.
      With it set, the port is protected by your firewall or container
      boundary (there is no login page).

## 11. Container (if you use it)

- [ ] `podman build -t vodka .` succeeds.
- [ ] `podman run` without a password refuses to start with a clear
      message.
- [ ] With `VODKA_PASSWORD_FILE` set and named volumes for `/data` and
      `/downloads`, the app starts, the UI loads and downloads land in
      the volume.
- [ ] Recreate the container: the library and queue are still there.

## 12. Scale (optional)

- [ ] With a large library, `/api/items` searches and pages feel
      instant; the 200,000-item performance test in
      `internal/server/items_perf_test.go` passes on your machine
      (`go test ./internal/server` without `-short`).
