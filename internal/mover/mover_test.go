package mover

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/safety"
)

type testTree struct {
	root   string
	dbPath string
	hot    string
	cold   string
	src    string
}

func makeMoverTree(t *testing.T) testTree {
	t.Helper()
	root := t.TempDir()
	dbPath := filepath.Join(root, "config", "frigate.db")
	hot := filepath.Join(root, "hot")
	cold := filepath.Join(root, "cold")
	src := filepath.Join(hot, "2023-11-14", "22", "driveway", "13.20.mp4")
	for _, d := range []string{filepath.Dir(dbPath), filepath.Dir(src), cold} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(src, []byte(strings.Repeat("video", 1024)), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_, err = raw.Exec(`
		PRAGMA journal_mode=WAL;
		CREATE TABLE recordings (id TEXT PRIMARY KEY, camera TEXT, path TEXT UNIQUE, start_time REAL, end_time REAL, duration REAL, segment_size REAL, objects INTEGER);
		CREATE TABLE previews (id TEXT PRIMARY KEY, camera TEXT, path TEXT UNIQUE, start_time REAL, end_time REAL, duration REAL);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec("INSERT INTO recordings VALUES ('r1', 'driveway', ?, 1700000000, 1700000010, 10.0, 0.0, 0)", src)
	if err != nil {
		t.Fatal(err)
	}
	return testTree{root: root, dbPath: dbPath, hot: hot, cold: cold, src: src}
}

func TestHardlinkedPartialNotSweptOrTruncated(t *testing.T) {
	tt := makeMoverTree(t)
	orig, _ := os.ReadFile(tt.src)
	rel, _ := safety.RelativeTo(tt.src, tt.hot)
	part := filepath.Join(tt.cold, rel) + PartSuffix
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(tt.src, part); err != nil {
		t.Skipf("hardlinks unavailable: %v", err)
	}
	if removed := SweepStaleParts([]string{filepath.Dir(part)}, 0); len(removed) != 0 {
		t.Fatalf("expected hardlinked partial untouched, removed %v", removed)
	}

	d, err := db.Open(tt.dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, err := SelectRows(d, "recordings", tt.hot, SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cands, err := Scan(rows, safety.PathMap{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := Relocate(d, "recordings", cands, tt.hot, tt.cold, safety.PathMap{}, RelocateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Failures() != 1 || report.RowsUpdated != 0 {
		t.Fatalf("expected 1 failure and 0 updates, got %d / %d", report.Failures(), report.RowsUpdated)
	}
	got, _ := os.ReadFile(tt.src)
	if string(got) != string(orig) {
		t.Fatal("source bytes changed")
	}
}

func TestShadowedMappingRefusesUpdate(t *testing.T) {
	tt := makeMoverTree(t)
	d, err := db.Open(tt.dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	pm, err := safety.ParsePathMap([]string{
		tt.cold + "=/media/archive",
		filepath.Join(tt.root, "other") + "=/media/archive/2023-11-14",
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := SelectRows(d, "recordings", tt.hot, SelectOptions{})
	cands, err := Scan(rows, safety.PathMap{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := Relocate(d, "recordings", cands, tt.hot, tt.cold, pm, RelocateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Failures() != 1 || !strings.Contains(report.Results[0].Detail, "does not round-trip") {
		t.Fatalf("unexpected report: %+v", report.Results)
	}
}

func TestSweepStalePartsAndRateLimiter(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "a.mp4"+PartSuffix)
	fresh := filepath.Join(dir, "b.mp4"+PartSuffix)
	_ = os.WriteFile(old, []byte("old"), 0o644)
	_ = os.WriteFile(fresh, []byte("fresh"), 0o644)
	past := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(old, past, past)

	removed := SweepStaleParts([]string{dir}, time.Hour)
	if !slices.Equal(removed, []string{old}) {
		t.Fatalf("removed = %v, want [%s]", removed, old)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("fresh part was removed")
	}

	rl := NewRateLimiter(0)
	start := time.Now()
	rl.Account(1 << 20)
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("zero rate limit slept")
	}
}

func TestMoveReusesIdenticalAndPrunesEmptyDirs(t *testing.T) {
	tt := makeMoverTree(t)
	d, err := db.Open(tt.dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, _ := SelectRows(d, "recordings", tt.hot, SelectOptions{})
	pm, _ := safety.ParsePathMap([]string{tt.cold + "=/media/archive/recordings"})
	cands, err := Scan(rows, pm)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Relocate(d, "recordings", cands, tt.hot, tt.cold, pm, RelocateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Moved() != 1 || report.RowsUpdated != 1 || report.Failures() != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.PrunedDirs) != 3 {
		t.Fatalf("expected 3 pruned dirs (driveway, 22, 2023-11-14), got %v", report.PrunedDirs)
	}
	if _, err := os.Stat(tt.hot); err != nil {
		t.Fatal("hot root itself must not be pruned")
	}
}

func TestMoveAccountsActualCopiedBytes(t *testing.T) {
	tt := makeMoverTree(t)
	d, err := db.Open(tt.dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, err := SelectRows(d, "recordings", tt.hot, SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cands, err := Scan(rows, safety.PathMap{})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(tt.src)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a stale pre-copy stat size to confirm BytesMoved reflects bytes copied.
	cands[0].Size = info.Size() - 123
	pm, _ := safety.ParsePathMap([]string{tt.cold + "=/media/archive/recordings"})
	report, err := Relocate(d, "recordings", cands, tt.hot, tt.cold, pm, RelocateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Moved() != 1 || report.BytesMoved != info.Size() {
		t.Fatalf("got moved=%d bytes=%d, want bytes=%d", report.Moved(), report.BytesMoved, info.Size())
	}
}

func TestRelocateContextCancellationStopsBetweenSegments(t *testing.T) {
	tt := makeMoverTree(t)
	src2 := filepath.Join(filepath.Dir(tt.src), "13.30.mp4")
	src3 := filepath.Join(filepath.Dir(tt.src), "13.40.mp4")
	for _, p := range []string{src2, src3} {
		if err := os.WriteFile(p, []byte(strings.Repeat("clip", 512)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := sql.Open("sqlite", tt.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec("INSERT INTO recordings VALUES ('r2', 'driveway', ?, 1700000010, 1700000020, 10.0, 0.0, 0)", src2)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	_, err = raw.Exec("INSERT INTO recordings VALUES ('r3', 'driveway', ?, 1700000020, 1700000030, 10.0, 0.0, 0)", src3)
	_ = raw.Close()
	if err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(tt.dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, err := SelectRows(d, "recordings", tt.hot, SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pm, _ := safety.ParsePathMap([]string{tt.cold + "=/media/archive/recordings"})
	cands, err := Scan(rows, pm)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var progressCalls [][2]int
	rep, err := Relocate(d, "recordings", cands, tt.hot, tt.cold, pm, RelocateOptions{
		Context:       ctx,
		ProgressEvery: 1,
		OnProgress: func(done, total int) {
			progressCalls = append(progressCalls, [2]int{done, total})
			if done == 1 {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Interrupted || rep.Moved() != 1 || rep.RowsUpdated != 1 || rep.Failures() != 0 {
		t.Fatalf("unexpected report: interrupted=%v moved=%d rows=%d failures=%d", rep.Interrupted, rep.Moved(), rep.RowsUpdated, rep.Failures())
	}
	if len(progressCalls) != 1 || progressCalls[0] != [2]int{1, 3} {
		t.Fatalf("unexpected progress calls: %v", progressCalls)
	}
	if _, err := os.Stat(src2); err != nil {
		t.Fatalf("second segment should remain on hot tier: %v", err)
	}
	if _, err := os.Stat(src3); err != nil {
		t.Fatalf("third segment should remain on hot tier: %v", err)
	}

	// Pre-canceled context moves zero segments.
	preCanceled, stop := context.WithCancel(context.Background())
	stop()
	rep2, err := Relocate(d, "recordings", cands[1:], tt.hot, tt.cold, pm, RelocateOptions{Context: preCanceled})
	if err != nil {
		t.Fatal(err)
	}
	if !rep2.Interrupted || rep2.Moved() != 0 || rep2.RowsUpdated != 0 {
		t.Fatalf("expected immediate stop, got %+v", rep2)
	}
}

func TestScanPropagatesPermissionError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "seg.mp4")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Skipf("chmod unavailable: %v", err)
	}
	defer os.Chmod(dir, 0o755)
	if _, err := os.Stat(file); err == nil {
		t.Skip("filesystem ignores chmod 0000 (Windows or privileged user)")
	}
	_, err := Scan([]Row{{ID: "r1", Camera: "cam", Path: file}}, safety.PathMap{})
	if err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected permission error, got %v", err)
	}
}
