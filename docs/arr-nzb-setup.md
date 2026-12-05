# NZB & Sonarr / Radarr / Prowlarr Setup Guide

This guide details how to wire **Prowlarr**, **Sonarr**, **Radarr**, and **[Infinidysk 2.x](https://www.infinidysk.com/v2/)** ([GitHub](https://github.com/infinidysk/infinidysk)) together so NZB grabs automatically import as organized symlinks that `bloem.storage.infinidysk` streams directly over HTTP — with **zero local media downloads**, **no rclone required**, and **zero FUSE mounts on Bloem reader hosts**.

![NZB grab to Bloem playback flow](images/arr-nzb-import-flow.svg)

> Works for **all three topologies** ([Pure Infinidysk with no local storage](setup-guide.md#choosing-your-deployment-topology), Hybrid, or Hidden Fallback).

---

## How the NZB -> Bloem Pipeline Works

1. **Infinidysk emulates SABnzbd:** Sonarr and Radarr submit NZBs to Infinidysk (`infinidysk:3000`) just like SABnzbd. Instead of downloading multi-gigabyte video files to disk, Infinidysk verifies NNTP article availability and creates a lightweight completed symlink under `<mount_dir>/completed-symlinks/<category>/<job>/`.
2. **Sonarr & Radarr import symlinks directly (no rclone needed):**
   - On a standard Docker host, Infinidysk exposes its virtual filesystem locally (`INFINIDYSK__MOUNT__FUSE=true` with `/dev/fuse`) to Sonarr and Radarr on the Arr host.
   - When Sonarr or Radarr imports a completed job, it moves the symlink into `/mnt/library/...`, keeping the literal target string (`<mount_dir>/.ids/<5-level-shard>/<uuid>`) without reading any video bytes.
   - *(Only if your Arr host runs inside a restricted unprivileged container without `/dev/fuse`, see the [optional WebDAV fallback section](#optional-unprivileged-containers-without-devfuse) at the bottom.)*
3. **Bloem Server runs zero FUSE and zero rclone:** `bloem.storage.infinidysk` only reads symlink target strings from `/mnt/library` via `os.Readlink()`, strips `link_target_prefix` (matching `INFINIDYSK__MOUNT__DIR`), reads sizes from `/api/v1/files`, and streams bytes directly from `http://<infinidysk>:3000/.ids/<shard>/<uuid>` over HTTP `Range` requests.

---

## Step 1: Configure Infinidysk for SABnzbd + Symlinks

In your Infinidysk `.env` (or container environment — see the [Infinidysk 2.x environment reference](https://www.infinidysk.com/v2/reference/environment/)):

```env
# Built-in FUSE mount on the Arr host so Sonarr/Radarr see completed symlinks directly (no rclone!)
INFINIDYSK__MOUNT__FUSE=true
INFINIDYSK__IMPORTS__STRATEGY=symlinks
INFINIDYSK__MOUNT__DIR=/mnt/infinidysk
# Register your library symlink directory so Infinidysk maintenance knows imported files are linked
INFINIDYSK__IMPORTS__LIBRARY_DIRS='[{"path":"/mnt/library"}]'

# Categories accepted on Infinidysk's SABnzbd-compatible API
INFINIDYSK__SAB__CATEGORIES='["tv", "movies"]'

# Usenet providers & performance caches (configure providers in Web UI or INFINIDYSK__PROVIDERS)
INFINIDYSK__PERFORMANCE__PRESET=max_playback
INFINIDYSK__PERFORMANCE__MEMORY_CACHE_MB=4096
INFINIDYSK__PERFORMANCE__READ_AHEAD_MB=80
INFINIDYSK__PERFORMANCE__READ_AHEAD_MEMORY_MB=3072
INFINIDYSK__PERFORMANCE__DISK_CACHE_ENABLED=true
INFINIDYSK__PERFORMANCE__DISK_CACHE_GB=120
INFINIDYSK__HEALTH__ENABLED=true
INFINIDYSK__HEALTH__AUTO_REPAIR=true
# Recommended if you also import unowned/harvester jobs alongside Arrs
INFINIDYSK__HEALTH__UNOWNED_ACTION=action_needed
```

Note the three credentials you will need from Infinidysk (all generated on first start if unset):
- **Admin API key** (`X-Api-Key`, `auth.api_key`) — for `bloem.storage.infinidysk` (`api_key`)
- **WebDAV username & password** (`Settings -> Platform -> WebDAV -> Connection`) — for `bloem.storage.infinidysk` (`webdav_user` / `webdav_password` for `/.ids/` HTTP Range reads)
- **SABnzbd API key** (`sab.api_key`) — for Sonarr and Radarr's download client

---

## Step 2: Docker Compose for Infinidysk + Prowlarr + Sonarr + Radarr

Follows the official [Infinidysk 2.x Docker](https://www.infinidysk.com/v2/install/docker/) and [path layout](https://www.infinidysk.com/v2/install/paths/) setup (note that 2.x keeps the `ghcr.io/infinidysk/infinidysk-next` container image name). Create `/mnt/infinidysk` and `/mnt/library/{tv-shows,movies}` owned by the UID/GID Sonarr & Radarr run as (e.g. `1000:1000`):

```yaml
name: infinidysk-arrs

services:
  infinidysk:
    image: ghcr.io/infinidysk/infinidysk-next:latest
    container_name: infinidysk
    restart: unless-stopped
    env_file: .env
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=Etc/UTC
    devices:
      - /dev/fuse:/dev/fuse
    cap_add:
      - SYS_ADMIN
    security_opt:
      - apparmor:unconfined
    ports:
      - "3000:3000"
    volumes:
      - ./infinidysk:/config
      - /mnt:/mnt:rshared
      - /mnt/library:/mnt/library
      - /sys/devices/virtual/bdi:/sys/devices/virtual/bdi:rw

  prowlarr:
    image: lscr.io/linuxserver/prowlarr:latest
    restart: unless-stopped
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=Etc/UTC
    ports:
      - "9696:9696"
    volumes:
      - ./prowlarr:/config

  sonarr:
    image: lscr.io/linuxserver/sonarr:latest
    restart: unless-stopped
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=Etc/UTC
    ports:
      - "8989:8989"
    volumes:
      - ./sonarr:/config
      - /mnt:/mnt:rslave
      - /mnt/library:/mnt/library

  radarr:
    image: lscr.io/linuxserver/radarr:latest
    restart: unless-stopped
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=Etc/UTC
    ports:
      - "7878:7878"
    volumes:
      - ./radarr:/config
      - /mnt:/mnt:rslave
      - /mnt/library:/mnt/library
```

> Mounting `/mnt:/mnt:rshared` on Infinidysk and `/mnt:/mnt:rslave` on Sonarr/Radarr ensures Infinidysk's built-in FUSE mount at `/mnt/infinidysk` propagates cleanly across restarts. Mounting `/mnt/library` into Infinidysk (and listing it in `INFINIDYSK__IMPORTS__LIBRARY_DIRS` / **Settings -> Automation -> Library -> Folders**) lets Infinidysk's maintenance job see your imported symlinks so they are never treated as unlinked. **Bloem Server never mounts `/mnt/infinidysk`** — it only needs `/mnt/library` read-only.

---

## Step 3: Configure Sonarr & Radarr (Critical Settings)

### 3.1 Download Client (SABnzbd -> Infinidysk)

In both **Sonarr** (`Settings -> Download Clients -> Add -> SABnzbd`) and **Radarr** (see also [Infinidysk: Connect Arr instances](https://www.infinidysk.com/v2/install/connect-arr/)):

| Field | Sonarr | Radarr |
| --- | --- | --- |
| Name | `infinidysk` | `infinidysk` |
| Host | `infinidysk` | `infinidysk` |
| Port | `3000` | `3000` |
| Use SSL | Off | Off |
| API Key | Infinidysk `sab_api_key` | Infinidysk `sab_api_key` |
| Category | `tv` | `movies` |
| **Remove Completed** | **Off** *(Infinidysk owns cleanup)* | **Off** |
| Remove Failed | On | On |

### 3.2 Root Folders & Naming (Bloem Folder-ID Matching)

Include `{tvdb-{TvdbId}}` / `{tmdb-{TmdbId}}` in folder names so Bloem's folder-ID parser matches every imported show and movie unambiguously:

| Setting | Sonarr | Radarr |
| --- | --- | --- |
| Root Folder | `/mnt/library/tv-shows` | `/mnt/library/movies` |
| Series / Movie Folder Format | `{Series TitleYear} {tvdb-{TvdbId}}` | `{Movie CleanTitle} ({Release Year}) {tmdb-{TmdbId}}` |
| Season Folder Format | `Season {season:00}` | — |
| Rename Episodes / Movies | Off *(preserves release tags)* | Off |
| Auto-Rename Folders | — | Off |

### 3.3 Media Management Settings (Prevent Usenet Bandwidth Burn!)

In **Settings -> Media Management** (enable **Show Advanced**) on **both** Sonarr and Radarr:

| Setting | Required Value | Why |
| --- | --- | --- |
| **Analyse video files** (`enableMediaInfo`) | **OFF** | Prevents Sonarr/Radarr from running `ffprobe` over Usenet on every imported symlink. |
| **Rescan Series/Movie Folder after Refresh** (`rescanAfterRefresh`) | **Never** | Stops periodic disk/symlink sweeps on refresh. |
| **Change File Date** (`fileDate`) | **None** | Prevents mtime updates that would force Bloem to re-probe cataloged files. |
| **Set Permissions** (`setPermissionsLinux`) | **OFF** | `chmod` follows symlinks into the Infinidysk mount. |
| **Recycle Bin** | *(empty)* | Ensures deletions remove symlinks cleanly rather than copying data. |
| **Import Extra Files** | **OFF** | Keeps the library tree limited to media symlinks. |
| **Create Empty Folders** | **OFF** | Avoids cluttering Bloem's symlink walk with empty directories. |
| **Completed Download Handling** | **ON** | Required so Arrs pick up completed Infinidysk jobs automatically. |

---

## Step 4: Configure Prowlarr (Newznab Indexers)

1. Open Prowlarr (`:9696`) -> **Indexers -> Add Indexer** and add your Usenet Newznab indexers with their API keys and daily query/grab limits.
2. Go to **Settings -> Apps -> Add Application** and add both **Sonarr** (`http://sonarr:8989`, sync TV categories such as `5000` or `5030, 5040`) and **Radarr** (`http://radarr:7878`, sync Movie categories such as `2000` or `2030, 2040`) with **Sync Level: Full Sync**.
3. Click **Sync App Indexers** and verify each indexer passes its test in Sonarr and Radarr.

---

## Step 5: Connect the Symlink Tree to Bloem Server

1. **Same host as Bloem:** bind `/mnt/library:/mnt/library:ro` into `silo-server`.
2. **Separate Bloem reader host:** mirror `/mnt/library` to the reader host every 60 seconds with `rsync -a --delete` (only symlinks are copied — a few KB!) and bind `/mnt/library:/mnt/library:ro` into `silo-server`.
3. In Bloem Admin (**Integrations -> Plugins -> Storage -> Add source -> Set up Infinidysk**), select **Local symlink tree (Sonarr / Radarr / harvester)**, set:
   - `library_root`: `/mnt/library/tv-shows` (and a second source for `/mnt/library/movies`)
   - `link_target_prefix`: `/mnt/infinidysk` *(must match `INFINIDYSK__MOUNT__DIR`)*
4. Attach the sources either as **pure Infinidysk primary libraries (zero local storage mounts)** or as **hidden `bloem.fallback_roots`** (see [Complete Setup Guide](setup-guide.md)).

---

## Optional: Unprivileged Containers Without `/dev/fuse`

If your Arr stack runs inside an unprivileged container where passing `/dev/fuse` and `SYS_ADMIN` to Infinidysk is not allowed (see [Infinidysk: WebDAV without FUSE](https://www.infinidysk.com/v2/operate/webdav/#without-fuse)):

1. Set `INFINIDYSK__MOUNT__FUSE=false` and `INFINIDYSK__MOUNT__DIR=/mnt/fallback/dav` in Infinidysk.
2. On the **Arr host only**, mount Infinidysk's WebDAV read-write at `/mnt/fallback-rw/dav` with `rclone mount --links` (rclone v1.76+; `--links` converts Infinidysk's `*.rclonelink` files into real symlinks, and read-write allows Sonarr/Radarr's Move import to delete the completed link).
3. Bind `/mnt/fallback-rw:/mnt/fallback-rw:rslave` into Sonarr and Radarr, and add a **Remote Path Mapping** in both Arrs:
   - Host: `infinidysk`, Remote Path: `/mnt/fallback/dav/`, Local Path: `/mnt/fallback-rw/dav/`.
4. **Bloem reader hosts still never run rclone or FUSE** — set `link_target_prefix: "/mnt/fallback/dav"` in `bloem.storage.infinidysk`.

---

## Troubleshooting Arr / NZB Imports

| Symptom | Cause | Fix |
| --- | --- | --- |
| Heavy Usenet bandwidth spike right after Arr imports | `Analyse video files` (`enableMediaInfo`) left ON in Sonarr/Radarr | Turn off `Analyse video files` and set `Rescan after Refresh = Never` in Media Management. |
| Bloem `/browse` shows empty folders in Symlink-tree mode | `link_target_prefix` does not match `INFINIDYSK__MOUNT__DIR` | Check `readlink` on a symlink in `/mnt/library` and set `link_target_prefix` to the exact prefix before `/.ids/`. |
| Arr cannot see new completed jobs after Infinidysk restarts | Missing `:rshared` / `:rslave` mount propagation | Mount `/mnt:/mnt:rshared` on Infinidysk and `/mnt:/mnt:rslave` on Sonarr/Radarr. |
| Import fails with `EROFS` (optional WebDAV mode) | Arr mount is `--read-only` or Remote Path Mapping is missing | Omit `--read-only` on the Arr-only mount and confirm Remote Path Mapping maps `/mnt/fallback/dav/` -> `/mnt/fallback-rw/dav/`. |
