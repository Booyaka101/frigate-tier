package safety

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/Booyaka101/frigate-tier/internal/platform"
)

const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// RefusalError marks an unsafe layout or malformed --db-path-prefix mapping.
type RefusalError struct {
	Message string
}

func (e *RefusalError) Error() string { return e.Message }

// Finding describes one layout safety check result.
type Finding struct {
	Severity    string `json:"severity"`
	Code        string `json:"code"`
	Summary     string `json:"summary"`
	Detail      string `json:"detail"`
	Overridable bool   `json:"overridable"`
}

// Message returns summary and detail joined with a single space.
func (f Finding) Message() string {
	return strings.TrimSpace(f.Summary + " " + f.Detail)
}

// Render formats a finding as a header line plus a wrapped indented paragraph.
func (f Finding) Render(refuse bool) string {
	label := "warning"
	if refuse {
		label = "REFUSING"
	}
	head := fmt.Sprintf("%s: %s", label, f.Summary)
	if f.Detail == "" {
		return head
	}
	return head + "\n" + Indent(f.Detail, "  ")
}

// Indent wraps text to the bounded terminal width with a line prefix, matching Python's textwrap.fill.
func Indent(text, prefix string) string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return ""
	}
	limit := platform.TerminalWidth() - 1
	avail := limit - len(prefix)
	if avail < 1 {
		avail = 1
	}

	var lines []string
	var current string

	flush := func() {
		if current != "" {
			lines = append(lines, prefix+current)
			current = ""
		}
	}

	for _, word := range words {
		if current == "" {
			for len(word) > avail {
				lines = append(lines, prefix+word[:avail])
				word = word[avail:]
			}
			current = word
			continue
		}
		if len(current)+1+len(word) <= avail {
			current += " " + word
			continue
		}
		flush()
		for len(word) > avail {
			lines = append(lines, prefix+word[:avail])
			word = word[avail:]
		}
		current = word
	}
	flush()
	return strings.Join(lines, "\n")
}

func sepFor(text string) string {
	if strings.Contains(text, "\\") && !strings.Contains(text, "/") {
		return "\\"
	}
	return "/"
}

// AsPrefix returns text with a single trailing separator matching its own path style.
func AsPrefix(text string) string {
	stripped := strings.TrimRight(text, "/\\")
	ref := text
	if ref == "" {
		ref = stripped
	}
	return stripped + sepFor(ref)
}

