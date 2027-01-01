# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[semantic versioning](https://semver.org/spec/v2.0.0.html).

## [2.1.0] - 2027-01-01

### Added

- Graceful `SIGINT`/`SIGTERM` handling via `signal.NotifyContext` in
  `cmd/frigate-tier/main.go` and a new `cli.RunContext` entrypoint (keeping
  `cli.Run` for compatibility). `mover.Relocate` stops at the next segment
  boundary after finishing any active segment, releases the writer lock, marks
  `interrupted: true` in JSON output (and `(interrupted)` in summary output),
  and exits `130`.

### Fixed

- Terminated the idle background `sleep` PID immediately on `SIGTERM`/`SIGINT`
  in `docker-entrypoint.sh` instead of hanging until `SIGKILL`, and skipped
  launching `verify` or `sync-report` after shutdown begins.
- Preserved the highest-severity exit code across `move`, `verify`, and
  `sync-report` passes in `docker-entrypoint.sh` (e.g., refusal `3` beats
  failure `1`) instead of overwriting `status` with the latest exit code.
- Propagated `os.ErrPermission` in `mover.Scan` instead of misclassifying
  unreadable files as missing (matching `syncscan.Scan`), and classified
  `os.ErrPermission` as `permission-denied` in `verify`.
- Canonicalized remote `--db-path-prefix` paths with `path.Clean` in
  `safety.ParsePathMap` and `dbIsWithin` (preserving Windows drive roots and
  backslash style) so `..` segments cannot bypass `db-cold-under-db-hot` or
  duplicate-prefix detection.
- Emitted structured JSON on stdout (`refused`, `exit_code`, and `findings` or
  `error`) when `--json` is set on safety refusals and fatal errors across
  `move`, `restore`, `verify`, and `sync-report`, leaving non-`--json` stderr
  output unchanged.
- Checked both `recordings` and `previews` when building `verify`'s
  empty-result hint.

## [2.0.1] - 2026-12-27

### Changed

- Automated static release binary builds (`linux/amd64`, `linux/arm64`,
  `darwin/arm64`, `windows/amd64`) and `SHA256SUMS.txt` publishing in
  `.github/workflows/release.yml`, and added `darwin/arm64` cross-compilation
  to CI.
- Deduplicated shared internal helpers (`db.IsBusy`, `report.RoundDecimals`,
  `Audit.filterFindings`, and `RelocationReport.countMatching`).

### Fixed

- Rejected non-finite (`NaN`/`Inf`) timestamp values in `db.AsEpoch`.
- Accounted `BytesMoved` using actual bytes copied (`srcFP.size`) instead of a
  potentially stale pre-copy stat size.
- Rejected `float64` to `uint64` size overflows in `cli.resolveSize`.
- Returned permission errors from `syncscan.Scan` instead of misclassifying
  unreadable paths as missing files.

## [2.0.0] - 2026-12-26

### Changed

- Rewrote the CLI and daemon runtime from Python (`peewee` + `click`) to Go 1.26 with
  pure-Go SQLite (`modernc.org/sqlite`) and `golang.org/x/sys` (zero CGO). Existing
  CLI commands, flags, exit codes (`0/1/2/3`), JSON report schemas, refusal rules,
  locking sidecars, and crash-recovery semantics are preserved.
- Replaced the `python:3.11-slim` container image with a multi-stage
  `golang:1.26-alpine` to `alpine:3.21` build (6.95 MB image reported by Docker
  `{{.Size}}` in CI, native cross-compilation for `linux/amd64` and `linux/arm64`).
- Standalone static release binaries (`frigate-tier-linux-amd64`,
  `frigate-tier-linux-arm64`, `frigate-tier.exe`) are now attached to GitHub
  Releases (~7.1-7.4 MB each). The last Python release (`v1.3.0`) remains archived
  on PyPI.
- Moved `frigate_tier/fixture.py` to `tests/e2e/fixture.py` using only the Python
  standard library `sqlite3` module, and replaced the Python unit test suite with
  Go tests across `internal/*` (including POSIX `docker-entrypoint.sh` stub tests).
- Kept `docker-entrypoint.sh` unchanged; fixed the stale
  `org.opencontainers.image.licenses` image label from `MIT` to `AGPL-3.0-or-later`.
