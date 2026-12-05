#!/usr/bin/env python3
"""Draw SVG architecture, flow and setup diagrams under docs/images/.

Stdlib only, matching Bloem Server's visual palette and card layout so the
plugin docs and Bloem Server docs read as one cohesive set.

Usage:
  python3 scripts/draw-diagrams.py          # regenerate all SVGs
  python3 scripts/draw-diagrams.py --check  # fail if any SVG is out of date
"""
import os
import sys
from xml.sax.saxutils import escape

FONT = "'Segoe UI', 'Helvetica Neue', Helvetica, Arial, sans-serif"
INK = "#101827"
MUTED = "#4B5563"
SOFT = "#6B7280"
LINE = "#9CA3AF"

PALETTE = {
    "orange": {"fill": "#FFF4EC", "stroke": "#FA6400", "label": "#C2410C"},
    "indigo": {"fill": "#EEF2FF", "stroke": "#6366F1", "label": "#4338CA"},
    "violet": {"fill": "#F5F3FF", "stroke": "#8B5CF6", "label": "#6D28D9"},
    "emerald": {"fill": "#ECFDF5", "stroke": "#10B981", "label": "#047857"},
    "sky": {"fill": "#F0F9FF", "stroke": "#0EA5E9", "label": "#0369A1"},
    "teal": {"fill": "#F0FDFA", "stroke": "#14B8A6", "label": "#0F766E"},
    "amber": {"fill": "#FFFBEB", "stroke": "#F59E0B", "label": "#B45309"},
    "red": {"fill": "#FEF2F2", "stroke": "#EF4444", "label": "#B91C1C"},
    "grey": {"fill": "#F3F4F6", "stroke": "#9CA3AF", "label": "#374151"},
}

_CHAR = {"normal": 0.5, "600": 0.53, "700": 0.55}


def text_width(s, size, weight="normal"):
    return len(s) * size * _CHAR.get(weight, 0.5)


def wrap(s, width, size, weight="normal"):
    words, rows, row = s.split(), [], ""
    for word in words:
        trial = f"{row} {word}".strip()
        if row and text_width(trial, size, weight) > width:
            rows.append(row)
            row = word
        else:
            row = trial
    if row:
        rows.append(row)
    return rows


class Svg:
    def __init__(self, width, height, title, desc):
        self.w, self.h = width, height
        self.title, self.desc = title, desc
        self.parts = []

    def add(self, s):
        self.parts.append(s)

    def rect(self, x, y, w, h, fill, stroke="none", rx=12, sw=1.5, dash=None):
        d = f' stroke-dasharray="{dash}"' if dash else ""
        self.add(
            f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{rx}" '
            f'fill="{fill}" stroke="{stroke}" stroke-width="{sw}"{d}/>'
        )

    def text(self, x, y, s, size=15, weight="normal", fill=INK, anchor="start", mono=False):
        ff = " font-family=\"ui-monospace, SFMono-Regular, Menlo, monospace\"" if mono else ""
        self.add(
            f'<text x="{x}" y="{y}" font-size="{size}" font-weight="{weight}" '
            f'fill="{fill}" text-anchor="{anchor}"{ff}>{escape(s)}</text>'
        )

    def para(self, x, y, s, width, size=13.5, fill=MUTED, gap=None, weight="normal", anchor="start"):
        gap = gap or round(size * 1.42)
        rows = wrap(s, width, size, weight)
        for i, row in enumerate(rows):
            self.text(x, y + i * gap, row, size=size, fill=fill, weight=weight, anchor=anchor)
        return y + gap * len(rows)

    def box(self, x, y, w, h, color, title, body, size=13.5, pad=18):
        self.rect(x, y, w, h, color["fill"], color["stroke"], rx=14, sw=1.6)
        self.text(x + pad, y + 30, title, size=16, weight="700", fill=color["label"])
        return self.para(x + pad, y + 54, body, w - pad * 2, size=size, fill=INK)

    def badge(self, x, y, label, color, size=12.5, anchor="start"):
        w = round(len(label) * size * 0.65 + 24)
        left = x - w if anchor == "end" else x
        self.rect(left, y, w, size + 13, color["fill"], color["stroke"], rx=(size + 13) / 2, sw=1.2)
        self.text(
            left + w / 2,
            y + (size + 13) / 2 + size * 0.35,
            label,
            size=size,
            weight="600",
            fill=color["label"],
            anchor="middle",
        )
        return w

    def number(self, cx, cy, n, color, r=13):
        self.add(f'<circle cx="{cx}" cy="{cy}" r="{r}" fill="{color}"/>')
        self.text(cx, cy + 5, str(n), size=13.5, weight="700", fill="#FFFFFF", anchor="middle")

    def arrow(self, x1, y1, x2, y2, color=LINE, dash=None, width=2):
        d = f' stroke-dasharray="{dash}"' if dash else ""
        self.add(
            f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{color}" '
            f'stroke-width="{width}"{d} marker-end="url(#arrow)"/>'
        )

    def path(self, d, color=LINE, dash=None, width=2):
        da = f' stroke-dasharray="{dash}"' if dash else ""
        self.add(
            f'<path d="{d}" fill="none" stroke="{color}" stroke-width="{width}"{da} marker-end="url(#arrow)"/>'
        )

    def header(self, title, subtitle):
        self.text(40, 54, title, size=27, weight="700")
        self.text(40, 84, subtitle, size=16.5, fill=MUTED)

    def render(self):
        head = (
            f'<svg xmlns="http://www.w3.org/2000/svg" width="{self.w}" height="{self.h}" '
            f'viewBox="0 0 {self.w} {self.h}" role="img" aria-labelledby="t d" '
            f'font-family="{FONT}">\n'
            f'<title id="t">{escape(self.title)}</title>\n<desc id="d">{escape(self.desc)}</desc>\n'
            '<defs><marker id="arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="8" markerHeight="8" '
            f'orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="{LINE}"/></marker></defs>\n'
            f'<rect x="0.5" y="0.5" width="{self.w - 1}" height="{self.h - 1}" rx="16" fill="#FFFFFF" stroke="#E5E7EB"/>\n'
        )
        return head + "\n".join(self.parts) + "\n</svg>\n"


