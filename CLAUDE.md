# CLAUDE.md

ClipVault records Google Nest cameras on events and serves the clips on a web page, as one self-contained Go binary. `README.md` is the user documentation and has the full settings table.

## Commands

```bash
make deps                  # once: templ CLI, npm packages, go mod tidy
make generate              # after editing .templ files, Tailwind classes or web/input.css
make                       # generate + build bin/clipvault with ffmpeg packed in
make slim                  # same without ffmpeg (uses the one on PATH)
make docker                # build the clipvault image locally; nothing is pushed
make test                  # go test ./...
go vet ./... && gofmt -l cmd internal

go test ./internal/purge                              # one package
go test ./internal/recorder -run 'TestRTSPCamera$' -v # one test
```

- `go run ./cmd/clipvault` runs the server at http://localhost:8090. With no `CLIPVAULT_NEST_*` settings it only shows existing clips. For a local try-out, point `CLIPVAULT_RECORDINGS_DIR` and `CLIPVAULT_DATA_DIR` at scratch folders and set `CLIPVAULT_AUTH=off`. `CLIPVAULT_DEBUG=1` turns on debug logs.
- Nothing loads `.env` automatically: `set -a; . ./.env; set +a`.
- Tests that need ffmpeg, ffprobe or libx264 **skip** when they are missing. Check for skips with `-v` before trusting a pass in `recorder`, `rtpmedia` or `vision`.
- `internal/recorder` and `internal/rtpmedia` tests take 10 to 30 seconds: they stream in real time against fake Google and camera servers. No real account is needed.

## Rules that are easy to break

- **No cgo.** Builds use `CGO_ENABLED=0`; SQLite, WebRTC and the ONNX engine are all pure Go. Don't add a dependency that needs a C compiler.
- **Generated files are committed**: `*_templ.go` and `internal/web/assets/css/app.css`. Never edit them by hand; run `make generate` and commit the result with its source. The Dockerfile relies on them. Keep the templ CLI version in the Makefile equal to the one in `go.mod`. Tailwind scans the whole repo, not just the views, so ordinary words in other files can add a few unused classes to `app.css`; that is harmless.
- **Large binaries are committed**: `internal/ffmpeg/ffmpeg.gz` and `internal/vision/models/*.onnx`. `make FFMPEG=...` overwrites the first; don't commit that by accident. `ffmpeg.gz` is only compiled in with `-tags bundle`.
- **`ffmpeg.gz` is for one architecture**, and `make` keeps an existing one. Delete it before building for another.
- **Never delete or forget clips while the drive is away.** An unplugged drive looks like an empty folder. Call `library.Folder.Check` (the `.clipvault` marker) before acting on missing files.
- **Clip deletion goes through `internal/purge`**, which protects kept clips and files outside the recordings folder. Automatic deletion also has a minimum age; `Purger.Delete`, for the clip someone picked, does not.
- **Two storage modes.** `CLIPVAULT_STORAGE=files` or `database`, and both kinds of clip can exist at once. `Clip.Blob != 0` means the video is in SQLite and `Clip.Path` is a key, not a file. Handle and test both.
- **Every route needs a sign-in** unless listed in `open()` in `internal/web/auth.go`. Wrap routes that delete, keep or manage something in `s.admin(...)`, and hide their buttons from other users. Requests that change something must be same-origin; the purge webhook is the exception and checks its own token.
- **Secrets come from the environment, not flags** (flags show in the process list). The database holds the password hashes, faces and possibly the Google sign-in, so it stays mode 0600.

## How it fits together

`cmd/clipvault/main.go` maps subcommands to functions and wires everything up in `run`. `keeper.go` has the size limit and health checks; `vault.go` has import, export and backup.

```
Nest event (nest) → recorder → rtpmedia → mp4 → clip file
   files mode:    scanner (fsnotify + rescan) → store
   database mode: incoming/ → vault → store
store → events.Broker → web (SSE to browsers), vision.Worker, size limit
```