- CI E2E run (`run.sh` + `crash.sh` on 315 720p segments and SIGKILL recovery)
  moved 240 recordings (524.9 MB) and 12 previews (26.1 MB) in ~3.1s, restored in
  ~3.1s, and completed the full job in 9m29s (down from 13m24s on Python).

### Fixed

- Anchored `/frigate-tier` and `/frigate-tier.exe` in `.gitignore` so
  `cmd/frigate-tier/` is never masked.
- Clamped `--progress-every` values below `1` to `1` to match Python behavior.

## [1.3.0] - 2026-12-19

### Added

- Alert, detection, and retained-event pinning on `plan` and `move` via read-only
  reads of Frigate's `reviewsegment` and `event` tables (`--keep-alerts`,
  `--keep-detections`, `--keep-retained`, `--alerts-older-than`,
  `--detections-older-than`, and `--pad-seconds`, default 10s). Ongoing review
  segments and retained events (`end_time IS NULL`) stay pinned automatically, and
  pinning applies to both recordings and preview clips before `--until-free` and
  `--limit` trimming.
- Per-camera age overrides via repeatable `--camera-older-than CAMERA=DURATION`
  rules on `plan` and `move` (duplicate overrides for the same camera are rejected
  with exit code 2).
- Pinned segment and byte summaries broken down by reason (`alert`, `detection`,
  `retained`, `ongoing`) in `plan` and `move` human output (when pinning is active)
  and under `"pinned"` in `--json` output while preserving all existing JSON keys.
- Frigate 0.13 compatibility: `open_database` does not require `reviewsegment` or
  `event` tables; `--keep-detections` and `--detections-older-than` fall back to
  `recordings.objects > 0` when `reviewsegment` is absent, while alert and retained
  pinning fail cleanly with exit code 1 when their required table or column is absent.
- Docker entrypoint environment variables: `FRIGATE_TIER_KEEP_ALERTS`,
  `FRIGATE_TIER_KEEP_DETECTIONS`, `FRIGATE_TIER_KEEP_RETAINED`,
  `FRIGATE_TIER_ALERTS_OLDER_THAN`, `FRIGATE_TIER_DETECTIONS_OLDER_THAN`,
  `FRIGATE_TIER_PAD_SECONDS`, and `FRIGATE_TIER_CAMERA_OLDER_THAN`.
- Optional `reviewsegment` and `event` generation in `frigate_tier.fixture`
  (`--with-policy-samples`), plus unit, CLI, schema-compatibility, and interleaved
  hot/cold ffmpeg concat playback tests.

## [1.2.0] - 2026-12-03

### Fixed

- Preserve the destination when a move or restore is interrupted after its database
  update commits. Cleanup could previously delete the file the row now points to,
  potentially losing the segment if the source had already been removed.
- Close the commit-boundary interruption window by retaining verified copies after
  attempting a database update, including when the commit outcome is uncertain.
- Resolve aliases when auditing roots and reject segment paths that escape or
  alias locations within their storage trees. Never truncate a pre-existing
  partial file or sweep symlinked or hard-linked partials.
- Reject nonpositive `--limit` values, overflowing durations/sizes, invalid verify
  tolerances, and ambiguous path mappings. Preserve `/` when mapping a database root.
- Refuse per-segment destination mappings that resolve back to a different local
  file, and avoid claiming a free-space target was met when no eligible rows exist.
- Report failed source cleanup as an operational failure without deleting the archive.
- Match Frigate's sync behavior: preview sync does not delete missing-file rows,
  and recording partial files count as orphan files. Missing or unreadable scan roots
  no longer silently produce a healthy report.
- Preserve spaces in Docker preview roots, reject incomplete preview root pairs,
  and prevent environment argument lists from expanding filesystem globs.
- Remove fixed-date paths from sync-report tests.

### Added

- True read-only SQLite connections for plans, dry runs, verify and sync-report,
  preserving the database's journal mode and supporting read-only database access.
- OS-managed writer exclusion for moves and restores against the same database,
  with automatic lock release after termination and no lock on inspection commands.
- Verification rejects directories and other non-regular files in place of segments.