def system_architecture():
    s = Svg(
        1200,
        820,
        "Bloem + Infinidysk complete system architecture",
        "Complete deployment architecture showing Bloem Server with the bloem.storage.infinidysk plugin talking "
        "directly to Infinidysk over HTTP for metadata and byte ranges, with optional Arr/harvester symlink "
        "organization and rsync mirroring, and zero rclone or FUSE mounts on the Bloem reader host.",
    )
    s.header(
        "Complete system architecture",
        "Bloem reads directly from Infinidysk over HTTP; no rclone or FUSE mount runs on the Bloem reader host.",
    )
    o, v, e, sk, a, g = (
        PALETTE["orange"],
        PALETTE["violet"],
        PALETTE["emerald"],
        PALETTE["sky"],
        PALETTE["amber"],
        PALETTE["grey"],
    )

    # Left host card: Bloem Reader Host (x=40..516, w=476)
    s.rect(40, 114, 476, 444, o["fill"], o["stroke"], rx=16, sw=1.8)
    s.text(62, 146, "Bloem Reader Host (zero FUSE / zero rclone)", size=16.5, weight="700", fill=o["label"])
    s.box(
        60,
        164,
        436,
        124,
        PALETTE["indigo"],
        "Bloem Server (silo-server)",
        "Catalog, playback preflight, fallback hiding, scan scheduler, transcode relay. Verifies plugin binary "
        "against BLOEM_NATIVE_STORAGE_APPROVALS before launch.",
        size=13,
    )
    s.arrow(278, 290, 278, 322)
    s.text(290, 311, "gRPC (128 KiB chunks)", size=12, weight="600", fill=MUTED)
    s.box(
        60,
        326,
        436,
        124,
        v,
        "bloem.storage.infinidysk plugin subprocess",
        "Pooled HTTP client (max_concurrent_reads semaphore). Direct API mode (/content) or local symlink-tree "
        "mode (os.Readlink -> /.ids/<shard>/<uuid> + singleflight index cache).",
        size=13,
    )
    s.rect(60, 466, 436, 74, "#FFFFFF", o["stroke"], rx=10, sw=1.2, dash="5 3")
    s.text(76, 490, "Optional ro bind: /mnt/fallback/library (symlinks only)", size=13, weight="700", fill=INK)
    s.para(
        76,
        510,
        "Never dereferenced on disk; target strings like /mnt/fallback/dav/.ids/.../<uuid> are parsed as text.",
        404,
        size=12,
        fill=MUTED,
        gap=16,
    )

    # Right host card: Infinidysk Host (x=684..1160, w=476) -> clean 168px center channel (516..684)
    s.rect(684, 114, 476, 444, sk["fill"], sk["stroke"], rx=16, sw=1.8)
    s.text(706, 146, "Infinidysk Host (port 3000, allow-listed)", size=16.5, weight="700", fill=sk["label"])
    s.box(
        704,
        164,
        436,
        124,
        e,
        "Infinidysk v2 (MOUNT__FUSE=false)",
        "JSON Explorer API: GET /api/v1/files & /api/v1/files/{id} (X-Api-Key). Content-addressed Range endpoint: "
        "GET /.ids/<5-level-shard>/<uuid> (WebDAV Basic auth).",
        size=13,
    )
    s.arrow(922, 290, 922, 322)
    s.box(
        704,
        326,
        208,
        124,
        a,
        "RAM & NVMe cache",
        "Read-ahead + hot segment cache (4 GiB RAM, 120 GiB NVMe) absorbs seeks & probes.",
        size=12.5,
        pad=14,
    )
    s.box(
        932,
        326,
        208,
        124,
        g,
        "Usenet NNTP",
        "Backbone + fill servers fetched on cache miss; verified by Infinidysk health checks.",
        size=12.5,
        pad=14,
    )
    s.arrow(914, 388, 929, 388)
    s.rect(704, 466, 436, 74, "#FFFFFF", sk["stroke"], rx=10, sw=1.2)
    s.text(720, 490, "Optional writer stack: Sonarr / Radarr / Harvester", size=13, weight="700", fill=INK)
    s.para(
        720,
        510,
        "Submits NZBs to Infinidysk SABnzbd API and imports completed symlinks into /mnt/fallback/library.",
        404,
        size=12,
        fill=MUTED,
        gap=16,
    )

    # Clean orthogonal network connectors in the 168px center channel (516..684) — zero crossings
    # 1. Metadata API (purple): exits plugin top-right, runs up left edge of channel into upper pill -> Infinidysk
    s.path("M 498 358 L 522 358 L 522 200 L 700 200", color=v["stroke"], width=2.2)
    s.rect(532, 178, 142, 44, "#FFFFFF", v["stroke"], rx=8, sw=1.2)
    s.text(603, 196, "GET /api/v1/files", size=12, weight="700", fill=v["label"], anchor="middle")
    s.text(603, 213, "X-Api-Key (JSON)", size=11, fill=MUTED, anchor="middle")

    # 2. Byte-range streaming (sky blue): exits plugin lower-right, rises straight into lower pill -> Infinidysk
    s.path("M 498 408 L 603 408 L 603 262 L 700 262", color=sk["stroke"], width=2.2)
    s.rect(532, 240, 142, 44, "#FFFFFF", sk["stroke"], rx=8, sw=1.2)
    s.text(603, 258, "HTTP Range GET", size=12, weight="700", fill=sk["label"], anchor="middle")
    s.text(603, 275, "/.ids/<shard>/<uuid>", size=11, fill=MUTED, anchor="middle")

    # 3. Optional symlink rsync mirror (bottom dashed arrow)
    s.arrow(702, 503, 500, 503, color=LINE, dash="6 4", width=1.8)
    s.rect(536, 488, 128, 26, "#FFFFFF", "#CBD5E1", rx=6, sw=1.0)
    s.text(600, 505, "rsync symlinks", size=11.5, weight="600", fill=SOFT, anchor="middle")

    # Bottom row: Viewers & Health Drill
    s.box(
        40,
        588,
        476,
        118,
        e,
        "Viewers & Transcode Nodes",
        "Web, Apple, Android & Jellyfin clients stream via Direct Play or HLS transcode through Bloem -> gRPC -> "
        "Infinidysk HTTP Range. Fallback copies stay hidden while primary disk storage is healthy.",
        size=13,
    )
    s.arrow(278, 586, 278, 560)
    s.box(
        684,
        588,
        476,
        118,
        PALETTE["teal"],
        "Weekly Read Drill & Monitoring (no FUSE)",
        "Host drill reads random symlinks directly from Infinidysk HTTP /.ids/ (head + middle Range GETs) "
        "and pushes TTFB & throughput gauges to Prometheus.",
        size=13,
    )
    s.arrow(922, 586, 922, 560)

    s.rect(40, 728, 1120, 66, "#F8FAFC", "#CBD5E1", rx=12, sw=1.2)
    s.text(
        600,
        756,
        "Why no FUSE on reader hosts: eliminates stale FUSE mounts, double buffering, rclone VFS overhead, and kernel D-state hangs.",
        size=13.5,
        weight="600",
        fill=INK,
        anchor="middle",
    )
    s.text(
        600,
        778,
        "Every read is bounded by context timeouts, max_concurrent_reads, and Content-Range size verification.",
        size=12.5,
        fill=MUTED,
        anchor="middle",
    )
    return s


