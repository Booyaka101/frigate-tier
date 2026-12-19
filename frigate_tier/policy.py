"""Alert, detection, retained-event pinning and per-camera age policies.

All reads against Frigate's reviewsegment and event tables stay strictly
read-only. Matching intervals are loaded once per run, padded, merged per
camera, and queried in O(log n) time so large histories stay fast.
"""

from __future__ import annotations

import datetime as dt
import math
from bisect import bisect_right
from collections.abc import Iterable, Sequence
from dataclasses import dataclass, field

from peewee import OperationalError, SqliteDatabase

from .db import (
    Event,
    Recordings,
    ReviewSegment,
    available_policy_tables,
    table_columns,
)
from .mover import Candidate, _busy

REASON_ONGOING = "ongoing"
REASON_RETAINED = "retained"
REASON_ALERT = "alert"
REASON_DETECTION = "detection"
REASON_ORDER = (REASON_ALERT, REASON_DETECTION, REASON_RETAINED, REASON_ONGOING)

Interval = tuple[float, float]


class PolicyError(Exception):
    """A requested policy rule cannot be evaluated against this database."""


def _as_epoch(value: float | int | dt.datetime) -> float:
    if isinstance(value, dt.datetime):
        return value.timestamp()
    return float(value)


def merge_intervals(intervals: Iterable[Interval]) -> list[Interval]:
    """Merge overlapping or touching closed intervals into sorted disjoint spans."""
    ordered = sorted(intervals)
    if not ordered:
        return []
    merged: list[Interval] = [ordered[0]]
    for start, end in ordered[1:]:
        prev_start, prev_end = merged[-1]
        if start <= prev_end:
            if end > prev_end:
                merged[-1] = (prev_start, end)
        else:
            merged.append((start, end))
    return merged


@dataclass(frozen=True)
class IntervalSet:
    """Sorted, disjoint padded intervals with O(log n) closed-interval overlap."""

    intervals: tuple[Interval, ...] = ()
    starts: tuple[float, ...] = ()

    @classmethod
    def from_raw(
        cls, raw: Iterable[tuple[float, float | None]], pad: float
    ) -> IntervalSet:
        padded: list[Interval] = []
        for start, end in raw:
            s = float(start)
            e = math.inf if end is None else max(s, float(end))
            padded.append((s - pad, math.inf if math.isinf(e) else e + pad))
        merged = merge_intervals(padded)
        return cls(tuple(merged), tuple(iv[0] for iv in merged))

    def __bool__(self) -> bool:
        return bool(self.intervals)

    def overlaps(self, start: float, end: float) -> bool:
        if not self.intervals:
            return False
        idx = bisect_right(self.starts, end) - 1
        if idx < 0:
            return False
        return self.intervals[idx][1] >= start


@dataclass(frozen=True)
class TierPolicy:
    """Per-camera age cutoffs and review/event pinning rules."""

    older_than: float | None = None
    camera_older_than: dict[str, float] = field(default_factory=dict)
    keep_alerts: bool = False
    keep_detections: bool = False
    keep_retained: bool = False
    alerts_older_than: float | None = None
    detections_older_than: float | None = None
    pad_seconds: float = 10.0

    @property
    def uses_alert_rules(self) -> bool:
        return self.keep_alerts or self.alerts_older_than is not None

    @property
    def uses_detection_rules(self) -> bool:
        return self.keep_detections or self.detections_older_than is not None

    @property
    def uses_pinning(self) -> bool:
        return self.uses_alert_rules or self.uses_detection_rules or self.keep_retained

    @property
    def has_age_overrides(self) -> bool:
        return bool(self.camera_older_than)

    @property
    def active(self) -> bool:
        return self.uses_pinning or self.has_age_overrides

    def age_for_camera(self, camera: str) -> float | None:
        return self.camera_older_than.get(camera, self.older_than)

    def sql_before(self, now: float, cameras: Sequence[str] = ()) -> float | None:
        """Broadest upper bound on end_time that still catches every camera override."""
        if cameras:
            ages = [self.age_for_camera(camera) for camera in cameras]
            if any(age is None for age in ages):
                return None
            return now - min(age for age in ages if age is not None)
        if self.older_than is None:
            return None
        ages = [self.older_than, *self.camera_older_than.values()]
        return now - min(ages)

    def is_age_eligible(self, camera: str, end_time: float, now: float) -> bool:
        age = self.age_for_camera(camera)
        if age is None:
            return True
        return end_time < now - age


