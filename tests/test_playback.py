"""Prove a moved segment still plays the way Frigate plays it.

frigate/api/media.py builds playback and exports by writing the stored path into
an ffmpeg concat playlist, one `file '{clip.path}'` line per row, then handing
that to ffmpeg. This does the same thing with the paths the database holds after
a move, so a pass here means Frigate's own playback path resolves.
"""

from __future__ import annotations

import shutil
import sqlite3
import subprocess
from pathlib import Path

import pytest
from conftest import paths_under
from mediacheck import duration

from frigate_tier import db as ftdb
from frigate_tier import fixture as ftfixture
from frigate_tier.__main__ import cli


def _playlist(db_path: Path, camera: str, target: Path) -> int:
    with sqlite3.connect(db_path) as conn:
        clips = conn.execute(
            "select path from recordings where camera = ? order by start_time",
            (camera,),
        ).fetchall()
    with open(target, "w") as handle:
        for (path,) in clips:
            # Frigate writes clip.path verbatim; on Linux that is this string.
            # The concat demuxer treats a backslash as an escape, so the Windows
            # test run needs forward slashes to reach the same file.
            handle.write(f"file '{Path(path).as_posix()}'\n")
    return len(clips)


@pytest.fixture
def ffprobe():
    binary = shutil.which("ffprobe")
    if binary is None:
        pytest.skip("ffprobe is not on PATH")
    return binary


def test_a_camera_still_concatenates_after_a_move(
    tree, runner, ffmpeg, ffprobe, tmp_path
):
    playlist = tmp_path / "before.txt"
    clips = _playlist(tree.db_path, "driveway", playlist)
    before = tmp_path / "before.mp4"
    subprocess.run(
        [
            ffmpeg,
            "-hide_banner",
            "-loglevel",
            "error",
            "-f",
            "concat",
            "-safe",
            "0",
            "-i",
            str(playlist),
            "-c",
            "copy",
            "-y",
            str(before),
        ],
        check=True,
        capture_output=True,
    )

    result = runner.invoke(
        cli,
        [
            "move",
            "--db",
            str(tree.db_path),
            "--hot",
            str(tree.hot),
            "--cold",
            str(tree.cold),
            "--older-than",
            "3d",
            "--commit",
            "--i-know",
        ],
    )
    assert result.exit_code == 0, result.output
    assert paths_under(tree.db_path, str(tree.cold))

    after_playlist = tmp_path / "after.txt"
    assert _playlist(tree.db_path, "driveway", after_playlist) == clips
    assert "mnt" in after_playlist.read_text()  # the playlist now spans both tiers

    after = tmp_path / "after.mp4"
    subprocess.run(
        [
            ffmpeg,
            "-hide_banner",
            "-loglevel",
            "error",
            "-f",
            "concat",
            "-safe",
            "0",
            "-i",
            str(after_playlist),
            "-c",
            "copy",
            "-y",
            str(after),
        ],
        check=True,
        capture_output=True,
    )

    assert after.exists()
    assert duration(after) == pytest.approx(duration(before), abs=0.05)


def test_interleaved_pinned_hot_alerts_and_cold_clips_still_concatenate(
    tmp_path, runner, ffmpeg, ffprobe
):
    built = ftfixture.build(
        tmp_path / "mixed",
        cameras=("driveway",),
        day_offsets=(5, 0),
        per_day=8,
        ffmpeg=ffmpeg,
        with_policy_samples=True,
    )
    ftdb.close_database()

    playlist_before = tmp_path / "mixed_before.txt"
    clips = _playlist(built.db_path, "driveway", playlist_before)
    before = tmp_path / "mixed_before.mp4"
    subprocess.run(
        [
            ffmpeg,
            "-hide_banner",
            "-loglevel",
            "error",
            "-f",
            "concat",
            "-safe",
            "0",
            "-i",
            str(playlist_before),
            "-c",
            "copy",
            "-y",
            str(before),
        ],
        check=True,
        capture_output=True,
    )

    result = runner.invoke(
        cli,
        [
            "move",
            "--db",
            str(built.db_path),
            "--hot",
            str(built.hot),
            "--cold",
            str(built.cold),
            "--older-than",
            "3d",
            "--keep-alerts",
            "--keep-retained",
            "--pad-seconds",
            "0",
            "--commit",
            "--i-know",
        ],
    )
    assert result.exit_code == 0, result.output

    # Both cold continuous clips and hot pinned alert/retained clips exist on day 5.
    cold_paths = paths_under(built.db_path, str(built.cold))
    hot_paths = paths_under(built.db_path, str(built.hot))
    assert cold_paths
    assert len(hot_paths) > 8  # today's 8 clips plus pinned clips from 5 days ago

    playlist_after = tmp_path / "mixed_after.txt"
    assert _playlist(built.db_path, "driveway", playlist_after) == clips
    lines = playlist_after.read_text().splitlines()
    # The oldest 8 clips interleave cold -> hot (pinned alert) -> cold -> hot (retained)
    day5_tiers = ["cold" if "mnt" in line else "hot" for line in lines[:8]]
    assert "cold" in day5_tiers and "hot" in day5_tiers
    assert day5_tiers[0] == "cold"

    after = tmp_path / "mixed_after.mp4"
    subprocess.run(
        [
            ffmpeg,
            "-hide_banner",
            "-loglevel",
            "error",
            "-f",
            "concat",
            "-safe",
            "0",
            "-i",
            str(playlist_after),
            "-c",
            "copy",
            "-y",
            str(after),
        ],
        check=True,
        capture_output=True,
    )
    assert after.exists()
    assert duration(after) == pytest.approx(duration(before), abs=0.05)
