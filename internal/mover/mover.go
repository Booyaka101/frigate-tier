package mover

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/platform"
	"github.com/Booyaka101/frigate-tier/internal/safety"
)

const (
	ChunkSize  = 1 << 20
	PartSuffix = ".frigate-tier.part"

	StatusMoved        = "moved"
	StatusMissing      = "missing"
	StatusCollision    = "collision"
	StatusVerifyFailed = "verify-failed"
	StatusOutsideRoot  = "outside-root"
	StatusError        = "error"
	StatusAlreadyThere = "already-there"
)

// Row mirrors only the subset of columns frigate-tier reads from recordings/previews.
type Row struct {
	ID          string
	Camera      string
	Path        string
	StartTime   float64
	EndTime     float64
	HasSegSize  bool
	SegmentSize float64
	HasObjects  bool
	Objects     int64
}

// Candidate pairs a database row with the filesystem stat for the file it references.
type Candidate struct {
	RowID       string
	Camera      string
	DBPath      string
	LocalPath   string
	StartTime   float64
	EndTime     float64
	Size        int64
	Exists      bool
	HasSegSize  bool
	SegmentSize float64
	HasObjects  bool
	Objects     int64
}

// SegmentResult records the outcome of relocating one segment.
type SegmentResult struct {
	Candidate   Candidate
	Status      string
	Destination string
	NewDBPath   string
	HasDest     bool
	HasNewDB    bool
	Detail      string
}

// Failed reports whether the segment ended in an error status.
func (r SegmentResult) Failed() bool {
	switch r.Status {
	case StatusCollision, StatusVerifyFailed, StatusOutsideRoot, StatusError:
		return true
	default:
		return false
	}
}

// RelocationReport summarizes one relocation pass.
type RelocationReport struct {
	Results         []SegmentResult
	RowsUpdated     int
	BytesMoved      int64
	PrunedDirs      []string
	OrphanedSources []string
	Interrupted     bool
}

func (r *RelocationReport) countMatching(keep func(SegmentResult) bool) int {
	n := 0
	for _, res := range r.Results {
		if keep(res) {
			n++
		}
	}
	return n
}

func (r *RelocationReport) countStatus(status string) int {
	return r.countMatching(func(res SegmentResult) bool { return res.Status == status })
}

// Moved counts segments relocated successfully.
func (r *RelocationReport) Moved() int {
	return r.countStatus(StatusMoved)
}

// Failures counts failed segments plus sources that could not be unlinked after commit.
func (r *RelocationReport) Failures() int {
	return len(r.OrphanedSources) + r.countMatching(SegmentResult.Failed)
}

// Missing counts rows whose source file was already absent.
func (r *RelocationReport) Missing() int {
	return r.countStatus(StatusMissing)
}

// RateLimiter caps copy throughput in bytes per second.
type RateLimiter struct {
	BytesPerSecond float64
	started        time.Time
	sent           int64
}

// NewRateLimiter creates a rate limiter anchored at the current monotonic instant.
func NewRateLimiter(bytesPerSecond float64) *RateLimiter {
	return &RateLimiter{BytesPerSecond: bytesPerSecond, started: time.Now()}
}

// Account sleeps when cumulative bytes sent outpace the configured ceiling.
func (l *RateLimiter) Account(count int64) {
	if l == nil || l.BytesPerSecond <= 0 {
		return
	}
	l.sent += count
	owed := float64(l.sent)/l.BytesPerSecond - time.Since(l.started).Seconds()
	if owed > 0 {
		time.Sleep(time.Duration(owed * float64(time.Second)))
	}
}

type fingerprint struct {
	size   int64
	sha256 string
}

// SelectOptions filters rows selected from a media table.
type SelectOptions struct {
	Before   *float64
	Cameras  []string
	Limit    int
	HasLimit bool
}

