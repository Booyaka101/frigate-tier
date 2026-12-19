"""Alert, detection, retained-event pinning and per-camera policy tests."""

from __future__ import annotations

import datetime as dt
import json
import os
import sqlite3
import time
from dataclasses import dataclass
from pathlib import Path

import pytest
from conftest import missing_files, paths_under

from frigate_tier import __main__ as ftcli
from frigate_tier import db as ftdb
from frigate_tier.__main__ import cli
from frigate_tier.policy import (
    IntervalSet,
    TierPolicy,
    merge_intervals,
)

DAY = 86400.0
ENTRYPOINT = Path(__file__).resolve().parents[1] / "docker-entrypoint.sh"


@dataclass
class SyntheticTree:
    root: Path
    db_path: Path
    hot: Path
    cold: Path
    preview_hot: Path
    preview_cold: Path
    recordings: list[dict]
    previews: list[dict]


def _make_synthetic_tree(
    tmp_path: Path,
    *,
    cameras: tuple[str, ...] = ("driveway", "front_door"),
    day_offsets: tuple[int, ...] = (20, 10, 5, 0),
    per_day: int = 5,
    include_policy_tables: bool = True,
    review_segments: list[dict] | None = None,
    events: list[dict] | None = None,
    objects_by_index: dict[tuple[str, int, int], int] | None = None,
) -> SyntheticTree:
    """Fast local SQLite + real byte files fixture for policy tests."""
    root = tmp_path / "tree"
    db_path = root / "config" / "frigate.db"
    hot = root / "media" / "frigate" / "recordings"
    cold = root / "mnt" / "nas" / "frigate" / "recordings"
    preview_hot = root / "media" / "frigate" / "clips" / "previews"
    preview_cold = root / "mnt" / "nas" / "frigate" / "previews"
    db_path.parent.mkdir(parents=True, exist_ok=True)
    cold.mkdir(parents=True, exist_ok=True)
    preview_cold.mkdir(parents=True, exist_ok=True)

    now = dt.datetime.now(dt.UTC).replace(minute=0, second=0, microsecond=0)
    recordings: list[dict] = []
    previews: list[dict] = []
    objects_by_index = objects_by_index or {}

    counter = 0
    for offset in day_offsets:
        base = now - dt.timedelta(days=offset)
        base = base - dt.timedelta(hours=1) if offset == 0 else base.replace(hour=2)
        for camera in cameras:
            for idx in range(per_day):
                start = base + dt.timedelta(seconds=idx * 10)
                end = start + dt.timedelta(seconds=10)
                target = (
                    hot
                    / start.strftime("%Y-%m-%d")
                    / start.strftime("%H")
                    / camera
                    / f"{start.strftime('%M.%S')}.mp4"
                )
                target.parent.mkdir(parents=True, exist_ok=True)
                payload = f"seg-{camera}-{offset}-{idx}-{counter}".encode() * 64
                target.write_bytes(payload)
                counter += 1
                recordings.append(
                    {
                        "id": f"{start.timestamp()}-{counter:04d}",
                        "camera": camera,
                        "day_offset": offset,
                        "index": idx,
                        "path": target,
                        "start_time": start.timestamp(),
                        "end_time": end.timestamp(),
                        "duration": 10.0,
                        "bytes": len(payload),
                        "objects": objects_by_index.get((camera, offset, idx), 0),
                    }
                )
            p_start = base
            p_end = base + dt.timedelta(seconds=per_day * 10)
            preview = (
                preview_hot / camera / f"{p_start.timestamp()}-{p_end.timestamp()}.mp4"
            )
            preview.parent.mkdir(parents=True, exist_ok=True)
            p_bytes = f"preview-{camera}-{offset}".encode() * 32
            preview.write_bytes(p_bytes)
            previews.append(
                {
                    "id": f"prev-{camera}-{offset}",
                    "camera": camera,
                    "day_offset": offset,
                    "path": preview,
                    "start_time": p_start.timestamp(),
                    "end_time": p_end.timestamp(),
                    "duration": float(per_day * 10),
                    "bytes": len(p_bytes),
                }
            )

    ftdb.close_database()
    ftdb.database.init(str(db_path), pragmas=ftdb.PRAGMAS)
    ftdb.database.connect(reuse_if_open=True)
    tables = [ftdb.Recordings, ftdb.Previews]
    if include_policy_tables:
        tables.extend([ftdb.ReviewSegment, ftdb.Event])
    ftdb.database.create_tables(tables)
    with ftdb.database.atomic():
        for rec in recordings:
            ftdb.Recordings.create(
                id=rec["id"],
                camera=rec["camera"],
                path=str(rec["path"]),
                start_time=rec["start_time"],
                end_time=rec["end_time"],
                duration=rec["duration"],
                motion=10,
                objects=rec["objects"],
                dBFS=-25,
                segment_size=round(rec["bytes"] / (1 << 20), 2),
                regions=1,
                motion_heatmap=None,
            )
        for prev in previews:
            ftdb.Previews.create(
                id=prev["id"],
                camera=prev["camera"],
                path=str(prev["path"]),
                start_time=prev["start_time"],
                end_time=prev["end_time"],
                duration=prev["duration"],
            )
        if include_policy_tables:
            for i, item in enumerate(review_segments or ()):
                ftdb.ReviewSegment.create(
                    id=item.get("id", f"rev-{i}"),
                    camera=item["camera"],
                    start_time=item["start_time"],
                    end_time=item.get("end_time"),
                    severity=item.get("severity", "alert"),
                    has_been_reviewed=item.get("has_been_reviewed", False),
                )
            for i, item in enumerate(events or ()):
                ftdb.Event.create(
                    id=item.get("id", f"evt-{i}"),
                    camera=item["camera"],
                    start_time=item["start_time"],
                    end_time=item.get("end_time"),
                    has_clip=item.get("has_clip", True),
                    retain_indefinitely=item.get("retain_indefinitely", False),
                )
    ftdb.close_database()
    return SyntheticTree(
        root=root,
        db_path=db_path,
        hot=hot,
        cold=cold,
        preview_hot=preview_hot,
        preview_cold=preview_cold,
        recordings=recordings,
        previews=previews,
    )