def two_modes():
    s = Svg(
        1200,
        620,
        "Direct API mode vs Symlink-tree mode",
        "Side-by-side comparison of the two directory-layout modes supported by bloem.storage.infinidysk: "
        "Direct API mode browsing /content inside Infinidysk, and Symlink-tree mode walking local symlinks "
        "whose targets resolve to Infinidysk /.ids/ endpoints.",
    )
    s.header(
        "Two layout modes in one binary",
        "Pick Direct API mode for standalone Infinidysk folders, or Symlink-tree mode for Arr / harvester libraries.",
    )
    v, sk, e, a = PALETTE["violet"], PALETTE["sky"], PALETTE["emerald"], PALETTE["amber"]

    # Mode 1
    s.rect(40, 116, 540, 464, sk["fill"], sk["stroke"], rx=16, sw=1.8)
    s.badge(62, 134, "MODE 1", sk)
    s.text(146, 154, "Direct API mode (library_root empty)", size=18, weight="700", fill=INK)
    s.para(
        62,
        180,
        "Best when Infinidysk itself holds your organized /content folders and no local Arr symlink tree exists.",
        496,
        size=13.5,
    )
    steps1 = [
        ("Listing", "Paginates GET /api/v1/files?path=<dir> on Infinidysk with X-Api-Key."),
        ("Identity", "File IDs encode UUID + path; Revision is infinidysk-v1:<uuid>:<bytes>."),
        ("Byte reads", "HTTP Range GET /.ids/<5-level-shard>/<uuid> with Basic auth."),
        ("Permissions", "Can be configured by platform admins; no host paths needed."),
    ]
    y = 242
    for title, desc in steps1:
        s.rect(62, y, 496, 72, "#FFFFFF", sk["stroke"], rx=10, sw=1.2)
        s.text(80, y + 25, title, size=14.5, weight="700", fill=sk["label"])
        s.para(80, y + 46, desc, 460, size=13, fill=INK)
        y += 82

    # Mode 2
    s.rect(620, 116, 540, 464, v["fill"], v["stroke"], rx=16, sw=1.8)
    s.badge(642, 134, "MODE 2", v)
    s.text(726, 154, "Symlink-tree mode (library_root set)", size=18, weight="700", fill=INK)
    s.para(
        642,
        180,
        "Best for Sonarr, Radarr, or fallback harvesters that arrange symlinks into clean show/movie folders.",
        496,
        size=13.5,
    )
    steps2 = [
        ("Listing", "Walks local directory tree; calls os.Readlink() without ever stat'ing or mounting targets."),
        ("Metadata", "Extracts UUID from <link_target_prefix>/.ids/... and looks up size/mtime in singleflight-cached JSON index."),
        ("Byte reads", "Identical direct HTTP Range GET /.ids/<5-level-shard>/<uuid> with Basic auth."),
        ("Permissions", "library_root & link_target_prefix are platform-admin-only settings; container needs ro bind of library_root."),
    ]
    y = 242
    for title, desc in steps2:
        s.rect(642, y, 496, 72, "#FFFFFF", v["stroke"], rx=10, sw=1.2)
        s.text(660, y + 25, title, size=14.5, weight="700", fill=v["label"])
        s.para(660, y + 46, desc, 460, size=13, fill=INK)
        y += 82

    return s


