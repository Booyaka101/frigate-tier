"""Build a throwaway Frigate media tree with real mp4 segments.

End-to-end test and demo helper: creates a synthetic SQLite database and real
ffmpeg mp4 segments using only the Python standard library and ffmpeg on PATH.

    python tests/e2e/fixture.py /tmp/frigate-demo
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import random
import shutil
import sqlite3
import string
import subprocess
import sys
from collections.abc import Sequence
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from pathlib import Path

CAMERAS = ("driveway", "front_door")
DAY_OFFSETS = (5, 4, 0)  # the newest day is today, so --older-than has work to do
SEGMENTS_PER_DAY = 10
SEGMENT_SECONDS = 10


@dataclass(frozen=True)
class Profile:
    """How big and how long each rendered segment is."""

    width: int = 640
    height: int = 480
    rate: int = 15
    seconds: float = 2.0


SMALL = Profile()
# What a camera actually writes: ten seconds of 720p per segment, a few MB each.
REALISTIC = Profile(width=1280, height=720, rate=15, seconds=float(SEGMENT_SECONDS))

PROFILES = {"small": SMALL, "realistic": REALISTIC}


@dataclass(frozen=True)
class Clip:
    """One file to render. The hue and marker make every segment unique, so a
    mixed-up or duplicated file shows up as a changed sha256."""

    target: Path
    profile: Profile
    index: int


@dataclass
class Fixture:
    root: Path
    db_path: Path
    hot: Path
    preview_hot: Path
    cold: Path
    preview_cold: Path
    recordings: list[dict] = field(default_factory=list)
    previews: list[dict] = field(default_factory=list)
    review_segments: list[dict] = field(default_factory=list)
    events: list[dict] = field(default_factory=list)

    @property
    def total_bytes(self) -> int:
        return sum(r["bytes"] for r in self.recordings)


def _rand_id(start_time: float) -> str:
    suffix = "".join(random.choices(string.ascii_lowercase + string.digits, k=6))
    return f"{start_time}-{suffix}"


def _render(ffmpeg: str, clip: Clip) -> None:
    profile = clip.profile
    hue = (clip.index * 37) % 360
    marker = (clip.index * 17) % max(1, profile.width - 60)
    clip.target.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(
        [
            ffmpeg,
            "-hide_banner",
            "-loglevel",
            "error",
            "-f",
            "lavfi",
            "-i",
            f"testsrc2=size={profile.width}x{profile.height}"
            f":rate={profile.rate}:duration={profile.seconds}",
            "-vf",
            f"hue=h={hue},drawbox=x={marker}:y=0:w=60:h=60:color=white:t=fill",
            "-c:v",
            "libx264",
            "-preset",
            "veryfast",
            "-pix_fmt",
            "yuv420p",
            "-movflags",
            "+faststart",
            "-y",
            str(clip.target),
        ],
        check=True,
        capture_output=True,
    )


def ffmpeg_path(candidate: str = "ffmpeg") -> str | None:
    return shutil.which(candidate)


def build(
    root: Path,
    *,
    cameras: tuple[str, ...] = CAMERAS,
    day_offsets: tuple[int, ...] = DAY_OFFSETS,
    per_day: int = SEGMENTS_PER_DAY,
    profile: Profile = SMALL,
    ffmpeg: str = "ffmpeg",
    workers: int = 8,
    include_policy_tables: bool = True,
    review_segments: Sequence[dict] | None = None,
    events: Sequence[dict] | None = None,
    with_policy_samples: bool = False,
) -> Fixture:
    """Write the media tree, then a database whose rows point at it."""
    binary = ffmpeg_path(ffmpeg)
    if binary is None:
        raise RuntimeError(
            f"{ffmpeg} is not on PATH; the fixture generates real mp4 segments"
        )

    root = Path(root)
    fixture = Fixture(
        root=root,
        db_path=root / "config" / "frigate.db",
        hot=root / "media" / "frigate" / "recordings",
        preview_hot=root / "media" / "frigate" / "clips" / "previews",
        cold=root / "mnt" / "nas" / "frigate" / "recordings",
        preview_cold=root / "mnt" / "nas" / "frigate" / "previews",
    )
    fixture.db_path.parent.mkdir(parents=True, exist_ok=True)
    fixture.cold.mkdir(parents=True, exist_ok=True)
    fixture.preview_cold.mkdir(parents=True, exist_ok=True)

    now = dt.datetime.now(dt.UTC).replace(minute=0, second=0, microsecond=0)
    jobs: list[Clip] = []

    for offset in day_offsets:
        base = now - dt.timedelta(days=offset)
        # the newest day sits an hour back so it is always inside --older-than 3d
        base = base - dt.timedelta(hours=1) if offset == 0 else base.replace(hour=2)
        for camera in cameras:
            for index in range(per_day):
                start = base + dt.timedelta(seconds=index * SEGMENT_SECONDS)
                end = start + dt.timedelta(seconds=SEGMENT_SECONDS)
                target = (
                    fixture.hot
                    / start.strftime("%Y-%m-%d")
                    / start.strftime("%H")
                    / camera
                    / f"{start.strftime('%M.%S')}.mp4"
                )
                jobs.append(Clip(target, profile, len(jobs)))
                fixture.recordings.append(
                    {
                        "camera": camera,
                        "path": target,
                        "start_time": start.timestamp(),
                        "end_time": end.timestamp(),
                        "duration": float(SEGMENT_SECONDS),
                        "motion": index * 3,
                        "objects": index % 2,
                        "dBFS": -30 + index,
                        "regions": index % 4,
                    }
                )

            preview_start = base
            preview_end = base + dt.timedelta(seconds=per_day * SEGMENT_SECONDS)
            preview = (
                fixture.preview_hot
                / camera
                / f"{preview_start.timestamp()}-{preview_end.timestamp()}.mp4"
            )
            jobs.append(Clip(preview, profile, len(jobs)))
            fixture.previews.append(
                {
                    "camera": camera,
                    "path": preview,
                    "start_time": preview_start.timestamp(),
                    "end_time": preview_end.timestamp(),
                    "duration": float(per_day * SEGMENT_SECONDS),
                }
            )

    with ThreadPoolExecutor(max_workers=workers) as pool:
        list(pool.map(lambda clip: _render(binary, clip), jobs))

    for record in fixture.recordings:
        record["bytes"] = record["path"].stat().st_size
    for record in fixture.previews:
        record["bytes"] = record["path"].stat().st_size

    if review_segments is not None:
        fixture.review_segments.extend(dict(item) for item in review_segments)
    if events is not None:
        fixture.events.extend(dict(item) for item in events)
    if with_policy_samples:
        sample_reviews, sample_events = _sample_policy_rows(fixture.recordings)
        fixture.review_segments.extend(sample_reviews)
        fixture.events.extend(sample_events)

    _write_database(fixture, include_policy_tables=include_policy_tables)
    return fixture


def _sample_policy_rows(recordings: Sequence[dict]) -> tuple[list[dict], list[dict]]:
    """Sample alert, detection, ongoing, and retained rows aligned to recordings."""
    if not recordings:
        return [], []
    by_camera: dict[str, list[dict]] = {}
    for rec in recordings:
        by_camera.setdefault(rec["camera"], []).append(rec)

    reviews: list[dict] = []
    events: list[dict] = []
    for camera, recs in sorted(by_camera.items()):
        ordered = sorted(recs, key=lambda r: r["start_time"])
        if len(ordered) >= 3:
            mid = ordered[2]
            reviews.append(
                {
                    "camera": camera,
                    "start_time": mid["start_time"] + 2.0,
                    "end_time": mid["end_time"] - 2.0,
                    "severity": "alert",
                    "has_been_reviewed": False,
                }
            )
        if len(ordered) >= 6:
            det = ordered[5]
            reviews.append(
                {
                    "camera": camera,
                    "start_time": det["start_time"] + 1.0,
                    "end_time": det["end_time"] - 1.0,
                    "severity": "detection",
                    "has_been_reviewed": True,
                }
            )
        if len(ordered) >= 8:
            ret = ordered[7]
            events.append(
                {
                    "camera": camera,
                    "start_time": ret["start_time"],
                    "end_time": ret["end_time"],
                    "has_clip": True,
                    "retain_indefinitely": True,
                }
            )
        latest = ordered[-1]
        reviews.append(
            {
                "camera": camera,
                "start_time": latest["start_time"],
                "end_time": None,
                "severity": "alert",
                "has_been_reviewed": False,
            }
        )
    return reviews, events


def _write_database(fixture: Fixture, *, include_policy_tables: bool = True) -> None:
    conn = sqlite3.connect(fixture.db_path)
    try:
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("PRAGMA busy_timeout=15000")
        conn.execute(
            "CREATE TABLE recordings ("
            "id TEXT NOT NULL PRIMARY KEY, camera TEXT, path TEXT UNIQUE, "
            "start_time REAL, end_time REAL, duration REAL, motion INTEGER, "
            "objects INTEGER, dBFS INTEGER, segment_size REAL, regions INTEGER, "
            "motion_heatmap TEXT)"
        )
        conn.execute("CREATE INDEX recordings_camera ON recordings(camera)")
        conn.execute(
            "CREATE TABLE previews ("
            "id TEXT NOT NULL PRIMARY KEY, camera TEXT, path TEXT UNIQUE, "
            "start_time REAL, end_time REAL, duration REAL)"
        )
        conn.execute("CREATE INDEX previews_camera ON previews(camera)")

        if include_policy_tables or fixture.review_segments or fixture.events:
            conn.execute(
                "CREATE TABLE reviewsegment ("
                "id TEXT NOT NULL PRIMARY KEY, camera TEXT, start_time REAL, "
                "end_time REAL, severity TEXT, has_been_reviewed INTEGER)"
            )
            conn.execute("CREATE INDEX reviewsegment_camera ON reviewsegment(camera)")
            conn.execute(
                "CREATE TABLE event ("
                "id TEXT NOT NULL PRIMARY KEY, camera TEXT, start_time REAL, "
                "end_time REAL, has_clip INTEGER, retain_indefinitely INTEGER)"
            )
            conn.execute("CREATE INDEX event_camera ON event(camera)")

        with conn:
            conn.executemany(
                "INSERT INTO recordings "
                "(id, camera, path, start_time, end_time, duration, motion, objects, "
                "dBFS, segment_size, regions, motion_heatmap) "
                "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)",
                [
                    (
                        _rand_id(r["start_time"]),
                        r["camera"],
                        str(r["path"]),
                        r["start_time"],
                        r["end_time"],
                        r["duration"],
                        r["motion"],
                        r["objects"],
                        r["dBFS"],
                        round(r["bytes"] / (1 << 20), 2),
                        r["regions"],
                    )
                    for r in fixture.recordings
                ],
            )
            conn.executemany(
                "INSERT INTO previews (id, camera, path, start_time, end_time, duration) "
                "VALUES (?, ?, ?, ?, ?, ?)",
                [
                    (
                        _rand_id(r["start_time"]),
                        r["camera"],
                        str(r["path"]),
                        r["start_time"],
                        r["end_time"],
                        r["duration"],
                    )
                    for r in fixture.previews
                ],
            )
            if fixture.review_segments:
                conn.executemany(
                    "INSERT INTO reviewsegment "
                    "(id, camera, start_time, end_time, severity, has_been_reviewed) "
                    "VALUES (?, ?, ?, ?, ?, ?)",
                    [
                        (
                            item.get("id") or _rand_id(item["start_time"]),
                            item["camera"],
                            item["start_time"],
                            item.get("end_time"),
                            item.get("severity", "alert"),
                            int(bool(item.get("has_been_reviewed", False))),
                        )
                        for item in fixture.review_segments
                    ],
                )
            if fixture.events:
                conn.executemany(
                    "INSERT INTO event "
                    "(id, camera, start_time, end_time, has_clip, retain_indefinitely) "
                    "VALUES (?, ?, ?, ?, ?, ?)",
                    [
                        (
                            item.get("id") or _rand_id(item["start_time"]),
                            item["camera"],
                            item["start_time"],
                            item.get("end_time"),
                            int(bool(item.get("has_clip", True))),
                            int(bool(item.get("retain_indefinitely", False))),
                        )
                        for item in fixture.events
                    ],
                )
    finally:
        conn.close()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("root", type=Path, help="directory to build the tree in")
    parser.add_argument("--ffmpeg", default="ffmpeg")
    parser.add_argument("--json", action="store_true")
    parser.add_argument(
        "--profile",
        choices=sorted(PROFILES),
        default="small",
        help="small is 640x480 for tests, realistic is 10s of 720p per segment",
    )
    parser.add_argument("--cameras", nargs="+", default=list(CAMERAS))
    parser.add_argument(
        "--day-offsets",
        nargs="+",
        type=int,
        default=list(DAY_OFFSETS),
        help="days ago to write, 0 meaning an hour ago",
    )
    parser.add_argument("--per-day", type=int, default=SEGMENTS_PER_DAY)
    parser.add_argument("--workers", type=int, default=8)
    parser.add_argument(
        "--with-policy-samples",
        action="store_true",
        help="populate sample reviewsegment and retained event rows",
    )
    args = parser.parse_args(argv)

    if args.root.exists() and any(args.root.iterdir()):
        parser.error(f"{args.root} is not empty")

    try:
        fixture = build(
            args.root,
            cameras=tuple(args.cameras),
            day_offsets=tuple(args.day_offsets),
            per_day=args.per_day,
            profile=PROFILES[args.profile],
            ffmpeg=args.ffmpeg,
            workers=args.workers,
            with_policy_samples=args.with_policy_samples,
        )
    except RuntimeError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    except subprocess.CalledProcessError as exc:
        print(
            f"error: ffmpeg failed: {exc.stderr.decode(errors='replace')}",
            file=sys.stderr,
        )
        return 1

    summary = {
        "db": str(fixture.db_path),
        "hot": str(fixture.hot),
        "cold": str(fixture.cold),
        "preview_hot": str(fixture.preview_hot),
        "preview_cold": str(fixture.preview_cold),
        "recordings": len(fixture.recordings),
        "previews": len(fixture.previews),
        "bytes": fixture.total_bytes,
    }
    if args.json:
        print(json.dumps(summary, indent=2))
    else:
        for key, value in summary.items():
            print(f"{key}: {value}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
