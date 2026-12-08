# Architecture & Protocol Flows

This document describes every runtime flow between **Bloem Server**, the `bloem.storage.infinidysk` plugin subprocess, **[Infinidysk 2.x](https://www.infinidysk.com/v2/)** ([GitHub](https://github.com/infinidysk/infinidysk)), and optional **Arr / harvester** symlink producers.

For step-by-step installation and configuration, see the [Complete Setup Guide](setup-guide.md) and the [NZB & Sonarr / Radarr / Prowlarr Setup Guide](arr-nzb-setup.md).

---

## 1. Complete System Topology

![Complete system architecture](images/system-architecture.svg)

### Component roles

| Component | Runs on | Responsibility |
| --- | --- | --- |
| **Bloem Server (`silo-server`)** | Reader host(s) | Library catalog, viewer authorization, playback preflight, fallback hiding, scan orchestration, transcode relay. |
| **`bloem.storage.infinidysk`** | Subprocess of Bloem Server | Implements `bloem.plugin.v1.StorageProvider` (`Describe`, `List`, `Stat`, `Read`). Talks directly to Infinidysk over pooled HTTP. |
| **Infinidysk v2** | Infinidysk host (`:3000`) | Exposes JSON explorer API (`/api/v1/files`) and immutable content-addressed byte endpoints (`/.ids/<5-level-shard>/<uuid>`), backed by RAM + NVMe caches and Usenet NNTP providers. Runs with `MOUNT__FUSE=false` for Direct API mode (or unprivileged containers), or `MOUNT__FUSE=true` on a standard Docker Arr host so Arrs import symlinks directly. |
| **Arr / Harvester stack (optional)** | Writer host | Organizes completed Usenet imports into clean show/movie folders of symlinks pointing to `<link_target_prefix>/.ids/<shard>/<uuid>`. Uses Infinidysk's built-in mount on standard Docker hosts (no rclone needed), or an optional Arr-only read-write WebDAV mount inside unprivileged containers without `/dev/fuse`. |
| **Symlink mirror (optional)** | Reader host(s) | Periodically `rsync`s the tiny symlink tree (`/mnt/fallback/library`) from the writer host to reader hosts and bind-mounts it read-only into Bloem. **No FUSE mount exists on reader hosts.** |

---

## 2. Two Directory-Layout Modes

![Direct API mode vs Symlink-tree mode](images/two-modes.svg)

The plugin chooses its listing strategy from a single configuration field: `library_root`.

### Mode 1: Direct API mode (`library_root` empty)

1. `Describe()` reports `root_entry_id = "root"`, `revision_pinned_reads = true`, `directory_only_listing = true`, and declared `media_kinds`.
2. `List(parent_id, cursor)` queries `GET /api/v1/files?path=<dir>&sort=name&order=asc&limit=1000&offset=<n>` with `X-Api-Key`, translating directories, files, and virtual `/.ids/` symlinks into `StorageEntry` rows.
3. Each directory's `entry_id` is `"root"` or `"d:" + base64url(rel_path)`, each file's `entry_id` is `"f:" + <uuid> + ":" + base64url(rel_path)`, and its `revision` is `infinidysk-v1:<uuid>:<bytes>`.
4. `Stat(entry_id)` queries `GET /api/v1/files/{id}` for files (or `ListDir` for directories) and returns current size, mtime, and revision.

### Mode 2: Symlink-tree mode (`library_root` set)

1. `List(parent_id)` walks the local directory under `library_root` using `os.ReadDir` and `os.Readlink` **only** — it never calls `os.Stat` on symlink targets, so a missing or unmounted `/mnt/fallback/dav` causes zero errors or hangs.
2. Each symlink target is validated against `<link_target_prefix>/.ids/<c0>/<c1>/<c2>/<c3>/<c4>/<uuid>`:
   - Targets outside `link_target_prefix`, containing `..` traversal, or missing a valid 5-level hex shard + UUID are skipped safely.
   - Regular files inside `library_root` are ignored; only valid Infinidysk symlinks are exposed.
3. File sizes and timestamps come from an in-memory map (`map[uuid]APIFileEntry`) populated from `GET /api/v1/files` (up to `maxIndexPages = 2,000`, `1,000` entries per page = 2,000,000 items) and cached for `index_ttl_seconds` (default `120` s), with singleflight **stale-while-revalidate** background refresh once warm and a bounded `10,000`-entry 404 negative cache so broken symlinks never hammer the API. Items marked in a terminal unhealthy state (`corrupted`, `failed`, `unavailable`, `missing`, `unhealthy`, `deleted`, `error`, `action_needed`) are filtered out in `List` and rejected in `Stat`. Unpinned `Stat` calls (`expected_revision == ""`) also hit this warm index cache.
4. Each file's `entry_id` is `"f:" + <uuid> + ":" + base64url(rel_path)` (and directories use `"root"` or `"d:" + base64url(rel_path)`), its `revision` is `infinidysk-v1:<uuid>:<bytes>`, and byte reads always resolve to the exact sharded URL `/.ids/<c0>/<c1>/<c2>/<c3>/<c4>/<uuid>`.

---

## 3. Scan & Zero-Read Mirroring Flow

![Scan and zero-read mirroring flow](images/scan-and-mirror-flow.svg)

### Pure / Primary Native Infinidysk Libraries (No Local Storage / No Fallback)

When an Infinidysk source is attached directly as a library's own location (no filesystem paths and no `bloem.fallback_roots`):

1. Bloem runs only the native storage scan (`library_storage_locations`), skipping any filesystem walk completely.
2. Each discovered movie or episode is probed once via bounded `ffprobe` over gRPC `Read()` -> HTTP `Range` GETs (`probe_source = 'storage'`) and published under a standard `bloem-storage:<sha256>` catalog key.
3. All titles are immediately visible to viewers as primary items. Note that `SkipsBackgroundReads` does **not** apply to ordinary primary libraries, so trickplay, chapter thumbnails, and intro/credits detection will read through Infinidysk unless disabled for that library.

### Primary Disk + Hidden Native Fallback Roots (`bloem.fallback_roots`)

When a Bloem library combines primary disk folders with native Infinidysk fallback roots (`bloem.fallback_roots`):

1. **Filesystem scan runs first:** Bloem's `ModeLibrary` scan walks the library's primary filesystem paths (local storage or NAS) so primary rows are fresh in `media_files`.
2. **Native locations scan next:** For each row in `library_storage_locations`, Bloem retains tenancy authority (`resourcetenancy.RetainNativeResourcesTx`, propagating `FallbackScoped = true`) and streams pages from `StorageProvider.List()`.
3. **Zero-read mirror branch (`mirrors_prefix` configured):**
   - `fallbackroots.MirrorOfLogicalPath` rewrites the provider's logical path `<rel>` to `<mirrors_prefix>/<rel>`.
   - `Scanner.MirrorStorageVideo` checks whether that primary path already exists in the same library, is not an extra, has a complete probe, and matches size within `1%`.
   - On match, Bloem copies the primary's streams, codecs, duration, chapters, `content_id`, and `episode_id` straight into the fallback row (`probe_source = 'mirror'`). **Zero HTTP Range requests are sent to Infinidysk and zero Usenet bytes are fetched.**
4. **Bounded probe branch (substitutes or unmatched filenames):**
   - If the root has no `mirrors_prefix` (e.g. a substitute-release root) or the primary filename differs, Bloem's `ScanReader` runs bounded `ffprobe` over gRPC `Read()` -> HTTP `Range` GETs (`probe_source = 'storage'`), skipping the full-file duration packet scan.
5. **Location-scoped publication & hiding:**
   - Every fallback-scoped row is stored with catalog key `bloem-storage:<location_id>/<sha256>` in `media_files` and linked via `bloem_storage_file_refs`.
   - `pathscope.DescendantRange("bloem-storage:<location_id>/")` hides the copy from viewer version lists, counts, badges, downloads, trickplay, chapter thumbnails, intro/credits analysis, and subtitle prefetch for as long as a healthy primary exists.

---

## 4. Playback & HTTP Range Byte-Read Flow

![Playback and HTTP Range read flow](images/playback-read-flow.svg)

1. **Authorization & preflight:** When a viewer starts Direct Play, Direct Download, or HLS transcoding, Bloem checks viewer permissions, verifies the source is enabled, and runs fallback preflight. If primary storage is in trouble or missing, Bloem transparently substitutes the matching `bloem-storage:<location_id>/<sha256>` file while preserving audio/subtitle selections and playback position.
2. **Revision-pinned gRPC `Read`:** Bloem opens a `StorageProvider.Read` stream carrying `(entry_id, expected_revision="infinidysk-v1:<uuid>:<bytes>", offset, length)`.
3. **Concurrency bound:** The plugin acquires a slot from `readSem` (`max_concurrent_reads`, default `128`, bounds `1..512`). If the caller's context cancels while waiting, the call aborts immediately without leaking goroutines or sockets.
4. **Adaptive 16 MiB sequential HTTP `Range` coalescing:**
   - First or random-seek reads (`ffprobe`, scrubbing, `< 512 KiB`) issue an exact-length `GET <base_url>/.ids/<c0>/<c1>/<c2>/<c3>/<c4>/<uuid>` (`Range: bytes=<offset>-<offset+length-1>`) so random seeks waste zero Usenet bandwidth and preserve HTTP keep-alive sockets.
   - Once consecutive sequential reads are detected on the same file, the plugin opens a coalesced **16 MiB** HTTP Range window and parks the live TCP stream in a bounded sequential cursor pool (`5s` idle TTL, LRU-capped, up to `64 KiB` forward-skip reuse). Subsequent 2 MiB `Read()` blocks drain directly from the open TCP buffer (**up to 8× fewer HTTP requests** to Infinidysk) with transparent fallback to a fresh Range GET if an idle socket closes.
   - Requests use a pre-parsed `*url.URL` clone, precomputed `Authorization: Basic ...` header, connection-pooled `http.Transport` (`MaxIdleConnsPerHost: max(128, max_concurrent_reads)`, `ReadBufferSize: 256 KiB`, `IdleConnTimeout: 90s`, `ResponseHeaderTimeout: 30s`, `DisableCompression: true`), 1-attempt idempotent retry (`150 ms`) on transient `502`/`503`/`504`/reset before the first byte, and a same-origin redirect guard (cross-origin redirects refused; max 5 hops).
5. **Revision verification (`Content-Range`):** Before streaming the first byte, the plugin parses `Content-Range: bytes <start>-<end>/<total>` and verifies `<total>` equals the pinned `<bytes>` in `expected_revision` (and `<start>` matches `<offset>`). Any drift aborts with gRPC `FailedPrecondition` (`revision_conflict`) rather than mixing bytes across different versions.
6. **Pooled chunked streaming:** The response body streams through a `sync.Pool` of `128 KiB` buffers directly into `ReadChunk` messages back to Bloem Server (over 4 MiB per-stream / 16 MiB connection gRPC windows with 256 KiB server write buffers and 256 KiB client read buffers), which writes them to the player's HTTP 206 socket or feeds `ffmpeg` on a Transcode Node. Bloem's `nativestorage.ReadAhead` prefetches pooled 2 MiB blocks (4 ahead) so warm Infinidysk cache reads sustain **~259 MiB/s (~2,072 Mbps)** per single stream and **~459 MiB/s (~3,671 Mbps)** aggregate across 8 concurrent streams (see [Measured end-to-end streaming performance](setup-guide.md#measured-end-to-end-streaming-performance)).

---

## 5. Error Mapping & Resilience Invariants

| Upstream Condition | Plugin gRPC Code | Bloem Behavior |
| --- | --- | --- |
| HTTP `401` / `403` | `PermissionDenied` | Fails request; never marks catalog files missing. |
| HTTP `404` on `/.ids/` or `/api/v1/files/{id}` | `NotFound` | Confirmed missing only on explicit `404`; directory listing gaps require 2 consecutive complete scans. |
| `Content-Range` total size != `expected_revision` | `FailedPrecondition` | Aborts read cleanly; prevents corrupt byte mixing. |
| HTTP `5xx`, timeout (`30s` header), TCP reset, DNS error | `Unavailable` | Triggers bounded scan/read retries without deleting catalog entries. |
| File in a terminal unhealthy state (`corrupted`, `failed`, `unavailable`, `missing`, `unhealthy`, `deleted`, `error`, `action_needed`): `Stat`, or a `Read` that failed while Infinidysk now reports that state (checked fresh with `GET /api/v1/files/{id}`) | `DataLoss` | The scan leaves that one file out and counts it as an error instead of failing its location. A read failure on a file Infinidysk still calls healthy, or whose state cannot be read, stays `Unavailable`. |
| Cross-origin redirect or >5 redirects | `Unavailable` | Refused by `CheckRedirect` before following any cross-origin target. |
| Symlink escaping `link_target_prefix` or malformed `/.ids/` shard | Skipped (`List`) / `FailedPrecondition` (`Stat`) | Rejected locally before any network request is made. |

### Security & Privacy Boundaries

- **Read-only:** The plugin never issues `PUT`, `POST`, `DELETE`, `MKCOL`, or `MOVE` requests against Infinidysk.
- **No secret leakage:** `api_key` and `webdav_password` are marked `secret: true` in `manifest.json`, encrypted at rest by Bloem, never returned in `ConnectionSummary`, and never written to logs or error messages.
- **Platform-admin isolation:** In Bloem Server, `bloem.storage.infinidysk` requires an explicit SHA-256 entry in `BLOEM_NATIVE_STORAGE_APPROVALS`; catalog installation/upgrades and local path settings (`library_root`, `link_target_prefix`) are restricted to platform administrators.
- **Silo handover & backups:** When switching a database back to stock Silo (`silo silo-switching prepare`), Bloem withdraws `bloem_fallback_storage_locations` and their catalog files so stock Silo never exposes hidden fallback copies; `resume` restores them automatically.