func splitCrossPlatform(text string) []string {
	replaced := strings.ReplaceAll(text, "\\", "/")
	var parts []string
	for _, p := range strings.Split(replaced, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

func isRootedPath(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\")
}

func absolutePath(p string) string {
	if isRootedPath(p) {
		return filepath.Clean(p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return abs
}

// ResolveBestEffort expands symlinks along the longest existing ancestor and cleans dot-dot parts.
func ResolveBestEffort(p string) string {
	abs := absolutePath(p)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, base)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := []string{resolved}
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

// RelativeTo returns the relative path from parent to child, rejecting escapes via "..".
func RelativeTo(child, parent string) (string, bool) {
	cClean := filepath.Clean(child)
	pClean := filepath.Clean(parent)
	rel, err := filepath.Rel(pClean, cClean)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// IsWithin reports whether child is equal to or nested beneath parent.
func IsWithin(child, parent string) bool {
	_, ok := RelativeTo(child, parent)
	return ok
}

func cleanDBSlash(p string) string {
	slashed := strings.ReplaceAll(p, "\\", "/")
	if hasLetterCaseDrive(slashed) {
		drive := slashed[:2]
		rest := slashed[2:]
		if rest == "" {
			return drive + "/"
		}
		return drive + path.Clean(rest)
	}
	return path.Clean(slashed)
}

func cleanRemotePath(raw string) string {
	sep := sepFor(raw)
	cleaned := cleanDBSlash(raw)
	if cleaned == "/" {
		return "/"
	}
	if sep == "\\" {
		return strings.ReplaceAll(cleaned, "/", "\\")
	}
	return cleaned
}

func dbIsWithin(child, parent string) bool {
	c := cleanDBSlash(child)
	p := cleanDBSlash(parent)
	return c == p || strings.HasPrefix(c, AsPrefix(p))
}

func hasLetterCaseDrive(p string) bool {
	return len(p) >= 2 && unicode.IsLetter(rune(p[0])) && p[1] == ':'
}

// PathPair maps one local directory root to the database path prefix Frigate uses.
type PathPair struct {
	Local  string
	Remote string
}

// PathMap translates between local filesystem paths and stored database paths.
type PathMap struct {
	Pairs []PathPair
}

// ParsePathMap validates and compiles repeatable LOCAL=DATABASE prefix specifications.
func ParsePathMap(specs []string) (PathMap, error) {
	var pairs []PathPair
	for _, spec := range specs {
		local, remote, ok := strings.Cut(spec, "=")
		local = strings.TrimSpace(local)
		remote = strings.TrimSpace(remote)
		if !ok || local == "" || remote == "" {
			return PathMap{}, &RefusalError{
				Message: fmt.Sprintf(
					"bad --db-path-prefix %q, expected LOCAL_PATH=DATABASE_PATH (for example /mnt/nas/frigate/recordings=/media/archive/recordings)",
					spec,
				),
			}
		}
		pairs = append(pairs, PathPair{
			Local:  filepath.Clean(local),
			Remote: cleanRemotePath(remote),
		})
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		return len(pairs[i].Local) > len(pairs[j].Local)
	})
	for i := 0; i < len(pairs); i++ {
		for j := i + 1; j < len(pairs); j++ {
			if (pairs[i].Local == pairs[j].Local && pairs[i].Remote != pairs[j].Remote) ||
				(pairs[i].Remote == pairs[j].Remote && pairs[i].Local != pairs[j].Local) {
				return PathMap{}, &RefusalError{
					Message: "ambiguous --db-path-prefix: each local root and database root must have only one mapping",
				}
			}
		}
	}
	return PathMap{Pairs: pairs}, nil
}

// Empty reports whether no path mappings are configured.
func (m PathMap) Empty() bool {
	return len(m.Pairs) == 0
}

// Covers reports whether local falls under any configured local mapping root.
func (m PathMap) Covers(local string) bool {
	clean := filepath.Clean(local)
	for _, pair := range m.Pairs {
		if IsWithin(clean, pair.Local) {
			return true
		}
	}
	return false
}

// ToDB translates a local path into the string stored in Frigate's database.
func (m PathMap) ToDB(local string) string {
	clean := filepath.Clean(local)
	for _, pair := range m.Pairs {
		rel, ok := RelativeTo(clean, pair.Local)
		if !ok {
			continue
		}
		if rel == "." || rel == "" {
			return pair.Remote
		}
		posixRel := filepath.ToSlash(rel)
		if pair.Remote == "/" {
			return "/" + strings.TrimLeft(posixRel, "/")
		}
		return path.Join(strings.ReplaceAll(pair.Remote, "\\", "/"), posixRel)
	}
	return local
}

// FromDB translates a stored database path into a local filesystem path.
func (m PathMap) FromDB(stored string) string {
	ordered := make([]PathPair, len(m.Pairs))
	copy(ordered, m.Pairs)
	sort.SliceStable(ordered, func(i, j int) bool {
		return len(ordered[i].Remote) > len(ordered[j].Remote)
	})
	for _, pair := range ordered {
		if stored == pair.Remote {
			return pair.Local
		}
		prefix := AsPrefix(pair.Remote)
		if strings.HasPrefix(stored, prefix) {
			parts := append([]string{pair.Local}, splitCrossPlatform(stored[len(prefix):])...)
			return filepath.Join(parts...)
		}
	}
	if hasLetterCaseDrive(stored) {
		return filepath.Clean(stored)
	}
	return filepath.FromSlash(stored)
}

// Audit collects all findings produced by auditing a pair of storage roots.
type Audit struct {
	Findings []Finding
}

func (a Audit) filterFindings(keep func(Finding) bool) []Finding {
	var out []Finding
	for _, f := range a.Findings {
		if keep(f) {
			out = append(out, f)
		}
	}
	return out
}

// Errors returns only error-severity findings.
func (a Audit) Errors() []Finding {
	return a.filterFindings(func(f Finding) bool {
		return f.Severity == SeverityError
	})
}

// Blocking returns error findings that remain unacknowledged when iKnow is applied.
func (a Audit) Blocking(iKnow bool) []Finding {
	return a.filterFindings(func(f Finding) bool {
		return f.Severity == SeverityError && !(iKnow && f.Overridable)
	})
}

// Enforce returns a RefusalError if any blocking finding remains.
func (a Audit) Enforce(iKnow bool) error {
	blocking := a.Blocking(iKnow)
	if len(blocking) == 0 {
		return nil
	}
	rendered := make([]string, len(blocking))
	for i, f := range blocking {
		rendered[i] = f.Render(true)
	}
	return &RefusalError{Message: strings.Join(rendered, "\n")}
}

// AuditRoots checks a hot/cold root pair against Frigate's media sync blast radius.
func AuditRoots(hot, cold string, pathMap PathMap, media string) Audit {
	var audit Audit
	hotAbs := absolutePath(hot)
	coldAbs := absolutePath(cold)
	physicalHot := ResolveBestEffort(hotAbs)
	physicalCold := ResolveBestEffort(coldAbs)
	scanned := "the previews root"
	if media == "recordings" {
		scanned = "the recordings root"
	}

	if physicalHot == physicalCold {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "same-root",
			Summary:  "--cold and --hot are the same directory, so there is nothing to move.",
			Detail:   fmt.Sprintf("Both point at %s.", hotAbs),
		})
		return audit
	}

	if IsWithin(physicalCold, physicalHot) {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "cold-under-hot",
			Summary:  "the cold tier is inside the hot tier, where Frigate deletes things.",
			Detail: fmt.Sprintf(
				"--cold %s is inside --hot %s. Frigate's media sync walks %s and unlinks every file with no matching database row, so a cold tier stored there can be deleted by one click of the Maintenance pane's sync button. Put the cold tier on its own mount.",
				coldAbs, hotAbs, scanned,
			),
		})
	} else if IsWithin(physicalCold, filepath.Dir(physicalHot)) {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "cold-under-media-root",
			Summary:  "the cold tier is inside Frigate's media root.",
			Detail: fmt.Sprintf(
				"--cold %s is inside %s. Media sync cleans several trees under that root, so keep the cold tier on its own mount outside it.",
				coldAbs, filepath.Dir(hotAbs),
			),
			Overridable: true,
		})
	}

	if IsWithin(physicalHot, physicalCold) {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "hot-under-cold",
			Summary:  "the hot tier is inside the cold tier, so the move would recurse.",
			Detail:   fmt.Sprintf("--hot %s is inside --cold %s.", hotAbs, coldAbs),
		})
	}

	if pathMap.Empty() {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "unverified-container-path",
			Summary:  "cannot tell whether the Frigate container sees the cold tier.",
			Detail: fmt.Sprintf(
				"Without --db-path-prefix, %s is written into the database verbatim, which is only correct if Frigate sees the cold tier at exactly that path. If it does not, playback breaks and a media sync deletes the rows. Pass --db-path-prefix %s=<path inside the container>, or --i-know if the paths really are identical.",
				coldAbs, coldAbs,
			),
			Overridable: true,
		})
		return audit
	}

	if !pathMap.Covers(coldAbs) {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "prefix-misses-cold",
			Summary:  "--db-path-prefix does not cover the cold tier.",
			Detail: fmt.Sprintf(
				"Nothing maps %s, so host paths would go into the database. Map the cold root itself: --db-path-prefix %s=/media/archive/%s.",
				coldAbs, coldAbs, media,
			),
		})
		return audit
	}

	coldDB := pathMap.ToDB(coldAbs)
	hotDB := pathMap.ToDB(hotAbs)
	if dbIsWithin(coldDB, hotDB) {
		audit.Findings = append(audit.Findings, Finding{
			Severity: SeverityError,
			Code:     "db-cold-under-db-hot",
			Summary:  "--db-path-prefix points the cold tier back inside Frigate's own root.",
			Detail: fmt.Sprintf(
				"It maps --cold to %s, which is inside %s. Frigate would look for the files under its own media root, not find them, and media sync would delete the rows.",
				coldDB, hotDB,
			),
		})
	}
	return audit
}
