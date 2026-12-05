# Complete System Setup Guide

This guide walks through setting up an end-to-end **Infinidysk + Bloem Server** deployment using `bloem.storage.infinidysk` — whether you want a **pure Infinidysk deployment with zero local media storage**, a hybrid local storage + Infinidysk library, or a zero-FUSE hidden fallback stack (with Sonarr/Radarr or a fallback harvester).

![Complete system setup roadmap](images/setup-pipeline.svg)

> All IP addresses (`192.0.2.x` / `198.51.100.x`) and hostnames in this guide are RFC 5737 documentation placeholders. Substitute your own internal addresses and secrets.

---

## Choosing Your Deployment Topology

Local media storage is **not required**. Choose the topology that matches your setup:

![Three deployment topologies](images/deployment-topologies.svg)

| Topology | Local Media Mounts on Bloem | How Infinidysk Is Attached | Background Jobs (Trickplay / Markers / Chapters) | Best For |
| --- | --- | --- | --- | --- |
| **1. Pure Infinidysk (No Local Storage)** | **None** in Mode 1 (Direct API); tiny read-only symlink tree only in Mode 2 | Ordinary primary library location (no `bloem.fallback_roots`) | **Run normally** and read bytes through Infinidysk unless disabled on that library | Diskless / zero-NAS movie & TV servers backed by Usenet + NVMe cache |
| **2. Hybrid (Local Storage + Infinidysk)** | Local storage for disk folders only | Mixed in the same library alongside filesystem paths | Local files read from disk; Infinidysk files read through Infinidysk | Keeping torrent-only or rare media on local storage while streaming mainstream titles from Usenet |
| **3. Primary Storage + Hidden Fallback** | Primary local storage / NAS + optional read-only symlink tree (zero FUSE) | Configured via `bloem.fallback_roots` (`source_key`, optional `mirrors_prefix`) | **Skipped automatically** (`SkipsBackgroundReads`) + zero-read mirroring | Zero-downtime outage protection behind primary local storage / NAS |

### Important trade-offs for Pure Infinidysk (Option 1 — no local storage)

- **Background analysis reads from Usenet:** `SkipsBackgroundReads` only applies to `bloem.fallback_roots`. On a pure primary Infinidysk library, trickplay (seek previews), chapter thumbnails, and intro/credits detection will pull bytes through Infinidysk (and into its NVMe cache). If you want to minimize Usenet bandwidth, disable trickplay, chapter thumbnails, and intro/credits analysis on that library.
- **Usenet coverage & takedowns:** Releases that are torrent-only, DMCA'd (`gone`), or unavailable on your Usenet providers have no local disk copy behind them.
- **Supported library types:** `bloem.storage.infinidysk` supports **`movies`** and **`series` (TV)** libraries (Direct Play, Transcode Nodes, and downloads). Ebooks, manga, and audiobooks stay on Bookwarehouse, S3, or local disk; mixed libraries are not supported on native storage.
- **Stock Silo switching:** Stock Silo does not read `bloem-storage:` locations, so a pure Infinidysk library only serves while running Bloem Server (not after failing back to stock Silo).

---

## Prerequisites