@dataclass
class ReasonCount:
    segments: int = 0
    bytes: int = 0


@dataclass
class PinnedSummary:
    by_reason: dict[str, ReasonCount] = field(default_factory=dict)
    used_objects_fallback: bool = False

    def add(self, reason: str, size: int) -> None:
        bucket = self.by_reason.get(reason)
        if bucket is None:
            bucket = ReasonCount()
            self.by_reason[reason] = bucket
        bucket.segments += 1
        bucket.bytes += size

    @property
    def segments(self) -> int:
        return sum(bucket.segments for bucket in self.by_reason.values())

    @property
    def bytes(self) -> int:
        return sum(bucket.bytes for bucket in self.by_reason.values())

    def to_dict(self) -> dict:
        return {
            "segments": self.segments,
            "bytes": self.bytes,
            "by_reason": {
                reason: {
                    "segments": self.by_reason[reason].segments,
                    "bytes": self.by_reason[reason].bytes,
                }
                for reason in REASON_ORDER
                if reason in self.by_reason and self.by_reason[reason].segments > 0
            },
        }


@dataclass(frozen=True)
class WindowIndex:
    ongoing: dict[str, IntervalSet] = field(default_factory=dict)
    retained: dict[str, IntervalSet] = field(default_factory=dict)
    alerts: dict[str, IntervalSet] = field(default_factory=dict)
    detections: dict[str, IntervalSet] = field(default_factory=dict)
    objects_fallback: bool = False


def validate_policy_tables(db: SqliteDatabase, policy: TierPolicy) -> dict[str, bool]:
    """Fail cleanly when requested pinning rules need tables absent from this DB."""
    if not policy.uses_pinning:
        return {}
    tables = available_policy_tables(db)
    if policy.uses_alert_rules and not tables["reviewsegment"]:
        raise PolicyError(
            "database has no reviewsegment table (Frigate 0.14+ is required for "
            "--keep-alerts and --alerts-older-than); refusing to move segments "
            "that may contain alerts"
        )
    if policy.keep_retained:
        if not tables["event"]:
            raise PolicyError(
                "database has no event table; cannot evaluate --keep-retained"
            )
        if "retain_indefinitely" not in table_columns(db, "event"):
            raise PolicyError(
                "event table has no retain_indefinitely column; "
                "cannot evaluate --keep-retained"
            )
    if (
        policy.uses_detection_rules
        and not tables["reviewsegment"]
        and "objects" not in table_columns(db, "recordings")
    ):
        raise PolicyError(
            "database has neither a reviewsegment table nor recordings.objects; "
            "cannot evaluate detection pinning"
        )
    return tables


def _build_camera_sets(
    buckets: dict[str, list[tuple[float, float | None]]], pad: float
) -> dict[str, IntervalSet]:
    return {
        camera: IntervalSet.from_raw(raw, pad) for camera, raw in buckets.items() if raw
    }


def _record_window(
    finished: dict[str, list[tuple[float, float | None]]],
    ongoing: dict[str, list[tuple[float, float | None]]],
    camera: str,
    start_time,
    end_time,
) -> None:
    start = _as_epoch(start_time)
    if end_time is None:
        ongoing.setdefault(camera, []).append((start, None))
    else:
        finished.setdefault(camera, []).append((start, _as_epoch(end_time)))