def scan_and_mirror_flow():
    s = Svg(
        1200,
        740,
        "Library scan and zero-read mirroring flow",
        "Detailed flow of a Bloem library scan over a native Infinidysk fallback root: local symlink walk, "
        "singleflight metadata index refresh, branching between zero-read MirrorStorageVideo when mirrors_prefix "
        "matches an existing primary and bounded HTTP Range ffprobe for substitutes or unmirrored files.",
    )
    s.header(
        "Scan & zero-read mirroring flow",
        "Mirrored fallback copies catalog in seconds with 0 Usenet bytes read; substitutes probe once over Range GETs.",
    )
    o, v, e, a, sk, g = (
        PALETTE["orange"],
        PALETTE["violet"],
        PALETTE["emerald"],
        PALETTE["amber"],
        PALETTE["sky"],
        PALETTE["grey"],
    )

    # Top horizontal pipeline (steps 1-3)
    top = [
        (o, "1. Scan starts", "Bloem ModeLibrary scan finishes filesystem roots, then opens each native location in library_storage_locations."),
        (v, "2. Plugin List()", "Walks local symlink tree (os.Readlink) and resolves UUID sizes/mtimes from singleflight-cached /api/v1/files index (index_ttl_seconds)."),
        (sk, "3. Mirror check", "If location.FallbackScoped and mirrors_prefix is set, MirrorOfLogicalPath maps <rel> to primary disk path."),
    ]
    x = 40
    for i, (c, title, body) in enumerate(top):
        s.box(x, 118, 350, 148, c, title, body, size=13)
        if i < 2:
            s.arrow(x + 352, 192, x + 382, 192)
        x += 385

    # Decision arrows down from box 3
    s.path("M 985 268 L 985 304 L 310 304 L 310 340", color=e["stroke"], width=2.2)
    s.text(460, 296, "Primary exists in same library, fully probed, size within 1%", size=13, weight="700", fill=e["label"])

    s.path("M 985 268 L 985 304 L 890 304 L 890 340", color=a["stroke"], width=2.2)
    s.text(1156, 326, "No mirrors_prefix / substitute / name differs", size=12, weight="700", fill=a["label"], anchor="end")

    # Branch A: Mirrored zero-read
    s.rect(40, 344, 540, 224, e["fill"], e["stroke"], rx=16, sw=1.8)
    s.badge(62, 362, "ZERO-READ MIRROR PATH", e)
    s.text(62, 412, "Scanner.MirrorStorageVideo -> probe_source='mirror'", size=16, weight="700", fill=INK)
    s.para(
        62,
        438,
        "Copies streams, codecs, duration, chapters, content_id and episode_id directly from the primary row. "
        "Zero HTTP Range GETs, zero Usenet bytes fetched, no ffprobe process spawned.",
        496,
        size=13.5,
    )
    s.rect(62, 514, 496, 36, "#FFFFFF", e["stroke"], rx=8, sw=1.2)
    s.text(310, 537, "bloem-storage:<loc>/<hash>  |  probe_source = mirror", size=12, weight="600", fill=e["label"], anchor="middle", mono=True)

    # Branch B: Storage probe
    s.rect(620, 344, 540, 224, a["fill"], a["stroke"], rx=16, sw=1.8)
    s.badge(642, 362, "BOUNDED PROBE PATH", a)
    s.text(642, 412, "Native ffprobe via HTTP Range -> probe_source='storage'", size=16, weight="700", fill=INK)
    s.para(
        642,
        438,
        "Bloem's ScanReader fetches only the container header & track metadata over gRPC Read -> HTTP Range GET "
        "/.ids/<shard>/<uuid>, then matches to content_id + episode_id. Duration packet scan is skipped.",
        496,
        size=13.5,
    )
    s.rect(642, 514, 496, 36, "#FFFFFF", a["stroke"], rx=8, sw=1.2)
    s.text(890, 537, "bloem-storage:<loc>/<hash>  |  probe_source = storage", size=12, weight="600", fill=a["label"], anchor="middle", mono=True)

    # Converge to bottom box
    s.path("M 310 570 L 310 604 L 580 604 L 580 622", color=LINE, width=2)
    s.path("M 890 570 L 890 604 L 620 604 L 620 622", color=LINE, width=2)

    s.box(
        40,
        626,
        1120,
        88,
        g,
        "4. Published to bloem_storage_file_refs & media_files (hidden while primary is healthy)",
        "Fallback-scoped files are excluded from viewer version lists, counts, trickplay, chapter thumbnails, intro/credits "
        "detection and subtitle prefetch until primary storage enters trouble. Subsequent scans skip unchanged entries completely.",
        size=13,
    )
    return s


