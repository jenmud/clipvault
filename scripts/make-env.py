#!/usr/bin/env python3
"""Write ClipVault's .env and Google sign-in from an existing go2rtc and Home Assistant setup.

Reads
  go2rtc.yaml        OAuth client ID and secret, refresh token and Device Access project
                     for each Nest camera (streams whose source starts with "nest:")
  automations.yaml   the cameras Home Assistant records; checked against go2rtc, not copied

Writes
  .env                       ClipVault settings, mode 0600
  <data dir>/nest-token.json the refresh token, in the format `clipvault connect` writes,
                             so the browser sign-in is not needed again, mode 0600

Secrets are never printed. Existing files are backed up before they are replaced.

Usage
  scripts/make-env.py --gcp-project MY-PROJECT [--verify]
  scripts/make-env.py --gcp-project MY-PROJECT --dry-run     # show what would be written

Needs Python 3.8+ and PyYAML (pip install pyyaml). --verify also needs network access to Google.
The Google Cloud project ID is not in either file: pass it, or set a default with
`gcloud config set project MY-PROJECT`.
"""

import argparse
import datetime
import json
import re
import shutil
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

try:
    import yaml
except ImportError:
    sys.exit("make-env.py needs PyYAML: pip install pyyaml")

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
TOKEN_URL = "https://www.googleapis.com/oauth2/v4/token"
SDM_URL = "https://smartdevicemanagement.googleapis.com/v1"
SAFE_VALUE = re.compile(r"^[A-Za-z0-9._/:@+=-]+$")  # no quotes, spaces or $ : safe in sh and docker --env-file
SECRET_KEYS = {"CLIPVAULT_NEST_CLIENT_SECRET", "CLIPVAULT_WEBHOOK_TOKEN", "CLIPVAULT_NTFY_TOKEN"}

# The .env that is written. main() fills in the Nest settings and folders; the rest are the defaults.
TEMPLATE = """\
# --- Where things live ---------------------------------------------------
# Folder of clips (ClipVault creates the rest). Use a local disk for the data folder.
CLIPVAULT_RECORDINGS_DIR=/path/to/recordings
CLIPVAULT_DATA_DIR=./data
CLIPVAULT_ADDR=:8090
# files = clips as MP4s in the recordings folder; database = everything in clipvault.db
CLIPVAULT_STORAGE=files

# --- Google Nest (Device Access) -- leave empty to run the viewer only ---
CLIPVAULT_NEST_PROJECT_ID=
CLIPVAULT_NEST_CLIENT_ID=
CLIPVAULT_NEST_CLIENT_SECRET=
# projects/MY-PROJECT/subscriptions/clipvault
CLIPVAULT_NEST_SUBSCRIPTION=
# What starts a clip: person, motion, doorbell, sound
CLIPVAULT_NEST_EVENTS=person,motion,doorbell
CLIPVAULT_CLIP_LENGTH=1m
CLIPVAULT_CLIP_MAX=4m30s
# Start clips before the event, such as 3s. Keeps the cameras' streams open all the time, which
# uses about 20 GB a day each and drains batteries: name only cameras that are plugged in.
CLIPVAULT_PREROLL=0
CLIPVAULT_PREROLL_CAMERAS=

# --- Web page and purge webhook ------------------------------------------
# on = people sign in (create the first admin with: clipvault password)
CLIPVAULT_AUTH=on
# Bearer token for POST /api/webhooks/purge. Empty = webhook off.
CLIPVAULT_WEBHOOK_TOKEN=
CLIPVAULT_RETENTION=336h
CLIPVAULT_MIN_RETENTION=24h

# --- Docker only (docker-compose.yml) --------------------------------------
# Token of the Cloudflare tunnel. Use full paths for the two folders above.
CLOUDFLARE_TUNNEL_TOKEN=
# 8090 opens the page to your home network; the default is this machine only
# CLIPVAULT_LISTEN=8090

# --- Storage and health ---------------------------------------------------
# Oldest clips go above this size, until the Schedule page is saved: then that decides
CLIPVAULT_MAX_SIZE=0
CLIPVAULT_MIN_FREE=5GB
CLIPVAULT_QUIET_ALERT=48h

# --- Alerts (set one, then check with: clipvault testalert) ----------------
CLIPVAULT_NTFY_URL=
CLIPVAULT_NTFY_TOKEN=
CLIPVAULT_ALERT_WEBHOOK=
CLIPVAULT_HEARTBEAT_URL=

# --- Detection -------------------------------------------------------------
CLIPVAULT_VISION=on
CLIPVAULT_VISION_FPS=4
# CLIPVAULT_VISION_THREADS=4

# --- ffmpeg (normally the one packed into the binary) ----------------------
# CLIPVAULT_FFMPEG=/usr/bin/ffmpeg
"""


def die(msg):
    sys.exit(f"make-env.py: {msg}")


def parse_query(s):
    """Parse key=value&... without turning '+' into a space, so tokens come through unchanged."""
    out = {}
    for part in s.split("&"):
        if "=" in part:
            k, v = part.split("=", 1)
            out[k] = urllib.parse.unquote(v)
    return out