| Package | Job |
|---|---|
| `nest` | Google SDM API, Pub/Sub events, WebRTC and RTSP streams |
| `ghome` | copies the clips Google recorded, through the unofficial interface of the Google Home app; off without a sign-in |
| `recorder`, `rtpmedia`, `mp4` | event → stream → fragmented MP4 |
| `scanner` | index the recordings folder; camera and time are parsed from the path |
| `store` | all SQL: clips, tracks and faces, blobs, settings |
| `vault` | move clips into and out of the database |
| `vision`, `vision/detect`, `nn` | detection and tracking on a pure Go ONNX engine that supports only the operations its two models use; `motion.go` finds other movement by comparing pictures. Raise `vision.Version` when clips already searched should be searched again |
| `web`, `web/views` | HTTP handlers, templ views, Datastar |
| `schedule` | when old clips are deleted: the plan is one row in `settings`, set on the Schedule page and carried out by `keeper.go` |
| `purge`, `library`, `health`, `alert`, `auth` | deletion, drive check, problem reports, notifications, users and sign-in |

- **Vision runs as a child process**: the worker starts this same binary as `clipvault analyze <clip>` at low priority. `analyze` must print only JSON on stdout.
- **Live updates**: after changing the library, publish an `events.Event`. `web` turns it into Datastar patches. Subscribers that fall behind get a `Refresh`.
- **Pre-roll** (`recorder/preroll.go`): with `CLIPVAULT_PREROLL` set, a camera's stream stays open and its last seconds stay in memory. A clip is a `tap` on that `feed`; without one it opens a stream of its own. A feed is extended, or replaced by one opened alongside it, before Google ends the session.
- **Recording on events is off by default**: the *Record events* switch is a row in `settings` (`recorder.Setting`), and `Recorder.SetRecording` applies it at once. While off, events are still heard (for the camera health check) and live view works; clips come from `ghome`.
- **Live view** is WebRTC between the browser and Google: `app.js` makes the offer, `web/live.go` → `recorder/live.go` → `nest/live.go` pass it on. No video goes through the server. The offer must list audio, video, data channel, in that order.
- **Clips are known by their full path**, so `docker-compose.yml` mounts the recordings at the same path inside the container. Another path would forget keep marks and what was found.
- **Never run two servers on one Pub/Sub subscription**, not even to try something: each event reaches only one of them, so the real one misses recordings. Leave `CLIPVAULT_NEST_*` unset, or use the fake Google in `recorder_test.go`.
- **Schema changes** happen at `store.Open` and must work on existing databases: `CREATE ... IF NOT EXISTS`, or add the column in `migrateSeen`. A new clip column also goes in `clipCols` and `scanClip`.
- **`nn` has two code paths**: AVX2 assembly (`fast_amd64.s`), used when `fast` is true, and plain Go for other processors. `fast_other.go` only holds stubs. Keep the results of both the same.

- **Clips without movement are hidden** by the default filter, `store.Everything`. Use `store.All` when every clip counts, as for camera health.
- **New clips**: `store/watched.go` has a line for each clip a user has watched; no line means new. The player reports it once the video plays. `views.Card` is a clip plus what depends on the user; make it with `Server.cards`.
- **Clip layouts** are only styles: `ClipCard` is the same in each, and `data-layout` on `#clips` (from a cookie) picks one in `web/input.css`. Colours are variables there, light and dark (`data-theme` on `<html>`, from a cookie, dark by default); don't use fixed greys in views.

## Conventions

- Standard library first: `net/http` routing, `log/slog`, `flag`, `database/sql`. Wrap errors with `%w`.
- Comments and user-facing text are short, plain sentences that say why or what to do next.
- A new setting goes in `internal/config/config.go`, the README table and, if people should see it in their `.env`, `TEMPLATE` in `scripts/make-env.py`.
