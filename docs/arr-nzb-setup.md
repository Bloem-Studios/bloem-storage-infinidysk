# NZB & Sonarr / Radarr / Prowlarr Setup Guide

This guide details how to wire **Prowlarr**, **Sonarr**, **Radarr**, and **Infinidysk** together so NZB grabs automatically import as organized symlinks that `bloem.storage.infinidysk` streams directly over HTTP — with **zero local media downloads** and **zero rclone/FUSE mounts on Bloem reader hosts**.

![NZB grab to Bloem playback flow](images/arr-nzb-import-flow.svg)

> Works for **all three topologies** ([Pure Infinidysk with no Ceph](setup-guide.md#choosing-your-deployment-topology), Hybrid, or Hidden Fallback). Only the Arr writer host runs a tiny read-write rclone WebDAV mount for import moves; Bloem reader hosts never mount WebDAV.

---

## Why This Layout Works

1. **Infinidysk emulates SABnzbd:** Sonarr and Radarr submit NZBs to Infinidysk (`infinidysk:3000`) exactly like SABnzbd. Instead of downloading multi-gigabyte video files to disk, Infinidysk verifies NNTP article availability and creates a lightweight completed symlink under `completed-symlinks/<category>/<job>/`.
2. **Why the Arr writer host needs `rclone --links` (read-write):**
   - WebDAV has no native symlink type, so Infinidysk serves each completed link as `<filename>.rclonelink` containing the target path `/mnt/fallback/dav/.ids/<5-level-shard>/<uuid>`.
   - Mounting Infinidysk's WebDAV with `rclone mount --links` translates `*.rclonelink` into real POSIX symlinks.
   - When Sonarr or Radarr imports from a SABnzbd client, it **moves** the file: it writes a new symlink into `/mnt/fallback/library/...` copying the literal target string (`/mnt/fallback/dav/.ids/...`) and then **deletes** the completed link in Infinidysk. A read-only mount returns `EROFS` and fails every import.
   - Binding a dedicated read-write mount (`/mnt/fallback-rw/dav`) **only** into Sonarr/Radarr with a **Remote Path Mapping** (`/mnt/fallback/dav/` -> `/mnt/fallback-rw/dav/`) lets imports delete the completed link while keeping every library symlink target clean at `/mnt/fallback/dav/.ids/...`.
3. **Why Bloem reader hosts need zero FUSE:** `bloem.storage.infinidysk` only reads the symlink target string with `os.Readlink()`, strips `link_target_prefix` (`/mnt/fallback/dav`), and fetches bytes directly from `http://<infinidysk>:3000/.ids/<shard>/<uuid>` over HTTP `Range` requests.

---

## Step 1: Configure Infinidysk for SABnzbd + Symlinks

In your Infinidysk `.env` (or container environment):

```env
# Serve via WebDAV + JSON API only (no FUSE inside Infinidysk)
INFINIDYSK__MOUNT__FUSE=false
INFINIDYSK__IMPORTS__STRATEGY=symlinks
INFINIDYSK__MOUNT__DIR=/mnt/fallback/dav

# Categories accepted on Infinidysk's SABnzbd-compatible API
INFINIDYSK__SAB__CATEGORIES='["tv", "movies"]'

# Usenet providers & performance caches (adjust for your host)
INFINIDYSK__PERFORMANCE__PRESET=max_playback
INFINIDYSK__PERFORMANCE__MEMORY_CACHE_MB=4096
INFINIDYSK__PERFORMANCE__READ_AHEAD_MB=80
INFINIDYSK__PERFORMANCE__READ_AHEAD_MEMORY_MB=3072
INFINIDYSK__PERFORMANCE__DISK_CACHE_ENABLED=true
INFINIDYSK__PERFORMANCE__DISK_CACHE_GB=120
INFINIDYSK__HEALTH__ENABLED=true
INFINIDYSK__HEALTH__AUTO_REPAIR=true
```

Note the three credentials you will need from Infinidysk:
- **Infinidysk API key** (`X-Api-Key`) — for `bloem.storage.infinidysk` (`api_key`)
- **WebDAV username & password** — for `bloem.storage.infinidysk` (`webdav_user` / `webdav_password`) and the writer host's `rclone.conf`
- **SABnzbd API key** (`sab_api_key`) — for Sonarr and Radarr's download client

---

## Step 2: Set Up the Read-Write WebDAV Mount (Writer Host Only)

Run this **only** on the host running Sonarr and Radarr (never on dedicated Bloem reader hosts).

### 2.1 Install rclone & write `/etc/rclone-fallback/rclone.conf` (`0600 root:root`)

Use `rclone` v1.76+ (must support `--links`):

```ini
[fallback-dav]
type = webdav
url = http://192.0.2.195:3000/
vendor = other
user = YOUR_WEBDAV_USER
pass = <output of: rclone obscure ->
```

Verify connectivity:

```sh
rclone lsd fallback-dav: --config /etc/rclone-fallback/rclone.conf
# Expected directories: .ids, completed-symlinks, content, nzbs
```

### 2.2 Create directories & systemd unit `fallback-dav-rw.service`

Create `/mnt/fallback-rw/dav` and `/mnt/fallback/library/{tv-shows,movies}` (owned by the UID/GID Sonarr & Radarr run as, e.g. `1000:1000`):

```ini
# /etc/systemd/system/fallback-dav-rw.service (writer host ONLY)
[Unit]
Description=Read-write rclone WebDAV mount of Infinidysk for Sonarr/Radarr imports
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
ExecStartPre=-/bin/sh -c 'findmnt -rn -t fuse.rclone -M /mnt/fallback-rw/dav >/dev/null && /bin/fusermount3 -uz /mnt/fallback-rw/dav || true'
ExecStart=/usr/bin/rclone mount fallback-dav: /mnt/fallback-rw/dav \
  --config /etc/rclone-fallback/rclone.conf \
  --allow-other \
  --links \
  --umask 022 \
  --vfs-cache-mode off \
  --buffer-size 4M \
  --vfs-read-chunk-size 8M \
  --vfs-read-chunk-size-limit 64M \
  --dir-cache-time 30s \
  --poll-interval 0 \
  --contimeout 5s \
  --timeout 30s \
  --low-level-retries 2 \
  --attr-timeout 30s \
  --no-checksum
ExecStop=/bin/fusermount3 -uz /mnt/fallback-rw/dav
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

Enable and start it:

```sh
systemctl daemon-reload
systemctl enable --now fallback-dav-rw.service
```

> **Infinidysk enforces write scope server-side:** even through a read-write mount, Infinidysk permits deleting completed symlinks (`completed-symlinks/...`) and managing queued NZBs (`nzbs/...`), while refusing deletion of content objects (`403`).

---

## Step 3: Docker Compose for Infinidysk + Prowlarr + Sonarr + Radarr

```yaml
name: infinidysk-arrs

services:
  infinidysk:
    image: ghcr.io/infinidysk/infinidysk-next:v2.0.0
    restart: unless-stopped
    env_file: .env
    ports:
      - "3000:3000"
    volumes:
      - ./infinidysk:/config

  prowlarr:
    image: lscr.io/linuxserver/prowlarr:latest
    restart: unless-stopped
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=UTC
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
      - TZ=UTC
    ports:
      - "8989:8989"
    volumes:
      - ./sonarr:/config
      - /mnt/fallback/library:/mnt/fallback/library
      - /mnt/fallback-rw:/mnt/fallback-rw:rslave

  radarr:
    image: lscr.io/linuxserver/radarr:latest
    restart: unless-stopped
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=UTC
    ports:
      - "7878:7878"
    volumes:
      - ./radarr:/config
      - /mnt/fallback/library:/mnt/fallback/library
      - /mnt/fallback-rw:/mnt/fallback-rw:rslave
```

> Notice `:rslave` on `/mnt/fallback-rw`: if `fallback-dav-rw.service` restarts on the host, the remount propagates automatically into Sonarr and Radarr without restarting the containers.

---

## Step 4: Configure Sonarr & Radarr (Critical Settings)

### 4.1 Download Client (SABnzbd -> Infinidysk)

In both **Sonarr** (`Settings -> Download Clients -> Add -> SABnzbd`) and **Radarr**:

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

### 4.2 Remote Path Mapping (Required for Import Moves)

In both **Sonarr** and **Radarr** (`Settings -> Download Clients -> Remote Path Mappings -> Add`):

| Field | Value |
| --- | --- |
| Host | `infinidysk` *(must exactly match the Download Client `Host` field)* |
| Remote Path | `/mnt/fallback/dav/` |
| Local Path | `/mnt/fallback-rw/dav/` |

### 4.3 Root Folders & Naming (Bloem Folder-ID Matching)

Include `{tvdb-{TvdbId}}` / `{tmdb-{TmdbId}}` in folder names so Bloem's folder-ID parser matches every imported show and movie unambiguously:

| Setting | Sonarr | Radarr |
| --- | --- | --- |
| Root Folder | `/mnt/fallback/library/tv-shows` | `/mnt/fallback/library/movies` |
| Series / Movie Folder Format | `{Series TitleYear} {tvdb-{TvdbId}}` | `{Movie CleanTitle} ({Release Year}) {tmdb-{TmdbId}}` |
| Season Folder Format | `Season {season:00}` | — |
| Rename Episodes / Movies | Off *(preserves release tags)* | Off |
| Auto-Rename Folders | — | Off |

### 4.4 Media Management Settings (Prevent Usenet Bandwidth Burn!)

In **Settings -> Media Management** (enable **Show Advanced**) on **both** Sonarr and Radarr:

| Setting | Required Value | Why |
| --- | --- | --- |
| **Analyse video files** (`enableMediaInfo`) | **OFF** | Prevents Sonarr/Radarr from running `ffprobe` over Usenet on every imported symlink. |
| **Rescan Series/Movie Folder after Refresh** (`rescanAfterRefresh`) | **Never** | Stops periodic disk/symlink sweeps on refresh. |
| **Change File Date** (`fileDate`) | **None** | Prevents mtime updates that would force Bloem to re-probe cataloged files. |
| **Set Permissions** (`setPermissionsLinux`) | **OFF** | `chmod` dereferences symlinks into WebDAV. |
| **Recycle Bin** | *(empty)* | Ensures deletions remove symlinks cleanly rather than copying data. |
| **Import Extra Files** | **OFF** | Keeps the library tree limited to media symlinks. |
| **Create Empty Folders** | **OFF** | Avoids cluttering Bloem's symlink walk with empty directories. |
| **Completed Download Handling** | **ON** | Required so Arrs pick up completed Infinidysk jobs automatically. |

---

## Step 5: Configure Prowlarr (Newznab Indexers)

1. Open Prowlarr (`:9696`) -> **Indexers -> Add Indexer** and add your Usenet Newznab indexers with their API keys and daily query/grab limits.
2. Go to **Settings -> Apps -> Add Application** and add both **Sonarr** (`http://sonarr:8989`, sync categories `5030, 5040`) and **Radarr** (`http://radarr:7878`, sync categories `2030, 2040`) with **Sync Level: Full Sync**.
3. Click **Sync App Indexers** and verify each indexer passes its test in Sonarr and Radarr.

---

## Step 6: Connect the Symlink Tree to Bloem Server

1. **Same host as Bloem:** bind `/mnt/fallback/library:/mnt/fallback/library:ro` into `silo-server`.
2. **Separate Bloem reader host:** mirror `/mnt/fallback/library` to the reader host every 60 seconds with `rsync -a --delete` (only symlinks are copied — a few KB!) and bind `/mnt/fallback/library:/mnt/fallback/library:ro` into `silo-server`.
3. Follow **[Steps 3–6 of the Complete Setup Guide](setup-guide.md#step-3-pin-the-plugin-release-in-bloem-server)** to pin `bloem.storage.infinidysk`, install sources for `/mnt/fallback/library/tv-shows` and `/mnt/fallback/library/movies` (`link_target_prefix: "/mnt/fallback/dav"`), and attach them either as **pure Infinidysk primary libraries (no Ceph needed)** or as **hidden `bloem.fallback_roots`**.

---

## Troubleshooting Arr / NZB Imports

| Symptom | Cause | Fix |
| --- | --- | --- |
| Import fails with `EROFS` / `Read-only file system` | Arrs pointed at a `--read-only` mount or missing Remote Path Mapping | Confirm `fallback-dav-rw.service` omits `--read-only` and Remote Path Mapping maps `/mnt/fallback/dav/` -> `/mnt/fallback-rw/dav/` with exact Host `infinidysk`. |
| Completed items show as tiny `.rclonelink` text files | rclone mount missing `--links` | Add `--links` to `fallback-dav-rw.service` and restart it (`rclone` v1.76+ required). |
| Imported symlink points to `/mnt/fallback-rw/dav/...` instead of `/mnt/fallback/dav/...` | `INFINIDYSK__MOUNT__DIR` was changed to `/mnt/fallback-rw/dav` | Keep `INFINIDYSK__MOUNT__DIR=/mnt/fallback/dav` so completed links always carry the canonical `/mnt/fallback/dav/.ids/...` target string; only the Arr Remote Path Mapping uses `/mnt/fallback-rw/dav/`. |
| Heavy Usenet bandwidth spike right after Arr imports | `Analyse video files` (`enableMediaInfo`) left ON in Sonarr/Radarr | Turn off `Analyse video files` and set `Rescan after Refresh = Never` in Media Management. |
| Arr cannot see new completed jobs after host rclone restart | Bind mount missing `:rslave` propagation | Mount `/mnt/fallback-rw:/mnt/fallback-rw:rslave` in Docker Compose and recreate Sonarr/Radarr. |
