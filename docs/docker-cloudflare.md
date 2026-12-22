# Docker and Cloudflare

`docker-compose.yml` runs ClipVault and a [Cloudflare tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/) to it. The page then has an HTTPS address of yours, with no port open on your router. You need a domain on Cloudflare.

1. In the Cloudflare dashboard, go to **Networking > Tunnels** and create a tunnel. It shows an install command; the long code starting with `eyJ` is the token. Don't run the command, because the container does that.
2. Add the token to `.env`. `CLIPVAULT_RECORDINGS_DIR` and `CLIPVAULT_DATA_DIR` must be full paths to folders that exist.

   ```bash
   CLOUDFLARE_TUNNEL_TOKEN=eyJ...
   # Only if `id -u` and `id -g` don't say 1000:
   # CLIPVAULT_UID=1001
   # CLIPVAULT_GID=1001
   ```

3. Stop any ClipVault that runs without Docker, or the two will miss each other's events. Then:

   ```bash
   make docker                                           # builds the image on this machine only
   docker compose run --rm --no-deps clipvault password  # only if there is no user yet
   docker compose up -d
   ```

4. In the dashboard, open the tunnel's **Routes** tab and add a **Published application** with your address and the service URL `http://clipvault:8090`.

## Notes

- Users, keep marks and the Google sign-in carry over, both ways.
- Other commands: `docker compose run --rm --no-deps clipvault user list`.
- On this machine the page is at http://localhost:8090. For the rest of your network, set `CLIPVAULT_LISTEN=8090`. Docker opens that port even if ufw blocks it.
- The tunnel ends at Cloudflare, which can therefore see the pages and clips that pass through it. Live video goes from Google to the browser, not through the tunnel.
- Cloudflare's terms limit serving video through its CDN on plans below Enterprise. They don't mention tunnels, and a few people watching their own clips is little traffic, but it can restrict an account.
- For a second lock, put a Cloudflare Access application in front of the address.
- `docker compose logs -f` shows what both are doing. After an update: `make docker`, then `docker compose up -d`.