def _find_rec(tree: SyntheticTree, camera: str, day_offset: int, index: int) -> dict:
    for rec in tree.recordings:
        if (
            rec["camera"] == camera
            and rec["day_offset"] == day_offset
            and rec["index"] == index
        ):
            return rec
    raise AssertionError(f"recording not found: {(camera, day_offset, index)}")


def _insert_review(
    db_path: Path,
    rid: str,
    camera: str,
    start_time: float,
    end_time: float | None,
    severity: str = "alert",
) -> None:
    with sqlite3.connect(db_path) as conn:
        conn.execute(
            "insert into reviewsegment "
            "(id, camera, start_time, end_time, severity, has_been_reviewed) "
            "values (?, ?, ?, ?, ?, 0)",
            (rid, camera, start_time, end_time, severity),
        )


def _insert_event(
    db_path: Path,
    eid: str,
    camera: str,
    start_time: float,
    end_time: float | None,
    retain_indefinitely: int = 1,
) -> None:
    with sqlite3.connect(db_path) as conn:
        conn.execute(
            "insert into event "
            "(id, camera, start_time, end_time, has_clip, retain_indefinitely) "
            "values (?, ?, ?, ?, 1, ?)",
            (eid, camera, start_time, end_time, retain_indefinitely),
        )


def _base_args(tree: SyntheticTree, *, media: str = "recordings") -> list[str]:
    hot = tree.hot if media == "recordings" else tree.preview_hot
    cold = tree.cold if media == "recordings" else tree.preview_cold
    return [
        "--db",
        str(tree.db_path),
        "--media",
        media,
        "--hot",
        str(hot),
        "--cold",
        str(cold),
    ]


# --- interval & policy unit tests -------------------------------------------


