package report

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Booyaka101/frigate-tier/internal/mover"
	"github.com/Booyaka101/frigate-tier/internal/policy"
)

const (
	CameraWidth = 14
	CountWidth  = 8
	SizeWidth   = 10
	TimeWidth   = 22
)

var units = []struct {
	label  string
	factor float64
}{
	{"TB", float64(1 << 40)},
	{"GB", float64(1 << 30)},
	{"MB", float64(1 << 20)},
	{"KB", float64(1 << 10)},
}

// HumanBytes formats byte counts using Frigate's binary units (TB, GB, MB, KB, B).
func HumanBytes(size float64) string {
	for _, u := range units {
		if size >= u.factor {
			return fmt.Sprintf("%.1f %s", size/u.factor, u.label)
		}
	}
	return fmt.Sprintf("%d B", int64(size))
}

// FormatTS renders Unix epoch seconds as UTC "YYYY-MM-DD HH:MMZ".
func FormatTS(epoch float64) string {
	return time.Unix(int64(math.Floor(epoch)), 0).UTC().Format("2006-01-02 15:04Z")
}

// RoundDecimals rounds using IEEE-754 round-half-to-even matching Python's round(x, n).
func RoundDecimals(val float64, prec int) float64 {
	out, err := strconv.ParseFloat(strconv.FormatFloat(val, 'f', prec, 64), 64)
	if err != nil {
		return val
	}
	return out
}

// FormatPyFloat formats floats cleanly like Python str(float) (e.g. 1.0 instead of 1).
func FormatPyFloat(val float64) string {
	s := strconv.FormatFloat(val, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		return s + ".0"
	}
	return s
}

// CameraSummary aggregates candidate counts, bytes, and bounds for one camera.
type CameraSummary struct {
	Camera   string
	Segments int
	Size     int64
	Oldest   float64
	Newest   float64
}

// Summarise groups candidates by camera sorted alphabetically.
func Summarise(candidates []mover.Candidate) []CameraSummary {
	byCam := map[string]*CameraSummary{}
	for _, c := range candidates {
		s, ok := byCam[c.Camera]
		if !ok {
			byCam[c.Camera] = &CameraSummary{
				Camera:   c.Camera,
				Segments: 1,
				Size:     c.Size,
				Oldest:   c.StartTime,
				Newest:   c.EndTime,
			}
			continue
		}
		s.Segments++
		s.Size += c.Size
		if c.StartTime < s.Oldest {
			s.Oldest = c.StartTime
		}
		if c.EndTime > s.Newest {
			s.Newest = c.EndTime
		}
	}
	out := make([]CameraSummary, 0, len(byCam))
	for _, s := range byCam {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Camera < out[j].Camera })
	return out
}

func formatRow(camera, count, size, oldest, newest string, width int) string {
	line := fmt.Sprintf("%-*s%*s   %-*s%-*s%s", width, camera, CountWidth, count, SizeWidth, size, TimeWidth, oldest, newest)
	return strings.TrimRight(line, " ")
}

// PlanTable renders the camera summary table printed by plan and dry runs.
func PlanTable(candidates []mover.Candidate) string {
	summaries := Summarise(candidates)
	width := CameraWidth
	for _, s := range summaries {
		if l := len(s.Camera) + 2; l > width {
			width = l
		}
	}
	lines := []string{formatRow("camera", "segments", "size", "oldest", "newest", width)}
	var totalSize int64
	totalCount := 0
	for _, s := range summaries {
		lines = append(lines, formatRow(s.Camera, strconv.Itoa(s.Segments), HumanBytes(float64(s.Size)), FormatTS(s.Oldest), FormatTS(s.Newest), width))
		totalSize += s.Size
		totalCount += s.Segments
	}
	lines = append(lines, formatRow("total", strconv.Itoa(totalCount), HumanBytes(float64(totalSize)), "", "", width))
	return strings.Join(lines, "\n")
}