def playback_read_flow():
    s = Svg(
        1200,
        670,
        "Playback and direct HTTP Range byte-read flow",
        "End-to-end byte read flow from viewer playback start through Bloem authorization, plugin gRPC Read, "
        "concurrency semaphore, HTTP Range GET to Infinidysk /.ids/, Content-Range size verification, and "
        "128 KiB streaming back to Direct Play or a Transcode Node.",
    )
    s.header(
        "Playback & HTTP Range read flow",
        "Revision-pinned 128 KiB streaming with zero local disk staging and strict Content-Range verification.",
    )
    o, v, sk, e, a, r = (
        PALETTE["orange"],
        PALETTE["violet"],
        PALETTE["sky"],
        PALETTE["emerald"],
        PALETTE["amber"],
        PALETTE["red"],
    )

    # Row 1: Request path (left -> right)
    row1 = [
        (PALETTE["indigo"], "1. Viewer request", "Direct Play, Direct Download, or Transcode Node requests byte range [offset, length] for file_id."),
        (o, "2. Bloem auth & resolve", "Checks viewer access, source enabled state, and fallback preflight; resolves bloem_storage_file_refs (entry_id + revision)."),
        (v, "3. gRPC Read()", "Acquires plugin readSem slot (max_concurrent_reads, default 128); maps UUID -> /.ids/a/b/c/d/e/<uuid>."),
        (sk, "4. Infinidysk HTTP", "Pooled HTTP Range (adaptive 16 MiB sequential coalescing, 1-attempt 5xx retry, same-origin redirect guard)."),
    ]
    x = 40
    for i, (c, title, body) in enumerate(row1):
        s.box(x, 120, 260, 178, c, title, body, size=13)
        if i < 3:
            s.arrow(x + 262, 209, x + 284, 209)
        x += 286

    # Down arrow from 4 to 5
    s.arrow(1028, 300, 1028, 344)

    # Row 2: Response verification & streaming (right -> left)
    s.box(
        760,
        348,
        400,
        166,
        a,
        "5. Content-Range pin check",
        "Verifies HTTP 206 Content-Range total size matches pinned revision (infinidysk-v1:<uuid>:<bytes>). "
        "A mismatch returns FailedPrecondition (revision_conflict) instead of mixing old and new bytes.",
        size=13,
    )
    s.arrow(758, 431, 718, 431)
    s.box(
        396,
        348,
        320,
        166,
        v,
        "6. Chunked gRPC stream",
        "Streams response body in <=128 KiB ReadChunk frames directly from the HTTP socket with bounded "
        "response-header timeout (30 s). Releases readSem on EOF or cancel.",
        size=13,
    )
    s.arrow(394, 431, 354, 431)
    s.box(
        40,
        348,
        312,
        166,
        e,
        "7. Client delivery",
        "Bloem serves HTTP 206 directly to the player (Direct Play / Download) or feeds ffmpeg on a "
        "Transcode Node for live HLS remux/transcode.",
        size=13,
    )

    # Error handling strip at bottom
    s.rect(40, 544, 1120, 94, r["fill"], r["stroke"], rx=14, sw=1.4)
    s.text(62, 574, "Typed error mapping (no raw upstream leakage)", size=15.5, weight="700", fill=r["label"])
    s.para(
        62,
        598,
        "HTTP 401/403 -> PermissionDenied  |  HTTP 404 -> NotFound  |  Size/Content-Range drift -> FailedPrecondition  |  "
        "HTTP 5xx / timeout / connection reset -> Unavailable (triggers Bloem retry without marking files missing).",
        1076,
        size=13,
        fill=INK,
    )
    return s