def test_merge_intervals_and_padding_boundaries():
    assert merge_intervals([]) == []
    assert merge_intervals([(20, 30), (5, 10), (10, 15), (12, 18)]) == [
        (5, 18),
        (20, 30),
    ]

    window = IntervalSet.from_raw([(100.0, 110.0)], pad=10.0)
    assert not window.overlaps(80.0, 89.999)
    assert window.overlaps(80.0, 90.0)
    assert window.overlaps(105.0, 106.0)
    assert window.overlaps(120.0, 130.0)
    assert not window.overlaps(120.001, 130.0)

    zero_pad = IntervalSet.from_raw([(100.0, 110.0)], pad=0.0)
    assert not zero_pad.overlaps(80.0, 99.999)
    assert zero_pad.overlaps(90.0, 100.0)
    assert zero_pad.overlaps(110.0, 120.0)
    assert not zero_pad.overlaps(110.001, 120.0)


def test_ongoing_interval_extends_to_infinity():
    ongoing = IntervalSet.from_raw([(500.0, None)], pad=10.0)
    assert not ongoing.overlaps(400.0, 489.9)
    assert ongoing.overlaps(480.0, 490.0)
    assert ongoing.overlaps(1_000_000.0, 1_000_010.0)


def test_policy_sql_before_uses_shortest_camera_cutoff():
    now = 1_000_000.0
    policy = TierPolicy(
        older_than=3 * DAY,
        camera_older_than={"driveway": 12 * 3600.0, "front_door": 10 * DAY},
    )
    assert policy.sql_before(now) == now - 12 * 3600.0
    assert policy.sql_before(now, cameras=["front_door"]) == now - 10 * DAY
    assert policy.sql_before(now, cameras=["side_gate"]) == now - 3 * DAY


# --- alert, detection, retained, ongoing & pad-seconds ----------------------


def test_keep_alerts_detections_retained_and_ongoing(tmp_path, runner):
    tree = _make_synthetic_tree(tmp_path, cameras=("driveway",), day_offsets=(5, 0))
    # Day 5 has 5 clips: indices 0..4, 10s each.
    c0 = _find_rec(tree, "driveway", 5, 0)
    c2 = _find_rec(tree, "driveway", 5, 2)
    c4 = _find_rec(tree, "driveway", 5, 4)

    _insert_review(
        tree.db_path,
        "rev-alert",
        "driveway",
        c0["start_time"] + 2.0,
        c0["end_time"] - 2.0,
        "alert",
    )
    _insert_review(
        tree.db_path,
        "rev-det",
        "driveway",
        c2["start_time"] + 2.0,
        c2["end_time"] - 2.0,
        "detection",
    )
    _insert_event(
        tree.db_path,
        "evt-ret",
        "driveway",
        c4["start_time"] + 2.0,
        c4["end_time"] - 2.0,
        retain_indefinitely=1,
    )
    # Non-retained event and significant_motion must NOT pin anything.
    _insert_event(
        tree.db_path,
        "evt-not-ret",
        "driveway",
        _find_rec(tree, "driveway", 5, 1)["start_time"] + 2.0,
        _find_rec(tree, "driveway", 5, 1)["end_time"] - 2.0,
        retain_indefinitely=0,
    )
    _insert_review(
        tree.db_path,
        "rev-motion",
        "driveway",
        _find_rec(tree, "driveway", 5, 3)["start_time"] + 2.0,
        _find_rec(tree, "driveway", 5, 3)["end_time"] - 2.0,
        "significant_motion",
    )

    # With pad=0: only c0 is alert, only c2 is detection, only c4 is retained.
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "3d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    assert data["segments"] == 4
    assert data["pinned"]["segments"] == 1
    assert data["pinned"]["bytes"] == c0["bytes"]
    assert data["pinned"]["by_reason"] == {
        "alert": {"segments": 1, "bytes": c0["bytes"]}
    }

    # --keep-detections pins both alert (c0) and detection (c2).
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "3d",
            "--keep-detections",
            "--keep-retained",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    assert data["segments"] == 2  # c1 and c3 only
    assert data["pinned"]["segments"] == 3
    assert set(data["pinned"]["by_reason"]) == {"alert", "detection", "retained"}

    # Human output displays the pinned breakdown before dry run line.
    human = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "3d",
            "--keep-detections",
            "--keep-retained",
            "--pad-seconds",
            "0",
        ],
    )
    assert human.exit_code == 0, human.output
    assert "pinned: 3 segments" in human.stdout
    assert "alert: 1" in human.stdout
    assert "detection: 1" in human.stdout
    assert "retained: 1" in human.stdout
    assert human.stdout.strip().splitlines()[-1] == "dry run - nothing moved"