// MissingNote explains candidates whose underlying file is already missing on disk.
func MissingNote(candidates []mover.Candidate) string {
	var missing []mover.Candidate
	for _, c := range candidates {
		if !c.Exists {
			missing = append(missing, c)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	limit := len(missing)
	if limit > 10 {
		limit = 10
	}
	lines := make([]string, limit)
	for i := 0; i < limit; i++ {
		lines[i] = "  " + missing[i].DBPath
	}
	more := ""
	if len(missing) > 10 {
		more = fmt.Sprintf("\n  ... and %d more", len(missing)-10)
	}
	return fmt.Sprintf(
		"%d row(s) point at a file that is already gone. They will be reported and skipped, never deleted:\n%s%s",
		len(missing), strings.Join(lines, "\n"), more,
	)
}

// MoveSummary formats the final one-line summary for a move or restore pass.
func MoveSummary(r *mover.RelocationReport) string {
	summary := fmt.Sprintf(
		"moved %d segments, %s, %d failures, %d rows updated",
		r.Moved(), HumanBytes(float64(r.BytesMoved)), r.Failures(), r.RowsUpdated,
	)
	if r.Interrupted {
		summary += " (interrupted)"
	}
	return summary
}

// PinnedSummaryLine formats the per-reason pinned breakdown line.
func PinnedSummaryLine(p *policy.PinnedSummary) string {
	base := fmt.Sprintf("pinned: %d segments (%s)", p.Segments(), HumanBytes(float64(p.Bytes())))
	var parts []string
	for _, reason := range policy.ReasonOrder {
		if b, ok := p.ByReason[reason]; ok && b.Segments > 0 {
			parts = append(parts, fmt.Sprintf("%s: %d (%s)", reason, b.Segments, HumanBytes(float64(b.Bytes))))
		}
	}
	if len(parts) == 0 {
		return base
	}
	return base + " - " + strings.Join(parts, ", ")
}

func capLines(items []string, limit int) []string {
	if len(items) <= limit {
		return items
	}
	out := make([]string, limit+1)
	copy(out, items[:limit])
	out[limit] = fmt.Sprintf("... and %d more", len(items)-limit)
	return out
}

// FailureLines returns formatted failure, missing, and warning detail lines up to limit.
func FailureLines(r *mover.RelocationReport, limit int) []string {
	var lines []string
	for _, res := range r.Results {
		if res.Failed() || res.Status == mover.StatusMissing || res.Detail != "" {
			lines = append(lines, fmt.Sprintf("%s: %s - %s", res.Status, res.Candidate.DBPath, res.Detail))
		}
	}
	return capLines(lines, limit)
}

// VerifyProblem describes one mismatch found by verify.
type VerifyProblem struct {
	DBPath    string `json:"db_path"`
	LocalPath string `json:"local_path"`
	Kind      string `json:"kind"`
	Detail    string `json:"detail"`
}

// VerifyLines renders verify problems up to limit.
func VerifyLines(problems []VerifyProblem, limit int) []string {
	lines := make([]string, len(problems))
	for i, p := range problems {
		lines[i] = fmt.Sprintf("%s: %s - %s", p.Kind, p.DBPath, p.Detail)
	}
	return capLines(lines, limit)
}

// BuildPinnedJSON returns an ordered JSON-friendly struct preserving ReasonOrder keys.
func BuildPinnedJSON(p *policy.PinnedSummary) *PinnedJSON {
	ordered := make([]string, 0, len(policy.ReasonOrder))
	byReason := make(map[string]policy.ReasonCount, len(p.ByReason))
	for _, r := range policy.ReasonOrder {
		if b, ok := p.ByReason[r]; ok && b.Segments > 0 {
			ordered = append(ordered, r)
			byReason[r] = *b
		}
	}
	return &PinnedJSON{
		Segments: p.Segments(),
		Bytes:    p.Bytes(),
		ByReason: OrderedReasonMap{order: ordered, items: byReason},
	}
}

type PinnedJSON struct {
	Segments int              `json:"segments"`
	Bytes    int64            `json:"bytes"`
	ByReason OrderedReasonMap `json:"by_reason"`
}

// OrderedReasonMap marshals JSON object keys in policy.ReasonOrder rather than alphabetical order.
type OrderedReasonMap struct {
	order []string
	items map[string]policy.ReasonCount
}

func (m OrderedReasonMap) MarshalJSON() ([]byte, error) {
	if len(m.order) == 0 {
		return []byte("{}"), nil
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range m.order {
		if i > 0 {
			b.WriteByte(',')
		}
		v := m.items[k]
		fmt.Fprintf(&b, "%q:{\"segments\":%d,\"bytes\":%d}", k, v.Segments, v.Bytes)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

// CameraJSON is one entry in a plan JSON report's cameras array.
type CameraJSON struct {
	Camera   string `json:"camera"`
	Segments int    `json:"segments"`
	Bytes    int64  `json:"bytes"`
	Oldest   string `json:"oldest"`
	Newest   string `json:"newest"`
}

// PlanJSON is the JSON shape emitted by plan and dry runs.
type PlanJSON struct {
	Segments     int          `json:"segments"`
	Bytes        int64        `json:"bytes"`
	MissingFiles int          `json:"missing_files"`
	Cameras      []CameraJSON `json:"cameras"`
	DryRun       bool         `json:"dry_run"`
	Direction    string       `json:"direction"`
	Media        string       `json:"media"`
	Pinned       *PinnedJSON  `json:"pinned,omitempty"`
}

// EmptyJSON is the JSON shape emitted when a pass has zero eligible segments or already meets --until-free.
type EmptyJSON struct {
	Segments int          `json:"segments"`
	Cameras  []CameraJSON `json:"cameras"`
	Note     string       `json:"note"`
	Pinned   *PinnedJSON  `json:"pinned,omitempty"`
}

// RefusedJSON is the JSON shape emitted when cold headroom refuses a move.
type RefusedJSON struct {
	Segments int         `json:"segments"`
	Refused  string      `json:"refused"`
	Pinned   *PinnedJSON `json:"pinned,omitempty"`
}

// ResultJSON is one entry in MoveJSON.Segments.
type ResultJSON struct {
	ID          string  `json:"id"`
	Camera      string  `json:"camera"`
	Status      string  `json:"status"`
	Source      string  `json:"source"`
	Destination *string `json:"destination"`
	DBPath      string  `json:"db_path"`
	NewDBPath   *string `json:"new_db_path"`
	Bytes       int64   `json:"bytes"`
	Detail      string  `json:"detail"`
}

// MoveJSON is the JSON shape emitted by committed move and restore passes.
type MoveJSON struct {
	Moved           int          `json:"moved"`
	Bytes           int64        `json:"bytes"`
	Failures        int          `json:"failures"`
	Missing         int          `json:"missing"`
	RowsUpdated     int          `json:"rows_updated"`
	PrunedDirs      []string     `json:"pruned_dirs"`
	OrphanedSources []string     `json:"orphaned_sources"`
	Segments        []ResultJSON `json:"segments"`
	Pinned          *PinnedJSON  `json:"pinned,omitempty"`
	Direction       string       `json:"direction"`
	Media           string       `json:"media"`
	SweptPartials   []string     `json:"swept_partials"`
	Interrupted     bool         `json:"interrupted,omitempty"`
}

// CandidatesPayload builds the JSON report for a non-empty plan or dry run.
func CandidatesPayload(candidates []mover.Candidate, direction, media string, pinned *policy.PinnedSummary) PlanJSON {
	summaries := Summarise(candidates)
	cams := make([]CameraJSON, len(summaries))
	for i, s := range summaries {
		cams[i] = CameraJSON{
			Camera:   s.Camera,
			Segments: s.Segments,
			Bytes:    s.Size,
			Oldest:   FormatTS(s.Oldest),
			Newest:   FormatTS(s.Newest),
		}
	}
	var totalBytes int64
	missing := 0
	for _, c := range candidates {
		totalBytes += c.Size
		if !c.Exists {
			missing++
		}
	}
	out := PlanJSON{
		Segments:     len(candidates),
		Bytes:        totalBytes,
		MissingFiles: missing,
		Cameras:      cams,
		DryRun:       true,
		Direction:    direction,
		Media:        media,
	}
	if pinned != nil {
		out.Pinned = BuildPinnedJSON(pinned)
	}
	return out
}

// MovePayload builds the JSON report for a committed move or restore pass.
func MovePayload(r *mover.RelocationReport, direction, media string, swept []string, pinned *policy.PinnedSummary) MoveJSON {
	segs := make([]ResultJSON, len(r.Results))
	for i, res := range r.Results {
		var dest, newDB *string
		if res.HasDest {
			d := res.Destination
			dest = &d
		}
		if res.HasNewDB {
			n := res.NewDBPath
			newDB = &n
		}
		segs[i] = ResultJSON{
			ID:          res.Candidate.RowID,
			Camera:      res.Candidate.Camera,
			Status:      res.Status,
			Source:      res.Candidate.LocalPath,
			Destination: dest,
			DBPath:      res.Candidate.DBPath,
			NewDBPath:   newDB,
			Bytes:       res.Candidate.Size,
			Detail:      res.Detail,
		}
	}
	if swept == nil {
		swept = []string{}
	}
	out := MoveJSON{
		Moved:           r.Moved(),
		Bytes:           r.BytesMoved,
		Failures:        r.Failures(),
		Missing:         r.Missing(),
		RowsUpdated:     r.RowsUpdated,
		PrunedDirs:      r.PrunedDirs,
		OrphanedSources: r.OrphanedSources,
		Segments:        segs,
		Direction:       direction,
		Media:           media,
		SweptPartials:   swept,
		Interrupted:     r.Interrupted,
	}
	if pinned != nil {
		out.Pinned = BuildPinnedJSON(pinned)
	}
	return out
}
