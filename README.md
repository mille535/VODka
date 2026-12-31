# VODka

VODka connects to your own IPTV subscription (Xtream Codes panels or
M3U/M3U8 playlists), shows the movies and series in a fast table you can
search, sort and filter, and downloads selected items through a persistent
queue that survives restarts and produces file names Jellyfin and Plex
recognize.

It is one static executable. It runs a small web server on your machine
and serves the interface to your browser; it can also run headless on a
server or in a container.

Out of scope by design: live TV, catch-up, EPG, DRM, transcoding, user
accounts, automatic updates.

## Install

**Download a release.** Each version tag builds two executables:

| File | Platform |
|---|---|
| `vodka-linux-amd64` | Linux, amd64 |
| `vodka-windows-amd64.exe` | Windows, amd64 |

No installation step: put the file anywhere and run it.

**Build from source.** Go 1.27 or newer, no cgo needed:

```sh
CGO_ENABLED=0 go build -o vodka ./cmd/vodka
```

**Container.** See [Run in a container](#run-in-a-container) below.

## First run

Start the executable:

```sh
./vodka            # Linux
vodka.exe          # Windows
```

It listens on `http://127.0.0.1:8787` and opens your browser (set
`VODKA_OPEN_BROWSER=false` to suppress this). Only the first copy may run:
a second copy against the same data folder exits with a clear message.

### Add a source

Open **Sources** and add one:

- **Xtream Codes** — enter the server URL (with or without a trailing
  slash or path, the port is kept), username and password. VODka tests
  the details against the panel before saving and shows the account
  status, expiry date, connection limit and current connections. A wrong
  password or an expired account is rejected with a clear message.
- **M3U/M3U8 playlist** — enter a playlist URL. The playlist is read as
  a stream, so playlists over 100 MB are fine. If the URL is a
  provider `get.php` URL whose credentials also work on the Xtream API,
  VODka suggests adding the source as Xtream instead, because Xtream
  provides ratings, dates and series structure that M3U lacks. You can
  still keep the M3U source.

After adding, press **Refresh**. Live
entries and unrecognized entries are skipped and counted; movies, series
and episodes are imported. Refreshes never delete anything: items that
disappear from the panel are marked unavailable and hidden by default.

### Browse and download

The **Movies** and **Series** views search (all words must match),
filter by source, category, year, rating, added date, file type and
download status, and sort by title, year, rating or date added — all in
the server, so a library of 200,000 items stays fast. Filters, sort and
page live in the URL, so reload and back work.

Tick items (Shift-click selects a range) and press **Queue selected**,
or use "select all N matching" with its confirmation. In a series you
can queue a single episode, a season or the whole series; episodes load
on demand and are cached for 24 hours.

The **Queue** view shows live progress (percentage, speed, time left),
per-job actions (pause, resume, cancel, retry, remove, move) and global
actions (pause all, resume all, clear completed). Cancelling deletes the
`.part` file; removing a completed job never deletes the finished file.
Downloads resume where the server allows it, even after a crash.

## Configuration

Priority, highest first: command-line flag, environment variable, value
saved in Settings, default.

| Flag | Environment variable | Default | Meaning |
|---|---|---|---|
| `-listen` | `VODKA_LISTEN` | `127.0.0.1:8787` | Address to listen on |
| `-data-dir` | `VODKA_DATA_DIR` | see below | Database and app data |
| `-download-dir` | `VODKA_DOWNLOAD_DIR` | `vodka` inside your Downloads folder | Finished downloads |
| | `VODKA_PASSWORD` or `VODKA_PASSWORD_FILE` | none | Required for any non-loopback listen address |
| | `VODKA_ALLOWED_HOSTS` | none | Comma-separated extra Host values accepted |
| | `VODKA_OPEN_BROWSER` | `true` on a desktop | Open the browser at startup |
| | `VODKA_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

There is no password flag on purpose: a flag would be visible in the
process list. Use the environment variable, or a file it points at.

The **Settings** view stores the naming templates (with a live preview),
the playful-messages switch, the global download limit and the download
folder.

## Where data is kept

- **Data directory** (database, settings, lock file):
  - Linux: `$XDG_DATA_HOME/vodka`, normally `~/.local/share/vodka`
  - Windows: `%LOCALAPPDATA%\vodka`
- **Download directory**: the `vodka` folder inside your Downloads
  folder, unless you change it in Settings or with
  `VODKA_DOWNLOAD_DIR`.

The database is a single SQLite file (`vodka.db`, WAL mode). Stop a run
with Ctrl+C or SIGTERM: VODka stops taking jobs, closes files cleanly,
saves progress and exits within 10 seconds.

### Credential storage, plainly

**Your IPTV username and password are stored unencrypted in the
database.** Anyone who can read that file can read your credentials.
Protections in place:

- Downloaded folders/files use `0777`/`0666` so the system umask decides and media servers running as another user can read them. The data folder is created `0700` and the database `0600`, so
  only your user can read them. On Windows VODka relies on your user
  profile's permissions.
- Every log line, stored error and API error passes through a redactor
  that removes known usernames, passwords and playlist URLs in raw and
  URL-escaped form, because Xtream credentials travel inside URLs and Go
  HTTP errors include URLs.
- No API response ever contains a password, playlist URL or stream URL;
  a saved password is shown only as `password_set: true`.

Keep the data folder private, back it up only where you trust it, and
delete it when you are done with a subscription.

## Network exposure and security

- VODka listens on `127.0.0.1` by default and **refuses to start on any
  other address unless an access password is set**. There is no login
  page: if you expose VODka beyond the local machine, secure the port
  with your host firewall or a container boundary, and set
  `VODKA_PASSWORD` (or `VODKA_PASSWORD_FILE`).
- The Host header is checked against the listen address and
  `VODKA_ALLOWED_HOSTS`, and state-changing requests must carry a
  matching Origin, to stop DNS rebinding and cross-site requests.
- The interface sends a Content-Security-Policy allowing only the
  application's own files and loads nothing from a CDN; it works with no
  internet access. Provider text is inserted with `textContent` only.
- Poster images load lazily through a server-side proxy that fetches
  only the stored URL, only JPEG/PNG/WebP, up to 5 MB, so the provider's
  address never reaches the browser.
- Downloaded file names are sanitised and confined to the download
  folder; provider text cannot escape it.

## Run in a container

The `Containerfile` produces a small non-root image. It listens on
`0.0.0.0:8787` *inside* the container, so it requires an access password
and will refuse to start without one. **The password is never asked
for and protects nothing**: whoever can reach the port has full
control. Publish the port only on `127.0.0.1` (see below).

```sh
podman build -t vodka .

podman volume create vodka-data
podman volume create vodka-downloads

podman run -d --name vodka \
  -p 127.0.0.1:8787:8787 \
  -e VODKA_PASSWORD_FILE=/run/secrets/vodka_password \
  -v vodka-data:/data \
  -v vodka-downloads:/downloads \
  localhost/vodka
```

Then open `http://127.0.0.1:8787`. `/data` holds the database,
`/downloads` the finished files; both are declared volumes, so they
survive container recreation. Named volumes are the recommended way to
use the image with rootless Podman: they inherit the image's ownership
and the container runs as the non-root user `vodka` (uid 1000). If you
bind-mount host folders instead, make sure the container user can write
them (for example `podman run --userns=keep-id` with a host uid of
1000, or match the folder's ownership to uid 1000).

To pass the password by file, create a secrets directory:

```sh
mkdir -p ~/vodka-secret
printf '%s' 'your-password' > ~/vodka-secret/vodka_password
chmod 600 ~/vodka-secret/vodka_password

podman run -d --name vodka -p 127.0.0.1:8787:8787 \
  -v ~/vodka-secret:/run/secrets:ro,Z \
  -e VODKA_PASSWORD_FILE=/run/secrets/vodka_password \
  -v vodka-data:/data -v vodka-downloads:/downloads \
  localhost/vodka
```

## Manual testing without a provider

`cmd/fakeprovider` serves a generated panel with 200,000 movies and
5,000 series plus download endpoints that imitate ranges, drops,
stalls and errors:

```sh
go run ./cmd/fakeprovider
```

It prints fake credentials to add as a source. Before trying VODka
against your real provider, work through `CHECKLIST.md`.

## Development

```sh
go vet ./...
go test ./...          # includes the web logic tests, run via node
CGO_ENABLED=0 go build ./cmd/vodka
```

The only third-party dependency is `modernc.org/sqlite` (pure Go, so
`CGO_ENABLED=0` cross-compiling works). `PROGRESS.md` records what is
built, what is next and every decision made.