## [1.1.0] - 2026-09-03

### Added

- `sync-report`, a read-only reimplementation of Frigate's own media sync. It tells you exactly
  what the Maintenance pane button would delete, on both sides, before you press it. Exits
  non-zero if anything would go.
- `--until-free 500G` or `--until-free 20%`: move oldest segments first until the hot filesystem
  has that much space, instead of a fixed age. Warns when both tiers are on one device, since
  moving between them frees nothing.
- `--min-free-on-cold`: refuse a move that would leave the cold tier below a floor. A move that
  plainly would not fit is now refused even without the flag.
- `--bandwidth-limit 50M`: cap the copy rate so a first run does not saturate the link the cameras
  are writing over.
- `--media all` with `--preview-hot` / `--preview-cold`, so recordings and previews move in one
  invocation. Every root is audited before anything moves.
- Stale `.frigate-tier.part` files older than an hour are swept at the start of a move. The age
  guard keeps a second frigate-tier from deleting a copy that is still in flight.
- `tests/e2e/`: a containerised end to end run over 315 real 10-second 720p segments, and a crash
  test that `SIGKILL`s a move in flight and proves nothing was lost. Both check every file by
  sha256, decoded frame count and a full `ffmpeg -f null` decode.
- `python -m frigate_tier.fixture --profile realistic`, plus `--cameras`, `--day-offsets` and
  `--per-day`, for building a tree that weighs what a real one weighs.

### Changed

- Refusals and warnings now print a one-line summary followed by a wrapped, indented explanation.
  They used to be a single long line that the terminal broke mid-word.
- `sync-report` and the empty-result messages read better: a run with nothing to do now says the
  rows are already archived rather than blaming the flags.
- The Docker entrypoint uses `--media all` for a single pass, and gained
  `FRIGATE_TIER_UNTIL_FREE`, `FRIGATE_TIER_MIN_FREE_ON_COLD`, `FRIGATE_TIER_BANDWIDTH_LIMIT` and
  `FRIGATE_TIER_SYNC_REPORT`.
- Row selection names the six columns it reads instead of `SELECT *`, so an older Frigate schema
  without `motion_heatmap` still works.

## [1.0.0] - 2026-09-03

First release.

### Added

- `plan`, `move`, `verify` and `restore` commands over Frigate's `recordings` and `previews`
  tables, with `--json` reports on all four.
- Per-segment copy, fsync, read-back size and sha256 check, path UPDATE inside `db.atomic()`,
  then unlink. One transaction per segment, so an interrupted run is resumable and never leaves a
  row pointing at a missing file.
- `--db-path-prefix LOCAL=DATABASE` for the common case where the tool runs on the host and Frigate
  sees the same storage at a different path inside its container.
- Refusals for the layouts Frigate's media sync would destroy: a cold tier under the hot recordings
  root, a cold tier mapped back under Frigate's own recordings path, and an unmapped cold tier whose
  visibility to the container cannot be proved. The last two are overridable with `--i-know`.
- Empty source directories are pruned after a move, walking up but never past `--hot`.
- Docker image whose entrypoint loops on `FRIGATE_TIER_INTERVAL`, with an optional second pass for
  preview clips and an optional `verify` after each pass.
- 63 pytest tests against 60 real mp4 segments generated with ffmpeg. No mocks. One of them
  rebuilds Frigate's own concat playlist from the post-move rows and runs ffmpeg over it, so
  playback across both tiers is proved rather than asserted.

[2.1.0]: https://github.com/Booyaka101/frigate-tier/releases/tag/v2.1.0
[2.0.1]: https://github.com/Booyaka101/frigate-tier/releases/tag/v2.0.1
[2.0.0]: https://github.com/Booyaka101/frigate-tier/releases/tag/v2.0.0
[1.3.0]: https://github.com/Booyaka101/frigate-tier/releases/tag/v1.3.0
[1.2.0]: https://github.com/Booyaka101/frigate-tier/releases/tag/v1.2.0
[1.1.0]: https://github.com/Booyaka101/frigate-tier/releases/tag/v1.1.0
[1.0.0]: https://github.com/Booyaka101/frigate-tier/releases/tag/v1.0.0
