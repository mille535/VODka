# VODka code review, M1 to M3

Project: `/home/kirk/ai-stack/pi/work`, reviewed at commit `0f414f3`. Line numbers refer to that commit.

**What was covered**
- M3 (`0f414f3`) had a full review.
- M1 and M2 had one read-through, not a full review. Expect more bugs there.

**How sure this is**
- Every problem was reproduced on a copy of the code unless it says "from reading the code" or "not confirmed".
- Fixes marked **(tested)** were tried on a copy. All other fixes are recommendations that have not been run.

## Rules for the fixing agent

1. `SPEC.md` section 2 still applies. In particular, never weaken or delete a failing test to make it pass.
2. For each fix, first write a test that fails because of the bug, then fix the code.
3. Run `go vet ./...` and `go test ./...` after each group.
4. Update `PROGRESS.md` when a fix changes a recorded decision.
5. Do not decide the items in "Ask the user first" yourself.
6. Use only fake credentials in tests.

## Suggested order

1. Database: 5, 1, 16
2. Credentials: 3, 2, 4, 17, 18, 19
3. Refresh and network: 6, 10, 7, 20, 21
4. API: 8, 13, 22, 23
5. Parser: 9, 11, 12, 14, 15, 24, 25
6. The rest

Do 3 before 13, because 13 calls a function whose error messages leak the URL until 3 is done.

---

# Part 1: fix before merging M3

## 1. Database locked during a playlist download
- **Where:** `internal/library/m3u.go:49`
- **Problem:** `refreshM3U` opens its transaction before it reads the response body. SQLite allows one writer, so every other write fails for the whole download.
- **Seen:** `POST` and `PATCH /api/sources` return 400 and `DELETE` returns 500, all "database is locked". When two sources refresh together, the second returns 202, then ends with 0 items and `last_error` null (it succeeded in 14 of 362 runs).
- **Fix:**
  1. Download to a temp file first, then open the transaction and import from the file **(tested)**.
  2. Do fix 5, so every connection has the busy timeout.
  3. Make writers wait for each other inside the app, for example with one mutex in `store.DB` used by every write. Steps 1 and 2 are not enough: importing 60,000 items holds the lock for about 7 s, longer than the 5 s busy timeout.
- **Watch out:**
  - Do not read the playlist into memory (SPEC 4.2).
  - Put the temp file in the data folder, not the system temp folder, because it contains stream URLs with credentials. Delete it afterwards, and remove leftovers at startup.
  - Do not use `SetMaxOpenConns(1)`. Every request would then wait for the refresh.
  - This changes decision 7 in `PROGRESS.md`.

## 2. [security] Failed refresh shows username and password
- **Where:** `internal/library/library.go:390`
- **Problem:** Only the exact playlist URL is registered with the redactor. After a redirect, or when Go rewrites the URL (upper-case scheme, spaces, non-ASCII characters), the error text no longer matches.
- **Seen:** With `HTTP://panel/get.php?username=alice&password=hunter2` and the panel down, `last_error`, `GET /api/sources` and the log all show the password.
- **Fix (tested):** In `refreshM3U`, unwrap `*url.Error` and store only the inner error. Also register the username and password from `m3u.GetPhPCredentials(src.PlaylistURL)`.
- **Watch out:** Do not strip the URL from Xtream refresh errors. `TestFailedRefreshRedactsCredentialsFromURLErrors` requires `[redacted]` in that text.

## 3. [security] Error responses show username and password
- **Where:** `internal/library/library.go:197, 202, 205, 235, 317`, the Xtream add and test paths (`:151`, `:241`), and `internal/provider/xtream/client.go:67, 70, 75`
- **Problem:** These errors contain the raw URL, or the `player_api.php` request with the password, before the credentials are registered with the redactor.
- **Seen:** `POST /api/sources` with `ftp://h/get.php?username=alice&password=hunter2` returns that URL in the 400. After a restart, a `PATCH` that changes only `base_url` can return the saved password.
- **Fix:**
  1. Remove the URL from the validation messages **(tested for library.go)**. For `url.Parse` errors, unwrap `*url.Error`.
  2. Register the username and password at the top of `testXtream`, before the request **(tested)**.
  3. Do the same for the three messages in `client.go`.

## 4. [security] Credentials sent to redirect targets
- **Where:** `internal/library/m3u.go:33`, and `internal/provider/xtream/client.go:51`
- **Problem:** On a redirect, Go sends the original URL as the `Referer` header, so the other host receives the username and password.
- **Fix:** Set `CheckRedirect` to delete the `Referer` header and stop after 10 redirects. Use the same client setup for both.
- **Test:** Redirect from one `httptest` server to another, and check that the second gets no `Referer`.