def read_go2rtc(path):
    cfg = yaml.safe_load(path.read_text()) or {}
    streams = cfg.get("streams") or {}
    cams = {}
    for name, src in streams.items():
        for s in src if isinstance(src, list) else [src]:
            if isinstance(s, str) and s.startswith("nest:"):
                q = parse_query(s.split("?", 1)[1]) if "?" in s else {}
                missing = [k for k in ("client_id", "client_secret", "refresh_token", "project_id", "device_id") if not q.get(k)]
                if missing:
                    die(f"go2rtc stream {name!r} has no {', '.join(missing)}")
                cams[name] = q
    if not cams:
        die(f"no nest: streams found in {path}")
    return cams


def check_one_account(cams):
    """ClipVault keeps one sign-in, so every camera must share the same client, project and token."""
    first = next(iter(cams.values()))
    for name, q in cams.items():
        for k in ("client_id", "client_secret", "project_id"):
            if q[k] != first[k]:
                die(f"go2rtc stream {name!r} uses a different {k} from the others; ClipVault needs one account")
        if q["refresh_token"] != first["refresh_token"]:
            print(f"warning: {name!r} has a different refresh token; using the first one", file=sys.stderr)
    return first


def read_automation_cameras(path, names):
    """Which go2rtc cameras does Home Assistant record? Returns {name: [HA entity ids]}."""
    text = path.read_text()
    # Entity ids have an underscore (camera.front_door_...); service calls such as camera.record don't.
    entities = sorted(set(re.findall(r"\b(?:camera|event)\.([a-z0-9]+(?:_[a-z0-9]+)+)", text)))
    found = {}
    for name in names:
        found[name] = [e for e in entities if e.startswith(name + "_")]
    orphans = sorted({e for e in entities if not any(e.startswith(n + "_") for n in names)})
    return found, orphans


def gcloud_project():
    if not shutil.which("gcloud"):
        return ""
    r = subprocess.run(["gcloud", "config", "get-value", "project"], capture_output=True, text=True)
    value = r.stdout.strip()
    return "" if value in ("", "(unset)") else value


def http_json(req):
    try:
        with urllib.request.urlopen(req, timeout=20) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        detail = e.read().decode(errors="replace")[:300]
        die(f"Google answered {e.code} for {req.full_url}: {detail}")
    except urllib.error.URLError as e:
        die(f"cannot reach Google: {e.reason}")


def subscription_exists(gcp, sub):
    """True/False when gcloud can say; None when it is not installed."""
    if not shutil.which("gcloud"):
        return None
    r = subprocess.run(["gcloud", "pubsub", "subscriptions", "describe", sub, "--project", gcp],
                       capture_output=True, text=True)
    return r.returncode == 0


def verify(cams, project, gcp, sub):
    first = next(iter(cams.values()))
    body = urllib.parse.urlencode({
        "grant_type": "refresh_token",
        "refresh_token": first["refresh_token"],
        "client_id": first["client_id"],
        "client_secret": first["client_secret"],
    }).encode()
    tok = http_json(urllib.request.Request(TOKEN_URL, data=body, headers={"Content-Type": "application/x-www-form-urlencoded"}))
    auth = {"Authorization": "Bearer " + tok["access_token"]}
    devices = http_json(urllib.request.Request(f"{SDM_URL}/enterprises/{project}/devices", headers=auth)).get("devices", [])
    by_id = {d["name"].split("/")[-1]: d for d in devices}
    print(f"Google sign-in works. Device Access project lists {len(devices)} device(s).")
    for name, q in cams.items():
        d = by_id.get(q["device_id"])
        if d is None:
            print(f"  warning: go2rtc camera {name!r} is not in this Device Access project")
            continue
        label = d.get("traits", {}).get("sdm.devices.traits.Info", {}).get("customName") or name
        print(f"  ok: {name} -> {label}")
    exists = subscription_exists(gcp, sub)
    if exists is None:
        print("  gcloud not installed: subscription not checked")
    elif exists:
        print(f"  ok: Pub/Sub subscription {sub} exists in {gcp}")
    else:
        print(f"  missing: Pub/Sub subscription {sub} in {gcp}; create it with the command below")


def render(template, values, header):
    """Fill in KEY=value lines of the template; append any key the template lacks."""
    out, done = [header], set()
    for line in template.splitlines():
        m = re.match(r"^([A-Z][A-Z0-9_]*)=", line)
        if m and m.group(1) in values:
            out.append(f"{m.group(1)}={values[m.group(1)]}")
            done.add(m.group(1))
        else:
            out.append(line)
    extra = [k for k in values if k not in done]
    if extra:
        out.append("")
        out.extend(f"{k}={values[k]}" for k in extra)
    return "\n".join(out) + "\n"


def backup(path):
    if path.exists():
        stamp = datetime.datetime.now().strftime("%Y%m%d-%H%M%S")
        dst = path.with_name(f"{path.name}.bak-{stamp}")
        path.rename(dst)
        dst.chmod(0o600)
        print(f"  kept the old {path.name} as {dst.name}")