// SelectRows returns rows whose stored path sits under dbRoot, oldest first.
// SUBSTR is used instead of LIKE because camera names contain underscores.
func SelectRows(database *db.DB, table, dbRoot string, opts SelectOptions) ([]Row, error) {
	cols, err := database.TableColumns(table)
	if err != nil {
		return nil, err
	}
	hasSegSize := table == "recordings" && cols["segment_size"]
	hasObjects := table == "recordings" && cols["objects"]

	selectCols := []string{"id", "camera", "path", "start_time", "end_time"}
	if hasSegSize {
		selectCols = append(selectCols, "segment_size")
	}
	if hasObjects {
		selectCols = append(selectCols, "objects")
	}

	prefix := safety.AsPrefix(dbRoot)
	query := fmt.Sprintf(
		"SELECT %s FROM %s WHERE SUBSTR(path, 1, ?) = ?",
		strings.Join(selectCols, ", "),
		table,
	)
	args := []any{utf8.RuneCountInString(prefix), prefix}

	if opts.Before != nil {
		query += " AND end_time < ?"
		args = append(args, *opts.Before)
	}
	if len(opts.Cameras) > 0 {
		placeholders := make([]string, len(opts.Cameras))
		for i, cam := range opts.Cameras {
			placeholders[i] = "?"
			args = append(args, cam)
		}
		query += fmt.Sprintf(" AND camera IN (%s)", strings.Join(placeholders, ", "))
	}
	query += " ORDER BY start_time, id"
	if opts.HasLimit && opts.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, opts.Limit)
	}

	rows, err := database.SQL.Query(query, args...)
	if err != nil {
		return nil, db.WrapBusy(err)
	}
	defer rows.Close()

	var out []Row
	for rows.Next() {
		var r Row
		var rawStart, rawEnd any
		dest := []any{&r.ID, &r.Camera, &r.Path, &rawStart, &rawEnd}
		var segSize sql.NullFloat64
		var objects sql.NullInt64
		if hasSegSize {
			dest = append(dest, &segSize)
		}
		if hasObjects {
			dest = append(dest, &objects)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		start, ok, err := db.AsEpoch(rawStart)
		if err != nil || !ok {
			return nil, fmt.Errorf("row %s has invalid start_time: %v", r.ID, rawStart)
		}
		end, ok, err := db.AsEpoch(rawEnd)
		if err != nil || !ok {
			return nil, fmt.Errorf("row %s has invalid end_time: %v", r.ID, rawEnd)
		}
		r.StartTime = start
		r.EndTime = end
		if hasSegSize && segSize.Valid {
			r.HasSegSize = true
			r.SegmentSize = segSize.Float64
		}
		if hasObjects && objects.Valid {
			r.HasObjects = true
			r.Objects = objects.Int64
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, db.WrapBusy(err)
	}
	return out, nil
}

// Scan stats each row's local path once and returns Candidates in input order.
// Permission errors are returned instead of being misclassified as missing files.
func Scan(rows []Row, pathMap safety.PathMap) ([]Candidate, error) {
	candidates := make([]Candidate, 0, len(rows))
	for _, row := range rows {
		local := pathMap.FromDB(row.Path)
		info, err := os.Stat(local)
		cand := Candidate{
			RowID:       row.ID,
			Camera:      row.Camera,
			DBPath:      row.Path,
			LocalPath:   local,
			StartTime:   row.StartTime,
			EndTime:     row.EndTime,
			HasSegSize:  row.HasSegSize,
			SegmentSize: row.SegmentSize,
			HasObjects:  row.HasObjects,
			Objects:     row.Objects,
		}
		if err == nil {
			cand.Size = info.Size()
			cand.Exists = true
		} else if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("cannot inspect %s: %w", local, err)
		}
		candidates = append(candidates, cand)
	}
	return candidates, nil
}

// RelocateOptions configures a relocation pass.
type RelocateOptions struct {
	Context       context.Context
	OnProgress    func(done, total int)
	ProgressEvery int
	OnCopied      func(SegmentResult)
	DisablePrune  bool
	Limiter       *RateLimiter
}

// Relocate moves every candidate from sourceRoot to destRoot using one SQLite transaction per segment.
// If opts.Context is canceled, relocation stops cleanly before the next segment boundary.
func Relocate(
	database *db.DB,
	table string,
	candidates []Candidate,
	sourceRoot, destRoot string,
	pathMap safety.PathMap,
	opts RelocateOptions,
) (*RelocationReport, error) {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	report := &RelocationReport{
		Results:         make([]SegmentResult, 0, len(candidates)),
		PrunedDirs:      []string{},
		OrphanedSources: []string{},
	}
	touched := make(map[string]struct{})
	progressEvery := opts.ProgressEvery
	if progressEvery < 1 {
		progressEvery = 1
	}

	for i, cand := range candidates {
		if ctx.Err() != nil {
			report.Interrupted = true
			break
		}
		index := i + 1
		res, err := relocateOne(database, table, cand, sourceRoot, destRoot, pathMap, opts.OnCopied, report, opts.Limiter)
		if err != nil {
			return report, err
		}
		report.Results = append(report.Results, res)
		if res.Status == StatusMoved {
			touched[filepath.Dir(cand.LocalPath)] = struct{}{}
		}
		if opts.OnProgress != nil && index%progressEvery == 0 {
			opts.OnProgress(index, len(candidates))
		}
	}
	if !report.Interrupted && opts.OnProgress != nil && len(candidates) > 0 && len(candidates)%progressEvery != 0 {
		opts.OnProgress(len(candidates), len(candidates))
	}
	if !opts.DisablePrune {
		report.PrunedDirs = PruneEmptyDirs(keysOf(touched), sourceRoot)
	}
	return report, nil
}

