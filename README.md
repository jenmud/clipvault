# ClipVault

Fetches the clips Google Nest cameras recorded, records its own if you want, and shows the clips on a web page. One file, with the page, the detection models and ffmpeg inside. No Home Assistant needed.

- **Fetches the clips Google recorded**, every two minutes or as often as you like
- **Records by itself** on a Nest person, motion or doorbell event, once you turn on *Record events*
- **Finds people, faces, vehicles and animals** in each clip, on your own machine
- Clips by camera, newest first, updating live; full-screen player with a **timeline** of that camera to scroll through; **live view** with sound
- Clips you haven't watched are marked **New**, for each user separately, and every clip says what was spotted in it
- **Keep** clips so nothing deletes them; a **schedule** and a size limit for the rest
- Large, medium or small thumbnails, or a list; dark, or light at the press of a button
- **Users and passwords** for everything, videos included
- **Alerts** when Google signs it out, a camera goes quiet, the drive is unplugged or the disk is full

## Quick start

You need Go 1.27.5+, Node, make, curl, tar and xz. No C compiler.

```bash
make deps                 # templ, Tailwind and go.sum
make                      # build; packs ffmpeg and the detection models
$EDITOR .env              # your settings: see Configuration
set -a; . ./.env; set +a
./bin/clipvault password  # creates the user "admin"
./bin/clipvault           # http://localhost:8090
```

- `make slim` uses the ffmpeg on your PATH. `make FFMPEG=/path` packs your own static build.
- The packed ffmpeg is LGPL. If you pass the binary on, include its licence and where to get its source.
- Linux, x86-64 or arm64, with glibc.

## Signing in

Each person has a name and password. Admins can also keep and delete clips and manage users.

```bash
./bin/clipvault user add NAME        # add -admin for an admin
./bin/clipvault user remove NAME
./bin/clipvault password NAME        # without a name: "admin"
```

- Removing someone, or changing a password, signs them out everywhere.
- `CLIPVAULT_AUTH=off` turns sign-in off, for a proxy that has its own.
- From outside your home, use a VPN such as Tailscale, the [Cloudflare tunnel](docs/docker-cloudflare.md), or an HTTPS proxy. Plain HTTP sends passwords in the clear.

## Alerts

