<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/banner-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/banner-light.svg">
    <img alt="frigate-tier" src=".github/assets/banner-dark.svg" width="100%">
  </picture>
</p>

<p align="center">
  <a href="#quick-start"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-1-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-1-light.svg">
    <img alt="Install / Quickstart" src=".github/assets/btn-1-dark.svg" height="34">
  </picture></a>
  &nbsp;
  <a href="https://github.com/Booyaka101/frigate-tier/releases/tag/v2.1.0"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-2-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-2-light.svg">
    <img alt="Release v2.1.0" src=".github/assets/btn-2-dark.svg" height="34">
  </picture></a>
  &nbsp;
  <a href="#docker"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-3-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-3-light.svg">
    <img alt="Docker Compose" src=".github/assets/btn-3-dark.svg" height="34">
  </picture></a>
</p>

<p align="center">
  <a href="https://github.com/Booyaka101/frigate-tier/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/Booyaka101/frigate-tier/ci.yml?branch=main&style=flat-square&label=CI&labelColor=181816&color=1f6f4a"></a>
  <a href="https://github.com/Booyaka101/frigate-tier/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/Booyaka101/frigate-tier?style=flat-square&label=RELEASE&labelColor=181816&color=c24d2c"></a>
  <a href="go.mod"><img alt="Go" src="https://img.shields.io/github/go-mod/go-version/Booyaka101/frigate-tier?style=flat-square&label=GO&labelColor=181816&color=5c5a54"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/Booyaka101/frigate-tier?style=flat-square&label=LICENSE&labelColor=181816&color=5c5a54"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick Start</a>
  &nbsp;&middot;&nbsp;
  <a href="#pipeline">Pipeline</a>
  &nbsp;&middot;&nbsp;
  <a href="#safety-and-path-mapping">Safety</a>
  &nbsp;&middot;&nbsp;
  <a href="#docker">Docker</a>
  &nbsp;&middot;&nbsp;
  <a href="#telemetry">Telemetry</a>
  &nbsp;&middot;&nbsp;
  <a href="#reference">Reference</a>
</p>

