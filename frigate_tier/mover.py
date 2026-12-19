"""Selecting, copying and re-pointing individual media segments.

One segment is one unit of work and one transaction: copy, verify the bytes that
actually landed, commit the new path, then unlink the source. An interrupted run
leaves the database consistent because nothing is ever deleted before its UPDATE
has committed, and a resumed run simply picks up the rows that are still hot.
"""

from __future__ import annotations

import contextlib
import hashlib
import os
import shutil
import stat
import time
from collections.abc import Callable, Iterable, Iterator, Sequence
from dataclasses import dataclass, field
from pathlib import Path

from peewee import Database, IntegrityError, Model, OperationalError, fn

from .safety import PathMap, as_prefix

CHUNK = 1 << 20
PART_SUFFIX = ".frigate-tier.part"

STATUS_MOVED = "moved"
STATUS_MISSING = "missing"
STATUS_COLLISION = "collision"
STATUS_VERIFY_FAILED = "verify-failed"
STATUS_OUTSIDE_ROOT = "outside-root"
STATUS_ERROR = "error"
STATUS_ALREADY_THERE = "already-there"

FAILURE_STATUSES = frozenset(
    {STATUS_COLLISION, STATUS_VERIFY_FAILED, STATUS_OUTSIDE_ROOT, STATUS_ERROR}
)


class DatabaseBusy(Exception):
    """The Frigate database stayed locked past busy_timeout."""


@dataclass
class Candidate:
    """A database row plus what the filesystem says about the file it points at."""

    row_id: str
    camera: str
    db_path: str
    local_path: Path
    start_time: float
    end_time: float
    size: int
    exists: bool
    segment_size: float | None = None
    objects: int | None = None


@dataclass
class SegmentResult:
    candidate: Candidate
    status: str
    destination: Path | None = None
    new_db_path: str | None = None
    detail: str = ""

    @property
    def failed(self) -> bool:
        return self.status in FAILURE_STATUSES


@dataclass
class RelocationReport:
    results: list[SegmentResult] = field(default_factory=list)
    rows_updated: int = 0
    bytes_moved: int = 0
    pruned_dirs: list[Path] = field(default_factory=list)
    orphaned_sources: list[Path] = field(default_factory=list)

    @property
    def moved(self) -> int:
        return sum(1 for r in self.results if r.status == STATUS_MOVED)

    @property
    def failures(self) -> int:
        return sum(1 for r in self.results if r.failed) + len(self.orphaned_sources)

    @property
    def missing(self) -> int:
        return sum(1 for r in self.results if r.status == STATUS_MISSING)

    def by_status(self, status: str) -> list[SegmentResult]:
        return [r for r in self.results if r.status == status]


def columns(model: type[Model]) -> list:
    """Only the columns this tool reads, so an older Frigate schema still works."""
    wanted = (
        "id",
        "camera",
        "path",
        "start_time",
        "end_time",
        "segment_size",
        "objects",
    )
    return [getattr(model, name) for name in wanted if hasattr(model, name)]


def select_rows(
    model: type[Model],
    db_root: str,
    *,
    before: float | None = None,
    cameras: Sequence[str] = (),
    limit: int | None = None,
) -> Iterator[Model]:
    """Rows whose stored path sits under ``db_root``, oldest first.

    SUBSTR rather than LIKE because camera names contain underscores, which LIKE
    would treat as single-character wildcards.
    """
    prefix = as_prefix(db_root)
    query = model.select(*columns(model)).where(
        fn.SUBSTR(model.path, 1, len(prefix)) == prefix
    )
    if before is not None:
        query = query.where(model.end_time < before)
    if cameras:
        query = query.where(model.camera.in_(list(cameras)))
    query = query.order_by(model.start_time, model.id)
    if limit:
        query = query.limit(limit)
    try:
        yield from query.iterator()
    except OperationalError as exc:
        raise _busy(exc) from exc


def scan(rows: Iterable[Model], path_map: PathMap) -> list[Candidate]:
    """Turn rows into candidates, stat-ing each file exactly once."""
    candidates: list[Candidate] = []
    for row in rows:
        local = path_map.from_db(row.path)
        try:
            size = local.stat().st_size
            exists = True
        except OSError:
            size = 0
            exists = False
        candidates.append(
            Candidate(
                row_id=row.id,
                camera=row.camera,
                db_path=row.path,
                local_path=local,
                start_time=float(row.start_time),
                end_time=float(row.end_time),
                size=size,
                exists=exists,
                segment_size=getattr(row, "segment_size", None),
                objects=getattr(row, "objects", None),
            )
        )
    return candidates


