# Beachcam Capture

Captures frames and short video clips from the Portuguese Beachcam live streams
(the `group-title="Beachcam"` entries of the [M3UPT playlist][playlist]), runs
them in parallel with `ffmpeg`, and stores the results as a browsable archive.
It works as a plain command-line tool and as a self-hosted web frontend with a
run form, a live log, and a gallery of everything captured so far.

[playlist]: https://raw.githubusercontent.com/LITUATUI/M3UPT/refs/heads/main/M3U/M3UPT.m3u

## Dependencies

- **ffmpeg** — required. The tool checks it at startup and exits with a clear
  error if it is missing from `PATH`. It is used for every capture (stream →
  JPEG frames or MP4 clip) and for every gallery thumbnail.
- **Go** — to build. Any recent Go toolchain works; there are no third-party
  modules, the standard library is all it uses.
- **Network access** to `raw.githubusercontent.com` (playlist download) and to
  the `iol.pt` CDN (stream fetch). The stream requests send a `Referer` and a
  browser user-agent, as the source site expects.

Build:

```
cd beachcam-capture
go build .
```

`go build .` uses the module name in `go.mod`, so it writes
`beachcam-capture.exe` (on Windows) directly — no rename step needed.

The web page is embedded in the binary, so the server needs no static files.
The only files on disk are the cached playlist, the `captures/` tree, and the
`.thumbs/` thumbnail cache.

## Command line

```
beachcam-capture                       # no flags: prints help, runs nothing
beachcam-capture -i 10 -f Barra        # 10 frames, names containing "Barra"
beachcam-capture -v 30                 # 30 seconds of video from every cam
beachcam-capture -dry-run              # show what would be captured, run nothing
```

With no flags the tool prints its help (examples plus the flag list with
defaults) and exits without touching the network. A capture needs at least one
flag, so `-i 4` is the explicit way to ask for 4 frames from every Beachcam.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-i` | `4` | Frames to capture per cam (frames mode). |
| `-fps` | `1/8` | Frame spacing as an ffmpeg fps value: `1/8` = one frame every 8 seconds, `1/1` = one per second, `2` = 2 frames per second. Applies to the web form's Fps box too; empty box keeps the default. A value ffmpeg would not accept is warned about and the default is used. |
| `-v` | `0` | Capture N seconds of video; any value > 0 switches to video mode and overrides frame mode. |
| `-f` | `""` | Name filter. See [Filters](#filters) below. |
| `-j` | `3` | Concurrent captures. Must be ≥ 1. |
| `-timeout` | `0` (off) | Hard limit per capture. It **adds headroom only** — a value below the natural capture time is warned about and ignored, so a capture is never cut short. |
| `-playlist` | `playlist.m3u` | Path of the cached playlist. |
| `-dry-run` | `false` | Print the matched streams, do not run `ffmpeg`. |
| `-serve` | `""` (off) | Host the web frontend on this address, e.g. `127.0.0.1:8080`; the CLI run is skipped. |

Frame spacing is the ffmpeg filter `-vf fps=<value>`, default `1/8` = one frame
every 8 seconds, with `-frames:v` set to `-i`. So the default `-i 4` samples 4
frames spanning about 32 seconds of the live stream, and `-i 20` spans about 160
seconds; `-fps 1/1 -i 4` spans about 4 seconds. The per-capture time budget is
`frames × spacing + 60s` of headroom, computed from the spacing (`-timeout` can
only raise that, never cut it short), so a faster fps shrinks the budget as
well. The web form has the same field (Fps); leaving it blank keeps `1/8`.

A run prints one line per event, timestamped:

```
[15:04:05] playlist: cached copy is 3h12m0s old, refreshing
[15:04:07] playlist refreshed (151203 bytes)
[15:04:07] found 34 beachcam(s) -> starting capture (mode=frames)
[15:04:07] [1/34] > Costa_de_Caparica_CDS_NORTE
[15:04:31] [1/34] + Costa_de_Caparica_CDS_NORTE: 4 frames
[15:04:33] [2/34] + Praia_da_Barra: 4 frames
...
[2026-12-29 15:06:02] completed: 34 ok, 0 failed (of 34)
```

Failed captures print the last `ffmpeg` error line, e.g.
`[5/34] x Guia_Reserve_Rotifadeira: timed out after 1m0s: ...`. The process exits
non-zero if any capture failed.

## Web interface

```
beachcam-capture -serve 127.0.0.1:8080
```

Open `http://127.0.0.1:8080/`. One page, two panels.

**Run form** — the same knobs as the CLI, laid out as rows. A **Video** radio row
carries its own field to the right (video seconds); a **Frames** radio row carries
frames and fps (frame spacing). The checked radio's row is highlighted, and only
that row's fields apply to the run. A **Both modes** row holds the shared
parameters: filter, parallel, timeout, dry run. **Run Capture** starts a run;
a second request while one is in flight is refused (`409`). While a run is
active, a red **Cancel Capture** button stops dispatching new captures and kills
in-flight `ffmpeg` jobs, so the cancel takes effect within a second. A progress
line shows `done / started / failed`, and the live log shows the same lines the
CLI prints. Form values start from the command-line defaults, so
`-serve 127.0.0.1:8080 -i 10 -f Barra` pre-fills the form with those.

**Captures browser (gallery)** — date folders newest first, each collapsible,
files as a tile grid. Tiles show a cached thumbnail; videos carry a `▶` prefix
and open in a popup player, images open zoomed. The filter box and the
images/videos selector narrow the grid, and a count says
`42 visible of 1068 files`.

In the popup: `←`/`→` go to the previous/next file in the filtered list,
`+`/`-` zoom in/out, `shift` + arrow pans a zoomed image (inverted, as if you
were dragging the image: `shift` + `→` pulls the image left), `Esc` closes.