- **Bloem Server** with native storage and native series/movie support enabled (`bloem-server` `2026.12.05.2` or newer).
- **[Infinidysk 2.x](https://www.infinidysk.com/v2/)** ([GitHub](https://github.com/infinidysk/infinidysk); Docker image `ghcr.io/infinidysk/infinidysk-next:latest` or a pinned `v2.x.y` tag) reachable over HTTPS (or HTTP on a firewalled private LAN with `allow_insecure_http: true`).
- Platform administrator credentials on Bloem Server and shell access on each Bloem host (for approval pinning and, in Mode 2, read-only symlink bind mounts).

---

## Step 1: Configure Infinidysk & Network Firewall

### 1.1 Recommended Infinidysk configuration

Configure Infinidysk for HTTP streaming with generous RAM and NVMe caches (see the official [Infinidysk 2.x environment reference](https://www.infinidysk.com/v2/reference/environment/) and [WebDAV & Without FUSE guide](https://www.infinidysk.com/v2/operate/webdav/)):

- **Mode 1 (Direct API) or unprivileged containers without `/dev/fuse`:** set `INFINIDYSK__MOUNT__FUSE=false`.
- **Mode 2 (Symlink-tree) with Sonarr/Radarr on a standard Docker host:** set `INFINIDYSK__MOUNT__FUSE=true` and `INFINIDYSK__MOUNT__DIR=/mnt/infinidysk` on the Arr host so Sonarr/Radarr import symlinks directly with zero rclone (see [docs/arr-nzb-setup.md](arr-nzb-setup.md)).
- **Bloem Server reader hosts never run FUSE or rclone** in either mode — `bloem.storage.infinidysk` always reads directly over HTTP.

```env
# Set false for Direct API mode (Mode 1) or unprivileged containers;
# set true on a standard Docker Arr host (see docs/arr-nzb-setup.md)
INFINIDYSK__MOUNT__FUSE=false
INFINIDYSK__IMPORTS__STRATEGY=symlinks
INFINIDYSK__MOUNT__DIR=/mnt/infinidysk

# Playback & cache tuning (adjust to available RAM and NVMe)
INFINIDYSK__PERFORMANCE__PRESET=max_playback
INFINIDYSK__PERFORMANCE__MEMORY_CACHE_MB=4096
INFINIDYSK__PERFORMANCE__READ_AHEAD_MB=80
INFINIDYSK__PERFORMANCE__READ_AHEAD_MEMORY_MB=3072
INFINIDYSK__PERFORMANCE__DISK_CACHE_ENABLED=true
INFINIDYSK__PERFORMANCE__DISK_CACHE_GB=120
INFINIDYSK__PERFORMANCE__DISK_CACHE_MAX_AGE_HOURS=168

# Health & observability
INFINIDYSK__HEALTH__ENABLED=true
INFINIDYSK__HEALTH__AUTO_REPAIR=true
# Keep unowned/harvester items flagged rather than auto-deleted on health failures
INFINIDYSK__HEALTH__UNOWNED_ACTION=action_needed
INFINIDYSK__METRICS__PROMETHEUS=true
```

Verify Infinidysk is healthy from your Bloem host before continuing:

```sh
curl -fsS -o /dev/null -w "HTTP %{http_code}\n" http://192.0.2.195:3000/healthz
# Expected: HTTP 200
```

### 1.2 Firewall allow-list

Port `3000` serves both the JSON API and raw media streams. Restrict TCP `3000` on the Infinidysk host strictly to:

| Source | Purpose |
| --- | --- |
| Primary & standby Bloem Server IPs (e.g. `192.0.2.135`, `192.0.2.235`) | Direct `bloem.storage.infinidysk` metadata + HTTP `Range` reads |
| Writer host IP (Mode 2 only, if Arrs run on a separate host) | Arr SABnzbd API calls to Infinidysk (`:3000`) |
| Monitoring / drill host IP (optional) | Prometheus scrape + weekly direct-HTTP read drill |

> **Security note:** If using plain `http://` (`allow_insecure_http: true`), keep traffic strictly on an isolated management/storage VLAN or WireGuard tunnel because `X-Api-Key` and WebDAV Basic auth headers are sent unencrypted.

---

## Step 2: Choose Mode 1 (Direct API) or Mode 2 (Symlink-Tree)

### Mode 1: Direct API mode (simplest)

No host mounts or symlinks are needed. Skip to [Step 3](#step-3-pin-the-plugin-release-in-bloem-server) and leave `library_root` empty when installing the source; set `root_path` (default `/content`) to the folder inside Infinidysk you want Bloem to browse.

### Mode 2: Symlink-tree mode (Sonarr / Radarr / Harvester + zero-FUSE Bloem readers)

> **Full NZB & Arr walkthrough:** For complete Prowlarr, Sonarr, Radarr, Infinidysk SABnzbd emulator, Docker Compose, and zero-Usenet-burn Media Management settings (no rclone required; with flow diagram), see **[docs/arr-nzb-setup.md](arr-nzb-setup.md)**.

In Mode 2, writers (Sonarr, Radarr, or a fallback harvester) organize media into standard movie/TV directories of symlinks whose targets look like:

```text
/mnt/fallback/library/mirror-tv/television/20s/Example Show (2024) {tvdb-12345}/Season 01/Example Show - S01E01.mkv
  -> /mnt/infinidysk/.ids/0/1/9/0/a/0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b
```

1. **Organize symlinks on the Arr/writer host:** On a standard Docker host, Infinidysk exposes completed symlinks directly to Sonarr/Radarr via its built-in mount (`INFINIDYSK__MOUNT__FUSE=true`, no rclone needed; see [arr-nzb-setup.md](arr-nzb-setup.md)). Bloem reader hosts **never** run FUSE or `rclone mount`.
2. **Mirror the symlink tree to Bloem reader hosts (if Bloem runs on a separate host):**
   Sync only the tiny symlink tree (typically a few kilobytes) every 60 seconds with a systemd timer:

   ```sh
   rsync -a --delete root@writer-host:/mnt/fallback/library/ /mnt/fallback/library/
   ```

3. **Bind-mount `/mnt/fallback/library` read-only into the Bloem container:**
   - **Docker Compose:**
     ```yaml
     volumes:
       - /mnt/fallback/library:/mnt/fallback/library:ro
     ```
   - **Nested Linux containers (host -> container -> Docker):**
     Bind `/mnt/fallback/library` read-only into the container; `/mnt/infinidysk` does **not** need to be mounted or present on the reader host because `bloem.storage.infinidysk` only reads symlink target strings via `os.Readlink()`.

---

## Step 3: Pin the Plugin Release in Bloem Server

`bloem.storage.infinidysk` enforces `RequirePinned: true`. On **every** Bloem Server host (active and standby), add the release's exact entry from the [Bloem plugin catalog](https://github.com/Bloem-Studios/bloem-plugins) (`infinidysk-v0.1.1`) to the JSON map pointed to by `BLOEM_NATIVE_STORAGE_APPROVALS` (e.g. `/opt/bloem/native-storage-approvals.json`):

```json
{
  "infinidysk-0.1.1-linux-amd64-b26d5992632f": {
    "os": "linux",
    "arch": "amd64",
    "checksum": "b26d5992632f308213f6e5ad6c4ef4348c3bb62820e00e76f6cba3b74ae4781d",
    "manifest": {
      "pluginId": "bloem.storage.infinidysk",
      "version": "0.1.1",
      "checksum": "b26d5992632f308213f6e5ad6c4ef4348c3bb62820e00e76f6cba3b74ae4781d",
      "siloApiVersion": "v1",
      "supportedPlatforms": [
        { "os": "linux", "arch": "amd64" },
        { "os": "linux", "arch": "arm64" },
        { "os": "darwin", "arch": "arm64" }
      ],
      "globalConfigSchema": [ "...exact output of `./plugin-linux-amd64 manifest`..." ]
    }
  }
}
```

> Verify the exact `checksum` against `checksums.txt` of the catalog release you are installing (for `linux/arm64` or `darwin/arm64`, use the matching platform checksum and run `./plugin-<os>-<arch> manifest` to populate the `manifest` object with `"checksum"` set to the binary's SHA-256). Note that Bloem Server indexes pins by `(plugin_id, checksum)`, while the catalog `artifact_key` used in Step 4 includes the full 64-character SHA-256 (`GET /api/bloem/v2/admin/platform/native-storage/artifacts`).

Enforce strict permissions and restart `silo-server` so the new approval is loaded:

```sh
chown root:root /opt/bloem/native-storage-approvals.json
chmod 0400 /opt/bloem/native-storage-approvals.json
docker compose restart silo-server
```

---

## Step 4: Install Native Infinidysk Source(s) in Bloem

**In the Bloem Admin Web UI (easiest):** open **Integrations -> Plugins -> Storage -> Add source -> Set up Infinidysk**, choose **Direct API (/content, no local mounts)** or **Local symlink tree (Sonarr / Radarr / harvester)**, enter your Infinidysk server URL, API key, and WebDAV credentials, pick **Movies** and/or **TV Shows (Series)**, and click **Install Infinidysk**.

**Or via the Platform Admin API (`curl`):** obtain a platform-scoped admin token and check the exact catalog `artifact_key` (which uses the full 64-character SHA-256):

```sh
# 1. Sign in as a platform administrator
USER_TOKEN=$(curl -fsS -X POST https://bloem.example/api/v2/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"YOUR_PASSWORD"}' | jq -r '.access_token // .token')

# 2. Exchange for a platform admin session token
PLAT_TOKEN=$(curl -fsS -X POST https://bloem.example/api/bloem/v2/admin/session \
  -H "Authorization: Bearer $USER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"scope":"platform"}' | jq -r '.access_token // .token')

# 3. Read the exact admitted catalog artifact_key for this host platform
ARTIFACT_KEY=$(curl -fsS https://bloem.example/api/bloem/v2/admin/platform/native-storage/artifacts \
  -H "Authorization: Bearer $PLAT_TOKEN" \
  | jq -r '.artifacts[] | select(.plugin_id=="bloem.storage.infinidysk" and .catalog==true) | .artifact_key' | head -n1)
```

### Option A: Single source (Direct API or single Symlink tree)

```sh
curl -fsS -X POST https://bloem.example/api/bloem/v2/admin/platform/native-storage/catalog/installations \
  -H "Authorization: Bearer $PLAT_TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{
    \"artifact_key\": \"${ARTIFACT_KEY}\",
    \"provider_source_id\": \"infinidysk_tv\",
    \"root_entry_id\": \"root\",
    \"enabled\": true,
    \"config\": {
      \"connection\": {
        \"source_id\": \"infinidysk_tv\",
        \"source_name\": \"Infinidysk TV\",
        \"base_url\": \"http://192.0.2.195:3000\",
        \"api_key\": \"YOUR_INFINIDYSK_API_KEY\",
        \"webdav_user\": \"YOUR_WEBDAV_USER\",
        \"webdav_password\": \"YOUR_WEBDAV_PASSWORD\",
        \"library_root\": \"/mnt/fallback/library/mirror-tv\",
        \"link_target_prefix\": \"/mnt/infinidysk\",
        \"media_kinds\": [\"series\"],
        \"allow_insecure_http\": true,
        \"max_concurrent_reads\": 64,
        \"index_ttl_seconds\": 30
      }
    }
  }" | jq '.source | {source_key, installation_id, enabled}'
```

*(For Mode 1 Direct API, omit `library_root` and `link_target_prefix` and set `"root_path": "/content"`.)*

### Option B: Separate mirrored & substitute sources for the same library

Because `library_storage_locations` enforces `UNIQUE(source_key, folder_id)`, install **two** sources pointing to the same Infinidysk server when one library needs both:
- an exact-release mirrored fallback tree (`infinidysk_mirror_tv`, `library_root: "/mnt/fallback/library/mirror-tv"`), and
- a substitute-release fallback tree (`infinidysk_sub_tv`, `library_root: "/mnt/fallback/library/sub-tv"`).

### Verify each source via `/browse`

```sh
curl -fsS "https://bloem.example/api/bloem/v2/admin/platform/native-storage/sources/${SOURCE_KEY}/browse" \
  -H "Authorization: Bearer $PLAT_TOKEN" | jq '.directories | map(.name)'
# Expected: HTTP 200 listing your top-level folders (e.g. ["television"])
```

---

## Step 5: Attach to a Library or Configure `bloem.fallback_roots`

### Option A: Pure Infinidysk (no local storage) or Hybrid primary library

1. In Bloem Admin (**Libraries -> Create Library** or **Edit Library -> Locations**), create a `movies` or `series` library (or open an existing one).
2. For a **pure Infinidysk** library, leave **Filesystem paths** completely empty (zero local storage mounts), add your Infinidysk source, select the root folder(s), and save.
3. For a **hybrid** library, keep your existing local filesystem paths alongside the selected Infinidysk source folders.
4. *(Recommended for pure Infinidysk if you want to minimize Usenet pulls)*: disable trickplay generation, chapter thumbnails, and intro/credits detection for the Infinidysk library unless you want those jobs reading through Infinidysk's NVMe cache.
5. Save and trigger a library scan.

### Option B: Hidden native fallback roots (primary storage outage protection)

Set `bloem.fallback_roots` via `PUT /api/v2/admin/settings` using the `source_key` values returned in Step 4:

```sh
curl -fsS -X PUT https://bloem.example/api/v2/admin/settings \
  -H "Authorization: Bearer $USER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "values": {
      "bloem.fallback_roots": "[{\"library_id\":2,\"source_key\":\"<MIRROR_SOURCE_KEY>\",\"mirrors_prefix\":\"/mnt/primary-media\"},{\"library_id\":2,\"source_key\":\"<SUBSTITUTE_SOURCE_KEY>\"}]"
    }
  }'
```

- Only set `mirrors_prefix` on a root whose files are **exact releases** matching the primary paths under `mirrors_prefix` (copying metadata with 0 remote bytes read).
- Keep substitute releases in a separate source **without** `mirrors_prefix` so Bloem probes and matches them normally.

Trigger a full library scan (note `library_id` is a JSON string):

```sh
curl -fsS -X POST https://bloem.example/api/v2/scan \
  -H "Authorization: Bearer $USER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"library_id": "2"}'
```

---

## Step 6: End-to-End Verification Checklist

Run through all five checks before retiring any legacy rclone FUSE mount on reader hosts:

1. **Scan runs completed cleanly (Postgres):**
   ```sql
   SELECT source_key, state, created_at, completed_at
   FROM bloem_storage_scan_runs
   ORDER BY created_at DESC LIMIT 10;
   ```
   Expect `state = 'complete'` for every Infinidysk source.

2. **Files cataloged with expected `probe_source` and linked to episodes/movies:**
   ```sql
   SELECT split_part(file_path, '/', 1) AS location_prefix,
          probe_source,
          count(*) AS total,
          count(content_id) AS with_content,
          count(episode_id) AS with_episode
   FROM media_files
   WHERE file_path LIKE 'bloem-storage:<LOCATION_ID>/%'
   GROUP BY 1, 2;
   ```
   - Exact mirrored copies show `probe_source = 'mirror'` (0 Usenet bytes read).
   - Substitutes or renamed files show `probe_source = 'storage'`.

3. **Fallback hiding verified while primary is healthy:**
   Query `GET /api/v2/catalog/items/<episode_id>/versions` with a viewer session + `X-Profile-ID` header and confirm the native fallback `file_id` is **not** returned while primary storage is healthy.

4. **Direct HTTP Range playback verified end-to-end:**
   ```sh
   curl -fsS -D - -H "Authorization: Bearer $USER_TOKEN" \
     -H "X-Profile-ID: $PROFILE_ID" \
     -H "Range: bytes=0-65535" \
     "https://bloem.example/api/v2/direct-download?file_id=<FALLBACK_FILE_ID>" \
     -o /tmp/head.bin
   # Expect HTTP 206, Content-Range: bytes 0-65535/<file_size>
   # For MKV files, verify Matroska EBML header (1a 45 df a3):
   od -An -tx1 -N4 /tmp/head.bin
   ```

5. **Retire legacy reader FUSE mount (if migrating from rclone):**
   Disable and stop your legacy WebDAV/FUSE mount service on Bloem reader host(s), confirm the old mount directory is unmounted, and **re-run checks 3 and 4** plus any scheduled health drill (pointing the drill directly at `http://<infinidysk>:3000/.ids/...`) to prove zero FUSE dependency remains.

---

## Streaming Performance & Tuning

### Measured end-to-end streaming performance

The table below shows real end-to-end measurements through the full Bloem playback read path (`GET /api/v2/direct-download` -> Bloem `nativestorage.ReadAhead` in 2 MiB pooled blocks, 4 blocks ahead -> gRPC `StorageProvider.Read` with 4 MiB stream / 16 MiB connection flow-control windows, 256 KiB server write buffers, and pooled 128 KiB chunks -> `bloem.storage.infinidysk v0.1.5` with adaptive 16 MiB sequential stream coalescing -> HTTP `Range` GETs to Infinidysk 2.x on a private LAN with `max_playback`, 4 GiB RAM cache, 120 GiB NVMe disk cache, and 80 MiB read-ahead):

| Scenario | Payload | TTFB | Throughput | Bitrate Equivalent |
| --- | --- | --- | --- | --- |
| **Cold start** (0–32 MiB from Usenet) | 32 MiB | ~190 ms | ~10.4 MiB/s | ~83 Mbps |
| **Cold mid-file seek** (50% offset from Usenet) | 16 MiB | ~840 ms | ~13.0 MiB/s | ~104 Mbps |
| **Cold sustained pull** (32–160 MiB from Usenet) | 128 MiB | ~850 ms | ~6.7 MiB/s | ~53 Mbps |
| **Warm start** (0–32 MiB from RAM / NVMe) | 32 MiB | **~99 ms** | **~153.4 MiB/s** | **~1,227 Mbps** |
| **Warm mid-file seek** (16 MiB at 50% offset) | 16 MiB | **~67 ms** | **~144.1 MiB/s** | **~1,153 Mbps** |
| **Warm sustained stream** (32–160 MiB from RAM / NVMe) | 128 MiB | **~74 ms** | **~259.1 MiB/s** | **~2,072 Mbps** |
| **4 concurrent warm streams** (32 MiB each) | 128 MiB total | **~147 ms max** | **~262.3 MiB/s** | **~2,098 Mbps aggregate** |
| **8 concurrent warm streams** (32 MiB each) | 256 MiB total | **~174 ms max** | **~458.9 MiB/s** | **~3,671 Mbps aggregate** |

**Key takeaways:**

- **The plugin and Bloem Server are not the bottleneck:** warm single-stream reads reach **~2.07 Gbps (~259 MiB/s)**, warm starts and mid-file seeks deliver **~1.15–1.23 Gbps at ~67–99 ms TTFB**, and 8 concurrent streams scale to **~3.67 Gbps aggregate (~459 MiB/s)** at ~174 ms max TTFB from a single client.
- **Cold playback speed follows your Usenet providers and read-ahead:** cold starts (~190 ms TTFB) and cold mid-file seeks (~840 ms TTFB) sustain ~53–104 Mbps on pooled US backbones — comfortably ahead of 1080p WEB-DL (~5–15 Mbps) and typical 4K streams (~20–50 Mbps).
- **High-bitrate 4K remuxes (60–90+ Mbps):** pool multiple fast Usenet backbones at equal priority, keep `INFINIDYSK__PERFORMANCE__READ_AHEAD_MB` at `80–150` MiB, and back Infinidysk's disk cache with NVMe SSD so seeks and repeated reads stay warm.

### Sizing for 1 Gbps vs 10 Gbps (Direct Play)

On high-bandwidth pipes, concurrent **Direct Play** capacity is usually bounded by **Usenet backbone speed**, **Infinidysk's read-ahead RAM pool** (`READ_AHEAD_MEMORY_MB / READ_AHEAD_MB`), and **per-process gRPC/HTTP concurrency** before the NIC saturates (transcoded streams are capped by GPU transcode nodes first):

| Link / Profile | 1080p WEB-DL (10–15 Mbps) | 4K WEB-DL (25–30 Mbps) | 4K UHD Remux (60–80 Mbps) | Suggested Tuning |
| --- | --- | --- | --- | --- |
| **1 Gbps (~940 Mbps usable)** | ~60–90 streams | ~30–35 streams | ~11–15 streams | `max_concurrent_reads: 64`, `READ_AHEAD_MB=60–80`, `READ_AHEAD_MEMORY_MB=3072–4096`, `MEMORY_CACHE_MB=4096` |
| **10 Gbps — Cold Usenet** *(pooled backbones, ~2–4 Gbps)* | ~150–300 streams | ~70–140 streams | ~25–55 streams | `max_concurrent_reads: 128–256`, `READ_AHEAD_MB=40–80`, `READ_AHEAD_MEMORY_MB=16384–32768`, NVMe disk cache |
| **10 Gbps — Warm Cache** *(single Bloem node, ~5–7 Gbps)* | ~350–600 streams | ~170–260 streams | ~65–110 streams | `max_concurrent_reads: 128–256` (HTTP keep-alive pool scales with `max_concurrent_reads`); add a second Bloem API node to saturate the full 10 Gbps |

> **Rule of thumb for distinct cold streams:** `INFINIDYSK__PERFORMANCE__READ_AHEAD_MEMORY_MB / INFINIDYSK__PERFORMANCE__READ_AHEAD_MB` sets how many distinct uncached streams can hold a full read-ahead buffer simultaneously (for example, `3072 / 80 ≈ 38` streams on a 16 GiB host, or `16384 / 60 ≈ 270` streams on a 64 GiB host). Shared/warm titles served from RAM or NVMe cache do not consume extra NNTP bandwidth.

### Performance tuning guidelines

| Lever | Where | Guidance |
| --- | --- | --- |
| `max_concurrent_reads` | Plugin `connection` (default `64`) | Keep `>=` peak concurrent viewer streams + transcode segments + probes, while staying within Infinidysk's NNTP connection budget. |
| `index_ttl_seconds` | Plugin `connection` (default `30`) | In symlink-tree mode, increase to `60–120` s on large Infinidysk libraries (`>10k` files) to reduce full `/api/v1/files` refreshes during back-to-back scans. |
| `INFINIDYSK__PERFORMANCE__MEMORY_CACHE_MB` | Infinidysk env | Size generously (e.g. 4–8 GiB) so active streams and seeks hit RAM without re-fetching NNTP segments. |
| `INFINIDYSK__PERFORMANCE__READ_AHEAD_MB` | Infinidysk env | `64–80` MiB balances fast sequential playback against wasted read-ahead on ffprobe/seeks. |
| `INFINIDYSK__PERFORMANCE__DISK_CACHE_GB` | Infinidysk env | Put on NVMe SSD; keeps recently played or drilled episodes warm across restarts. |

### Common issues

| Symptom | Likely Cause | Fix |
| --- | --- | --- |
| `artifact_rejected` on install | Missing or mismatched SHA-256 in `BLOEM_NATIVE_STORAGE_APPROVALS`, or file mode/owner rejected | Verify exact SHA-256, `root:root` ownership, `0400` permissions, no symlinks in path, and restart `silo-server`. |
| `platform_setting_required` (HTTP 403) or `not_found` (HTTP 404) | Organization-admin scope used for Infinidysk catalog install/upgrade or `library_root` / `link_target_prefix` | Use a platform-scoped admin token (`/api/bloem/v2/admin/session` with `{"scope":"platform"}`) against `/api/bloem/v2/admin/platform/native-storage/...`. |
| `/browse` returns empty list in Mode 2 | `library_root` not bind-mounted into Bloem container, or symlink targets do not start with `link_target_prefix + "/.ids/"` | Check `ls -l` inside the Bloem container and confirm `link_target_prefix` matches `readlink` output. |
| Scan completes with `0` files | Symlink UUID not present in Infinidysk `/api/v1/files` index, or `media_kinds` excludes library type | Confirm `media_kinds` includes `"series"`/`"movies"`, and check `GET /api/v1/files` returns the file's `item_id`. |
| `HTTP 401` / `PermissionDenied` on `Read` | Wrong `webdav_user` / `webdav_password` (note: `/api/v1/files` uses `api_key`, while `/.ids/` uses WebDAV Basic auth) | Verify `curl -u user:pass -I http://<infinidysk>:3000/.ids/...` returns `HTTP 200`. |
| `FailedPrecondition` (`revision_conflict`) | File size changed in Infinidysk after Bloem scanned it | Trigger a library scan to refresh `bloem_storage_file_refs` with the new revision. |