def relocate(
    database: Database,
    model: type[Model],
    candidates: Sequence[Candidate],
    source_root: Path,
    dest_root: Path,
    path_map: PathMap,
    *,
    on_progress: Callable[[int, int], None] | None = None,
    progress_every: int = 500,
    on_copied: Callable[[SegmentResult], None] | None = None,
    prune: bool = True,
    limiter: RateLimiter | None = None,
) -> RelocationReport:
    """Move every candidate from ``source_root`` to ``dest_root``.

    ``on_copied`` runs once the destination file is verified and before the row
    is updated. It is the point at which a run can be interrupted without the
    database ever pointing at a file that is not there.
    """
    report = RelocationReport()
    touched_dirs: set[Path] = set()

    for index, candidate in enumerate(candidates, start=1):
        result = _relocate_one(
            database,
            model,
            candidate,
            source_root,
            dest_root,
            path_map,
            on_copied,
            report,
            limiter,
        )
        report.results.append(result)
        if result.status == STATUS_MOVED:
            touched_dirs.add(candidate.local_path.parent)
        if on_progress and index % progress_every == 0:
            on_progress(index, len(candidates))

    if on_progress and candidates and len(candidates) % progress_every != 0:
        on_progress(len(candidates), len(candidates))

    if prune:
        report.pruned_dirs = prune_empty_dirs(touched_dirs, source_root)
    return report


def _relocate_one(
    database: Database,
    model: type[Model],
    candidate: Candidate,
    source_root: Path,
    dest_root: Path,
    path_map: PathMap,
    on_copied: Callable[[SegmentResult], None] | None,
    report: RelocationReport,
    limiter: RateLimiter | None = None,
) -> SegmentResult:
    source = candidate.local_path
    if not candidate.exists:
        return SegmentResult(
            candidate,
            STATUS_MISSING,
            detail=f"file is gone, row left untouched: {source}",
        )

    try:
        relative = source.relative_to(source_root)
    except ValueError:
        return SegmentResult(
            candidate,
            STATUS_OUTSIDE_ROOT,
            detail=f"{source} is not under {source_root}",
        )

    destination = dest_root / relative
    new_db_path = path_map.to_db(destination)
    if new_db_path == candidate.db_path:
        return SegmentResult(
            candidate,
            STATUS_ALREADY_THERE,
            destination=destination,
            new_db_path=new_db_path,
            detail="database already points at the destination",
        )

    part = destination.with_name(destination.name + PART_SUFFIX)
    created_part = False
    copied_here = False
    try:
        if not _unaliased(source_root, relative) or not _unaliased(
            dest_root, relative.parent
        ):
            return SegmentResult(
                candidate,
                STATUS_OUTSIDE_ROOT,
                destination=destination,
                detail="segment path escapes or aliases its root; source left in place",
            )
        if destination.is_symlink() or source.resolve() == destination.resolve():
            return SegmentResult(
                candidate,
                STATUS_COLLISION,
                destination=destination,
                detail=(
                    "destination aliases a source or uses a symlink; "
                    "source left in place"
                ),
            )
        try:
            round_trips = (
                path_map.from_db(new_db_path).resolve() == destination.resolve()
            )
        except RuntimeError:  # Python <3.13 raises this for a symlink loop.
            round_trips = False
        if not round_trips:
            return SegmentResult(
                candidate,
                STATUS_OUTSIDE_ROOT,
                destination=destination,
                detail="destination mapping does not round-trip; source left in place",
            )
        if not stat.S_ISREG(source.stat().st_mode):
            return SegmentResult(
                candidate,
                STATUS_ERROR,
                detail=f"source is not a regular file: {source}",
            )
        if (info := _lstat_if_present(destination)) is not None:
            if not stat.S_ISREG(info.st_mode) or not _same_bytes(source, destination):
                return SegmentResult(
                    candidate,
                    STATUS_COLLISION,
                    destination=destination,
                    detail=f"{destination} is not an identical regular file",
                )
        else:
            destination.parent.mkdir(parents=True, exist_ok=True)
            if (info := _lstat_if_present(part)) is not None:
                if not _single_link_file(info):
                    return SegmentResult(
                        candidate,
                        STATUS_COLLISION,
                        destination=destination,
                        detail=f"refusing unsafe partial: {part}",
                    )
                part.unlink()
            # Never truncate an existing name, even if it appeared after the check.
            with part.open("xb") as sink:
                created_part = True
                digest = _digest(source, sink, limiter)
                sink.flush()
                os.fsync(sink.fileno())
            landed = _digest(part)
            if landed != digest:
                return SegmentResult(
                    candidate,
                    STATUS_VERIFY_FAILED,
                    destination=destination,
                    detail=(
                        "copy did not match the source after being written to disk "
                        f"({digest.size}/{digest.sha256[:12]} vs "
                        f"{landed.size}/{landed.sha256[:12]}); source left in place"
                    ),
                )
            os.replace(part, destination)
            created_part = False
            copied_here = True
            _fsync_dir(destination.parent)

        result = SegmentResult(
            candidate,
            STATUS_MOVED,
            destination=destination,
            new_db_path=new_db_path,
        )
        if on_copied is not None:
            on_copied(result)

        # A signal can arrive just after COMMIT but before Python records success.
        # From here on, keep the verified copy even if the commit outcome is unclear.
        # A retry can reuse it; deleting it could leave a committed row dangling.
        copied_here = False
        try:
            with database.atomic():
                updated = (
                    model.update(path=new_db_path)
                    .where(
                        (model.id == candidate.row_id)
                        & (model.path == candidate.db_path)
                    )
                    .execute()
                )
        except IntegrityError as exc:
            return SegmentResult(
                candidate,
                STATUS_COLLISION,
                destination=destination,
                detail=f"another row already claims {new_db_path} ({exc})",
            )
        except OperationalError as exc:
            raise _busy(exc) from exc

        if updated != 1:
            return SegmentResult(
                candidate,
                STATUS_ERROR,
                destination=destination,
                detail="row changed underneath us, nothing updated",
            )

        report.rows_updated += updated
        report.bytes_moved += candidate.size

        try:
            source.unlink()
        except OSError as exc:
            report.orphaned_sources.append(source)
            result.detail = f"row updated but the source could not be removed: {exc}"
        return result
    except OSError as exc:
        # A full disk, an unreadable file or a dropped mount should cost one
        # segment, not the rest of the run.
        if copied_here:
            _discard(destination)
        return SegmentResult(
            candidate,
            STATUS_ERROR,
            destination=destination,
            detail=f"{exc}; source left in place",
        )
    except BaseException:
        if copied_here:
            _discard(destination)
        raise
    finally:
        if created_part:
            _discard(part)