Set `CLIPVAULT_NTFY_URL` (phone push with [ntfy](https://ntfy.sh); use a long random topic) or `CLIPVAULT_ALERT_WEBHOOK` (JSON `POST`). Test with `./bin/clipvault testalert`.

You get one message when something breaks, a daily reminder while it stays broken, and one when it's fixed. For a whole-server check, use a [healthchecks.io](https://healthchecks.io) URL in `CLIPVAULT_HEARTBEAT_URL`.

## Keeping and deleting clips

- The bookmark (or `k`) keeps a clip. Nothing deletes it until you unmark it.
- *Select* picks several clips to delete at once. Shift-click picks a whole row.
- *Schedule* (admins only) deletes clips older than so many days, on the days and at the time you choose, and sets a size limit above which the oldest go. Both are off until you turn them on. A clean-up that was missed because ClipVault wasn't running happens when it starts again.
- `CLIPVAULT_MAX_SIZE` and `CLIPVAULT_RETENTION` are what the Schedule page starts with. Once it has been saved, the page decides.
- Keep the `.clipvault` file in the recordings folder. If it's missing, ClipVault assumes the drive is unplugged and deletes nothing.

## One database file

`CLIPVAULT_STORAGE=database` keeps clips, pictures of who was seen, passwords and the Google sign-in in `clipvault.db`.

```bash
./bin/clipvault import -move          # bring in the recordings folder
./bin/clipvault backup /mnt/usb/clipvault.db
./bin/clipvault export /some/folder   # back to ordinary files
```

- Back up with `backup`, not by copying the file while ClipVault runs.
- The database is not encrypted and holds the Google sign-in. Keep the data folder on a local disk.

## Detection

After each clip is saved, ClipVault searches it in the background. The page lists what was found, filters on it, and draws a box around each person (`b` toggles). Moving things without a known label get a pink **Movement** box.

- It finds faces but does **not** recognise anyone.
- *People*, *Faces*, *Vehicles* and *Animals* show a picture of each one found. Pick one or more to see only those videos. The same person can appear several times.
- *From Google* shows only the clips [fetched from Google](#fetching-googles-own-clips).
- Clips in which nothing moves are hidden, not deleted: find them under *No movement*. Clips you keep, recorded by hand, or set off by a doorbell, a sound or a person always show. *Google: person* means that Google saw someone, but they had left before the recording began.
- Parked vehicles are ignored; only moving ones count.
- Small, distant or dark figures are missed, and mistakes happen. Not a reliable alarm.
- Fast with AVX2 (Intel and AMD since about 2015). Without it, including on a Raspberry Pi, set `CLIPVAULT_VISION=off`.
- `clipvault analyze clip.mp4` prints the findings as JSON.
- Models: YOLOX (Apache 2.0) and YuNet (MIT), from [OpenCV's model zoo](https://github.com/opencv/opencv_zoo).

## Connect your Nest cameras

If you already have a Device Access project and OAuth client from Home Assistant, reuse them and start at step 3.

1. Register at the [Device Access Console](https://console.nest.google.com/device-access) (one-off fee). In [Google Cloud](https://console.cloud.google.com), enable **Smart Device Management** and **Pub/Sub**.
2. Create an OAuth client of type **Web application**, then a Device Access project that uses its client ID.
3. Add `https://www.google.com` as an authorised redirect URI.
4. Set the consent screen to **In production**. In *Testing*, sign-in ends after 7 days.
5. Create the topic and subscription, replacing `MY-PROJECT`:

   ```bash
   gcloud pubsub topics create nest-events --project MY-PROJECT
   gcloud pubsub topics add-iam-policy-binding nest-events --project MY-PROJECT \
     --member="group:sdm-publisher@googlegroups.com" --role="roles/pubsub.publisher"
   gcloud pubsub subscriptions create clipvault --project MY-PROJECT \
     --topic nest-events --message-retention-duration=10m
   ```

   In the Device Access Console, enable events with `projects/MY-PROJECT/topics/nest-events`. Never share one subscription between two programs.

6. Fill in the `CLIPVAULT_NEST_*` settings, then:

   ```bash
   ./bin/clipvault connect                  # sign-in link, then lists your cameras
   ./bin/clipvault record "Front Door" 15s  # one test clip
   ./bin/clipvault
   ```

7. Choose where clips come from. You can use both.
   - **From Google:** see [Fetching Google's own clips](#fetching-googles-own-clips).
   - **Its own:** an admin turns on *Record events* at the top of the page. It is off until then, takes effect at once and is remembered. Live view works either way.

**Nothing recorded?** Check that *Record events* is on. Then run with `CLIPVAULT_DEBUG=1` and walk past a camera. If you see `waiting for camera events` and nothing else, Google isn't sending events: check the topic in the Device Access Console and that the camera detects people in the Google Home app.

## Starting clips before the event

Google reports an event a few seconds late, and opening the stream takes a few more, so clips normally start about 10 seconds too late. To start them 3 seconds *before* the event:

```bash
CLIPVAULT_PREROLL=3s
CLIPVAULT_PREROLL_CAMERAS="Front door camera, Backyard camera"
```

This only works while *Record events* is on. It keeps those cameras' streams open all day, with the last seconds in memory. Name only cameras that are plugged in: it drains a battery. Each uses about 20 GB of internet data a day at 2 Mbit/s. If a stream can't be kept open, that camera starts late again and the log says why. In the log, `clip_starts_after_event` should be negative.

## Fetching Google's own clips

Google's clips start before the event, and Google records some events that it never reports. ClipVault can copy them next to its own, labelled *From Google*:

```bash
./bin/clipvault google        # asks for a sign-in, then lists the cameras
./bin/clipvault google off    # stop, and forget the sign-in
```

- **Google offers no official way to do this.** ClipVault uses what the Google Home app uses. It can stop working at any time and may be against Google's terms.
- **Use a separate Google account.** The saved key opens the whole account, and it is in ClipVault's database and its backups. Make a new account and invite it to your home in the Google Home app.
- It looks every two minutes (admins can change that on the *Schedule* page), or at once when an admin presses *Fetch from Google* at the top of the page. A bar shows how far the downloads are. It fetches the last 24 hours the first time, and shows a problem on the page if it can't. Clips you delete don't come back. The start of clips over 10 minutes is fetched, not the rest.
- You get only what your Google plan keeps (a few hours without a subscription), and both clips of an event take up space.

## Watching live

*Watch live* streams video from Google straight to your browser, not through ClipVault, so the browser must reach Google too. Google ends a session after five minutes; the page extends it while in view. Watching drains battery cameras. Cameras that only offer RTSP can't be watched in a browser, but still record.

## Clip folders

The camera comes from the folder under the recordings folder, and the time from the filename or the file's date. Examples: `front_door/20261221-103000.mp4`, `backyard/clip_103000.mp4`. Supported: `.mp4 .m4v .mov .webm .mkv`.

## Configuration

Set these as environment variables. Flags work too.

| Env | Default | |
|---|---|---|
| `CLIPVAULT_RECORDINGS_DIR` | `/run/media/home-assistance/www/recordings` | clips folder |
| `CLIPVAULT_DATA_DIR` | `./data` | SQLite DB + thumbnails |
| `CLIPVAULT_STORAGE` | `files` | `database` keeps clips and everything else in one file |
| `CLIPVAULT_ADDR` | `:8090` | listen address |
| `CLIPVAULT_WEBHOOK_TOKEN` | *(empty → webhook off)* | bearer token for purges |
| `CLIPVAULT_RETENTION` | `336h` (14 days) | purge age for the webhook, and what the Schedule page starts with |
| `CLIPVAULT_MIN_RETENTION` | `24h` | purges never touch anything younger |
| `CLIPVAULT_SETTLE` | `10s` | quiet time before indexing a new file |
| `CLIPVAULT_RESCAN` | `10m` | full re-scan interval |
| `CLIPVAULT_AUTH` | `on` | `off` lets anyone in, as an admin |
| `CLIPVAULT_TUNNEL_HOST` | | host name of `cloudflared`, trusted to say who a visitor is. `docker-compose.yml` sets it |
| `CLIPVAULT_MAX_SIZE` | `0` (no limit) | delete the oldest unkept clips above this, e.g. `200GB`, until the Schedule page is saved |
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
| `CLIPVAULT_PREROLL` | `0` *(off)* | start clips this long before the event, such as `3s` (up to `30s`); see below |
| `CLIPVAULT_PREROLL_CAMERAS` | | cameras to do that for, by name, or `all`; needed with the setting above |
| `CLIPVAULT_VISION` | `on` | `off` stops searching clips |
| `CLIPVAULT_VISION_FPS` | `4` | pictures examined per second of video |
| `CLIPVAULT_VISION_THREADS` | half the cores | processor cores to use |

## Purge webhook

```bash
curl -X POST http://homeserver:8090/api/webhooks/purge \
  -H "Authorization: Bearer $CLIPVAULT_WEBHOOK_TOKEN" \
  -d '{"older_than_days": 14, "dry_run": true}'
```

Kept clips are skipped, and only files inside the recordings folder are deleted. Gorun can run it daily: see [docs/gorun.md](docs/gorun.md).

## Running as a service

`deploy/clipvault.service` is a hardened systemd unit. Put the settings in `/etc/clipvault.env` and set `User=` to an account that can write to the recordings folder.

## Docker and Cloudflare

`docker compose up -d` runs ClipVault with a Cloudflare tunnel, so the page gets an HTTPS address with no open port. Full steps: [docs/docker-cloudflare.md](docs/docker-cloudflare.md).

## Developing

Generated files (`*_templ.go` and `internal/web/assets/css/app.css`) are committed, so `go build` works without Node. Run `make generate` after editing `.templ` files or Tailwind classes. Run tests with `make test`.