func relocateOne(
	database *db.DB,
	table string,
	cand Candidate,
	sourceRoot, destRoot string,
	pathMap safety.PathMap,
	onCopied func(SegmentResult),
	report *RelocationReport,
	limiter *RateLimiter,
) (SegmentResult, error) {
	source := cand.LocalPath
	if !cand.Exists {
		return SegmentResult{
			Candidate: cand,
			Status:    StatusMissing,
			Detail:    fmt.Sprintf("file is gone, row left untouched: %s", source),
		}, nil
	}
	rel, ok := safety.RelativeTo(source, sourceRoot)
	if !ok {
		return SegmentResult{
			Candidate: cand,
			Status:    StatusOutsideRoot,
			Detail:    fmt.Sprintf("%s is not under %s", source, sourceRoot),
		}, nil
	}
	dest := filepath.Join(destRoot, rel)
	newDBPath := pathMap.ToDB(dest)
	if newDBPath == cand.DBPath {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusAlreadyThere,
			Destination: dest,
			HasDest:     true,
			NewDBPath:   newDBPath,
			HasNewDB:    true,
			Detail:      "database already points at the destination",
		}, nil
	}

	part := dest + PartSuffix
	createdPart := false
	copiedHere := false
	defer func() {
		if createdPart {
			_ = os.Remove(part)
		}
		if copiedHere {
			_ = os.Remove(dest)
		}
	}()

	if !Unaliased(sourceRoot, rel) || !Unaliased(destRoot, filepath.Dir(rel)) {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusOutsideRoot,
			Destination: dest,
			HasDest:     true,
			Detail:      "segment path escapes or aliases its root; source left in place",
		}, nil
	}
	if isSymlink(dest) || safety.ResolveBestEffort(source) == safety.ResolveBestEffort(dest) {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusCollision,
			Destination: dest,
			HasDest:     true,
			Detail:      "destination aliases a source or uses a symlink; source left in place",
		}, nil
	}
	roundTripTarget, rtErr := filepath.EvalSymlinks(pathMap.FromDB(newDBPath))
	destResolved, destErr := filepath.EvalSymlinks(dest)
	roundTrips := false
	if rtErr == nil && destErr == nil {
		roundTrips = filepath.Clean(roundTripTarget) == filepath.Clean(destResolved)
	} else {
		roundTrips = safety.ResolveBestEffort(pathMap.FromDB(newDBPath)) == safety.ResolveBestEffort(dest)
	}
	if !roundTrips {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusOutsideRoot,
			Destination: dest,
			HasDest:     true,
			Detail:      "destination mapping does not round-trip; source left in place",
		}, nil
	}

	srcInfo, err := os.Stat(source)
	if err != nil {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      fmt.Sprintf("%s; source left in place", err),
		}, nil
	}
	if !srcInfo.Mode().IsRegular() {
		return SegmentResult{
			Candidate: cand,
			Status:    StatusError,
			Detail:    fmt.Sprintf("source is not a regular file: %s", source),
		}, nil
	}

	copiedSize := cand.Size
	if destInfo, err := lstatIfPresent(dest); err != nil {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      fmt.Sprintf("%s; source left in place", err),
		}, nil
	} else if destInfo != nil {
		if !destInfo.Mode().IsRegular() || !sameBytes(source, dest) {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusCollision,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s is not an identical regular file", dest),
			}, nil
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusError,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s; source left in place", err),
			}, nil
		}
		if partInfo, err := lstatIfPresent(part); err != nil {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusError,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s; source left in place", err),
			}, nil
		} else if partInfo != nil {
			if !platform.SingleLinkFile(part, partInfo) {
				return SegmentResult{
					Candidate:   cand,
					Status:      StatusCollision,
					Destination: dest,
					HasDest:     true,
					Detail:      fmt.Sprintf("refusing unsafe partial: %s", part),
				}, nil
			}
			if err := os.Remove(part); err != nil {
				return SegmentResult{
					Candidate:   cand,
					Status:      StatusError,
					Destination: dest,
					HasDest:     true,
					Detail:      fmt.Sprintf("%s; source left in place", err),
				}, nil
			}
		}

		// O_EXCL guarantees we never truncate a file that appeared after the check.
		sink, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if err != nil {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusError,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s; source left in place", err),
			}, nil
		}
		createdPart = true
		srcFP, copyErr := digestFile(source, sink, limiter)
		var syncErr error
		if copyErr == nil {
			syncErr = sink.Sync()
		}
		closeErr := sink.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil {
			firstErr := copyErr
			if firstErr == nil {
				firstErr = syncErr
			}
			if firstErr == nil {
				firstErr = closeErr
			}
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusError,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s; source left in place", firstErr),
			}, nil
		}

		landedFP, err := digestFile(part, nil, nil)
		if err != nil {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusError,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s; source left in place", err),
			}, nil
		}
		if landedFP != srcFP {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusVerifyFailed,
				Destination: dest,
				HasDest:     true,
				Detail: fmt.Sprintf(
					"copy did not match the source after being written to disk (%d/%s vs %d/%s); source left in place",
					srcFP.size, srcFP.sha256[:12], landedFP.size, landedFP.sha256[:12],
				),
			}, nil
		}
		if err := os.Rename(part, dest); err != nil {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusError,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("%s; source left in place", err),
			}, nil
		}
		createdPart = false
		copiedHere = true
		copiedSize = srcFP.size
		platform.FsyncDir(filepath.Dir(dest))
	}

	result := SegmentResult{
		Candidate:   cand,
		Status:      StatusMoved,
		Destination: dest,
		HasDest:     true,
		NewDBPath:   newDBPath,
		HasNewDB:    true,
	}
	if onCopied != nil {
		onCopied(result)
	}

	// Keep the verified copy from here onward even if commit outcome is uncertain.
	// Deleting it could leave a committed row pointing at a missing file.
	copiedHere = false
	tx, err := database.SQL.Begin()
	if err != nil {
		if db.IsBusy(err) {
			return result, db.WrapBusy(err)
		}
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      fmt.Sprintf("%s; source left in place", err),
		}, nil
	}
	execRes, err := tx.Exec(
		fmt.Sprintf("UPDATE %s SET path = ? WHERE id = ? AND path = ?", table),
		newDBPath, cand.RowID, cand.DBPath,
	)
	if err != nil {
		_ = tx.Rollback()
		if isConstraintError(err) {
			return SegmentResult{
				Candidate:   cand,
				Status:      StatusCollision,
				Destination: dest,
				HasDest:     true,
				Detail:      fmt.Sprintf("another row already claims %s (%s)", newDBPath, err),
			}, nil
		}
		if db.IsBusy(err) {
			return result, db.WrapBusy(err)
		}
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      fmt.Sprintf("%s; source left in place", err),
		}, nil
	}
	updated, err := execRes.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      fmt.Sprintf("%s; source left in place", err),
		}, nil
	}
	if err := tx.Commit(); err != nil {
		if db.IsBusy(err) {
			return result, db.WrapBusy(err)
		}
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      fmt.Sprintf("%s; source left in place", err),
		}, nil
	}
	if updated != 1 {
		return SegmentResult{
			Candidate:   cand,
			Status:      StatusError,
			Destination: dest,
			HasDest:     true,
			Detail:      "row changed underneath us, nothing updated",
		}, nil
	}

	report.RowsUpdated += int(updated)
	report.BytesMoved += copiedSize

	if err := os.Remove(source); err != nil {
		report.OrphanedSources = append(report.OrphanedSources, source)
		result.Detail = fmt.Sprintf("row updated but the source could not be removed: %s", err)
	}
	return result, nil
}