def _discard(path: Path) -> None:
    """Remove a file this run created, tolerating a path that was never valid.

    ``missing_ok`` only swallows FileNotFoundError. When the copy failed because
    a parent is a regular file, unlink raises ENOTDIR, and a cleanup handler that
    dies on the error it is cleaning up after takes the whole run down with it.
    """
    with contextlib.suppress(OSError):
        path.unlink(missing_ok=True)


class RateLimiter:
    """Keeps the copy loop under a bytes-per-second ceiling.

    A first tiering run is usually hundreds of gigabytes over the same link the
    cameras are writing to, so the useful knob is the one that stops this tool
    saturating it.
    """

    def __init__(self, bytes_per_second: float) -> None:
        self.bytes_per_second = bytes_per_second
        self._started = time.monotonic()
        self._sent = 0

    def account(self, count: int) -> None:
        if self.bytes_per_second <= 0:
            return
        self._sent += count
        owed = self._sent / self.bytes_per_second - (time.monotonic() - self._started)
        if owed > 0:
            time.sleep(owed)


@dataclass(frozen=True)
class _Fingerprint:
    size: int
    sha256: str


def _digest(
    source: Path, sink=None, limiter: RateLimiter | None = None
) -> _Fingerprint:
    """Size and sha256 of ``source``, copying into ``sink`` on the way through."""
    digest = hashlib.sha256()
    size = 0
    with open(source, "rb") as handle:
        while chunk := handle.read(CHUNK):
            digest.update(chunk)
            size += len(chunk)
            if sink is not None:
                sink.write(chunk)
                if limiter is not None:
                    limiter.account(len(chunk))
    return _Fingerprint(size, digest.hexdigest())


def _lstat_if_present(path: Path) -> os.stat_result | None:
    try:
        return path.lstat()
    except FileNotFoundError:
        return None


def _single_link_file(info: os.stat_result) -> bool:
    return stat.S_ISREG(info.st_mode) and info.st_nlink == 1


