# Bloem Storage: Infinidysk

Native `bloem.plugin.v1.StorageProvider` plugin for [Bloem Server](https://github.com/Bloem-Studios/bloem-server) that reads media directly from an [Infinidysk](https://github.com/infinidysk/infinidysk-next) Usenet streaming server over HTTP, removing rclone and FUSE from the read path.

Offered under the GNU AGPL v3 ([LICENSE](LICENSE)) without support.

## How it works

The plugin talks directly to Infinidysk over a connection-pooled HTTP client:

- **Metadata and directory listing:** uses Infinidysk's JSON explorer API (`GET /api/v1/files`, `GET /api/v1/files/{id}`) with `X-Api-Key`.
- **Byte reads (`Read`):** issues exact HTTP `Range` requests straight to Infinidysk's immutable content-addressed `/.ids/<shard>/<uuid>` endpoints using WebDAV Basic auth, streaming 128 KiB gRPC chunks with `Content-Range` size verification (`revision_pinned_reads: true`).

Two directory-layout modes are supported in the same binary:

1. **Direct API mode** (`library_root` empty): lists folders and files directly under `root_path` (default `/content`) inside Infinidysk.
2. **Symlink-tree mode** (`library_root` set): lists organized movie and TV folders from a local directory tree of symlinks whose targets end in `/.ids/<5-level-shard>/<uuid>` (for example, a Sonarr, Radarr, or harvester symlink tree). Directory walks stay on local disk, file sizes come from Infinidysk's JSON file index (cached in memory with singleflight coalescing), and all byte reads go straight to Infinidysk over HTTP.

## Configuration (`connection`)

| Field | Required | Default | Description |
| --- | --- | --- | --- |
| `source_id` | no | `infinidysk` | Stable provider source ID (`^[A-Za-z0-9_-]{1,128}$`). |
| `source_name` | no | `Infinidysk` | Display name shown in Bloem. |
| `base_url` | yes | — | Origin URL of the Infinidysk server (no userinfo, query or fragment). |
| `api_key` | yes | — | Infinidysk `X-Api-Key` for `/api/v1/files`. |
| `webdav_user` | yes | — | WebDAV Basic auth username for `/.ids/` byte reads. |
| `webdav_password` | yes | — | WebDAV Basic auth password. |
| `root_path` | no | `/content` | Infinidysk directory to browse in direct mode. |
| `library_root` | no | `""` | Optional local absolute path of an organized symlink tree. |
| `link_target_prefix` | no | `/mnt/fallback/dav` | Required prefix before `/.ids/` on symlink targets in symlink-tree mode. |
| `media_kinds` | no | `["movie","series"]` | Supported library kinds (`movie`, `series`). |
| `allow_insecure_http` | no | `false` | Allow plain `http://` for a trusted local network. |
| `max_concurrent_reads` | no | `64` | Maximum concurrent HTTP `Range` reads to Infinidysk (`1..512`). |
| `index_ttl_seconds` | no | `30` | Metadata index cache lifetime in symlink-tree mode (`1..600`). |

## Development

```sh
GOWORK=off go vet ./...
GOWORK=off go test -race -count=1 ./...
GOWORK=off go build ./cmd/bloem-storage-infinidysk
```
