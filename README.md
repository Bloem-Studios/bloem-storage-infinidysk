# Bloem Storage: Infinidysk

> [!CAUTION]
> **Offered without support.** The Infinidysk storage plugin is provided as-is under the GNU AGPL v3, with no support of any kind. Issues are turned off, questions go unanswered, and pull requests are not accepted. You are free to fork it under the AGPL v3.

Native `bloem.plugin.v1.StorageProvider` plugin for [Bloem Server](https://github.com/Bloem-Studios/bloem-server) (`plugin_id`: `bloem.storage.infinidysk`) that reads media directly from an [Infinidysk 2.x](https://www.infinidysk.com/v2/) ([GitHub](https://github.com/infinidysk/infinidysk)) Usenet streaming server over HTTP, removing rclone and FUSE from the read path.

![Complete system architecture](docs/images/system-architecture.svg)

## Documentation

- **[Complete System Setup Guide](docs/setup-guide.md)** — step-by-step setup for Infinidysk, firewall rules, Pure/Hybrid/Fallback topologies, Direct API & Symlink-tree modes, approval pinning, `bloem.fallback_roots`, live verification, performance tuning, and troubleshooting.
- **[NZB & Sonarr / Radarr / Prowlarr Setup Guide](docs/arr-nzb-setup.md)** — complete walkthrough for Prowlarr indexers, Infinidysk's SABnzbd API, native symlink imports (no rclone required), Docker Compose, and zero-Usenet-burn Arr Media Management settings (with flow diagram).
- **[Architecture & Protocol Flows](docs/flows.md)** — detailed system topology, scan & zero-read mirroring flow, revision-pinned HTTP `Range` read flow, error mapping, and security boundaries (with SVG diagrams).

## What it does (and does not do)

- **Direct HTTP metadata & byte reads:** lists files via Infinidysk's JSON explorer API (`GET /api/v1/files`, `GET /api/v1/files/{id}` with `X-Api-Key`) and streams exact byte ranges straight from immutable content-addressed `/.ids/<5-level-shard>/<uuid>` endpoints using WebDAV Basic auth.
- **No rclone or FUSE on reader hosts:** eliminates stale FUSE mounts, double buffering, VFS cache disk churn, and hung kernel lookups.
- **Revision-pinned streaming:** every `Read` validates `Content-Range` total length against the scanned `infinidysk-v1:<uuid>:<bytes>` revision before streaming 128 KiB gRPC chunks (`revision_pinned_reads: true`).
- **Read-only & locked down:** never writes, deletes, or modifies Infinidysk data; refuses cross-origin redirects; rejects symlink traversal outside `link_target_prefix`; never logs or returns secrets.

## Streaming performance

Measured end-to-end through Bloem Server (`/api/v2/direct-download`, `nativestorage.ReadAhead` 2 MiB blocks, 4 blocks ahead, 4 MiB gRPC stream window) -> `bloem.storage.infinidysk` (`v0.1.6`, adaptive 16 MiB sequential stream coalescing + 256 KiB gRPC write buffer via SDK `v0.29.3`) -> Infinidysk 2.x (`max_playback` preset, 4 GiB RAM cache, 120 GiB NVMe disk cache, 80 MiB read-ahead) on a private LAN:

| Workload | TTFB | Sustained Throughput | Equivalent Bitrate |
| --- | --- | --- | --- |
| Cold start (first 32 MiB from Usenet) | ~190 ms | ~10.4 MiB/s | ~83 Mbps |
| Cold mid-file seek (16 MiB at 50% offset) | ~840 ms | ~13.0 MiB/s | ~104 Mbps |
| Cold sustained pull (128 MiB from Usenet) | ~850 ms | ~6.7 MiB/s | ~53 Mbps |
| Warm start (first 32 MiB from RAM / NVMe) | **~99 ms** | **~153.4 MiB/s** | **~1,227 Mbps** |
| Warm mid-file seek (16 MiB at 50% offset) | **~67 ms** | **~144.1 MiB/s** | **~1,153 Mbps** |
| Warm sustained pull (128 MiB from RAM / NVMe) | **~74 ms** | **~259.1 MiB/s** | **~2,072 Mbps** |
| 8 concurrent warm streams (32 MiB each) | **~174 ms max** | **~458.9 MiB/s** | **~3,671 Mbps aggregate** |

The plugin + gRPC + Bloem Server read path sustains >2.0 Gbps per single stream and >3.6 Gbps aggregate across concurrent streams; cold-stream throughput is bounded by your Usenet providers and Infinidysk read-ahead settings. See [Streaming performance & tuning](docs/setup-guide.md#streaming-performance--tuning) for full details.

## Two directory-layout modes & three deployment topologies

**Local media storage is completely optional.** You can run a Bloem `movies` or `series` (TV) library 100% natively on Infinidysk (zero local media mounts in Direct API mode, or just a tiny read-only symlink folder in Symlink-tree mode), mix local storage folders with Infinidysk side-by-side, or attach Infinidysk as hidden fallback roots behind primary local storage.

![Three deployment topologies](docs/images/deployment-topologies.svg)

![Direct API mode vs Symlink-tree mode](docs/images/two-modes.svg)

1. **Direct API mode** (`library_root` empty): browses folders and files directly under `root_path` (default `/content`) inside Infinidysk.
2. **Symlink-tree mode** (`library_root` set): walks a local read-only directory tree of Sonarr, Radarr, or harvester symlinks via `os.Readlink()` (never dereferencing targets on disk), resolves file sizes/mtimes from a singleflight-cached Infinidysk JSON index, and fetches all media bytes directly over HTTP `Range` requests.

## Configuration (`connection`)

The plugin defines one configuration object, `connection` ("Infinidysk storage connection"), in [manifest.json](manifest.json). Unknown fields are rejected.

| Field | Required | Default | Description |
| --- | --- | --- | --- |
| `source_id` | no | `infinidysk` | Stable provider source ID (`^[A-Za-z0-9_-]{1,128}$`). |
| `source_name` | no | `Infinidysk` | Display name shown in Bloem (at most 256 bytes). |
| `base_url` | yes | — | Base URL of the Infinidysk server (`https://` required unless `allow_insecure_http` is `true`; no userinfo, query, or fragment). |
| `api_key` | yes | — | Secret Infinidysk `X-Api-Key` for `/api/v1/files`. |
| `webdav_user` | yes | — | WebDAV Basic auth username for `/.ids/` byte reads. |
| `webdav_password` | yes | — | Secret WebDAV Basic auth password. |
| `root_path` | no | `/content` | Infinidysk directory to browse in Direct API mode. |
| `library_root` | no | `""` | Optional local absolute path of a symlink tree (platform-admin-only in Bloem). |
| `link_target_prefix` | no | `/mnt/fallback/dav` | Required prefix before `/.ids/` on symlink targets in Symlink-tree mode (platform-admin-only). |
| `media_kinds` | no | `["movies","series"]` | Supported library kinds (`movies`, `series`; legacy `"movie"` is normalized to `"movies"`). |
| `allow_insecure_http` | no | `false` | Allow plain `http://` on a trusted private network (credentials sent unencrypted). |
| `max_concurrent_reads` | no | `128` | Maximum concurrent HTTP `Range` reads to Infinidysk (`1..512`). |
| `index_ttl_seconds` | no | `120` | Metadata index cache lifetime in Symlink-tree mode (`1..600`, refreshed in background on expiry). |

## Build, test & diagrams

Requires Go 1.26+ (`go.mod` specifies `go 1.26.0`, depending on `github.com/Bloem-Studios/bloem-plugin-sdk`).

```sh
GOWORK=off go vet ./...
GOWORK=off go test -race -count=1 ./...
GOWORK=off go build ./cmd/bloem-storage-infinidysk
python3 scripts/draw-diagrams.py --check
```

## License

GNU Affero General Public License v3.0 — see [LICENSE](LICENSE).
