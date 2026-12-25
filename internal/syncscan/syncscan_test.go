package syncscan

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/mover"
	"github.com/Booyaka101/frigate-tier/internal/safety"
)

func TestSyncScanRecordingsAndPreviewsSemantics(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "frigate.db")
	recRoot := filepath.Join(root, "recordings")
	prevRoot := filepath.Join(root, "previews")
	recFile := filepath.Join(recRoot, "2023-11-14", "22", "driveway", "00.00.mp4")
	strayPart := filepath.Join(recRoot, "2023-11-14", "22", "driveway", "00.10.mp4"+mover.PartSuffix)
	prevFile := filepath.Join(prevRoot, "driveway", "1-2.mp4")
	_ = os.MkdirAll(filepath.Dir(recFile), 0o755)
	_ = os.MkdirAll(filepath.Dir(prevFile), 0o755)
	_ = os.WriteFile(recFile, []byte("ok"), 0o644)
	_ = os.WriteFile(strayPart, []byte("part"), 0o644)
	// Preview file intentionally omitted to prove previews sync does not report missing-file rows.

	raw, _ := sql.Open("sqlite", dbPath)
	_, _ = raw.Exec(`
		CREATE TABLE recordings (id TEXT PRIMARY KEY, path TEXT UNIQUE);
		CREATE TABLE previews (id TEXT PRIMARY KEY, path TEXT UNIQUE);
	`)
	_, _ = raw.Exec("INSERT INTO recordings VALUES ('r1', ?)", recFile)
	_, _ = raw.Exec("INSERT INTO previews VALUES ('p1', ?)", prevFile)
	_ = raw.Close()

	d, err := db.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	recScan, err := Scan(d, "recordings", recRoot, safety.PathMap{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recScan.Partials) != 1 || len(recScan.OrphanFiles) != 1 || recScan.WouldDelete() != 1 || recScan.WouldAbort() {
		t.Fatalf("unexpected recordings scan: %+v", recScan)
	}

	prevScan, err := Scan(d, "previews", prevRoot, safety.PathMap{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prevScan.OrphanRows) != 0 || prevScan.WouldDelete() != 0 {
		t.Fatalf("previews sync should not flag missing-file rows: %+v", prevScan)
	}

	if _, err := Scan(d, "recordings", filepath.Join(root, "missing"), safety.PathMap{}); err == nil {
		t.Fatal("expected error for missing scan root")
	}
}
