package safety

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func findingCodes(hot, cold string, pm PathMap, media string) []string {
	audit := AuditRoots(hot, cold, pm, media)
	out := make([]string, len(audit.Findings))
	for i, f := range audit.Findings {
		out[i] = f.Code
	}
	return out
}

func TestAuditRefusals(t *testing.T) {
	hot := "/media/frigate/recordings"
	noMap := PathMap{}

	t.Run("cold under hot is non-overridable", func(t *testing.T) {
		audit := AuditRoots(hot, filepath.Join(hot, "archive"), noMap, "recordings")
		var found bool
		for _, f := range audit.Findings {
			if f.Code == "cold-under-hot" {
				found = true
				if f.Overridable {
					t.Fatal("cold-under-hot must not be overridable")
				}
			}
		}
		if !found {
			t.Fatalf("expected cold-under-hot, got %+v", audit.Findings)
		}
		if err := audit.Enforce(true); err == nil {
			t.Fatal("expected Enforce(true) to fail")
		}
	})

	t.Run("cold under media root is overridable", func(t *testing.T) {
		audit := AuditRoots(hot, "/media/frigate/archive", noMap, "recordings")
		if !slices.Contains(findingCodes(hot, "/media/frigate/archive", noMap, "recordings"), "cold-under-media-root") {
			t.Fatalf("expected cold-under-media-root, got %+v", audit.Findings)
		}
		if err := audit.Enforce(true); err != nil {
			t.Fatalf("expected Enforce(true) to pass: %v", err)
		}
	})

	t.Run("same root", func(t *testing.T) {
		got := findingCodes(hot, hot, noMap, "recordings")
		if !slices.Equal(got, []string{"same-root"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("hot under cold", func(t *testing.T) {
		got := findingCodes(hot, "/media/frigate", noMap, "recordings")
		if !slices.Contains(got, "hot-under-cold") {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("missing prefix overridable", func(t *testing.T) {
		got := findingCodes(hot, "/mnt/nas/recordings", noMap, "recordings")
		if !slices.Equal(got, []string{"unverified-container-path"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("prefix misses cold", func(t *testing.T) {
		pm, err := ParsePathMap([]string{"/mnt/other=/media/archive"})
		if err != nil {
			t.Fatal(err)
		}
		got := findingCodes(hot, "/mnt/nas/recordings", pm, "recordings")
		if !slices.Equal(got, []string{"prefix-misses-cold"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("db cold under db hot", func(t *testing.T) {
		pm, err := ParsePathMap([]string{"/mnt/nas/recordings=/media/frigate/recordings/archive"})
		if err != nil {
			t.Fatal(err)
		}
		got := findingCodes(hot, "/mnt/nas/recordings", pm, "recordings")
		if !slices.Equal(got, []string{"db-cold-under-db-hot"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("good layout clean", func(t *testing.T) {
		pm, err := ParsePathMap([]string{"/mnt/nas/recordings=/media/archive/recordings"})
		if err != nil {
			t.Fatal(err)
		}
		got := findingCodes(hot, "/mnt/nas/recordings", pm, "recordings")
		if len(got) != 0 {
			t.Fatalf("expected clean audit, got %v", got)
		}
	})
}

func TestDotDotAndRootMapping(t *testing.T) {
	tmp := t.TempDir()
	hot := filepath.Join(tmp, "hot")
	cold := filepath.Join(tmp, "elsewhere", "..", "hot", "archive")
	audit := AuditRoots(hot, cold, PathMap{}, "recordings")
	if !slices.Contains(findingCodes(hot, cold, PathMap{}, "recordings"), "cold-under-hot") {
		t.Fatalf("expected cold-under-hot, got %+v", audit.Findings)
	}

	pm, err := ParsePathMap([]string{"/mnt/archive=/"})
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join("/mnt/archive", "camera", "clip.mp4")
	stored := pm.ToDB(local)
	if stored != "/camera/clip.mp4" {
		t.Fatalf("ToDB = %q", stored)
	}
	if back := pm.FromDB(stored); filepath.Clean(back) != filepath.Clean(local) {
		t.Fatalf("FromDB = %q, want %q", back, local)
	}
}

func TestSymlinkAliasAudit(t *testing.T) {
	tmp := t.TempDir()
	hot := filepath.Join(tmp, "hot")
	if err := os.Mkdir(hot, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(tmp, "alias")
	if err := os.Symlink(hot, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	audit := AuditRoots(hot, filepath.Join(alias, "archive"), PathMap{}, "recordings")
	if !slices.Contains(findingCodes(hot, filepath.Join(alias, "archive"), PathMap{}, "recordings"), "cold-under-hot") {
		t.Fatalf("expected cold-under-hot, got %+v", audit.Findings)
	}
}

func TestPathMapValidationAndLongestPrefix(t *testing.T) {
	for _, bad := range []string{"no-equals", "=/media/archive", "/mnt/nas=", ""} {
		if _, err := ParsePathMap([]string{bad}); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	for _, specs := range [][]string{
		{"/mnt/a=/media/archive", "/mnt/b=/media/archive"},
		{"/mnt/a=/media/archive", "/mnt/a=/media/other"},
	} {
		if _, err := ParsePathMap(specs); err == nil {
			t.Fatalf("expected ambiguous error for %v", specs)
		}
	}
	pm, err := ParsePathMap([]string{"/mnt/nas=/media/nas", "/mnt/nas/recordings=/media/archive/recordings"})
	if err != nil {
		t.Fatal(err)
	}
	if got := pm.ToDB("/mnt/nas/recordings/a.mp4"); !strings.HasPrefix(got, "/media/archive/recordings") {
		t.Fatalf("got %q", got)
	}
	if got := pm.ToDB("/mnt/nas/other/a.mp4"); !strings.HasPrefix(got, "/media/nas") {
		t.Fatalf("got %q", got)
	}
	if got := pm.FromDB("/media/frigate/recordings/a.mp4"); filepath.ToSlash(got) != "/media/frigate/recordings/a.mp4" {
		t.Fatalf("got %q", got)
	}
}

func TestRenderWrappingAndShortSummaries(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	hot := "/media/frigate/recordings"
	f := AuditRoots(hot, hot+"/archive", PathMap{}, "recordings").Findings[0]
	lines := strings.Split(f.Render(true), "\n")
	if !strings.HasPrefix(lines[0], "REFUSING: ") {
		t.Fatalf("bad header: %q", lines[0])
	}
	for _, l := range lines[1:] {
		if !strings.HasPrefix(l, "  ") || len(l) > 80 {
			t.Fatalf("bad wrapped line (%d): %q", len(l), l)
		}
	}
	for _, cold := range []string{hot, hot + "/archive", "/media/frigate/archive", "/media/frigate", "/mnt/nas/recordings"} {
		for _, finding := range AuditRoots(hot, cold, PathMap{}, "recordings").Findings {
			if len(finding.Summary) > 80 || finding.Summary != strings.TrimSpace(finding.Summary) {
				t.Fatalf("bad summary for %s: %q", finding.Code, finding.Summary)
			}
		}
	}
}

func TestAuditErrorsAndBlockingFiltering(t *testing.T) {
	a := Audit{Findings: []Finding{
		{Severity: SeverityWarning, Code: "warn"},
		{Severity: SeverityError, Code: "over", Overridable: true},
		{Severity: SeverityError, Code: "hard", Overridable: false},
	}}
	if len(a.Errors()) != 2 {
		t.Fatalf("Errors() = %+v, want 2", a.Errors())
	}
	if len(a.Blocking(false)) != 2 {
		t.Fatalf("Blocking(false) = %+v, want 2", a.Blocking(false))
	}
	b := a.Blocking(true)
	if len(b) != 1 || b[0].Code != "hard" {
		t.Fatalf("Blocking(true) = %+v, want [hard]", b)
	}
}

func TestRemotePathCanonicalizationAndDotDotBypass(t *testing.T) {
	hot := "/media/frigate/recordings"
	pmBypass, err := ParsePathMap([]string{"/mnt/nas/recordings=/media/frigate/archive/../recordings/cold"})
	if err != nil {
		t.Fatal(err)
	}
	if pmBypass.Pairs[0].Remote != "/media/frigate/recordings/cold" {
		t.Fatalf("Remote = %q, want canonical path", pmBypass.Pairs[0].Remote)
	}
	if got := findingCodes(hot, "/mnt/nas/recordings", pmBypass, "recordings"); !slices.Equal(got, []string{"db-cold-under-db-hot"}) {
		t.Fatalf("expected db-cold-under-db-hot, got %v", got)
	}

	pmSibling, err := ParsePathMap([]string{"/mnt/nas/recordings=/media/frigate/recordings/../archive"})
	if err != nil {
		t.Fatal(err)
	}
	if pmSibling.Pairs[0].Remote != "/media/frigate/archive" {
		t.Fatalf("Remote = %q, want /media/frigate/archive", pmSibling.Pairs[0].Remote)
	}
	if got := pmSibling.ToDB("/mnt/nas/recordings/clip.mp4"); got != "/media/frigate/archive/clip.mp4" {
		t.Fatalf("ToDB = %q", got)
	}

	// Ambiguous mapping check must also compare canonicalized remote paths.
	if _, err := ParsePathMap([]string{"/mnt/a=/media/archive", "/mnt/b=/media/archive/sub/.."}); err == nil {
		t.Fatal("expected ambiguous error for canonicalized duplicate remote paths")
	}

	// Root and Windows drive canonicalization edge cases.
	pmRoot, err := ParsePathMap([]string{"/mnt/root=/a/.."})
	if err != nil {
		t.Fatal(err)
	}
	if pmRoot.Pairs[0].Remote != "/" {
		t.Fatalf("root Remote = %q, want /", pmRoot.Pairs[0].Remote)
	}
	pmWin, err := ParsePathMap([]string{`D:\cold=C:\frigate\archive\..\recordings\cold`})
	if err != nil {
		t.Fatal(err)
	}
	if pmWin.Pairs[0].Remote != `C:\frigate\recordings\cold` {
		t.Fatalf("windows Remote = %q", pmWin.Pairs[0].Remote)
	}
	pmWinRoot, err := ParsePathMap([]string{`D:\cold=C:\a\..\..`})
	if err != nil {
		t.Fatal(err)
	}
	if pmWinRoot.Pairs[0].Remote != `C:\` {
		t.Fatalf("windows root Remote = %q, want C:\\", pmWinRoot.Pairs[0].Remote)
	}
	if !dbIsWithin("/media/frigate/archive/../recordings/cold", "/media/frigate/recordings") {
		t.Fatal("expected dbIsWithin to catch .. traversal into hot root")
	}
	if !dbIsWithin("/media/frigate/recordings/cold", "/media/frigate/archive/../recordings") {
		t.Fatal("expected dbIsWithin to canonicalize parent")
	}
	if !dbIsWithin(`C:\frigate\archive\..\recordings\cold`, `C:\frigate\recordings`) {
		t.Fatal("expected dbIsWithin to catch Windows drive .. traversal")
	}
	if !dbIsWithin(`C:\frigate\recordings`, `C:\`) {
		t.Fatal("expected dbIsWithin to treat drive root as parent")
	}
	if dbIsWithin("/media/frigate/recordings/../archive", "/media/frigate/recordings") {
		t.Fatal("sibling resolved from .. should not be treated as under hot root")
	}
}
