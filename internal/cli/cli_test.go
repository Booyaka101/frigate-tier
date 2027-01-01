package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestParsersAndValidation(t *testing.T) {
	durCases := map[string]float64{"3d": 259200, "36h": 129600, "90m": 5400, "2w": 1209600, "45": 45}
	for in, want := range durCases {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Fatalf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"soon", "3 days", "-1d", "", "d", strings.Repeat("9", 400)} {
		if _, err := ParseDuration(bad); err == nil {
			t.Fatalf("expected ParseDuration(%q) error", bad)
		}
	}
	sizeCases := map[string]SizeSpec{
		"500G": {Kind: "bytes", Value: 500 * (1 << 30)},
		"1.5T": {Kind: "bytes", Value: 1.5 * (1 << 40)},
		"50M":  {Kind: "bytes", Value: 50 * (1 << 20)},
		"1024": {Kind: "bytes", Value: 1024},
		"2KB":  {Kind: "bytes", Value: 2048},
		"20%":  {Kind: "percent", Value: 20},
	}
	for in, want := range sizeCases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Fatalf("ParseSize(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"big", "10X", "", "-5G", "120%", strings.Repeat("9", 400)} {
		if _, err := ParseSize(bad); err == nil {
			t.Fatalf("expected ParseSize(%q) error", bad)
		}
	}
}