def write_private(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.touch(mode=0o600, exist_ok=True)
    path.chmod(0o600)
    path.write_text(text)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--go2rtc", default="/run/media/go2rtc/go2rtc.yaml")
    ap.add_argument("--automations", default="/run/media/home-assistant/automations.yaml")
    ap.add_argument("--gcp-project", default="", help="Google Cloud project ID that holds the Pub/Sub topic")
    ap.add_argument("--subscription", default="clipvault", help="Pub/Sub subscription name for ClipVault")
    ap.add_argument("--topic", default="nest-events", help="Pub/Sub topic the Device Access project sends events to")
    ap.add_argument("--recordings", default=str(Path.home() / "clipvault" / "recordings"))
    ap.add_argument("--data", default=str(Path.home() / "clipvault" / "data"))
    ap.add_argument("--env-file", default=str(REPO / ".env"))
    ap.add_argument("--verify", action="store_true", help="check the sign-in and the cameras with Google")
    ap.add_argument("--dry-run", action="store_true", help="print what would be written, secrets masked; write nothing")
    args = ap.parse_args()

    go2rtc = Path(args.go2rtc)
    auto = Path(args.automations)
    if not go2rtc.is_file():
        die(f"no go2rtc file at {go2rtc}")
    cams = read_go2rtc(go2rtc)
    acct = check_one_account(cams)

    project_id = acct["project_id"]
    gcp = args.gcp_project or gcloud_project()
    if not gcp:
        die("no Google Cloud project: pass --gcp-project MY-PROJECT (or run `gcloud config set project MY-PROJECT`)")
    if not re.fullmatch(r"[a-z][a-z0-9-]{4,28}[a-z0-9]", gcp):
        die(f"{gcp!r} does not look like a Google Cloud project ID")

    values = {
        "CLIPVAULT_RECORDINGS_DIR": str(Path(args.recordings).expanduser()),
        "CLIPVAULT_DATA_DIR": str(Path(args.data).expanduser()),
        "CLIPVAULT_NEST_PROJECT_ID": project_id,
        "CLIPVAULT_NEST_CLIENT_ID": acct["client_id"],
        "CLIPVAULT_NEST_CLIENT_SECRET": acct["client_secret"],
        "CLIPVAULT_NEST_SUBSCRIPTION": f"projects/{gcp}/subscriptions/{args.subscription}",
    }
    for k, v in values.items():
        if k not in ("CLIPVAULT_RECORDINGS_DIR", "CLIPVAULT_DATA_DIR") and not SAFE_VALUE.match(v):
            die(f"{k} has characters that need quoting in .env; refusing to write it")

    # The camera names from Home Assistant, to check against go2rtc.
    ha_note = []
    if auto.is_file():
        ha, orphans = read_automation_cameras(auto, cams.keys())
        for name in cams:
            ents = ha.get(name) or []
            if ents:
                ha_note.append(f"#   {name}: Home Assistant entities {', '.join(ents)}")
            else:
                ha_note.append(f"#   {name}: no Home Assistant automation entity found")
        if orphans:
            ha_note.append(f"# automations mention cameras go2rtc does not stream: {', '.join(orphans)}")
    else:
        ha_note.append(f"# no automations file at {auto}; camera names not cross-checked")

    stamp = datetime.datetime.now().strftime("%Y-%m-%d %H:%M")
    header = "\n".join([
        f"# Generated by scripts/make-env.py on {stamp} from {go2rtc.name} and {auto.name}.",
        "# Contains the Google client secret: keep this file private (mode 600).",
        "# Cameras (go2rtc stream -> Home Assistant):",
        *ha_note,
        "",
    ])
    env_text = render(TEMPLATE, values, header)
    token_path = Path(values["CLIPVAULT_DATA_DIR"]) / "nest-token.json"
    token_text = json.dumps({"refresh_token": acct["refresh_token"]}) + "\n"

    if args.dry_run:
        for k, v in values.items():
            shown = v[:6] + "…" if k in SECRET_KEYS else v
            print(f"{k}={shown}")
        print(f"(+ refresh token -> {token_path}, not shown)")
        print(f"cameras: {', '.join(cams)}")
        return

    env_path = Path(args.env_file)
    backup(env_path)
    write_private(env_path, env_text)
    print(f"Wrote {env_path} (mode 600) with {len(values)} Nest settings and {len(cams)} camera(s).")
    backup(token_path)
    write_private(token_path, token_text)
    print(f"Wrote the sign-in to {token_path} (mode 600). clipvault connect is not needed.")

    if args.verify:
        verify(cams, project_id, gcp, args.subscription)
    print("\nNext, in the repo:")
    print(f"  gcloud pubsub subscriptions create {args.subscription} --project {gcp} "
          f"--topic {args.topic} --message-retention-duration=10m   # skip if it exists")
    print("  set -a; . ./.env; set +a")
    print("  ./bin/clipvault password")
    print("  ./bin/clipvault record \"<camera name>\" 15s")


if __name__ == "__main__":
    main()