Inline progress bar in the gallery panel reports thumbnail indexing
(`Indexing media: 888 / 1021 thumbnails (87%)`) and the grid repaints as tiles
become available.

### HTTP endpoints

| Route | Method | Purpose |
| --- | --- | --- |
| `/` | GET | The page (embedded HTML). |
| `/api/run` | POST | Starts a run from the form. `202` accepted, `409` if a run is already going. |
| `/api/cancel` | POST | Stops the current run. `202` accepted, `409` if none is running. |
| `/api/status` | GET | JSON: running, total, started, done, failed, log lines, indexing state, index total/done. |
| `/api/gallery` | GET | JSON: date folders and their files (name, path, size, kind, thumbnail path, has_thumb). |
| `/captures/<path>` | GET | Read-only file server for the captured media. |
| `/thumbs/<path>` | GET | Read-only file server for cached thumbnails. |

Only the page, the API, and the two read-only file servers exist; nothing writes
to disk outside a run.

## Filters

Filters are shared by the CLI `-f` flag, the web form, and the gallery box, and
they work the same way: **split on whitespace, every word must appear, matching
is case-insensitive, accent-agnostic, and literal** (no regex, no glob).
Accents are folded to their base letter on both sides, so an ASCII filter finds
an accented name: `Sao` matches `São`, `Est tica` matches `Estática`.

- `-f Barra` → names containing "Barra"
- `-f "Barra Norte"` → names containing **both** words, in any order
- `-f "Sao Jacinto"` → matches `Praia_de_São_Jacinto_Barra`
- empty filter → every Beachcam

Note on the existing archive: captures made before accents were kept have the
accented letter replaced by `_` (e.g. `S_o_Jacinto`), so `Sao` cannot recover
them — filter those by the underscore form shown in the gallery.

In the gallery, the type selector (images + videos / images only / videos only)
combines with the word filter, so `videos` + `Caparica Norte` shows only the
matching clips.

## Output layout

```
captures/
  2026-12-29/                             # one folder per run date
    Costa_de_Caparica_CDS_NORTE-2026-12-29_14-45-55 (EST)_001.jpg
    Costa_de_Caparica_CDS_NORTE-2026-12-29_14-45-55 (EST)_002.jpg
    Costa_de_Caparica_Praia_Norte-2026-12-29_15-22-10 (EST).mp4
    .thumbs/                              # mirrors the tree, one JPEG per file
      Costa_de_Caparica_CDS_NORTE-2026-12-29_14-45-55 (EST)_001.jpg
      Costa_de_Caparica_Praia_Norte-2026-12-29_15-22-10 (EST).mp4.jpg
playlist.m3u                              # cached playlist
```

- Names come from the playlist's `#EXTINF` display name (the text after the
  last comma), reduced to Unicode letters, digits, `_`, and `-` — so accents
  survive (`Praia_de_São_Jacinto_Barra`), spaces become `_`, and any run of
  other characters collapses to one `_`. The name is followed by the run's
  timestamp, which ends with the host's time zone abbreviation:
  `2026-12-29_15-04-05 (EST)`. Frames get `_001`, `_002`, … suffixes, so a
  full frame name reads `Praia_da_Barra-2026-12-29_15-04-05 (EST)_001.jpg`.
- The date folder is computed once per run, so a run crossing midnight keeps
  writing into the folder it started in.
- Frames mode writes JPEGs at quality `-q:v 2`, spaced at `-fps` (default
  `fps=1/8`, one frame every 8 seconds), so the default `-i 4` covers 32
  seconds of stream.
- Video mode copies the stream (`-c copy`, no re-encode) for `-v` seconds and
  applies `-movflags +faststart`, so browsers can play the file and paint a
  poster without downloading all of it.
- A capture that ends up empty is deleted, and the failure is reported.

## Thumbnail index

The gallery does not load the source files per tile — a 7 MB clip per tile is
the load a 1000-file gallery cannot carry. `ffmpeg` caches a 200-px-wide JPEG
for every capture file under `captures/.thumbs/`, mirroring the tree: a scaled
copy for images, a poster frame (`-ss 1` keyframe seek) for videos.

- The pass starts at server startup and again after each run, so new captures
  get posters without a manual refresh.
- 3 workers run the jobs (well below capture parallelism), each with a 25 s
  deadline so one corrupt file cannot stall the indexer.
- Pending files come newest-folder-first, so the part of the gallery you are
  looking at fills in first; tiles without a poster yet show "thumbnail
  pending".
- Starting a capture run stops the indexing pass: captures outrank thumbnails
  for CPU and network. A failed thumbnail is skipped and logged, never retried
  in a loop.
- Deleting `.thumbs/` is safe: the next startup regenerates it.

## Playlist cache

The playlist is downloaded on the first run, then reused while it is fresher
than 24 hours (`maxAge`); each run reports which it did. A body that does not
contain `#EXTM3U` is rejected, a non-200 response is reported, and a stalled
download is cut off after 20 s. Only entries with `group-title="Beachcam"` are
kept. The cache is written to a `.tmp` file and renamed, so a partial download
never leaves a half-written playlist.

## Notes and limits

- The server is single-user by design: one run at a time, no auth, no TLS.
  Bind to `127.0.0.1` and keep it local.
- `parallel` is the number of concurrent `ffmpeg` processes; the sensible
  ceiling is your network and CPU, not a flag value.
- A capture timeout below the natural capture time is a self-contradictory
  config: it warns and ignores it, so a long capture is never truncated.
- Cancel is honest about partial results: cancelled captures report
  `cancelled while capturing` and count as failures.
- The web log is kept in memory for the current run only.