func isConstraintError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "constraint")
}

func digestFile(src string, sink io.Writer, limiter *RateLimiter) (fingerprint, error) {
	f, err := os.Open(src)
	if err != nil {
		return fingerprint{}, err
	}
	defer f.Close()

	hasher := sha256.New()
	buf := make([]byte, ChunkSize)
	var size int64
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = hasher.Write(chunk)
			size += int64(n)
			if sink != nil {
				if _, werr := sink.Write(chunk); werr != nil {
					return fingerprint{}, werr
				}
				limiter.Account(int64(n))
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fingerprint{}, readErr
		}
	}
	return fingerprint{size: size, sha256: hex.EncodeToString(hasher.Sum(nil))}, nil
}

func lstatIfPresent(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func sameBytes(left, right string) bool {
	li, err := os.Stat(left)
	if err != nil {
		return false
	}
	ri, err := os.Stat(right)
	if err != nil {
		return false
	}
	if li.Size() != ri.Size() {
		return false
	}
	lfp, err := digestFile(left, nil, nil)
	if err != nil {
		return false
	}
	rfp, err := digestFile(right, nil, nil)
	if err != nil {
		return false
	}
	return lfp == rfp
}

// PruneEmptyDirs removes empty directories walking upward without crossing root.
func PruneEmptyDirs(directories []string, root string) []string {
	pruned := []string{}
	rootClean := filepath.Clean(root)
	seen := make(map[string]struct{}, len(directories))
	ordered := make([]string, 0, len(directories))
	for _, d := range directories {
		c := filepath.Clean(d)
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			ordered = append(ordered, c)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return pathDepth(ordered[i]) > pathDepth(ordered[j])
	})
	for _, dir := range ordered {
		cur := dir
		for cur != rootClean {
			if !safety.IsWithin(cur, rootClean) {
				break
			}
			entries, err := os.ReadDir(cur)
			if err != nil || len(entries) > 0 {
				break
			}
			if err := os.Remove(cur); err != nil {
				break
			}
			pruned = append(pruned, cur)
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return pruned
}

func pathDepth(p string) int {
	return len(strings.Split(filepath.ToSlash(filepath.Clean(p)), "/"))
}

// FreeBytes returns available space in bytes on the filesystem containing path.
func FreeBytes(path string) (uint64, error) {
	usage, err := platform.StatFS(path)
	return usage.Free, err
}

// TotalBytes returns total capacity in bytes on the filesystem containing path.
func TotalBytes(path string) (uint64, error) {
	usage, err := platform.StatFS(path)
	return usage.Total, err
}

// SameFilesystem reports whether left and right reside on the same filesystem device.
func SameFilesystem(left, right string) bool {
	return platform.SameFilesystem(left, right)
}

// TrimToFreeTarget selects the shortest oldest-first prefix that reaches target free bytes.
func TrimToFreeTarget(candidates []Candidate, available, target uint64) []Candidate {
	if available >= target {
		return []Candidate{}
	}
	needed := target - available
	var taken []Candidate
	var freed uint64
	for _, c := range candidates {
		taken = append(taken, c)
		if c.Size > 0 {
			freed += uint64(c.Size)
		}
		if freed >= needed {
			break
		}
	}
	return taken
}

// SweepStaleParts deletes single-link regular .frigate-tier.part files older than olderThan in dirs.
func SweepStaleParts(directories []string, olderThan time.Duration) []string {
	removed := []string{}
	cutoff := time.Now().Add(-olderThan)
	seen := make(map[string]struct{}, len(directories))
	var ordered []string
	for _, d := range directories {
		c := filepath.Clean(d)
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			ordered = append(ordered, c)
		}
	}
	sort.Strings(ordered)
	for _, dir := range ordered {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), PartSuffix) {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			full := filepath.Join(dir, name)
			info, err := os.Lstat(full)
			if err != nil {
				continue
			}
			if platform.SingleLinkFile(full, info) && info.ModTime().Before(cutoff) {
				if err := os.Remove(full); err == nil {
					removed = append(removed, full)
				}
			}
		}
	}
	return removed
}

// DestinationDirs returns destination directories for existing, unaliased candidates.
func DestinationDirs(candidates []Candidate, sourceRoot, destRoot string) []string {
	dirs := make(map[string]struct{})
	for _, c := range candidates {
		if !c.Exists {
			continue
		}
		rel, ok := safety.RelativeTo(c.LocalPath, sourceRoot)
		if !ok {
			continue
		}
		if Unaliased(sourceRoot, rel) && Unaliased(destRoot, filepath.Dir(rel)) {
			dirs[filepath.Dir(filepath.Join(destRoot, rel))] = struct{}{}
		}
	}
	return keysOf(dirs)
}

// Unaliased allows an aliased mount root while rejecting symlinks or ".." within its tree.
func Unaliased(root, relative string) bool {
	for _, part := range strings.Split(filepath.ToSlash(relative), "/") {
		if part == ".." {
			return false
		}
	}
	joined := filepath.Join(root, relative)
	resolvedRoot := safety.ResolveBestEffort(root)
	expected := filepath.Clean(filepath.Join(resolvedRoot, relative))
	actual := safety.ResolveBestEffort(joined)
	return actual == expected
}

func keysOf(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