## 5. Deleting a source leaves its items behind
- **Where:** `internal/store/store.go:33-42`
- **Problem:** The PRAGMAs run on one pooled connection only. Other connections have foreign keys off and no busy timeout, so a `DELETE` there does not cascade.
- **Seen:** `DELETE` returned 200 but items stayed in 170 of 255 runs with overlapping requests. The next source reuses the ID and shows the old items, including stream URLs with the old credentials.
- **Fix (tested):** Put the PRAGMAs in the DSN so every connection gets them:
  `path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"`
- **Test:** Hold several connections open at once and check `PRAGMA foreign_keys` and `PRAGMA busy_timeout` on each.

## 6. A silent host blocks a source until restart
- **Where:** `internal/library/m3u.go:33`, `internal/server/api.go:219`
- **Problem:** There is no header timeout or no-data timeout, and the refresh context is never cancelled.
- **Seen:** The source stays on `refreshing: true` and new refreshes return 409. A live-stream URL entered as a playlist never ends.
- **Fix:** Use the limits from SPEC 6.3: 15 s to connect, 30 s for headers, 60 s without data **(header and no-data timeouts tested)**. Also add a size limit, because the timeouts do not stop an endless body.
- **Watch out:**
  - Do not use `http.Client.Timeout`. It cuts off large playlists.
  - The no-data timeout shows up as "context canceled". Replace it with a clear message.
  - Make the timeouts adjustable so tests do not wait in real time (SPEC 11).

## 7. A deleted source's refresh fills the next source
- **Where:** `internal/library/library.go:340`, `internal/library/m3u.go:45`, `internal/server/api.go:219`
- **Problem:** `DeleteSource` does not stop a running refresh. SQLite reuses the ID, so the old refresh writes its items into the new source.
- **Seen:** Add a wrong URL, refresh, delete it while the host is slow, then add the right URL. The new source gets 409 on refresh and later shows the old provider's film.
- **Fix:** Give each refresh a cancel function and a done channel. `DeleteSource` cancels, waits until the refresh has ended, then deletes. Block new refreshes of that ID meanwhile.
- **Watch out:** Refusing the delete with 409 is not enough. With a silent host, the source could never be deleted.

## 8. Changing a playlist URL does nothing
- **Where:** `internal/server/api.go:156`, `internal/library/library.go:279`
- **Problem:** `PATCH` with `playlist_url` returns 200 but the field does not exist, so nothing is saved.
- **Fix:** Add `playlist_url` to the request and to `UpdateInput`. Validate it, save it and register it with the redactor. Accept it only for `m3u_url` sources.

## 9. Episodes from 1000 up and year-numbered seasons are not recognized
- **Where:** `internal/provider/m3u/parser.go:336`
- **Seen:** `One Piece S01E1085` becomes its own series. `Daily News S2024E12` on a plain URL becomes a film.
- **Fix (pattern checked on sample titles):**
  `(?i)\b(?:s(\d{1,4}) ?e(\d{1,4})|(\d{1,2})x(\d{1,4}))\b`
- **Watch out:** Keep the season in the `1x02` form at two digits. Otherwise `1920x1080` matches.

## 10. An error page counts as a successful refresh
- **Where:** `internal/library/m3u.go:237`
- **Seen:** On a new source, an HTML page, an empty body or `{"user_info":{"auth":0}}` with status 200 sets `last_refresh_at`, leaves `last_error` null and stores 0 items.
- **Fix:** Fail when the body contained neither `#EXTM3U` nor `#EXTINF`.
- **Watch out:**
  - Do not require `#EXTM3U` alone. Some playlists have no header.
  - `TestM3UEmptyRefreshKeepsLibrary` must still pass: a new source with only live entries is not an error.

## 11. URLs with a stray % are dropped silently
- **Where:** `internal/provider/m3u/parser.go:265-269`
- **Seen:** With `http://h/movie/alice/100%pass/1.mkv`, the entry is lost. If the password contains `%`, nothing is imported and the refresh still reports success.
- **Fix:** When `url.Parse` fails, replace each `%` not followed by two hex digits with `%25`, then parse again. Store the repaired URL. Log `Stats.InvalidURLs`.
- **Watch out:** Repair only the part after the host. `TestClassificationRules` requires `http://%zz` to stay unrecognized.