def load_windows(
    db: SqliteDatabase,
    policy: TierPolicy,
    *,
    cameras: Sequence[str] = (),
    for_previews: bool = False,
) -> WindowIndex:
    """Load and merge all relevant review/event intervals once per run."""
    if not policy.uses_pinning:
        return WindowIndex()

    tables = validate_policy_tables(db, policy)
    ongoing_raw: dict[str, list[tuple[float, float | None]]] = {}
    retained_raw: dict[str, list[tuple[float, float | None]]] = {}
    alerts_raw: dict[str, list[tuple[float, float | None]]] = {}
    detections_raw: dict[str, list[tuple[float, float | None]]] = {}
    objects_fallback = False

    cam_list = list(cameras)
    try:
        if (policy.uses_alert_rules or policy.uses_detection_rules) and tables[
            "reviewsegment"
        ]:
            severities = ["alert"]
            if policy.uses_detection_rules:
                severities.append("detection")
            query = ReviewSegment.select(
                ReviewSegment.camera,
                ReviewSegment.start_time,
                ReviewSegment.end_time,
                ReviewSegment.severity,
            ).where(ReviewSegment.severity.in_(severities))
            if cam_list:
                query = query.where(ReviewSegment.camera.in_(cam_list))
            for row in query.iterator():
                target = alerts_raw if row.severity == "alert" else detections_raw
                _record_window(
                    target, ongoing_raw, row.camera, row.start_time, row.end_time
                )
        elif policy.uses_detection_rules:
            objects_fallback = True
            if for_previews:
                query = Recordings.select(
                    Recordings.camera, Recordings.start_time, Recordings.end_time
                ).where(Recordings.objects > 0)
                if cam_list:
                    query = query.where(Recordings.camera.in_(cam_list))
                for row in query.iterator():
                    _record_window(
                        detections_raw,
                        ongoing_raw,
                        row.camera,
                        row.start_time,
                        row.end_time,
                    )

        if policy.keep_retained:
            query = Event.select(
                Event.camera, Event.start_time, Event.end_time
            ).where(Event.retain_indefinitely == True)  # noqa: E712
            if cam_list:
                query = query.where(Event.camera.in_(cam_list))
            for row in query.iterator():
                _record_window(
                    retained_raw, ongoing_raw, row.camera, row.start_time, row.end_time
                )
    except OperationalError as exc:
        raise _busy(exc) from exc

    pad = policy.pad_seconds
    return WindowIndex(
        ongoing=_build_camera_sets(ongoing_raw, pad),
        retained=_build_camera_sets(retained_raw, pad),
        alerts=_build_camera_sets(alerts_raw, pad),
        detections=_build_camera_sets(detections_raw, pad),
        objects_fallback=objects_fallback,
    )


def _overlaps(
    camera_sets: dict[str, IntervalSet], candidate: Candidate
) -> bool:
    interval_set = camera_sets.get(candidate.camera)
    if interval_set is None:
        return False
    return interval_set.overlaps(candidate.start_time, candidate.end_time)


def _pin_reason(
    candidate: Candidate,
    policy: TierPolicy,
    windows: WindowIndex,
    now: float,
    *,
    for_previews: bool,
) -> str | None:
    if _overlaps(windows.ongoing, candidate):
        return REASON_ONGOING

    if policy.keep_retained and _overlaps(windows.retained, candidate):
        return REASON_RETAINED

    base_age = policy.age_for_camera(candidate.camera) or 0.0

    if (policy.uses_alert_rules or policy.uses_detection_rules) and _overlaps(
        windows.alerts, candidate
    ):
        if policy.keep_alerts or policy.keep_detections:
            return REASON_ALERT
        alert_age = max(
            base_age,
            policy.alerts_older_than or 0.0,
            policy.detections_older_than or 0.0,
        )
        if candidate.end_time >= now - alert_age:
            return REASON_ALERT

    if policy.uses_detection_rules:
        if windows.objects_fallback and not for_previews:
            is_detection = candidate.objects is not None and candidate.objects > 0
        else:
            is_detection = _overlaps(windows.detections, candidate)
        if is_detection:
            if policy.keep_detections:
                return REASON_DETECTION
            det_age = max(base_age, policy.detections_older_than or 0.0)
            if candidate.end_time >= now - det_age:
                return REASON_DETECTION

    return None


def evaluate_policy(
    db: SqliteDatabase,
    candidates: Sequence[Candidate],
    policy: TierPolicy,
    *,
    now: float,
    cameras: Sequence[str] = (),
    for_previews: bool = False,
) -> tuple[list[Candidate], PinnedSummary]:
    """Partition candidates into movable segments and a summary of pinned ones."""
    summary = PinnedSummary()
    if not policy.active:
        return list(candidates), summary

    windows = load_windows(db, policy, cameras=cameras, for_previews=for_previews)
    summary.used_objects_fallback = windows.objects_fallback

    eligible: list[Candidate] = []
    for candidate in candidates:
        if not policy.is_age_eligible(candidate.camera, candidate.end_time, now):
            continue
        if policy.uses_pinning:
            reason = _pin_reason(
                candidate, policy, windows, now, for_previews=for_previews
            )
            if reason is not None:
                summary.add(reason, candidate.size)
                continue
        eligible.append(candidate)
    return eligible, summary