def test_pad_seconds_pins_boundary_segments_and_commit_keeps_them_hot(tmp_path, runner):
    tree = _make_synthetic_tree(tmp_path, cameras=("driveway",), day_offsets=(5,))
    # Alert sits strictly inside clip 2: [22, 28].
    # With pad=5s -> [17, 33], so clips 1 ([10, 20]), 2 ([20, 30]), 3 ([30, 40]) pin.
    # Clips 0 ([0, 10]) and 4 ([40, 50]) move.
    c2 = _find_rec(tree, "driveway", 5, 2)
    _insert_review(
        tree.db_path,
        "rev-mid",
        "driveway",
        c2["start_time"] + 2.0,
        c2["end_time"] - 2.0,
        "alert",
    )

    res = runner.invoke(
        cli,
        [
            "move",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "5",
            "--commit",
            "--i-know",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    assert data["moved"] == 2
    assert data["pinned"]["segments"] == 3
    assert len(paths_under(tree.db_path, str(tree.cold))) == 2
    assert len(paths_under(tree.db_path, str(tree.hot))) == 3
    assert missing_files(tree.db_path) == []


def test_ongoing_null_end_time_is_always_pinned_even_with_age_window(tmp_path, runner):
    tree = _make_synthetic_tree(tmp_path, cameras=("driveway",), day_offsets=(10,))
    # Ongoing alert started at clip 3 on day 10 (end_time IS NULL).
    c3 = _find_rec(tree, "driveway", 10, 3)
    _insert_review(tree.db_path, "rev-open", "driveway", c3["start_time"] + 1.0, None)

    # Even though clips are 10d old and --alerts-older-than is 1d, clips 3 and 4
    # overlap the ongoing interval and must stay pinned as "ongoing".
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--alerts-older-than",
            "1d",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    assert data["segments"] == 3  # clips 0, 1, 2
    assert data["pinned"]["segments"] == 2  # clips 3, 4
    assert list(data["pinned"]["by_reason"]) == ["ongoing"]


def test_alerts_and_detections_older_than_vs_base_older_than(tmp_path, runner):
    tree = _make_synthetic_tree(
        tmp_path, cameras=("driveway",), day_offsets=(20, 10, 5), per_day=2
    )
    # Alert on day 20 (clip 0), day 10 (clip 0), day 5 (clip 0).
    # Detection on day 10 (clip 1), day 5 (clip 1).
    for day in (20, 10, 5):
        rec = _find_rec(tree, "driveway", day, 0)
        _insert_review(
            tree.db_path,
            f"alert-{day}",
            "driveway",
            rec["start_time"] + 2.0,
            rec["end_time"] - 2.0,
            "alert",
        )
    for day in (10, 5):
        rec = _find_rec(tree, "driveway", day, 1)
        _insert_review(
            tree.db_path,
            f"det-{day}",
            "driveway",
            rec["start_time"] + 2.0,
            rec["end_time"] - 2.0,
            "detection",
        )

    # --older-than 1d --alerts-older-than 14d --detections-older-than 7d:
    # Day 20: alert (20d >= 14d) moves, continuous clip 1 moves -> 2 move.
    # Day 10: alert (10d < 14d) pinned, detection (10d >= 7d) moves -> 1 move, 1 pinned.
    # Day 5:  alert (5d < 14d) pinned, detection (5d < 7d) pinned -> 0 move, 2 pinned.
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--alerts-older-than",
            "14d",
            "--detections-older-than",
            "7d",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    assert data["segments"] == 3
    assert data["pinned"]["segments"] == 3
    assert data["pinned"]["by_reason"]["alert"]["segments"] == 2
    assert data["pinned"]["by_reason"]["detection"]["segments"] == 1

    # When base --older-than 15d > --alerts-older-than 7d, max(15d, 7d) = 15d applies:
    # only day 20 (2 clips) is age-eligible, and its alert is 20d > 15d -> both move.
    res2 = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "15d",
            "--alerts-older-than",
            "7d",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res2.exit_code == 0, res2.output
    data2 = json.loads(res2.stdout)
    assert data2["segments"] == 2
    assert data2["pinned"]["segments"] == 0


def test_until_free_and_limit_never_evict_pinned_clips(tmp_path, runner, monkeypatch):
    tree = _make_synthetic_tree(tmp_path, cameras=("driveway",), day_offsets=(5,))
    # Pin the oldest 3 clips (indices 0, 1, 2); leave clips 3 and 4 movable.
    for idx in (0, 1, 2):
        rec = _find_rec(tree, "driveway", 5, idx)
        _insert_review(
            tree.db_path,
            f"alert-{idx}",
            "driveway",
            rec["start_time"] + 2.0,
            rec["end_time"] - 2.0,
            "alert",
        )

    # Demand unreachable free space: --until-free must only take the 2 unpinned clips.
    monkeypatch.setattr(ftcli, "free_bytes", lambda root: 0)
    res = runner.invoke(
        cli,
        [
            "move",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
            "--until-free",
            "100G",
            "--commit",
            "--i-know",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    assert data["moved"] == 2
    assert data["pinned"]["segments"] == 3
    assert len(paths_under(tree.db_path, str(tree.cold))) == 2
    assert len(paths_under(tree.db_path, str(tree.hot))) == 3

    # Verify --limit counts movable (unpinned) segments, not pinned ones.
    tree2 = _make_synthetic_tree(
        tmp_path / "lim", cameras=("driveway",), day_offsets=(5,)
    )
    for idx in (0, 1, 2):
        rec = _find_rec(tree2, "driveway", 5, idx)
        _insert_review(
            tree2.db_path,
            f"alert-{idx}",
            "driveway",
            rec["start_time"] + 2.0,
            rec["end_time"] - 2.0,
            "alert",
        )
    res_lim = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree2),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
            "--limit",
            "2",
            "--json",
        ],
    )
    assert res_lim.exit_code == 0, res_lim.output
    lim_data = json.loads(res_lim.stdout)
    assert lim_data["segments"] == 2
    assert lim_data["pinned"]["segments"] == 3


def test_all_eligible_segments_pinned_reports_policy_note(tmp_path, runner):
    tree = _make_synthetic_tree(
        tmp_path, cameras=("driveway",), day_offsets=(5,), per_day=2
    )
    for idx in (0, 1):
        rec = _find_rec(tree, "driveway", 5, idx)
        _insert_review(
            tree.db_path,
            f"a-{idx}",
            "driveway",
            rec["start_time"] + 1.0,
            rec["end_time"] - 1.0,
            "alert",
        )

    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
        ],
    )
    assert res.exit_code == 0, res.output
    assert "pinned: 2 segments" in res.stdout
    assert "pinned by policy" in res.stdout
    assert "check --hot" not in res.stdout

    res_json = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res_json.exit_code == 0
    payload = json.loads(res_json.stdout)
    assert payload["segments"] == 0
    assert payload["pinned"]["segments"] == 2