Move old [Frigate NVR](https://github.com/blakeblackshear/frigate) recording segments off a fast disk onto a slow, large one, and keep every one of them playable in the Frigate UI.

Frigate writes everything to a single `/media/frigate` volume and has no notion of storage tiers. [Issue #3673](https://github.com/blakeblackshear/frigate/issues/3673) has asked for them since 2022 (68 reactions, 93 comments) and the answer has consistently been that this belongs outside Frigate: "We don't want frigate managing the native filesystems, we want one volume mount for recordings without caring what the actual file system is behind that." The usual workaround is a mergerfs setup plus a nightly `cp`/`sqlite3` script, written up in [discussion #18343](https://github.com/blakeblackshear/frigate/discussions/18343), where a user answers the "it is quite achievable outside of Frigate" line with "it isn't for most people. This is pretty complex."

frigate-tier is that job done properly: one command, per-segment verification, a transaction per file, and refusals for the layouts that quietly destroy footage.

<table>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/plan.png" alt="frigate-tier plan output" width="100%"><br>
      <sub><code>plan</code> dry run across three cameras</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/move-verify.png" alt="frigate-tier move, verify and sync-report" width="100%"><br>
      <sub><code>move --commit</code>, <code>verify</code>, and <code>sync-report</code></sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/sync-report.png" alt="frigate-tier sync-report with the mapping missing" width="100%"><br>
      <sub><code>sync-report</code> catching a missing container path mapping</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/refusals.png" alt="frigate-tier refusing two bad layouts" width="100%"><br>
      <sub><code>internal/safety</code> refusing unsafe cold-tier layouts</sub>
    </td>
  </tr>
</table>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/demo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/demo-light.svg">
    <img alt="frigate-tier terminal replay" src=".github/assets/demo-dark.svg" width="100%">
  </picture>
</p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-dark.svg" width="100%">
</picture>

## Quick Start

Download a static binary from the [latest release](https://github.com/Booyaka101/frigate-tier/releases/latest) (`frigate-tier-linux-amd64`, `frigate-tier-linux-arm64`, `frigate-tier-darwin-arm64`, or `frigate-tier.exe`, verified against `SHA256SUMS.txt`), use the Docker image below, or build from source:

```bash
go install github.com/Booyaka101/frigate-tier/cmd/frigate-tier@latest
```

Static Go binary with pure-Go SQLite (`modernc.org/sqlite`) and `golang.org/x/sys`, with zero CGO and no runtime dependencies. The legacy Python `1.3.0` release remains archived on PyPI.

Look before you leap. `plan` never writes anything:

```bash
frigate-tier plan --db /config/frigate.db \
    --hot /media/frigate/recordings \
    --cold /mnt/nas/frigate/recordings \
    --older-than 3d \
    --db-path-prefix /mnt/nas/frigate/recordings=/media/archive/recordings
```

```
camera        segments   size      oldest                newest
driveway            45   103.9 MB  2026-08-25 02:00Z     2026-08-27 02:02Z
front_door          45   103.9 MB  2026-08-25 02:00Z     2026-08-27 02:02Z
side_gate           45   104.1 MB  2026-08-25 02:00Z     2026-08-27 02:02Z
total              135   312.0 MB
dry run - nothing moved
```

Add `--commit` to perform the move, then run `verify` and `sync-report` as cron health checks (both exit non-zero on any mismatch or deletion risk).

`restore` reverses a move, file for file and row for row:

```bash
frigate-tier restore --db /config/frigate.db \
    --hot /media/frigate/recordings --cold /mnt/nas/frigate/recordings \
    --db-path-prefix /mnt/nas/frigate/recordings=/media/archive/recordings --commit
```

Every command takes `--json` for a machine-readable report, including safety refusals and fatal errors.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-dark.svg" width="100%">
</picture>

## Pipeline

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/pipeline-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/pipeline-light.svg">
    <img alt="frigate-tier architecture pipeline" src=".github/assets/pipeline-dark.svg" width="100%">
  </picture>
</p>

Every segment is copied to `<destination>.frigate-tier.part`, `fsync`ed, read back and verified by size and SHA-256, atomically replaced, and updated in its own SQLite transaction **before** the source file is unlinked. An interrupted run leaves zero rows pointing at a missing file, and re-running picks up where it stopped.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-dark.svg" width="100%">
</picture>

## Safety and Path Mapping

frigate-tier normally runs on the host while Frigate runs in a container. The database must store the path **Frigate** sees, not the host path:

```diff
# Recordings.path written during move --db-path-prefix /mnt/nas/frigate/recordings=/media/archive/recordings
- /media/frigate/recordings/2026-08-25/02/driveway/00.00.mp4
+ /media/archive/recordings/2026-08-25/02/driveway/00.00.mp4
```

The left side of `--db-path-prefix` is where frigate-tier finds the files; the right side is what gets written into `Recordings.path`. The flag is repeatable if the hot tier also needs remapping. Pair it with a matching bind mount on Frigate:

```yaml
services:
  frigate:
    volumes:
      - /mnt/nas/frigate/recordings:/media/archive/recordings
```

If you leave `--db-path-prefix` off, frigate-tier writes its own paths into the database, which is only correct if the tool and container see the cold tier at the exact same path (for instance, running inside the Frigate container). Because the tool cannot prove that from outside, `plan` warns and `move` refuses until you pass either the mapping or `--i-know`.

### The Media Sync hazard

Frigate 0.18 added `POST /api/media/sync` and a Maintenance pane button that reconcile the database against the disk. From `frigate/util/media.py`, `sync_recordings` does two destructive things:

1. It walks `/media/frigate/recordings` and `os.unlink`s every file with no matching `Recordings.path` row.
2. It deletes every `Recordings` row whose `path` does not exist **as seen from inside the Frigate container**.

Both abort at a 50% threshold, and `force: true` removes even that.

Consequences, all enforced in `internal/safety/safety.go`:

- **A cold tier under the hot recordings root will be eaten.** frigate-tier refuses that layout outright, with no override. A cold tier elsewhere under the Frigate media root is refused unless you pass `--i-know`.
- **A cold tier Frigate cannot see means the rows get deleted, not just unplayable.** That is why the container mapping is a refusal and not a note in the docs. Get the bind mount right, run `frigate-tier verify` from the host, and confirm playback in the UI before a large move.
- **The source file is never unlinked before its UPDATE has committed**, so a sync can never catch a segment with neither a row nor a file.
- **A failed byte check leaves the source in place** and skips the row.

Run `sync-report` before touching Frigate's Maintenance pane; it performs the same comparison read-only and exits non-zero if anything would be deleted:

```bash
frigate-tier sync-report --db /config/frigate.db \
    --recordings-root /media/frigate/recordings \
    --previews-root /media/frigate/clips/previews \
    --db-path-prefix /mnt/nas/frigate/recordings=/media/archive/recordings
```

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-dark.svg" width="100%">
</picture>

## Docker

The image loops on an interval and sits beside Frigate in the same compose file:

```yaml
services:
  frigate:
    # ... your existing frigate service, plus one extra mount so it can open
    # what frigate-tier archives:
    volumes:
      - /mnt/nas/frigate/recordings:/media/archive/recordings

  frigate-tier:
    image: ghcr.io/booyaka101/frigate-tier:2.1.0
    restart: unless-stopped
    environment:
      FRIGATE_TIER_COLD: /mnt/archive/recordings
      FRIGATE_TIER_OLDER_THAN: 3d
      FRIGATE_TIER_INTERVAL: 3600
      FRIGATE_TIER_DB_PATH_PREFIX: /mnt/archive/recordings=/media/archive/recordings
      FRIGATE_TIER_BANDWIDTH_LIMIT: 50M
      FRIGATE_TIER_VERIFY: "1"
      FRIGATE_TIER_SYNC_REPORT: "1"
    volumes:
      - /path/to/frigate/config:/config
      - /path/to/fast/media:/media/frigate
      - /mnt/nas/frigate/recordings:/mnt/archive/recordings
```

The same NAS directory is mounted at `/mnt/archive/recordings` for frigate-tier and `/media/archive/recordings` for Frigate. Mount it at the same path in both to drop the prefix and set `FRIGATE_TIER_I_KNOW=1`.

With `FRIGATE_TIER_INTERVAL=0` the container runs one pass and exits with the worst exit code of that pass (ideal for cron or a systemd timer). `SIGTERM` wakes the idle sleep immediately and lets an in-progress move stop cleanly at the next segment boundary. Passing arguments to the container skips the loop and runs the CLI once:

```bash
docker run --rm -v /path/to/config:/config ghcr.io/booyaka101/frigate-tier:2.1.0 --help
```

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-dark.svg" width="100%">
</picture>

## Telemetry

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/metrics-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/metrics-light.svg">
    <img alt="frigate-tier measured telemetry" src=".github/assets/metrics-dark.svg" width="100%">
  </picture>
</p>

After archiving 252 of 315 real segments across three cameras, each camera's ffmpeg concat playlist spans both tiers and matches the original duration exactly:

```
driveway:   100 clips concat to 1000.00s (sum of parts 1000.00s) ok
front_door: 100 clips concat to 1000.00s (sum of parts 1000.00s) ok
side_gate:  100 clips concat to 1000.00s (sum of parts 1000.00s) ok
```

CI runs `gofmt`, `go vet`, `go test ./...`, cross-compiles static binaries for `linux/amd64`, `linux/arm64`, `darwin/arm64`, and `windows/amd64`, builds the Alpine Docker image (6.95 MB), and runs the full Linux e2e + `SIGKILL` crash-recovery jobs.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-dark.svg" width="100%">
</picture>

## Reference

<details>
<summary><strong>Why moving a segment works at all</strong></summary>

Frigate resolves recordings through the database, not through a fixed directory:

- `frigate/models.py` stores the full path on the row: `path = CharField(unique=True)` on both `Recordings` and `Previews`.
- `frigate/api/media.py` builds playback and exports by writing that stored value straight into an ffmpeg concat playlist: `file.write(f"file '{clip.path}'\n")`. Whatever path the row holds is the path ffmpeg opens.
- `frigate/record/cleanup.py` expires footage with `Path(recording.path).unlink(missing_ok=True)`, so retention keeps working after a move and cannot crash on a file that is mid-flight.

So a segment plays from any path the Frigate container can see, as long as the row is updated to match. That is the whole trick, and it is why `--db-path-prefix` matters so much.

The CI suite verifies concat playback directly in `tests/e2e/checkdb.py`, which builds the same concat playlist Frigate builds from the database paths after a move and hands it to ffmpeg.

</details>

<details>
<summary><strong>Commands, filtering, pinning, and exit codes</strong></summary>

Every command takes `--db`, `--camera` (repeatable), `--limit`, `--db-path-prefix` (repeatable) and `--json`.

| Command       | Roots                | What it does                                        |
| ------------- | -------------------- | --------------------------------------------------- |
| `plan`        | `--hot --cold`       | Prints the summary table. Reads only.               |
| `move`        | `--hot --cold`       | Hot to cold. A dry run without `--commit`.          |
| `restore`     | `--hot --cold`       | Cold back to hot. A dry run without `--commit`.     |
| `verify`      | `--cold`             | Every archived row still has its file, at its size. |
| `sync-report` | `--recordings-root`  | What Frigate's media sync would delete. Reads only. |

### Choosing what moves

`--older-than` takes `s`, `m`, `h`, `d` or `w` suffixes and filters on `end_time`, so a segment Frigate is still writing is never a candidate. It is required on `plan` and `move`, and it is the floor under everything else here.

`--until-free` stops as soon as the hot filesystem has that much space, oldest segments first. It takes a size or a percentage of the filesystem:

```bash
frigate-tier move ... --older-than 3d --until-free 500G --commit
frigate-tier move ... --older-than 3d --until-free 20%  --commit
```

`--min-free-on-cold` refuses the move unless the cold tier still has that much free afterwards. Even without it, a move that plainly would not fit is refused. Both are overridable with `--i-know`.

`--bandwidth-limit 50M` caps the write rate to the cold tier so a large first run stays out of the way of camera writes.

`--limit N` stops after N segments per media type (easy way to test on ten files first). N must be positive; omitting the flag is the only way to request no limit. When pinning is active, `--limit` counts only movable (unpinned) segments and `--until-free` never evicts pinned segments.

### Pinning alerts, detections, retained events, and per-camera ages

To move bulky 24/7 continuous footage to slow storage quickly while keeping high-value clips on fast SSD, `plan` and `move` inspect Frigate's `reviewsegment` and `event` tables read-only:

```bash
frigate-tier move --db /config/frigate.db \
    --hot /media/frigate/recordings --cold /mnt/nas/frigate/recordings \
    --older-than 1d --alerts-older-than 14d --keep-retained \
    --camera-older-than front_door=3d \
    --db-path-prefix /mnt/nas/frigate/recordings=/media/archive/recordings \
    --commit
```

- `--keep-alerts` pins segments overlapping `reviewsegment` rows with `severity = 'alert'` indefinitely. Mutually exclusive with `--alerts-older-than`.
- `--keep-detections` pins segments overlapping both `alert` and `detection` review segments indefinitely. Mutually exclusive with `--detections-older-than` and `--alerts-older-than`.
- `--keep-retained` pins segments overlapping `event` rows with `retain_indefinitely = 1` indefinitely.
- `--alerts-older-than DURATION` and `--detections-older-than DURATION` hold matching clips on the hot tier until they pass that age (always taking the longer of the camera's base age and the review age; `--detections-older-than` protects alerts for at least the same duration).
- `--pad-seconds FLOAT` (default `10`) expands each review or event interval on both sides when checking overlap, so adjacent boundary segments stay hot too. Ongoing rows (`end_time IS NULL`) stay pinned automatically.
- `--camera-older-than CAMERA=DURATION` (repeatable) overrides `--older-than` for a specific camera. Duplicate overrides for the same camera are rejected with exit code 2.
- `--media previews` and `--media all` honor the same timestamp overlap windows on preview clips.
- On older Frigate 0.13 databases without `reviewsegment`, `--keep-detections` and `--detections-older-than` fall back to `recordings.objects > 0`, while alert or retained pinning exits 1 cleanly rather than silently moving protected footage.

When pinning is active, `plan` and `move` print a `pinned:` breakdown by reason (`alert`, `detection`, `retained`, `ongoing`), and `--json` reports include `"pinned": {"segments": N, "bytes": B, "by_reason": {...}}`.

### Choosing which media

`--media` picks the table and tree: `recordings` (default), `previews`, or `all`. Preview clips live under `/media/frigate/clips/previews/<camera>/`, a different tree from recordings, so `all` needs its own pair of roots:

```bash
frigate-tier move --media all \
    --db /config/frigate.db \
    --hot /media/frigate/recordings --cold /mnt/nas/frigate/recordings \
    --preview-hot /media/frigate/clips/previews \
    --preview-cold /mnt/nas/frigate/previews \
    --older-than 3d \
    --db-path-prefix /mnt/nas/frigate/recordings=/media/archive/recordings \
    --db-path-prefix /mnt/nas/frigate/previews=/media/archive/previews \
    --commit
```

Every root is audited before anything moves, so a bad previews layout stops the recordings pass too.

`verify` has no `--media`: it checks both tables for rows under `--cold`, so one call covers both if they share a root.

With `--json`, a single media type gives one report object. `--media all` gives `{"media": "all", "passes": [<recordings report>, <previews report>]}`.

Exit codes: `0` success, `1` an operational failure (unreadable database, failed segments, a verify mismatch, a sync-report that found something), `2` a bad command line, `3` a safety refusal, `130` interrupted by `SIGINT`/`SIGTERM`.

</details>

<details>
<summary><strong>Docker environment variables</strong></summary>

| Variable                             | Default                                         |
| ------------------------------------ | ----------------------------------------------- |
| `FRIGATE_TIER_DB`                    | `/config/frigate.db`                            |
| `FRIGATE_TIER_HOT`                   | `/media/frigate/recordings`                     |
| `FRIGATE_TIER_COLD`                  | required                                        |
| `FRIGATE_TIER_OLDER_THAN`            | `3d`                                            |
| `FRIGATE_TIER_INTERVAL`              | `3600` seconds, `0` runs once and exits         |
| `FRIGATE_TIER_DB_PATH_PREFIX`        | unset, space separated                          |
| `FRIGATE_TIER_PREVIEW_HOT`           | unset, both preview vars switch on `--media all` |
| `FRIGATE_TIER_PREVIEW_COLD`          | unset                                           |
| `FRIGATE_TIER_UNTIL_FREE`            | unset                                           |
| `FRIGATE_TIER_MIN_FREE_ON_COLD`      | unset                                           |
| `FRIGATE_TIER_BANDWIDTH_LIMIT`       | unset                                           |
| `FRIGATE_TIER_KEEP_ALERTS`           | `0`                                             |
| `FRIGATE_TIER_KEEP_DETECTIONS`       | `0`                                             |
| `FRIGATE_TIER_KEEP_RETAINED`         | `0`                                             |
| `FRIGATE_TIER_ALERTS_OLDER_THAN`     | unset                                           |
| `FRIGATE_TIER_DETECTIONS_OLDER_THAN` | unset                                           |
| `FRIGATE_TIER_PAD_SECONDS`           | unset (CLI default `10`)                        |
| `FRIGATE_TIER_CAMERA_OLDER_THAN`     | unset, whitespace-separated `cam=dur`           |
| `FRIGATE_TIER_VERIFY`                | `0`                                             |
| `FRIGATE_TIER_SYNC_REPORT`           | `0`                                             |
| `FRIGATE_TIER_DRY_RUN`               | `0`                                             |
| `FRIGATE_TIER_I_KNOW`                | `0`                                             |
| `FRIGATE_TIER_ARGS`                  | unset, whitespace-separated CLI tokens          |

Allow enough container stop time for the active command to finish on `SIGTERM`; an enforced `SIGKILL` uses the crash-recovery behavior described below.

Set both preview roots or neither. Ordinary root variables support spaces; the prefix list and `FRIGATE_TIER_ARGS` are whitespace-separated tokens, not shell expressions, and do not support quoted spaces. Use explicit container CLI arguments for mappings containing spaces.

</details>

<details>
<summary><strong>What one segment actually does (WAL, locking, symlinks)</strong></summary>

1. `stat` the file the row points at. Gone already? Report it and skip. Nothing is ever deleted because the file is missing.
2. Copy to `<destination>.frigate-tier.part`, `fsync`, then read the written file back off the disk and compare its size and sha256 against the source. A mismatch removes the part file and leaves the source alone.
3. `os.Rename` the part file into place, `fsync` the directory.
4. `UPDATE ... SET path = ? WHERE id = ? AND path = ?` inside a SQLite transaction. A unique-constraint collision aborts that one segment, logs it, and moves on to the next. Once an update has been attempted, keep the verified copy even if commit success is uncertain. Retrying can reuse it.
5. Only then unlink the source.
6. After the run, prune source directories that are now empty, walking up but never past `--hot`.

Because step 4 is the commit point and each segment is its own transaction, an interrupted run leaves zero rows pointing at a missing file, and re-running picks up where it stopped.

Committed moves and restores open the database with `PRAGMA journal_mode=WAL` and `busy_timeout=15000`, matching Frigate. Plans, dry runs, `verify`, and `sync-report` use SQLite read-only mode without changing its journal mode or requiring database write access. For a live WAL database on a read-only mount, include its `-wal` and `-shm` sidecars so current recordings remain visible. frigate-tier never creates, alters or migrates a table.

Writers take an OS-managed lock on `<database>.frigate-tier.lock`. A second move or restore against the same database fails promptly rather than sharing temporary files. Frigate itself and read-only checks are not excluded. The lock releases if the writer crashes; leave the sidecar in place. All writers must use the same database path, and separate databases must not share a cold destination tree. The filesystem hosting the lock must support advisory locking.

Root checks resolve symlinks and dot-dot components. A segment cannot escape its roots or use a symlink as its destination or temporary file. If source cleanup fails after a successful commit, the archived file is kept, the leftover source is reported, and the command exits non-zero.

</details>

<details>
<summary><strong>Not in scope and limitations</strong></summary>

### Not in scope

Exports, snapshots, event thumbnails, S3 or any cloud target, a web UI, changes to your Frigate config, and Home Assistant. frigate-tier also never deletes a recording. Retention stays Frigate's job, and it keeps working across the move because `cleanup.py` unlinks by stored path.

### Limitations

- Sizes are compared against `segment_size`, which Frigate stores as `round(bytes / 2**20, 2)`. A byte-identical file reproduces that exactly. If your storage does something exotic, loosen it with `verify --tolerance-mb`.
- `verify` only looks at rows under `--cold`. Rows still on the hot tier are Frigate's business. `sync-report` is the one that looks at everything.
- `sync-report` answers from where it is standing. If it runs on the host and Frigate is in a container, get the `--db-path-prefix` right or the answer is about the host, not about Frigate.
- Recordings sync checks missing rows and orphan files; previews sync only removes orphan files. Use `verify` to find missing preview files. Leftover recording `.part` files are included in the sync report's orphan-file totals because Frigate would delete them too.
- Nothing here detects that you have pointed Frigate at the wrong mount. It can only refuse the layouts it can see are wrong, which is why the container mapping is a refusal and why you should confirm playback in the UI after the first move.
- `--until-free` reads the free space on the hot filesystem before it starts and does not re-check as it goes, so on a live Frigate it can undershoot slightly. Run it on an interval.
- Moving across filesystems is a full copy. A large first run is bounded by your NAS write speed, not by the tool. `--bandwidth-limit` makes that deliberate rather than accidental.
- A `SIGKILL` in the middle of a copy leaves one `<segment>.frigate-tier.part` on the cold tier. The next run over that segment replaces it, and regular, single-link part files older than an hour are swept from the directories a move is about to write into. That is deliberately not a walk of the whole cold tier, so a part orphaned somewhere the tool no longer visits needs `find <cold> -name '*.frigate-tier.part' -delete`. Nothing ever reads one.

</details>

<details>
<summary><strong>Development and end-to-end tests</strong></summary>

```bash
go test ./...
go vet ./...
go build -o frigate-tier ./cmd/frigate-tier
```

The end-to-end suite uses real media. `tests/e2e/fixture.py` renders real mp4 segments with `ffmpeg -f lavfi -i testsrc2`, laid out as `YYYY-MM-DD/HH/<camera>/MM.SS.mp4`, plus preview clips, then writes a SQLite database using only the Python standard library `sqlite3` module. Every segment gets its own hue and marker box, so a mixed-up file shows up as a changed sha256. Unit and integration tests run under `go test ./...` covering safety refusals, policy pinning and Frigate 0.13 fallback, read-only SQLite URI handling, writer locking, hardlink/symlink guards, sync-report asymmetry, and the POSIX container entrypoint runner.

CI builds static binaries for `linux/amd64`, `linux/arm64`, `darwin/arm64`, and `windows/amd64`, builds the Alpine runtime image, and runs both Linux e2e jobs.

### The end to end run

`tests/e2e/` is the part that answers "did it lose any video". It runs in a Linux container against a realistic tree: three cameras, five days, 10 second 720p segments, about 640 MB.

```bash
docker build -f tests/e2e/Dockerfile -t frigate-tier:e2e .
docker run --rm -v "$PWD:/src" -v /tmp/ft-e2e:/work frigate-tier:e2e sh /src/tests/e2e/run.sh
docker run --rm -v "$PWD:/src" -v /tmp/ft-e2e:/work frigate-tier:e2e sh /src/tests/e2e/crash.sh
```

`run.sh` fingerprints every segment by sha256, frame count and decoded duration, moves both media types, then compares content-keyed so a move between roots is not counted as a difference. It also decodes every file with `ffmpeg -f null` at each step, which is what catches a truncated moov atom that a self-consistent hash would miss. Then it restores and compares again.

`crash.sh` starts a move, `SIGKILL`s it four seconds in, and checks the wreckage: no row pointing at a missing file, no segment lost, everything still decoding, playback still concatenating. Then it resumes and finishes the job. A real run from this machine:

```
=== 3. state right after the kill ===
recordings   hot=106   cold=14
part files left   : 1
=== 4. no row points at a missing file, and no segment was lost ===
driveway: 60 clips concat to 600.00s (sum of parts 600.00s) ok
front_door: 60 clips concat to 600.00s (sum of parts 600.00s) ok
126 segments before, 126 after, 0 problems
decoded 126 segments, 0 corrupt
=== 5. resume, and finish the job ===
moved 66 segments, 144.3 MB, 0 failures, 66 rows updated
checked 80 rows under /media/archive/recordings, 0 problems
```

To poke at it by hand:

```bash
python tests/e2e/fixture.py /tmp/frigate-demo --profile realistic
frigate-tier plan --db /tmp/frigate-demo/config/frigate.db \
    --hot /tmp/frigate-demo/media/frigate/recordings \
    --cold /tmp/frigate-demo/mnt/nas/frigate/recordings \
    --older-than 3d
```

</details>

## Support

If frigate-tier helps manage your NVR storage, you can support development via [GitHub Sponsors](https://github.com/sponsors/Booyaka101).

## License

Dual-licensed under GNU AGPL-3.0-or-later ([LICENSE](LICENSE)) and a Commercial License.

Copyright (c) 2026 Christo Bosch (Booyaka101).

Previously published MIT releases remain available under MIT. Changes on `main` and future releases are licensed under AGPL-3.0-or-later unless covered by a commercial license.

For commercial licensing inquiries, contact `cbosch101@gmail.com`.
