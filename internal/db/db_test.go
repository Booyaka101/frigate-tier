package db

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Booyaka101/frigate-tier/internal/platform"
)

func TestReadOnlyPreservesJournalModeAndSpecialChars(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "database with # and spaces.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE recordings (path TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE previews (path TEXT)"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open(path, true)
	if err != nil {
		t.Fatalf("Open readOnly failed: %v", err)
	}
	var mode string
	if err := d.SQL.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "delete" {
		t.Fatalf("journal_mode changed to %q", mode)
	}
	if _, err := d.SQL.Exec("DELETE FROM recordings"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "readonly") {
		t.Fatalf("expected readonly error, got %v", err)
	}
	_ = d.Close()

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("read-only open modified database bytes")
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatal("read-only open created -wal sidecar")
	}
}

func TestWriterLockExclusion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frigate.db")
	if err := os.WriteFile(path, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	first, err := platform.AcquireWriterLock(path)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	defer first.Close()

	_, err = platform.AcquireWriterLock(path)
	if !errors.Is(err, platform.ErrDatabaseBusy) {
		t.Fatalf("expected ErrDatabaseBusy, got %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := platform.AcquireWriterLock(path)
	if err != nil {
		t.Fatalf("second lock after release failed: %v", err)
	}
	_ = second.Close()
}

func TestIsBusyAndAsEpochFiniteGuard(t *testing.T) {
	if !IsBusy(errors.New("database is locked")) || !IsBusy(errors.New("SQLITE_BUSY")) || IsBusy(errors.New("no such table")) || IsBusy(nil) {
		t.Fatal("IsBusy classification mismatch")
	}
	for _, bad := range []any{"nan", "NaN", "inf", "-inf", "+Inf"} {
		if _, _, err := AsEpoch(bad); err == nil {
			t.Fatalf("expected AsEpoch(%q) error", bad)
		}
	}
}