# --- per-camera cutoffs -----------------------------------------------------


def test_per_camera_older_than_overrides_base_shorter_and_longer(tmp_path, runner):
    tree = _make_synthetic_tree(
        tmp_path,
        cameras=("driveway", "front_door", "side_gate"),
        day_offsets=(10, 5, 2, 0),
        per_day=2,
    )
    # Base 4d: side_gate moves days 10 & 5 (4 segs).
    # driveway=1d (shorter than base): moves days 10, 5, 2 (6 segs).
    # front_door=7d (longer than base): moves day 10 only (2 segs).
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "4d",
            "--camera-older-than",
            "driveway=1d",
            "--camera-older-than",
            "front_door=7d",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.stdout)
    by_cam = {c["camera"]: c["segments"] for c in data["cameras"]}
    assert by_cam == {"driveway": 6, "front_door": 2, "side_gate": 4}
    # Age overrides are not reported as pinned.
    assert data["pinned"]["segments"] == 0


# --- previews overlap -------------------------------------------------------


def test_previews_and_media_all_honor_pinning_windows(tmp_path, runner):
    tree = _make_synthetic_tree(
        tmp_path, cameras=("driveway",), day_offsets=(10, 5), per_day=2
    )
    # Alert overlaps day 5 preview only.
    rec5 = _find_rec(tree, "driveway", 5, 0)
    _insert_review(
        tree.db_path,
        "rev-day5",
        "driveway",
        rec5["start_time"] + 1.0,
        rec5["end_time"] - 1.0,
        "alert",
    )

    res = runner.invoke(
        cli,
        [
            "plan",
            "--db",
            str(tree.db_path),
            "--media",
            "all",
            "--hot",
            str(tree.hot),
            "--cold",
            str(tree.cold),
            "--preview-hot",
            str(tree.preview_hot),
            "--preview-cold",
            str(tree.preview_cold),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    payload = json.loads(res.stdout)
    assert payload["media"] == "all"
    rec_pass, prev_pass = payload["passes"]
    assert rec_pass["media"] == "recordings"
    assert rec_pass["segments"] == 3
    assert rec_pass["pinned"]["segments"] == 1
    assert prev_pass["media"] == "previews"
    assert prev_pass["segments"] == 1  # day 10 preview moves
    assert prev_pass["pinned"]["segments"] == 1  # day 5 preview pinned


# --- Frigate 0.13 fallback & Frigate 0.18 schema compatibility --------------


def test_frigate_013_missing_reviewsegment_fails_alerts_and_falls_back_for_detections(
    tmp_path, runner
):
    tree = _make_synthetic_tree(
        tmp_path,
        cameras=("driveway",),
        day_offsets=(5,),
        per_day=4,
        include_policy_tables=False,
        objects_by_index={("driveway", 5, 1): 2, ("driveway", 5, 3): 1},
    )
    before_db = tree.db_path.read_bytes()

    db = ftdb.open_database(tree.db_path, read_only=True)
    assert ftdb.available_policy_tables(db) == {"reviewsegment": False, "event": False}
    ftdb.close_database()

    # --keep-alerts MUST fail cleanly with exit 1 rather than silently moving alerts.
    for flag in (["--keep-alerts"], ["--alerts-older-than", "14d"]):
        res = runner.invoke(
            cli,
            [
                "move",
                *_base_args(tree),
                "--older-than",
                "1d",
                *flag,
                "--commit",
                "--i-know",
            ],
        )
        assert res.exit_code == 1, res.output
        assert "reviewsegment" in res.output
        assert not any(tree.cold.rglob("*.mp4"))

    # --keep-retained MUST fail cleanly when event table is absent.
    res_ret = runner.invoke(
        cli,
        ["plan", *_base_args(tree), "--older-than", "1d", "--keep-retained"],
    )
    assert res_ret.exit_code == 1
    assert "event table" in res_ret.output

    # Read-only plans never create tables or touch the database file.
    assert tree.db_path.read_bytes() == before_db

    # --keep-detections gracefully falls back to Recordings.objects > 0.
    res_det = runner.invoke(
        cli,
        [
            "move",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-detections",
            "--commit",
            "--i-know",
            "--json",
        ],
    )
    assert res_det.exit_code == 0, res_det.output
    data = json.loads(res_det.stdout)
    assert data["moved"] == 2
    assert data["pinned"]["segments"] == 2
    assert list(data["pinned"]["by_reason"]) == ["detection"]


def test_frigate_018_schema_without_has_been_reviewed_or_retain_indefinitely(
    tmp_path, runner
):
    """Frigate 0.18 dropped has_been_reviewed and event.retain_indefinitely."""
    tree = _make_synthetic_tree(
        tmp_path, cameras=("driveway",), day_offsets=(5,), per_day=2,
        include_policy_tables=False,
    )
    rec0 = _find_rec(tree, "driveway", 5, 0)
    with sqlite3.connect(tree.db_path) as conn:
        conn.execute(
            "create table reviewsegment "
            "(id text primary key, camera text, start_time real, "
            "end_time real, severity text)"
        )
        conn.execute(
            "insert into reviewsegment values ('r1', 'driveway', ?, ?, 'alert')",
            (rec0["start_time"] + 1.0, rec0["end_time"] - 1.0),
        )
        conn.execute(
            "create table event "
            "(id text primary key, camera text, start_time real, "
            "end_time real, has_clip integer)"
        )

    # Alert pinning works without has_been_reviewed.
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--pad-seconds",
            "0",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    assert json.loads(res.stdout)["pinned"]["segments"] == 1

    # Retained pinning fails cleanly when retain_indefinitely column is missing.
    res_ret = runner.invoke(
        cli,
        ["plan", *_base_args(tree), "--older-than", "1d", "--keep-retained"],
    )
    assert res_ret.exit_code == 1
    assert "retain_indefinitely" in res_ret.output


def test_read_only_plan_with_pinning_needs_no_write_access(
    tmp_path, runner, monkeypatch
):
    tree = _make_synthetic_tree(
        tmp_path, cameras=("driveway",), day_offsets=(5,), per_day=2
    )
    rec0 = _find_rec(tree, "driveway", 5, 0)
    _insert_review(
        tree.db_path, "r1", "driveway", rec0["start_time"], rec0["end_time"], "alert"
    )
    access = os.access
    monkeypatch.setattr(
        ftdb.os, "access", lambda path, mode: mode != os.W_OK and access(path, mode)
    )
    res = runner.invoke(
        cli,
        [
            "plan",
            *_base_args(tree),
            "--older-than",
            "1d",
            "--keep-alerts",
            "--keep-retained",
            "--json",
        ],
    )
    assert res.exit_code == 0, res.output
    assert json.loads(res.stdout)["pinned"]["segments"] >= 1


# --- CLI validation errors (exit 2) -----------------------------------------


@pytest.mark.parametrize(
    ("extra_args", "expected_text"),
    [
        (["--keep-alerts", "--alerts-older-than", "14d"], "mutually exclusive"),
        (["--keep-detections", "--detections-older-than", "7d"], "mutually exclusive"),
        (["--keep-detections", "--alerts-older-than", "14d"], "cannot be combined"),
        (["--pad-seconds", "-1"], "finite and nonnegative"),
        (["--pad-seconds", "nan"], "finite and nonnegative"),
        (["--pad-seconds", "inf"], "finite and nonnegative"),
        (["--camera-older-than", "driveway"], "expected CAMERA=DURATION"),
        (["--camera-older-than", "=3d"], "expected CAMERA=DURATION"),
        (["--camera-older-than", "driveway="], "expected CAMERA=DURATION"),
        (["--camera-older-than", "driveway=soon"], "is not a duration"),
        (
            [
                "--camera-older-than",
                "driveway=1d",
                "--camera-older-than",
                "driveway=2d",
            ],
            "duplicate --camera-older-than",
        ),
    ],
)
def test_invalid_policy_cli_flags_exit_2(tmp_path, runner, extra_args, expected_text):
    res = runner.invoke(
        cli,
        [
            "plan",
            "--db",
            str(tmp_path / "missing.db"),
            "--hot",
            str(tmp_path / "hot"),
            "--cold",
            str(tmp_path / "cold"),
            "--older-than",
            "3d",
            *extra_args,
        ],
    )
    assert res.exit_code == 2, res.output
    assert expected_text in res.output


def test_docker_entrypoint_declares_all_policy_env_vars():
    script = ENTRYPOINT.read_text(encoding="utf-8")
    for env_var, flag in [
        ("FRIGATE_TIER_KEEP_ALERTS", "--keep-alerts"),
        ("FRIGATE_TIER_KEEP_DETECTIONS", "--keep-detections"),
        ("FRIGATE_TIER_KEEP_RETAINED", "--keep-retained"),
        ("FRIGATE_TIER_ALERTS_OLDER_THAN", "--alerts-older-than"),
        ("FRIGATE_TIER_DETECTIONS_OLDER_THAN", "--detections-older-than"),
        ("FRIGATE_TIER_PAD_SECONDS", "--pad-seconds"),
        ("FRIGATE_TIER_CAMERA_OLDER_THAN", "--camera-older-than"),
    ]:
        assert env_var in script
        assert flag in script
    # Confirm LF-only line endings for POSIX containers.
    assert b"\r\n" not in ENTRYPOINT.read_bytes()


def test_policy_default_timestamp_helper_handles_non_empty_history():
    now = time.time()
    policy = TierPolicy(older_than=3600.0)
    assert policy.is_age_eligible("cam", now - 7200.0, now)
    assert not policy.is_age_eligible("cam", now - 100.0, now)
