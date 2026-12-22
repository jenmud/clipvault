# ClipVault

Records Google Nest cameras when they see something, and shows the clips on a fast, modern web page. One file to install, with the web page, the detection models and ffmpeg inside. No Home Assistant needed.

- **Records by itself**: Google sends the event (person, motion, doorbell), ClipVault opens the camera's live stream and saves an MP4 to your own disk
- **Sees who and what is there**: it finds people, faces, vehicles and animals in every clip and follows them through it, on your own machine
- Clips grouped by camera, **newest first**, with thumbnails, durations and a quick filter bar
- **Live**: new recordings slide in without a reload (Datastar server-sent events)
- **Live view** of each camera, with sound
- Full-screen player with older/newer stepping (`[` / `]`, `Esc` to close) and download
- SQLite index kept in sync by a file watcher (fsnotify), plus a periodic re-scan
- **Tells you when it stops working**: a push message if Google signs it out, a camera goes quiet, the drive is unplugged or the disk fills up
- **Keep** a clip and nothing deletes it; an optional size limit deletes the oldest of the rest
- **Users and passwords** on everything, videos included
- **Purge webhook** (`POST /api/webhooks/purge`) to delete clips older than two weeks, called from Gorun

Stack: Go · [Pion](https://github.com/pion/webrtc) for WebRTC · our own pure Go engine for the detection models · SQLite (pure Go) · [templ](https://templ.guide) · [Datastar](https://data-star.dev) · Tailwind CSS v4

## Quick start

To build it you need Go 1.24+, Node, make, curl, tar and xz. There is no cgo: no C or C++ compiler and no system libraries.

```bash
make deps        # templ CLI, Tailwind (npm) and go.sum
make             # templ + CSS + detection models (36 MB) and ffmpeg (130 MB), once + build
$EDITOR .env      # your settings, one NAME=value per line: see "Configuration"
set -a; . ./.env; set +a
./bin/clipvault password  # creates the user "admin"; at least 10 characters
./bin/clipvault           # http://localhost:8090
```

### One file

`bin/clipvault` (about 110 MB) is all you need to copy to the server. At its first start it unpacks ffmpeg into `bin/` in the data folder, so that folder mustn't be on a disk mounted `noexec`. ffmpeg makes thumbnails, reads durations and turns the cameras' Opus sound into AAC, which plays everywhere.

- Packaged for Linux on x86-64 and arm64, with glibc (so not Alpine).
- `make FFMPEG=/path/to/ffmpeg` packs your own ffmpeg instead. It must run on the server, so use a static build.
- `make slim` leaves ffmpeg out and uses the one on the PATH. Without any, clips are still saved. `CLIPVAULT_FFMPEG` always wins.
- The packed build is the LGPL one from [BtbN/FFmpeg-Builds](https://github.com/BtbN/FFmpeg-Builds), at a fixed, checked version. If you hand the program to others, the LGPL applies to that part: include its licence and say where its source is.

## Signing in

Everyone signs in with a name and password of their own, for the page and every video, picture and face behind it. An **admin** can also delete and keep clips and manage users; other users watch clips and live video.

`clipvault password` creates the first admin, called `admin`. After that, admins add and remove people under **Users** at the top of the page, and give someone a new password there. Anyone can change their own. The same from the command line, run as the same user and with the same settings as the server:

```bash
./bin/clipvault user list
./bin/clipvault user add NAME          # or: user add -admin NAME
./bin/clipvault user remove NAME       # signs them out at once
./bin/clipvault password NAME          # a new password; without a name, for "admin"
```

- The single password of earlier versions becomes the user `admin`; browsers that were signed in stay so.
- Removing someone, or changing their password, signs them out everywhere. The last admin can't be removed.
- A sign-in lasts 30 days from the last visit. After five wrong tries an address has to wait a minute.
- `CLIPVAULT_AUTH=off` turns signing in off, for use behind a proxy that has its own sign-in.
- The purge webhook has its own token and needs no password.
- To reach it from outside your home, use a VPN such as Tailscale, the [Cloudflare tunnel](#docker-and-cloudflare) below, or another proxy with HTTPS. Over plain HTTP the password can be read on the way.

## Alerts

Set at least one of these, then check it with `clipvault testalert`:

- `CLIPVAULT_NTFY_URL`: push messages to your phone with the [ntfy](https://ntfy.sh) app. Choose a long random topic such as `https://ntfy.sh/clipvault-x7Kq29fLm4`: on ntfy.sh anyone who knows the topic can read it.
- `CLIPVAULT_ALERT_WEBHOOK`: a JSON `POST` with `app`, `event` (`problem`, `reminder`, `fixed` or `test`), `title` and `text`.

You get one message when something breaks, a reminder each day it stays broken, and one when it's fixed. Problems also show at the top of the page.

| Alert | When |
|---|---|
| Signed out of Google, or can't reach it | at once / after 10 minutes |
| A camera isn't recording | its recordings keep failing |
| A camera has gone quiet | nothing from it for `CLIPVAULT_QUIET_ALERT`. Google doesn't report cameras that go offline, so silence is the only clue |
| Can't reach the recordings | the drive is unplugged or the folder is gone |
| The disk is nearly full | less than `CLIPVAULT_MIN_FREE` left |

ClipVault can't tell you that it, or the whole server, is down. For that, put a check-in address from a service such as [healthchecks.io](https://healthchecks.io) in `CLIPVAULT_HEARTBEAT_URL`; that service warns you when the check-ins stop.

## Keeping clips and disk space

- The bookmark button in the player (or `k`) **keeps** a clip. No purge or limit deletes it until you unmark it. The *Kept* filter lists them.
- The bin button in the player deletes a clip for good, however new it is, after asking once more. Unmark a kept clip first.
- `CLIPVAULT_MAX_SIZE=200GB` deletes the oldest clips that aren't kept whenever the total goes over. It is off by default, and never deletes clips younger than `CLIPVAULT_MIN_RETENTION`.
- ClipVault puts a small `.clipvault` file in the recordings folder. If it's missing, the drive is taken to be unplugged: nothing is recorded, deleted or forgotten until it's back. Leave it there, and copy it along if you move the clips.

## One file for everything

Set `CLIPVAULT_STORAGE=database` and `clipvault.db` in the data folder holds it all: clips, thumbnails, faces, keep marks, password and Google sign-in. Nothing else there needs a backup; ffmpeg is unpacked again when missing, and `incoming/` holds a clip only until it's stored.

```bash
./bin/clipvault import -move         # bring in the recordings folder, or: import -move /some/folder
./bin/clipvault backup /mnt/usb/clipvault-2026-12-22.db
./bin/clipvault export /some/folder  # the way back: ordinary files again
```

- **Import** keeps keep marks and what was found. Each copy is read back and compared before `-move` deletes the original; without `-move` the originals stay. Set the storage option first, then restart the server. It can run during the import, and the disk needs room for the largest clip on top of what's there.
- **Back up with the `backup` command**, not by copying `clipvault.db` while ClipVault runs: the newest data may still be in the `-wal` file beside it. It writes a complete copy each time. To restore, stop ClipVault and put the copy back as `clipvault.db`, removing any `clipvault.db-wal` and `clipvault.db-shm`.
- The database and its backups are not encrypted, and hold the Google sign-in. Only the user that runs ClipVault can read them.
- With everything in one file, damage to it can affect every clip. Keep a backup on another disk.
- The recordings folder is no longer watched: use `import` for clips from elsewhere.
- Purges and the size limit work as before. Within a minute or so the space goes back to the disk, except 64 MB kept ready for new clips.
- Keep the data folder on a local disk. SQLite isn't safe on network shares.

Going back to `files` is possible at any time: clips in the database still play, and new ones are saved as files.

## People, faces, vehicles and animals

After a clip is saved it is searched in the background, newest first, including clips you already had. The page then shows what was found, can filter on it, and draws boxes that follow each person as the clip plays (`b` turns them off). Anything else that moved gets a pink **Movement** box, so you can see what set off the recording. The rest of the picture darkens around it, a strip under the video shows when each thing was in view, and the clip starts just before the first of them. If nothing moves, the player says so: recording starts about 10 seconds after the camera sees something, and by then it may have gone. Faces appear under the player; click one to jump to it.

- It finds faces. It does **not** recognise whose they are.
- Nothing leaves your machine. Face pictures are kept in ClipVault's database and are deleted with their clip, purges included.
- Parked vehicles are ignored; only ones that move count. "3 people" means three in view at the same moment.
- Small, distant or dark figures can be missed, and mistakes happen. Don't rely on it as an alarm.
- Each clip is analysed in a separate low-priority process, so it can't hold up or stop a recording.
- It is fast on Intel and AMD processors with AVX2 (nearly all since 2015). Without it, and on ARM such as a Raspberry Pi, it works but is more than ten times slower; set `CLIPVAULT_VISION=off` there.
- Boxes aren't drawn in the browser's own full-screen mode. On a phone, turn it on its side instead: the picture then fills the screen, boxes included.

### What it looks like

These are two public-domain photos, turned into six-second clips and run through `clipvault analyze`. They are not camera footage. Green boxes are people and orange boxes are dogs. Labels and scores are in the JSON output, not drawn on the picture.

![A person walking three dogs on a wet street: three dogs and several people are boxed](docs/examples/people-and-dogs.jpg)

Three dogs and ten people tracks in this clip. The walker's dogs are boxed in orange, and the people in the background, some of them small, are boxed in green. Each track is a person or dog seen across the clip, not a count at one moment.

![Two people walking towards the camera, with two more people further back, all boxed](docs/examples/people-walking.jpg)

Four people, two of them in front and two far back. The people in the distance are smaller, so their boxes are smaller and less exact.

A photo of a parked car gets no box, because parked vehicles are ignored (see above). Cars that drive past are a case for a real clip, not for a still photo, so none is shown here.

Sources, both CC0 (no rights reserved, no credit needed):
- [Person walking three dogs on a wet street, Quebec City](https://commons.wikimedia.org/wiki/File:Person_walking_three_dogs_on_a_wet_street,_Quebec_City.jpg)
- [Young people walking in the street, Hungary 2011](https://commons.wikimedia.org/wiki/File:Young_people_walking_in_the_street,_Hungary_2011.jpg)

`clipvault analyze clip.mp4` prints what it finds as JSON. The two models are run by `internal/nn`, a small pure Go engine that supports just the operations they use. The models are YOLOX (Apache 2.0) and YuNet (MIT) from [OpenCV's model zoo](https://github.com/opencv/opencv_zoo).

## Connect your Nest cameras

If you set up Nest in Home Assistant you already have the Device Access project and OAuth client: reuse them and start at step 3.

1. Register at the [Device Access Console](https://console.nest.google.com/device-access) (a one-off fee to Google) and, in [Google Cloud](https://console.cloud.google.com), enable the **Smart Device Management** and **Pub/Sub** APIs.
2. Create an OAuth client of type **Web application**, then a Device Access project that uses its client ID.
3. Add `https://www.google.com` to the OAuth client's **Authorized redirect URIs**.
4. Set the OAuth consent screen to **In production**. While it is in *Testing*, Google ends the sign-in after 7 days.
5. Create a topic and ClipVault's own subscription, replacing `MY-PROJECT` with your Google Cloud project ID. Google's old hosted topics stopped on 30 November 2026. If your Device Access project already uses a topic of yours, keep it and only create the subscription.

   ```bash
   gcloud pubsub topics create nest-events --project MY-PROJECT
   gcloud pubsub topics add-iam-policy-binding nest-events --project MY-PROJECT \
     --member="group:sdm-publisher@googlegroups.com" --role="roles/pubsub.publisher"
   gcloud pubsub subscriptions create clipvault --project MY-PROJECT \
     --topic nest-events --message-retention-duration=10m
   ```

   In the Device Access Console, open your project and enable events with `projects/MY-PROJECT/topics/nest-events`. Don't share one subscription between two programs: each event goes to only one of them.
6. Fill in the `CLIPVAULT_NEST_*` settings, then sign in and test:

   ```bash
   ./bin/clipvault connect                  # prints a link, then lists your cameras
   ./bin/clipvault record "Front Door" 15s  # saves one clip now
   ./bin/clipvault                          # from here on it records by itself
   ```

Run these as the same user and with the same settings as the server. The sign-in is kept in `nest-token.json` in the data folder (or in the database, with `CLIPVAULT_STORAGE=database`), readable only by that user.

### If nothing is recorded

Start ClipVault with `CLIPVAULT_DEBUG=1` and walk past a camera. Every event it gets is logged, as `recording` or as `event ignored` with the reason.

- **Nothing at all after `waiting for camera events`:** Google isn't sending events here. In the Device Access Console, check that events are on and use the topic of your subscription. In the Google Home app, check that the camera is set to detect people and motion. Also make sure that no other ClipVault uses the same subscription: each event reaches only one of them.
- **`message without a camera event`:** the link to Google works, but the camera reports only other things.

### How recording behaves

- A clip runs until `CLIPVAULT_CLIP_LENGTH` after the last event, up to 4½ minutes; Google's streams end at 5.
- Recording starts once the event has arrived and the stream is up, so the first few seconds of what happened are missed.
- Files are named `front_door/20261222-101500_person.mp4`. If motion turns out to be a person, the clip is filed as *person*.
- After a failure a camera rests for 30 seconds, to stay inside Google's rate limits. The problem shows at the top of the page.
- Clips cut off by a crash are recovered at the next start.

The generated `*_templ.go` files and `internal/web/assets/css/app.css` are committed, so `go build` works without Node or templ. Re-run `make generate` after editing `.templ` files or classes.

## Watching live

The *Watch live* buttons open a camera's picture and sound. The video goes from Google straight to your browser, encrypted, and not through ClipVault, so away from home the browser needs to reach Google as well as ClipVault.

- A camera can take several seconds to answer, battery ones longest.
- Google ends a session after five minutes. ClipVault extends it while the page is in view; battery cameras refuse that, so press *Watch again*.
- Watching drains battery cameras, and Google limits how often a camera may be asked for a stream.
- Older cameras that only offer RTSP can't be watched in a browser. Their buttons are greyed out; clips are recorded as usual.

## How clips are grouped

The camera comes from the path under the recordings folder; date-only folders are skipped. The time comes from a timestamp in the filename, or the file's modified time.

| Path | Camera | Time |
|---|---|---|
| `front_door/20261221-103000.mp4` | Front Door | from filename |
| `2026-12-21/backyard/clip_103000.mp4` | Backyard | file mtime |
| `camera.back_door_20261221_103000.mp4` | Back Door | from filename |
| `anything.mp4` | Unsorted | file mtime |

Supported: `.mp4 .m4v .mov .webm .mkv`. Files ending `.part`/`.tmp` or starting with `.` are ignored, and new files are only indexed once they've stopped growing for `CLIPVAULT_SETTLE`.

## Configuration

Flags or environment variables:

| Env | Default | |
|---|---|---|
| `CLIPVAULT_RECORDINGS_DIR` | `/run/media/home-assistance/www/recordings` | clips folder |
| `CLIPVAULT_DATA_DIR` | `./data` | SQLite DB + thumbnails |
| `CLIPVAULT_STORAGE` | `files` | `database` keeps clips and everything else in one file |
| `CLIPVAULT_ADDR` | `:8090` | listen address |
| `CLIPVAULT_WEBHOOK_TOKEN` | *(empty → webhook off)* | bearer token for purges |
| `CLIPVAULT_RETENTION` | `336h` (14 days) | default purge age |
| `CLIPVAULT_MIN_RETENTION` | `24h` | purges never touch anything younger |
| `CLIPVAULT_SETTLE` | `10s` | quiet time before indexing a new file |
| `CLIPVAULT_RESCAN` | `10m` | full re-scan interval |
| `CLIPVAULT_AUTH` | `on` | `off` lets anyone in, as an admin |
| `CLIPVAULT_TUNNEL_HOST` | | host name of `cloudflared`, trusted to say who a visitor is. `docker-compose.yml` sets it |
| `CLIPVAULT_MAX_SIZE` | `0` (no limit) | delete the oldest unkept clips above this, e.g. `200GB` |
| `CLIPVAULT_MIN_FREE` | `5GB` | warn when the disk has less than this left |
| `CLIPVAULT_QUIET_ALERT` | `48h` | warn when a camera is silent this long; `0` = never |
| `CLIPVAULT_NTFY_URL`, `CLIPVAULT_NTFY_TOKEN` | | push alerts; the token is only for protected topics |
| `CLIPVAULT_ALERT_WEBHOOK` | | alerts as JSON |
| `CLIPVAULT_HEARTBEAT_URL` | | fetched regularly while ClipVault is running |
| `CLIPVAULT_FFMPEG` | the packed one | use this ffmpeg instead |
| `CLIPVAULT_NEST_PROJECT_ID` | *(empty → recording off)* | Device Access project ID |
| `CLIPVAULT_NEST_CLIENT_ID`, `CLIPVAULT_NEST_CLIENT_SECRET` | | OAuth client |
| `CLIPVAULT_NEST_SUBSCRIPTION` | | `projects/MY-PROJECT/subscriptions/clipvault` |
| `CLIPVAULT_NEST_EVENTS` | `person,motion,doorbell` | what starts a clip; `sound` is also available |
| `CLIPVAULT_CLIP_LENGTH` | `1m` | keep recording this long after the last event |
| `CLIPVAULT_CLIP_MAX` | `4m30s` | longest single clip |
| `CLIPVAULT_VISION` | `on` | `off` stops searching clips |
| `CLIPVAULT_VISION_FPS` | `4` | pictures examined per second of video |
| `CLIPVAULT_VISION_THREADS` | half the cores | processor cores to use |

## Purge webhook

```bash
curl -X POST http://homeserver:8090/api/webhooks/purge \
  -H "Authorization: Bearer $CLIPVAULT_WEBHOOK_TOKEN" \
  -d '{"older_than_days": 14, "dry_run": true}'
# {"dry_run":true,"cutoff":"…","matched":31,"deleted":31,"freed_bytes":412345678}
```

Body is optional (`older_than_days` or `older_than_hours`, `dry_run`); with no body it uses `CLIPVAULT_RETENTION`. Safeguards: constant-time token check, a minimum age floor, one purge at a time, kept clips are skipped, and it will only delete files inside the recordings folder. Open browsers refresh automatically afterwards.

## Gorun integration

[Gorun](https://go-run.dev) runs the two-week purge as an ordinary task on a schedule. The files are in `integrations/gorun`:

- `clipvault.toml`: the `clipvault-purge` task, which calls the webhook
- `Gorunfile.example`: the include, a daily 03:30 schedule and the local server the task runs on

1. Set `CLIPVAULT_WEBHOOK_TOKEN` to the same value for ClipVault and for gorun (environment or `.env`). Set `CLIPVAULT_URL` for gorun if ClipVault isn't at `http://127.0.0.1:8090`.
2. Copy both files into one folder, naming the example `Gorunfile`, or merge its parts into your own.
3. Try it, then start the scheduler:

```bash
gorun check clipvault-purge   # dry run: shows what would be deleted
gorun run clipvault-purge     # purge now
gorun web                     # runs the schedule
```

The task's check is a dry run, so a night with nothing to delete shows as *unchanged*. If ClipVault is down, `gorun check` shows *would run* and a real run fails. To change the age, edit `vars = { days = 14 }`.

**Gorun in Docker:** `127.0.0.1` is then the container itself, so set `CLIPVAULT_URL` to the host's address, and pass both variables with `-e`. The image has no `curl`; the task falls back to its `wget`.

**Starting it from elsewhere** (a button, another program): on Gorun's Webhooks page, add a token tied to the `clipvault-purge` task, then `POST` to `/hooks/<token>`.

## Running as a service

`deploy/clipvault.service` is a hardened systemd unit (put settings in `/etc/clipvault.env`; set `User=` to an account that can write to the recordings folder).

## Docker and Cloudflare

`docker-compose.yml` runs ClipVault and a [Cloudflare tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/) to it. The page is then on the internet at an HTTPS address of yours, with no port open on your router. You need a domain on Cloudflare.

1. In the Cloudflare dashboard, go to **Networking > Tunnels** and create a tunnel. It shows an install command for `cloudflared`; the long code in it, starting with `eyJ`, is the token. Don't run the command: the container does that job.
2. Add these to `.env`. `CLIPVAULT_RECORDINGS_DIR` and `CLIPVAULT_DATA_DIR` in it must be full paths to folders that exist.

   ```bash
   CLOUDFLARE_TUNNEL_TOKEN=eyJ...
   # Only if `id -u` and `id -g` don't say 1000:
   # CLIPVAULT_UID=1001
   # CLIPVAULT_GID=1001
   ```

3. Stop any ClipVault that runs without Docker, or the two will miss each other's events. Then:

   ```bash
   make docker  # builds the image, on this machine only
   docker compose run --rm --no-deps clipvault password  # only if there is no user yet
   docker compose up -d
   ```

4. Back in the dashboard, open the tunnel's **Routes** tab and add a **Published application** with your address and the service URL `http://clipvault:8090`.

- Everything in the data folder carries over, both ways: users, keep marks and the Google sign-in.
- Other commands work the same way: `docker compose run --rm --no-deps clipvault user list`.
- On this machine the page is at http://localhost:8090. For the rest of your network set `CLIPVAULT_LISTEN=8090`; Docker opens that port even if ufw blocks it.
- The tunnel ends at Cloudflare, which could therefore see the pages and clips that pass through. Live video goes from Google to the browser and not through the tunnel.
- Cloudflare's terms limit serving video through its CDN on plans below Enterprise. They don't mention tunnels, and a few people watching their own clips is little traffic, but it can restrict an account.
- For a second lock, put a Cloudflare Access application in front of the address.
- `docker compose logs -f` shows what both are doing. After an update: `make docker`, then `docker compose up -d`.