## 12. Category headers apply to one entry only
- **Where:** `internal/provider/m3u/parser.go:129`
- **Seen:** Two `#EXTGRP` lines, each followed by 50 films: 98 of 100 films have no category.
- **Fix:** Do not clear `p.extgrp` after each entry. Keep it until another `#EXTGRP` line (an empty one clears it) or a `group-title` replaces it.
- **Why:** Kodi's IPTV Simple client documents `#EXTGRP` this way. SPEC 4.2 does not say, so record it in `PROGRESS.md`.

## 13. Testing a source reports success for bad input
- **Where:** `internal/library/library.go:228`, `internal/server/api.go:141`
- **Seen:** An empty or invalid playlist URL returns 200, and so does `m3u_file`, which cannot be added. An `xtream` test with wrong credentials also returns 200 if the request contains a `playlist_url`.
- **Fix:** Choose the path by `kind`, not by whether `playlist_url` is set. Run `validatePlaylistURL` for `m3u_url`. Reject `m3u_file` (decision 18).
- **Watch out:** A valid plain playlist URL must still return 200 without being fetched (decision 21).

## 14. Episodes without a show name are merged
- **Where:** `internal/provider/m3u/parser.go:312`
- **Seen:** `S01E01` and `1x05 Pilot` from different shows land in one series with an empty name.
- **Fix:** When the show name is empty, use the show name from `tvg-name`, and if that is empty too, the full title.
- **Watch out:** A comment in `TestEpisodeMarkers` says the show name is empty here. The test does not check it, so only the comment needs updating.

## 15. Mangled film titles
- **Where:** `internal/provider/m3u/parser.go:192, 208-212`
- **Seen:** `group-title="Movies "4K"",Good Movie (2020)` is stored as `4K"",Good Movie`. `#EXTINF: -1,Good Movie` is stored as `-1,Good Movie`.
- **Fix:** Skip spaces before the duration. When an attribute cannot be parsed, start the title after the first comma that follows the last quote, or after the first comma if there is none after the last quote.

---

# Part 2: other bugs

## 16. A completed refresh can be reported as failed (rare)
- **Where:** `internal/library/m3u.go:253`, same in `internal/library/library.go:451`
- **Problem:** `last_refresh_at` is written after the commit, outside the transaction.
- **Fix (tested for M3U):** Do that update inside the transaction, before the commit.

## 17. [security] Any website can use the API
- **Where:** `internal/server/server.go:34-60`
- **Problem:** SPEC section 10 requires `Host` and `Origin` checks. Neither exists, `VODKA_ALLOWED_HOSTS` is never used, and no milestone lists this work.
- **Seen:** A `PATCH` of `base_url` sent with `Host: evil.example` made VODka send the saved username and password to another server. A web page can do this with DNS rebinding. A `POST` with a foreign `Origin` also added a source.
- **Fix:**
  - Allow a `Host` that is `localhost`, an IP address, the listen host or listed in `VODKA_ALLOWED_HOSTS`. Reject others with 403.
  - Reject state-changing requests with a foreign `Origin`. Go's `http.CrossOriginProtection` does this, but it does not replace the `Host` check.
- **Watch out:** Compare host names without the port. The API tests run on random ports.

## 18. [security] The log redactor misses error values
- **Where:** `internal/redact/redact.go:78-80, 96-108`
- **Seen:** `log.Error("x", "error", err)` prints the password when `err` is an error value. Only strings are redacted. `log.With("url", ...)` is not redacted either.
- **Fix:** Redact error and other non-string values by their text, and redact the attributes in `WithAttrs`.

## 19. [security] A pasted link in base_url exposes the password
- **Where:** `internal/library/library.go:159` and `UpdateSource`
- **Seen:** With `http://panel/get.php?username=alice&password=hunter2` as `base_url`, the source is added and `GET /api/sources` returns that full link.
- **Fix:** Store the result of `xtream.NormalizeBase`, not the raw input. Also remove any `user:pass@` part.

## 20. Large Xtream libraries never import
- **Where:** `internal/provider/xtream/client.go:28, 549`
- **Seen:** 200,000 realistic movies are 69.8 MB. The 64 MB limit cuts the response and the refresh fails with "unexpected end of JSON input". 100,000 movies worked. The project's goal is 200,000 items.
- **Fix:** Decode the list as a stream instead of reading it all first, or raise the limit. Give a clear error when the limit is reached.

## 21. Slow Xtream panels time out
- **Where:** `internal/provider/xtream/client.go:51`
- **Seen:** A list that was still arriving failed after 30 s, because the limit covers the whole response.
- **Fix:** Use a header timeout and a no-data timeout, as in 6. Allow more time for headers, since panels may build the whole list before answering.

