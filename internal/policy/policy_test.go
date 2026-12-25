package policy

import (
	"database/sql"
	"math"
	"path/filepath"
	"testing"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/mover"
)

func TestMergeIntervalsAndOverlap(t *testing.T) {
	if got := MergeIntervals(nil); len(got) != 0 {
		t.Fatalf("expected empty, got %v", got)
	}
	merged := MergeIntervals([]Interval{{10, 20}, {5, 10}, {25, 30}, {28, 40}})
	if len(merged) != 2 || merged[0] != (Interval{5, 20}) || merged[1] != (Interval{25, 40}) {
		t.Fatalf("unexpected merged: %v", merged)
	}
	set := NewIntervalSet([]rawWindow{{start: 100, end: 110, hasEnd: true}}, 10)
	if !set.Overlaps(80, 90) || !set.Overlaps(120, 130) || set.Overlaps(80, 89.9) || set.Overlaps(120.1, 130) {
		t.Fatal("padding overlap boundary mismatch")
	}
	ongoing := NewIntervalSet([]rawWindow{{start: 500, hasEnd: false}}, 10)
	if !ongoing.Overlaps(490, 490) || !ongoing.Overlaps(1e9, 1e9+10) || ongoing.Overlaps(400, 489) {
		t.Fatal("ongoing overlap mismatch")
	}
}

func makePolicyTestDB(t *testing.T, withReview, withEvent, withObjects bool) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "frigate.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	objCol := ""
	if withObjects {
		objCol = ", objects INTEGER"
	}
	stmts := []string{
		"CREATE TABLE recordings (id TEXT PRIMARY KEY, camera TEXT, path TEXT UNIQUE, start_time REAL, end_time REAL, duration REAL, segment_size REAL" + objCol + ")",
		"CREATE TABLE previews (id TEXT PRIMARY KEY, camera TEXT, path TEXT UNIQUE, start_time REAL, end_time REAL, duration REAL)",
	}
	if withReview {
		stmts = append(stmts, "CREATE TABLE reviewsegment (id TEXT PRIMARY KEY, camera TEXT, start_time REAL, end_time REAL, severity TEXT, has_been_reviewed INTEGER)")
	}
	if withEvent {
		stmts = append(stmts, "CREATE TABLE event (id TEXT PRIMARY KEY, camera TEXT, start_time REAL, end_time REAL, has_clip INTEGER, retain_indefinitely INTEGER)")
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

func TestEvaluatePolicyAndFallback(t *testing.T) {
	now := 1_750_000_000.0
	base := now - 20*86400

	dbPath := makePolicyTestDB(t, true, true, true)
	raw, _ := sql.Open("sqlite", dbPath)
	_, _ = raw.Exec("INSERT INTO reviewsegment VALUES ('rv1', 'driveway', ?, ?, 'alert', 0)", base+10, base+20)
	_, _ = raw.Exec("INSERT INTO reviewsegment VALUES ('rv2', 'driveway', ?, ?, 'detection', 0)", base+100, base+110)
	_, _ = raw.Exec("INSERT INTO reviewsegment VALUES ('rv3', 'driveway', ?, NULL, 'alert', 0)", base+1000)
	_, _ = raw.Exec("INSERT INTO event VALUES ('ev1', 'front_door', ?, ?, 1, 1)", base+50, base+60)
	_ = raw.Close()

	database, err := db.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cands := []mover.Candidate{
		{RowID: "plain", Camera: "driveway", StartTime: base + 500, EndTime: base + 510, Size: 100},
		{RowID: "alert", Camera: "driveway", StartTime: base + 12, EndTime: base + 18, Size: 200},
		{RowID: "det", Camera: "driveway", StartTime: base + 102, EndTime: base + 108, Size: 300},
		{RowID: "ongoing", Camera: "driveway", StartTime: base + 1005, EndTime: base + 1015, Size: 400},
		{RowID: "retained", Camera: "front_door", StartTime: base + 52, EndTime: base + 58, Size: 500},
	}
	older := 3 * 86400.0
	pol := TierPolicy{
		OlderThan:      &older,
		KeepAlerts:     true,
		KeepDetections: true,
		KeepRetained:   true,
		PadSeconds:     10,
	}
	eligible, pinned, err := EvaluatePolicy(database, cands, pol, now, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 1 || eligible[0].RowID != "plain" {
		t.Fatalf("unexpected eligible: %+v", eligible)
	}
	if pinned.Segments() != 4 || pinned.Bytes() != 1400 {
		t.Fatalf("unexpected pinned total: %d / %d", pinned.Segments(), pinned.Bytes())
	}
	if pinned.ByReason[ReasonAlert].Segments != 1 ||
		pinned.ByReason[ReasonDetection].Segments != 1 ||
		pinned.ByReason[ReasonOngoing].Segments != 1 ||
		pinned.ByReason[ReasonRetained].Segments != 1 {
		t.Fatalf("unexpected breakdown: %+v", pinned.ByReason)
	}

	// Frigate 0.13 fallback: no reviewsegment, objects > 0 still pins detections, alerts fail cleanly.
	oldDBPath := makePolicyTestDB(t, false, false, true)
	oldDB, err := db.Open(oldDBPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer oldDB.Close()

	if _, err := ValidatePolicyTables(oldDB, TierPolicy{KeepAlerts: true}); err == nil {
		t.Fatal("expected alert error when reviewsegment missing")
	}
	if _, err := ValidatePolicyTables(oldDB, TierPolicy{KeepRetained: true}); err == nil {
		t.Fatal("expected retained error when event missing")
	}
	oldCands := []mover.Candidate{
		{RowID: "obj0", Camera: "driveway", StartTime: base, EndTime: base + 10, Size: 10, HasObjects: true, Objects: 0},
		{RowID: "obj2", Camera: "driveway", StartTime: base + 20, EndTime: base + 30, Size: 20, HasObjects: true, Objects: 2},
	}
	el2, pin2, err := EvaluatePolicy(oldDB, oldCands, TierPolicy{OlderThan: &older, KeepDetections: true}, now, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !pin2.UsedObjectsFallback || len(el2) != 1 || el2[0].RowID != "obj0" || pin2.ByReason[ReasonDetection].Segments != 1 {
		t.Fatalf("unexpected fallback result: eligible=%+v pinned=%+v", el2, pin2)
	}

	// SQLBefore picks broadest cutoff across camera overrides.
	camPol := TierPolicy{OlderThan: &older, CameraOlderThan: map[string]float64{"front_door": 86400}}
	gotBefore := camPol.SQLBefore(now, nil)
	if gotBefore == nil || math.Abs(*gotBefore-(now-86400)) > 1e-6 {
		t.Fatalf("unexpected SQLBefore: %v", gotBefore)
	}
}