def setup_pipeline():
    s = Svg(
        1200,
        680,
        "Complete system setup roadmap",
        "Six-step end-to-end setup guide for running Infinidysk with Bloem Server: Infinidysk and firewall, "
        "optional Arr/harvester symlink tree and rsync mirror, approval pin and bind mounts, source install, "
        "library or fallback_roots wiring, and live verification.",
    )
    s.header(
        "Complete system setup roadmap",
        "Six ordered steps from a fresh Infinidysk instance to verified native streaming and automatic failover.",
    )
    sk, v, o, ind, e, t = (
        PALETTE["sky"],
        PALETTE["violet"],
        PALETTE["orange"],
        PALETTE["indigo"],
        PALETTE["emerald"],
        PALETTE["teal"],
    )
    steps = [
        (
            sk,
            "Deploy Infinidysk & firewall",
            "Run Infinidysk v2 with MOUNT__FUSE=false, RAM/NVMe caches, API key & WebDAV creds. "
            "Allow-list only Bloem server IPs (and host drill IP) to port 3000.",
        ),
        (
            v,
            "Symlink tree (optional)",
            "If using Mode 2, configure Sonarr/Radarr or harvester to write /.ids/ symlinks into "
            "/mnt/fallback/library; rsync symlinks to reader hosts and ro-bind into Bloem.",
        ),
        (
            o,
            "Pin release checksum",
            "Add the exact plugin-linux-<arch> SHA-256 entry to native-storage-approvals.json "
            "(0400 root:root) on every Bloem node and restart silo-server.",
        ),
        (
            ind,
            "Install native source(s)",
            "Use Admin -> Plugins -> Storage -> Add source (or POST .../catalog/installations). Use separate sources "
            "when one library needs both mirrored and substitute fallback roots.",
        ),
        (
            t,
            "Attach library or fallback",
            "Attach as a normal library location OR add source_key entries (with/without mirrors_prefix) "
            "to bloem.fallback_roots, then trigger a Library scan.",
        ),
        (
            e,
            "Verify & retire FUSE",
            "Confirm /browse HTTP 200, scan complete, probe_source=mirror/storage, hiding on healthy "
            "primary, HTTP 206 MKV read, and HTTP health drill; disable reader FUSE.",
        ),
    ]

    # 2 rows x 3 columns
    cw, ch, gx, gy = 350, 224, 35, 36
    for i, (c, title, body) in enumerate(steps):
        col = i % 3
        row = i // 3
        x = 40 + col * (cw + gx)
        y = 122 + row * (ch + gy)
        s.rect(x, y, cw, ch, c["fill"], c["stroke"], rx=14, sw=1.6)
        s.number(x + 26, y + 28, i + 1, c["stroke"])
        s.text(x + 50, y + 34, title, size=16, weight="700", fill=c["label"])
        s.para(x + 18, y + 66, body, cw - 36, size=13.5, fill=INK, gap=20)
        if col < 2:
            s.arrow(x + cw + 3, y + ch / 2, x + cw + gx - 3, y + ch / 2)
    # Connector from step 3 to step 4
    s.path("M 985 348 L 985 364 L 215 364 L 215 380", color=LINE, width=2)

    s.rect(40, 622, 1120, 36, "#F8FAFC", "#CBD5E1", rx=8, sw=1.1)
    s.text(
        600,
        645,
        "Full copy-paste commands, JSON payloads and verification queries: see docs/setup-guide.md",
        size=13,
        weight="600",
        fill=MUTED,
        anchor="middle",
    )
    return s