## 22. Account limits are not updated
- **Where:** `internal/library/library.go:316-335`
- **Seen:** After a `PATCH` to an account that allows 1 connection, `provider_max_connections` stayed at 3 and `max_parallel: 3` was accepted. The expiry date also stayed old, even after a refresh.
- **Fix:** Save the account data that `testXtream` returns, then limit `max_parallel` to it. Update it on every refresh too.

## 23. A failed Xtream check blocks a working playlist
- **Where:** `internal/library/library.go:235-238`
- **Seen:** If the host has `get.php` but no `player_api.php`, the source test returns 400, although adding and refreshing works.
- **Fix:** Return an error only for `xtream.ErrNotAuthenticated`. For other failures, return success without a suggestion.
- **Watch out:** Wrong credentials must still return an error (decision 21 and two tests).

## 24. Films named like "4x4" become episodes
- **Where:** `internal/provider/m3u/parser.go:284`
- **Seen:** `4x4 (2019)` and `10x10 (2018)` on plain URLs become episodes.
- **Fix:** In rule 4, accept the `1x02` form only when there is text before it.

## 25. Shows in Windows-1251 playlists merge
- **Where:** `internal/provider/m3u/parser.go:431-445` (`NormalizeShow`)
- **Seen:** Six Russian shows became four series, because all undecodable bytes turn into the same character.
- **Fix:** Read with `utf8.DecodeRuneInString` and copy undecodable bytes unchanged. Removing `strings.ToLower` alone is not enough.

## 26. Series dates, years and posters are probably missing (not confirmed)
- **Where:** `internal/provider/xtream/client.go:279-288, 397-401`
- **Problem:** The client reads `added` and `year` for series, and `poster_url` for series details. Two public client libraries use `last_modified`, `releaseDate` and `cover` instead. The fake provider uses the same names as the client, so tests cannot show this.
- **Fix:** Accept both sets of names, and add the real ones to the fake provider. Ask the user to check against their own panel.

## 27. The database is opened before the lock check
- **Where:** `cmd/vodka/main.go:44-53`
- **Seen:** A second copy created the database before it stopped with "another vodka instance". With a future migration, it would change a database that is in use.
- **Fix:** Take the lock before `store.Open`. Create the data folder (`0700`) first.

## 28. M3U series have no year
- **Where:** `internal/library/m3u.go:194-196`
- **Seen:** `The Office (2005) S01E01` creates the series `The Office (2005)` with an empty year, so the M4 year filter will miss it.
- **Fix:** Fill in `items.year`. Keep the year in the title and key, so shows with the same name stay separate.

---

# Part 3: before later milestones

- **29. Refresh counts (M4).** Decision 22 cannot work: the 202 response is sent before the refresh runs, and skipped entries are not stored. Save the counts per source.
- **30. Slow deletes (M5).** Deleting 20,000 items took 0.1 s with no jobs and 15 s with 10,000 finished jobs. Add migration 2: `CREATE INDEX jobs_item ON jobs (item_id)`. `TestOpenCreatesSchema` and `TestMigrateIdempotent` expect schema version 1. Changing that to 2 is part of adding a migration, not weakening a test.
- **31. Connection limit for M3U (M5, from reading the code).** M3U sources never store the provider's connection limit, so `max_parallel` has no upper bound.

# Part 4: small things

- **32.** `DELETE /api/sources/9999` returns 200 instead of 404 (`library.go:351`).
- **33.** `decodeJSON` has no size limit (`api.go:254`, from reading the code). Use `http.MaxBytesReader`.
- **34.** The `stored` count in the refresh log counts entries, not rows (`m3u.go:160, 179`).
- **35.** `Christmas Special (2019)` and `Christmas Special (2020)`, without episode markers, merge into one series (`parser.go:324-326`).
- **36. Tests that cannot fail.** The tests still passed after each of these was removed or broken. Add tests that catch them:
  - byte order mark handling
  - the `/live/` rule
  - the live and unrecognized counters
  - rollback when a download fails partway
  - the HTTP status check in `refreshM3U`
  - registering the playlist URL with the redactor at refresh

---

# Ask the user first

- **A. Item keys (`parser.go:415-426`, SPEC 4.3, decision 15).** Files with the same name in different `/movie/` or `/series/` folders overwrite each other: three films became one row. Suggested rule: use the last path segment only for `/movie/user/pass/file` URLs, otherwise the SHA-256 of the URL. This changes the spec.
- **B. No login yet (decision 2).** With `VODKA_PASSWORD` set, VODka listens on the network but never asks for the password. Either build the login now, or refuse network addresses until it exists. The second option conflicts with `TestNonLoopbackAllowedWithPassword`.