func TestCLIExitCodes(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run([]string{"--version"}, &out, &errBuf); code != ExitOK || out.String() != "frigate-tier, version "+Version+"\n" {
		t.Fatalf("version: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	for _, cmd := range []string{"plan", "move", "restore", "verify"} {
		for _, lim := range []string{"0", "-1"} {
			args := []string{cmd, "--db", "missing.db", "--cold", "cold", "--limit", lim}
			if cmd != "verify" {
				args = append(args, "--hot", "hot", "--older-than", "3d")
			}
			out.Reset()
			errBuf.Reset()
			if code := Run(args, &out, &errBuf); code != ExitUsage {
				t.Fatalf("%s --limit %s: code=%d err=%q", cmd, lim, code, errBuf.String())
			}
		}
	}

	for _, tol := range []string{"nan", "inf", "-1"} {
		out.Reset()
		errBuf.Reset()
		if code := Run([]string{"verify", "--db", "missing.db", "--cold", "cold", "--tolerance-mb", tol}, &out, &errBuf); code != ExitUsage {
			t.Fatalf("verify --tolerance-mb %s: code=%d err=%q", tol, code, errBuf.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"move", "--db", "missing.db", "--hot", "h", "--cold", "c", "--older-than", "3d", "--bandwidth-limit", "10%"}, &out, &errBuf); code != ExitUsage {
		t.Fatalf("bandwidth percent: code=%d err=%q", code, errBuf.String())
	}

	// Mutual exclusion checks return exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"plan", "--db", "missing.db", "--hot", "h", "--cold", "c", "--older-than", "3d", "--keep-alerts", "--alerts-older-than", "7d"}, &out, &errBuf); code != ExitUsage {
		t.Fatalf("mutual exclusion: code=%d err=%q", code, errBuf.String())
	}

	// Confirm ordered JSON keys serialize without HTML escaping.
	var buf bytes.Buffer
	writeJSON(&buf, map[string]string{"note": "a<b"})
	if !json.Valid(buf.Bytes()) || strings.Contains(buf.String(), `\u003c`) {
		t.Fatalf("unexpected json encoding: %q", buf.String())
	}
}

func TestResolveSizeRejectsOverflow(t *testing.T) {
	for _, bad := range []SizeSpec{
		{Kind: "bytes", Value: 0x1p64},
		{Kind: "bytes", Value: 1e30},
		{Kind: "bytes", Value: -1},
	} {
		if _, err := resolveSize(bad, t.TempDir()); err == nil {
			t.Fatalf("expected resolveSize(%+v) error", bad)
		}
	}
}

func makeTestDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "frigate.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_, err = raw.Exec(`
		CREATE TABLE recordings (id TEXT PRIMARY KEY, camera TEXT, path TEXT UNIQUE, start_time REAL, end_time REAL, duration REAL, segment_size REAL, objects INTEGER);
		CREATE TABLE previews (id TEXT PRIMARY KEY, camera TEXT, path TEXT UNIQUE, start_time REAL, end_time REAL, duration REAL);
	`)
	if err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func TestJSONOnRefusalAndFatalErrors(t *testing.T) {
	hot := filepath.Join(t.TempDir(), "hot")
	cold := filepath.Join(hot, "cold")
	var out, errBuf bytes.Buffer
	code := Run([]string{"move", "--db", "unused.db", "--hot", hot, "--cold", cold, "--older-than", "3d", "--commit", "--json"}, &out, &errBuf)
	if code != ExitRefused {
		t.Fatalf("code=%d, want %d; out=%s err=%s", code, ExitRefused, out.String(), errBuf.String())
	}
	var refusal struct {
		Refused  bool `json:"refused"`
		ExitCode int  `json:"exit_code"`
		Findings []struct {
			Code string `json:"code"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &refusal); err != nil {
		t.Fatalf("invalid refusal JSON %q: %v", out.String(), err)
	}
	if !refusal.Refused || refusal.ExitCode != ExitRefused || len(refusal.Findings) == 0 || refusal.Findings[0].Code != "cold-under-hot" {
		t.Fatalf("unexpected refusal JSON: %+v", refusal)
	}

	// Non-JSON refusal keeps stdout empty and stderr text unchanged.
	out.Reset()
	errBuf.Reset()
	code = Run([]string{"move", "--db", "unused.db", "--hot", hot, "--cold", cold, "--older-than", "3d", "--commit"}, &out, &errBuf)
	if code != ExitRefused || out.Len() != 0 || !strings.Contains(errBuf.String(), "REFUSING:") || !strings.Contains(errBuf.String(), "nothing was moved.") {
		t.Fatalf("non-json refusal: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	missingDB := filepath.Join(t.TempDir(), "missing.db")
	otherCold := filepath.Join(t.TempDir(), "cold")
	cases := [][]string{
		{"move", "--db", missingDB, "--hot", hot, "--cold", otherCold, "--older-than", "3d", "--db-path-prefix", otherCold + "=/media/archive", "--commit", "--json"},
		{"restore", "--db", missingDB, "--hot", hot, "--cold", otherCold, "--db-path-prefix", otherCold + "=/media/archive", "--commit", "--json"},
		{"verify", "--db", missingDB, "--cold", otherCold, "--json"},
		{"sync-report", "--db", missingDB, "--recordings-root", hot, "--json"},
		{"move", "--db", missingDB, "--hot", hot, "--cold", otherCold, "--older-than", "3d", "--db-path-prefix", "badprefix", "--json"},
	}
	for _, args := range cases {
		out.Reset()
		errBuf.Reset()
		code = Run(args, &out, &errBuf)
		if code != ExitFailure {
			t.Fatalf("%v: code=%d, want %d; err=%s", args, code, ExitFailure, errBuf.String())
		}
		var doc struct {
			Error    string `json:"error"`
			ExitCode int    `json:"exit_code"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("%v: invalid error JSON %q: %v", args, out.String(), err)
		}
		if doc.Error == "" || doc.ExitCode != ExitFailure {
			t.Fatalf("%v: unexpected error JSON %+v", args, doc)
		}
	}
}

func TestRunContextInterrupted(t *testing.T) {
	dbPath := makeTestDB(t)
	hot := filepath.Join(t.TempDir(), "media", "hot")
	cold := filepath.Join(t.TempDir(), "archive", "cold")
	_ = os.MkdirAll(hot, 0o755)
	_ = os.MkdirAll(cold, 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var out, errBuf bytes.Buffer
	code := RunContext(ctx, []string{
		"move", "--db", dbPath, "--hot", hot, "--cold", cold,
		"--older-than", "3d", "--db-path-prefix", cold + "=/media/archive",
		"--commit", "--json",
	}, &out, &errBuf)
	if code != ExitInterrupted {
		t.Fatalf("code=%d, want %d; out=%s err=%s", code, ExitInterrupted, out.String(), errBuf.String())
	}
	var doc struct {
		Interrupted bool `json:"interrupted"`
		ExitCode    int  `json:"exit_code"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || !doc.Interrupted || doc.ExitCode != ExitInterrupted {
		t.Fatalf("unexpected interrupted JSON %q (%v)", out.String(), err)
	}

	out.Reset()
	errBuf.Reset()
	code = RunContext(ctx, []string{
		"move", "--db", dbPath, "--hot", hot, "--cold", cold,
		"--older-than", "3d", "--db-path-prefix", cold + "=/media/archive",
		"--commit",
	}, &out, &errBuf)
	if code != ExitInterrupted || !strings.Contains(errBuf.String(), "interrupted") {
		t.Fatalf("non-json interrupted: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	prevHot := filepath.Join(t.TempDir(), "prev", "hot")
	prevCold := filepath.Join(t.TempDir(), "prevarchive", "cold")
	_ = os.MkdirAll(prevHot, 0o755)
	_ = os.MkdirAll(prevCold, 0o755)
	out.Reset()
	errBuf.Reset()
	code = RunContext(ctx, []string{
		"move", "--media", "all", "--db", dbPath,
		"--hot", hot, "--cold", cold,
		"--preview-hot", prevHot, "--preview-cold", prevCold,
		"--older-than", "3d",
		"--db-path-prefix", cold + "=/media/archive/rec",
		"--db-path-prefix", prevCold + "=/media/archive/prev",
		"--commit", "--json",
	}, &out, &errBuf)
	if code != ExitInterrupted {
		t.Fatalf("media all interrupted: code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}
	var allDoc struct {
		Media       string `json:"media"`
		Interrupted bool   `json:"interrupted"`
	}
	if err := json.Unmarshal(out.Bytes(), &allDoc); err != nil || allDoc.Media != "all" || !allDoc.Interrupted {
		t.Fatalf("unexpected media all interrupted JSON %q (%v)", out.String(), err)
	}
}

func TestVerifyStatProblemAndPreviewsHint(t *testing.T) {
	perm := verifyStatProblem("/db/a.mp4", "/local/a.mp4", fmt.Errorf("stat failed: %w", os.ErrPermission))
	if perm.Kind != "permission-denied" || !strings.Contains(perm.Detail, os.ErrPermission.Error()) {
		t.Fatalf("unexpected perm problem: %+v", perm)
	}
	miss := verifyStatProblem("/db/b.mp4", "/local/b.mp4", os.ErrNotExist)
	if miss.Kind != "missing" {
		t.Fatalf("unexpected missing problem: %+v", miss)
	}

	dbPath := makeTestDB(t)
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec("INSERT INTO previews VALUES ('p1', 'driveway', '/media/archive/previews/driveway/1.mp4', 100, 110, 10.0)")
	_ = raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := Run([]string{"verify", "--db", dbPath, "--cold", "/other/cold", "--json"}, &out, &errBuf)
	if code != ExitOK {
		t.Fatalf("code=%d err=%s", code, errBuf.String())
	}
	var doc struct {
		Checked int    `json:"checked"`
		Note    string `json:"note"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("invalid verify JSON %q: %v", out.String(), err)
	}
	if doc.Checked != 0 || !strings.Contains(doc.Note, "/media/archive/previews/driveway/1.mp4") {
		t.Fatalf("expected preview sample in note, got %+v", doc)
	}
}

func TestVerifyAndMovePermissionDeniedRealFS(t *testing.T) {
	dbPath := makeTestDB(t)
	locked := filepath.Join(t.TempDir(), "media", "locked")
	cold := filepath.Join(t.TempDir(), "archive", "cold")
	_ = os.MkdirAll(locked, 0o755)
	_ = os.MkdirAll(cold, 0o755)
	seg := filepath.Join(locked, "seg.mp4")
	_ = os.WriteFile(seg, []byte("data"), 0o644)
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Skipf("chmod unavailable: %v", err)
	}
	defer os.Chmod(locked, 0o755)
	if _, err := os.Stat(seg); err == nil {
		t.Skip("filesystem ignores chmod 0000 (Windows or privileged user)")
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec("INSERT INTO recordings VALUES ('r1', 'cam', ?, 100, 110, 10.0, 0.0, 0)", seg)
	_ = raw.Close()
	if err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := Run([]string{"verify", "--db", dbPath, "--cold", locked, "--json"}, &out, &errBuf)
	if code != ExitFailure {
		t.Fatalf("verify perm: code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}
	var vdoc struct {
		Problems []struct {
			Kind string `json:"kind"`
		} `json:"problems"`
	}
	if err := json.Unmarshal(out.Bytes(), &vdoc); err != nil || len(vdoc.Problems) != 1 || vdoc.Problems[0].Kind != "permission-denied" {
		t.Fatalf("unexpected verify perm JSON %q (%v)", out.String(), err)
	}

	out.Reset()
	errBuf.Reset()
	code = Run([]string{"move", "--db", dbPath, "--hot", locked, "--cold", cold, "--older-than", "1s", "--db-path-prefix", cold + "=/media/archive", "--commit", "--json"}, &out, &errBuf)
	if code != ExitFailure {
		t.Fatalf("move perm: code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}
	var mdoc struct {
		Error    string `json:"error"`
		ExitCode int    `json:"exit_code"`
	}
	if err := json.Unmarshal(out.Bytes(), &mdoc); err != nil || mdoc.ExitCode != ExitFailure || !strings.Contains(mdoc.Error, "cannot inspect") {
		t.Fatalf("unexpected move perm JSON %q (%v)", out.String(), err)
	}
}