def deployment_topologies():
    s = Svg(
        1200,
        700,
        "Three deployment topologies for Bloem + Infinidysk",
        "Comparison of three supported ways to run Bloem Server with Infinidysk: Pure Infinidysk with zero local "
        "storage mounts, Hybrid combining local storage and Infinidysk side-by-side, and Primary local storage with "
        "hidden Infinidysk fallback roots.",
    )
    s.header(
        "Three deployment topologies",
        "Local media storage is completely optional — choose the layout that fits your stack.",
    )
    e, sk, o, a = PALETTE["emerald"], PALETTE["sky"], PALETTE["orange"], PALETTE["amber"]

    cards = [
        (
            e,
            "OPTION 1",
            "Pure Infinidysk (No Local Disk)",
            "Zero local media mounts on Bloem. Attach bloem.storage.infinidysk directly as the library's only location.",
            [
                ("Mounts on Bloem", "None in Mode 1 (Direct API); tiny ro symlink folder only in Mode 2."),
                ("Visibility", "Every Infinidysk title is shown directly as a normal library item."),
                ("Background jobs", "Trickplay, chapter thumbs & markers WILL read from Usenet unless disabled per library."),
                ("Best for", "Zero-NAS / diskless movie & TV libraries backed purely by Usenet + NVMe cache."),
            ],
        ),
        (
            sk,
            "OPTION 2",
            "Hybrid (Local + Infinidysk)",
            "Mix local storage folders and an Infinidysk source side-by-side in the same movie or TV library.",
            [
                ("Mounts on Bloem", "Local storage for disk folders + direct HTTP to Infinidysk (no FUSE)."),
                ("Visibility", "Both local titles and Infinidysk titles appear as ordinary versions."),
                ("Background jobs", "Local files read from disk; Infinidysk files read through Infinidysk cache."),
                ("Best for", "Keeping torrent-only / rare titles locally while streaming mainstream titles from Usenet."),
            ],
        ),
        (
            o,
            "OPTION 3",
            "Local Storage + Hidden Fallback",
            "Local storage serves normally; configure Infinidysk via bloem.fallback_roots for automatic outage failover.",
            [
                ("Mounts on Bloem", "Primary local storage + tiny ro symlink tree (zero rclone/FUSE on reader hosts)."),
                ("Visibility", "Fallback copies stay hidden while primary is healthy; take over automatically on trouble."),
                ("Background jobs", "Skipped on fallback copies (SkipsBackgroundReads) + zero-read mirroring."),
                ("Best for", "Zero-downtime resilience during primary storage maintenance or outages."),
            ],
        ),
    ]

    cw, ch, gx = 356, 486, 26
    for i, (c, tag, title, intro, rows) in enumerate(cards):
        x = 40 + i * (cw + gx)
        y = 114
        s.rect(x, y, cw, ch, c["fill"], c["stroke"], rx=16, sw=1.8)
        s.badge(x + 18, y + 18, tag, c)
        s.text(x + 18, y + 70, title, size=16.5, weight="700", fill=INK)
        s.para(x + 18, y + 94, intro, cw - 36, size=13, fill=MUTED, gap=18)
        ry = y + 158
        for k, v in rows:
            s.rect(x + 16, ry, cw - 32, 72, "#FFFFFF", c["stroke"], rx=10, sw=1.1)
            s.text(x + 28, ry + 22, k, size=12.5, weight="700", fill=c["label"])
            s.para(x + 28, ry + 41, v, cw - 56, size=12, fill=INK, gap=16)
            ry += 80

    s.rect(40, 622, 1120, 56, a["fill"], a["stroke"], rx=12, sw=1.3)
    s.text(62, 646, "Notes across all topologies:", size=13.5, weight="700", fill=a["label"])
    s.para(
        262,
        646,
        "Supported library types: movies & series (TV). Pure Infinidysk libraries serve while running Bloem Server "
        "(stock Silo does not read bloem-storage: locations).",
        880,
        size=13,
        fill=INK,
    )
    return s