def _same_bytes(left: Path, right: Path) -> bool:
    try:
        if left.stat().st_size != right.stat().st_size:
            return False
        return _digest(left) == _digest(right)
    except OSError:
        return False


def _fsync_dir(path: Path) -> None:
    # Directory fsync is a POSIX guarantee; Windows has no equivalent handle.
    try:
        fd = os.open(path, os.O_RDONLY)
    except OSError:
        return
    try:
        os.fsync(fd)
    except OSError:
        pass
    finally:
        os.close(fd)


def prune_empty_dirs(directories: Iterable[Path], root: Path) -> list[Path]:
    """Remove now-empty directories, walking up but never past ``root``."""
    pruned: list[Path] = []
    for directory in sorted(set(directories), key=lambda p: len(p.parts), reverse=True):
        current = directory
        while current != root:
            try:
                current.relative_to(root)
            except ValueError:
                break
            try:
                next(current.iterdir())
                break
            except StopIteration:
                pass
            except OSError:
                break
            try:
                current.rmdir()
            except OSError:
                break
            pruned.append(current)
            current = current.parent
    return pruned


def _disk_usage(path: Path):
    """disk_usage for ``path``, walking up to a parent that already exists."""
    current = path
    while True:
        try:
            return shutil.disk_usage(current)
        except OSError:
            if current.parent == current:
                raise
            current = current.parent


def free_bytes(path: Path) -> int:
    return _disk_usage(path).free


def total_bytes(path: Path) -> int:
    return _disk_usage(path).total


def trim_to_free_target(
    candidates: Sequence[Candidate], available: int, target: int
) -> list[Candidate]:
    """The shortest oldest-first run of candidates that reaches ``target`` free.

    Candidates are already ordered by start_time, so the prefix is the oldest
    footage, which is what a tiering policy wants to shed first.
    """
    if available >= target:
        return []
    needed = target - available
    taken: list[Candidate] = []
    freed = 0
    for candidate in candidates:
        taken.append(candidate)
        freed += candidate.size
        if freed >= needed:
            break
    return taken


def same_filesystem(left: Path, right: Path) -> bool:
    """Whether two roots live on one device, so moving between them frees nothing."""
    try:
        return _existing(left).stat().st_dev == _existing(right).stat().st_dev
    except OSError:
        return False


def _existing(path: Path) -> Path:
    current = path
    while not current.exists() and current.parent != current:
        current = current.parent
    return current


def sweep_stale_parts(
    directories: Iterable[Path], older_than_seconds: float = 3600
) -> list[Path]:
    """Remove leftover .part files from a run that was killed mid-copy.

    Only the directories this run is about to write into, because walking a whole
    cold tier on every pass would cost more than the move. A segment killed
    mid-copy is still hot, so the run that retries it comes back to the same
    directory.

    The age guard avoids sweeping recent leftovers unrelated to the segment
    about to be retried. Writer exclusion is handled by the database sidecar.
    """
    removed: list[Path] = []
    cutoff = time.time() - older_than_seconds
    for directory in sorted(set(directories)):
        try:
            parts = sorted(directory.glob(f"*{PART_SUFFIX}"))
        except OSError:
            continue
        for part in parts:
            try:
                info = part.lstat()
                if _single_link_file(info) and info.st_mtime < cutoff:
                    part.unlink()
                    removed.append(part)
            except OSError:
                continue
    return removed


def destination_dirs(
    candidates: Sequence[Candidate], source_root: Path, dest_root: Path
) -> set[Path]:
    """Where this run will write, without doing any work yet."""
    dirs: set[Path] = set()
    for candidate in candidates:
        if not candidate.exists:
            continue
        try:
            relative = candidate.local_path.relative_to(source_root)
        except ValueError:
            continue
        if _unaliased(source_root, relative) and _unaliased(dest_root, relative.parent):
            dirs.add((dest_root / relative).parent)
    return dirs


def _unaliased(root: Path, relative: Path) -> bool:
    """Allow an aliased mount root, but no aliases within its segment tree."""
    if ".." in relative.parts:
        return False
    try:
        return (root / relative).resolve() == root.resolve() / relative
    except (OSError, RuntimeError):
        return False


def _busy(exc: OperationalError) -> Exception:
    if "locked" in str(exc).lower() or "busy" in str(exc).lower():
        return DatabaseBusy(
            "the Frigate database stayed locked for longer than busy_timeout "
            "(15s). Frigate is probably mid-write; try again, or run with a "
            "smaller --limit."
        )
    return exc