def arr_nzb_import_flow():
    s = Svg(
        1200,
        740,
        "NZB grab to Bloem playback flow with Prowlarr, Sonarr, Radarr and Infinidysk",
        "Complete end-to-end NZB workflow: Prowlarr syncs indexers to Sonarr and Radarr; an Arr sends an NZB to "
        "Infinidysk's SABnzbd API; Infinidysk validates segments and exposes completed symlinks; Sonarr/Radarr "
        "imports the symlink into /mnt/library/{Title} {tvdb/tmdb-id}/; Bloem's bloem.storage.infinidysk plugin "
        "reads the symlink target as text and streams directly from Infinidysk over HTTP Range requests with "
        "zero FUSE and zero rclone on the Bloem host.",
    )
    s.header(
        "NZB grab -> Arr symlink import -> Bloem playback",
        "No rclone needed; Infinidysk exposes symlinks to Sonarr/Radarr while Bloem streams directly over HTTP.",
    )
    o, v, sk, e, a, ind = (
        PALETTE["orange"],
        PALETTE["violet"],
        PALETTE["sky"],
        PALETTE["emerald"],
        PALETTE["amber"],
        PALETTE["indigo"],
    )

    # Row 1: Grab & Infinidysk ingest (left -> right)
    row1 = [
        (ind, "1. Prowlarr -> Arrs", "Prowlarr syncs Newznab indexers (TV 5030/5040, Movies 2030/2040) into Sonarr & Radarr."),
        (v, "2. Arr sends NZB", "Sonarr/Radarr grabs an NZB and submits it to Infinidysk's SABnzbd API (infinidysk:3000, cat tv/movies)."),
        (sk, "3. Infinidysk verifies", "Checks NNTP segments (no full download to disk) and writes completed symlinks under completed-symlinks/."),
        (a, "4. Arr-side completed view", "Sonarr/Radarr sees completed symlinks directly via Infinidysk's local mount (no rclone required)."),
    ]
    x = 40
    for i, (c, title, body) in enumerate(row1):
        s.box(x, 120, 260, 174, c, title, body, size=13)
        if i < 3:
            s.arrow(x + 262, 207, x + 284, 207)
        x += 286

    # Arrow down from 4 to 5
    s.arrow(1028, 296, 1028, 340)

    # Row 2: Import Move -> Symlink library -> Bloem direct HTTP (right -> left)
    s.box(
        760,
        344,
        400,
        186,
        v,
        "5. Arr symlink import",
        "Sonarr/Radarr moves the completed symlink into /mnt/library/{Title} {tvdb/tmdb-id}/, preserving the "
        "literal target string (<link_target_prefix>/.ids/<shard>/<uuid>) without reading any video bytes.",
        size=13,
    )
    s.arrow(758, 437, 718, 437)
    s.box(
        396,
        344,
        320,
        186,
        o,
        "6. Symlink tree -> Bloem (ro)",
        "Bind /mnt/library read-only into Bloem (or rsync symlinks every 60 s to remote Bloem hosts). "
        "Zero FUSE and zero rclone run on Bloem reader hosts.",
        size=13,
    )
    s.arrow(394, 437, 354, 437)
    s.box(
        40,
        344,
        312,
        186,
        e,
        "7. Bloem native HTTP play",
        "bloem.storage.infinidysk parses the symlink string via os.Readlink(), reads sizes from /api/v1/files, "
        "and streams bytes directly from http://<infinidysk>:3000/.ids/<shard>/<uuid>.",
        size=13,
    )

    # Critical Arr settings strip at bottom
    s.rect(40, 562, 1120, 146, PALETTE["red"]["fill"], PALETTE["red"]["stroke"], rx=14, sw=1.5)
    s.text(62, 592, "Critical Sonarr / Radarr settings (avoid unnecessary Usenet reads & import failures)", size=15.5, weight="700", fill=PALETTE["red"]["label"])
    bullets = [
        "1. Analyse video files (enableMediaInfo) = OFF  &  Rescan after refresh = Never  -> stops Arrs from ffprobing symlinks over Usenet.",
        "2. Change File Date = None  &  Set Permissions = OFF  -> prevents mtime churn (which triggers Bloem re-probes) and chmod on targets.",
        "3. Download client Remove Completed = OFF  -> let Infinidysk manage cleanup; match link_target_prefix to INFINIDYSK__MOUNT__DIR.",
        "4. Folder naming includes {tvdb-{TvdbId}} / {tmdb-{TmdbId}}  -> guarantees Bloem matches every show/movie to the exact catalog ID.",
    ]
    y = 618
    for b in bullets:
        s.text(62, y, b, size=13, fill=INK)
        y += 22
    return s


DIAGRAMS = [
    ("system-architecture", system_architecture),
    ("two-modes", two_modes),
    ("deployment-topologies", deployment_topologies),
    ("arr-nzb-import-flow", arr_nzb_import_flow),
    ("scan-and-mirror-flow", scan_and_mirror_flow),
    ("playback-read-flow", playback_read_flow),
    ("setup-pipeline", setup_pipeline),
]


def main(argv):
    check = "--check" in argv
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    out_dir = os.path.join(root, "docs", "images")
    os.makedirs(out_dir, exist_ok=True)
    stale = []
    for name, fn in DIAGRAMS:
        path = os.path.join(out_dir, f"{name}.svg")
        svg = fn().render()
        if check:
            current = open(path).read() if os.path.exists(path) else None
            if current != svg:
                stale.append(os.path.relpath(path, root))
            continue
        with open(path, "w") as fh:
            fh.write(svg)
        print(os.path.relpath(path, root))
    if stale:
        sys.exit("out of date, run python3 scripts/draw-diagrams.py:\n  " + "\n  ".join(stale))


if __name__ == "__main__":
    main(sys.argv[1:])
