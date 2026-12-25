package policy

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/mover"
)

const (
	ReasonOngoing   = "ongoing"
	ReasonRetained  = "retained"
	ReasonAlert     = "alert"
	ReasonDetection = "detection"
)

// ReasonOrder controls display and JSON emission order for pinned summaries.
var ReasonOrder = []string{ReasonAlert, ReasonDetection, ReasonRetained, ReasonOngoing}

// Error signals a pinning rule cannot be evaluated against the target database.
type Error struct {
	Message string
}

func (e *Error) Error() string { return e.Message }

// Interval represents a closed [Start, End] epoch-second span. End may be +Inf.
type Interval struct {
	Start float64
	End   float64
}

// MergeIntervals merges overlapping or touching closed intervals into sorted disjoint spans.
func MergeIntervals(intervals []Interval) []Interval {
	if len(intervals) == 0 {
		return nil
	}
	ordered := make([]Interval, len(intervals))
	copy(ordered, intervals)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Start != ordered[j].Start {
			return ordered[i].Start < ordered[j].Start
		}
		return ordered[i].End < ordered[j].End
	})
	merged := []Interval{ordered[0]}
	for _, cur := range ordered[1:] {
		last := &merged[len(merged)-1]
		if cur.Start <= last.End {
			if cur.End > last.End {
				last.End = cur.End
			}
		} else {
			merged = append(merged, cur)
		}
	}
	return merged
}

// IntervalSet stores sorted disjoint padded intervals for O(log n) closed-interval overlap tests.
type IntervalSet struct {
	Intervals []Interval
}

// NewIntervalSet pads raw (start, optional end) pairs and merges overlaps.
func NewIntervalSet(raw []rawWindow, pad float64) IntervalSet {
	padded := make([]Interval, 0, len(raw))
	for _, w := range raw {
		end := math.Inf(1)
		if w.hasEnd {
			end = math.Max(w.start, w.end)
		}
		paddedEnd := math.Inf(1)
		if !math.IsInf(end, 1) {
			paddedEnd = end + pad
		}
		padded = append(padded, Interval{Start: w.start - pad, End: paddedEnd})
	}
	return IntervalSet{Intervals: MergeIntervals(padded)}
}

// Overlaps reports whether [start, end] intersects any interval in the set.
func (s IntervalSet) Overlaps(start, end float64) bool {
	if len(s.Intervals) == 0 {
		return false
	}
	// bisect_right on Start using end.
	idx := sort.Search(len(s.Intervals), func(i int) bool {
		return s.Intervals[i].Start > end
	}) - 1
	if idx < 0 {
		return false
	}
	return s.Intervals[idx].End >= start
}

type rawWindow struct {
	start  float64
	end    float64
	hasEnd bool
}

// TierPolicy holds per-camera age cutoffs and review/event pinning rules.
type TierPolicy struct {
	OlderThan           *float64
	CameraOlderThan     map[string]float64
	KeepAlerts          bool
	KeepDetections      bool
	KeepRetained        bool
	AlertsOlderThan     *float64
	DetectionsOlderThan *float64
	PadSeconds          float64
}

func (p TierPolicy) UsesAlertRules() bool {
	return p.KeepAlerts || p.AlertsOlderThan != nil
}

func (p TierPolicy) UsesDetectionRules() bool {
	return p.KeepDetections || p.DetectionsOlderThan != nil
}

func (p TierPolicy) UsesPinning() bool {
	return p.UsesAlertRules() || p.UsesDetectionRules() || p.KeepRetained
}

func (p TierPolicy) HasAgeOverrides() bool {
	return len(p.CameraOlderThan) > 0
}

func (p TierPolicy) Active() bool {
	return p.UsesPinning() || p.HasAgeOverrides()
}

// AgeForCamera returns the effective minimum age in seconds for camera, if configured.
func (p TierPolicy) AgeForCamera(camera string) (float64, bool) {
	if p.CameraOlderThan != nil {
		if age, ok := p.CameraOlderThan[camera]; ok {
			return age, true
		}
	}
	if p.OlderThan != nil {
		return *p.OlderThan, true
	}
	return 0, false
}

// SQLBefore returns the broadest end_time upper bound that still captures every camera override.
func (p TierPolicy) SQLBefore(now float64, cameras []string) *float64 {
	if len(cameras) > 0 {
		var minAge float64
		for i, cam := range cameras {
			age, ok := p.AgeForCamera(cam)
			if !ok {
				return nil
			}
			if i == 0 || age < minAge {
				minAge = age
			}
		}
		v := now - minAge
		return &v
	}
	if p.OlderThan == nil {
		return nil
	}
	minAge := *p.OlderThan
	for _, age := range p.CameraOlderThan {
		if age < minAge {
			minAge = age
		}
	}
	v := now - minAge
	return &v
}

// IsAgeEligible reports whether a segment ending at endTime is older than its camera cutoff.
func (p TierPolicy) IsAgeEligible(camera string, endTime, now float64) bool {
	age, ok := p.AgeForCamera(camera)
	if !ok {
		return true
	}
	return endTime < now-age
}

// ReasonCount totals segments and bytes pinned for one reason.
type ReasonCount struct {
	Segments int   `json:"segments"`
	Bytes    int64 `json:"bytes"`
}

// PinnedSummary aggregates pinned segment counts and bytes by reason.
type PinnedSummary struct {
	ByReason            map[string]*ReasonCount
	UsedObjectsFallback bool
}

// NewPinnedSummary allocates an empty PinnedSummary.
func NewPinnedSummary() *PinnedSummary {
	return &PinnedSummary{ByReason: map[string]*ReasonCount{}}
}

// Add records one pinned segment under reason.
func (s *PinnedSummary) Add(reason string, size int64) {
	bucket, ok := s.ByReason[reason]
	if !ok {
		bucket = &ReasonCount{}
		s.ByReason[reason] = bucket
	}
	bucket.Segments++
	bucket.Bytes += size
}

// Segments returns the total count of pinned segments.
func (s *PinnedSummary) Segments() int {
	total := 0
	for _, b := range s.ByReason {
		total += b.Segments
	}
	return total
}

// Bytes returns the total byte size of pinned segments.
func (s *PinnedSummary) Bytes() int64 {
	var total int64
	for _, b := range s.ByReason {
		total += b.Bytes
	}
	return total
}

// WindowIndex holds per-camera merged pinning interval sets.
type WindowIndex struct {
	Ongoing         map[string]IntervalSet
	Retained        map[string]IntervalSet
	Alerts          map[string]IntervalSet
	Detections      map[string]IntervalSet
	ObjectsFallback bool
}

// ValidatePolicyTables fails cleanly if required pinning tables or columns are absent.
func ValidatePolicyTables(database *db.DB, policy TierPolicy) (map[string]bool, error) {
	if !policy.UsesPinning() {
		return map[string]bool{}, nil
	}
	tables, err := database.AvailablePolicyTables()
	if err != nil {
		return nil, err
	}
	if policy.UsesAlertRules() && !tables["reviewsegment"] {
		return nil, &Error{
			Message: "database has no reviewsegment table (Frigate 0.14+ is required for --keep-alerts and --alerts-older-than); refusing to move segments that may contain alerts",
		}
	}
	if policy.KeepRetained {
		if !tables["event"] {
			return nil, &Error{Message: "database has no event table; cannot evaluate --keep-retained"}
		}
		cols, err := database.TableColumns("event")
		if err != nil {
			return nil, err
		}
		if !cols["retain_indefinitely"] {
			return nil, &Error{Message: "event table has no retain_indefinitely column; cannot evaluate --keep-retained"}
		}
	}
	if policy.UsesDetectionRules() && !tables["reviewsegment"] {
		cols, err := database.TableColumns("recordings")
		if err != nil {
			return nil, err
		}
		if !cols["objects"] {
			return nil, &Error{Message: "database has neither a reviewsegment table nor recordings.objects; cannot evaluate detection pinning"}
		}
	}
	return tables, nil
}

func buildCameraSets(buckets map[string][]rawWindow, pad float64) map[string]IntervalSet {
	out := make(map[string]IntervalSet, len(buckets))
	for cam, raw := range buckets {
		if len(raw) > 0 {
			out[cam] = NewIntervalSet(raw, pad)
		}
	}
	return out
}

func recordWindow(finished, ongoing map[string][]rawWindow, camera string, rawStart, rawEnd any) error {
	start, ok, err := db.AsEpoch(rawStart)
	if err != nil || !ok {
		return fmt.Errorf("invalid window start_time for %s: %v", camera, rawStart)
	}
	end, hasEnd, err := db.AsEpoch(rawEnd)
	if err != nil {
		return fmt.Errorf("invalid window end_time for %s: %v", camera, rawEnd)
	}
	if !hasEnd {
		ongoing[camera] = append(ongoing[camera], rawWindow{start: start, hasEnd: false})
	} else {
		finished[camera] = append(finished[camera], rawWindow{start: start, end: end, hasEnd: true})
	}
	return nil
}

// LoadWindows loads and merges all relevant review and event intervals once per run.
func LoadWindows(database *db.DB, policy TierPolicy, cameras []string, forPreviews bool) (WindowIndex, error) {
	if !policy.UsesPinning() {
		return WindowIndex{}, nil
	}
	tables, err := ValidatePolicyTables(database, policy)
	if err != nil {
		return WindowIndex{}, err
	}
	ongoingRaw := map[string][]rawWindow{}
	retainedRaw := map[string][]rawWindow{}
	alertsRaw := map[string][]rawWindow{}
	detectionsRaw := map[string][]rawWindow{}
	objectsFallback := false

	camClause := ""
	camArgs := make([]any, 0, len(cameras))
	if len(cameras) > 0 {
		ph := make([]string, len(cameras))
		for i, c := range cameras {
			ph[i] = "?"
			camArgs = append(camArgs, c)
		}
		camClause = fmt.Sprintf(" AND camera IN (%s)", strings.Join(ph, ", "))
	}

	if (policy.UsesAlertRules() || policy.UsesDetectionRules()) && tables["reviewsegment"] {
		sevClause := "severity IN ('alert')"
		if policy.UsesDetectionRules() {
			sevClause = "severity IN ('alert', 'detection')"
		}
		query := "SELECT camera, start_time, end_time, severity FROM reviewsegment WHERE " + sevClause + camClause
		rows, err := database.SQL.Query(query, camArgs...)
		if err != nil {
			return WindowIndex{}, db.WrapBusy(err)
		}
		if err := scanWindowRows(rows, true, alertsRaw, detectionsRaw, ongoingRaw); err != nil {
			return WindowIndex{}, err
		}
	} else if policy.UsesDetectionRules() {
		objectsFallback = true
		if forPreviews {
			query := "SELECT camera, start_time, end_time FROM recordings WHERE objects > 0" + camClause
			rows, err := database.SQL.Query(query, camArgs...)
			if err != nil {
				return WindowIndex{}, db.WrapBusy(err)
			}
			if err := scanWindowRows(rows, false, nil, detectionsRaw, ongoingRaw); err != nil {
				return WindowIndex{}, err
			}
		}
	}

	if policy.KeepRetained {
		query := "SELECT camera, start_time, end_time FROM event WHERE retain_indefinitely = 1" + camClause
		rows, err := database.SQL.Query(query, camArgs...)
		if err != nil {
			return WindowIndex{}, db.WrapBusy(err)
		}
		if err := scanWindowRows(rows, false, nil, retainedRaw, ongoingRaw); err != nil {
			return WindowIndex{}, err
		}
	}

	return WindowIndex{
		Ongoing:         buildCameraSets(ongoingRaw, policy.PadSeconds),
		Retained:        buildCameraSets(retainedRaw, policy.PadSeconds),
		Alerts:          buildCameraSets(alertsRaw, policy.PadSeconds),
		Detections:      buildCameraSets(detectionsRaw, policy.PadSeconds),
		ObjectsFallback: objectsFallback,
	}, nil
}

func scanWindowRows(rows *sql.Rows, hasSeverity bool, alerts, fallback, ongoing map[string][]rawWindow) error {
	defer rows.Close()
	for rows.Next() {
		var cam, sev string
		var rawStart, rawEnd any
		var err error
		if hasSeverity {
			err = rows.Scan(&cam, &rawStart, &rawEnd, &sev)
		} else {
			err = rows.Scan(&cam, &rawStart, &rawEnd)
		}
		if err != nil {
			return err
		}
		target := fallback
		if hasSeverity && sev == "alert" {
			target = alerts
		}
		if err := recordWindow(target, ongoing, cam, rawStart, rawEnd); err != nil {
			return err
		}
	}
	return db.WrapBusy(rows.Err())
}

func overlaps(sets map[string]IntervalSet, cand mover.Candidate) bool {
	set, ok := sets[cand.Camera]
	if !ok {
		return false
	}
	return set.Overlaps(cand.StartTime, cand.EndTime)
}

func pinReason(cand mover.Candidate, policy TierPolicy, windows WindowIndex, now float64, forPreviews bool) string {
	if overlaps(windows.Ongoing, cand) {
		return ReasonOngoing
	}
	if policy.KeepRetained && overlaps(windows.Retained, cand) {
		return ReasonRetained
	}
	baseAge, _ := policy.AgeForCamera(cand.Camera)

	if (policy.UsesAlertRules() || policy.UsesDetectionRules()) && overlaps(windows.Alerts, cand) {
		if policy.KeepAlerts || policy.KeepDetections {
			return ReasonAlert
		}
		alertAge := baseAge
		if policy.AlertsOlderThan != nil && *policy.AlertsOlderThan > alertAge {
			alertAge = *policy.AlertsOlderThan
		}
		if policy.DetectionsOlderThan != nil && *policy.DetectionsOlderThan > alertAge {
			alertAge = *policy.DetectionsOlderThan
		}
		if cand.EndTime >= now-alertAge {
			return ReasonAlert
		}
	}

	if policy.UsesDetectionRules() {
		var isDetection bool
		if windows.ObjectsFallback && !forPreviews {
			isDetection = cand.HasObjects && cand.Objects > 0
		} else {
			isDetection = overlaps(windows.Detections, cand)
		}
		if isDetection {
			if policy.KeepDetections {
				return ReasonDetection
			}
			detAge := baseAge
			if policy.DetectionsOlderThan != nil && *policy.DetectionsOlderThan > detAge {
				detAge = *policy.DetectionsOlderThan
			}
			if cand.EndTime >= now-detAge {
				return ReasonDetection
			}
		}
	}
	return ""
}

// EvaluatePolicy partitions candidates into movable segments and a summary of pinned ones.
func EvaluatePolicy(database *db.DB, candidates []mover.Candidate, policy TierPolicy, now float64, cameras []string, forPreviews bool) ([]mover.Candidate, *PinnedSummary, error) {
	summary := NewPinnedSummary()
	if !policy.Active() {
		copied := make([]mover.Candidate, len(candidates))
		copy(copied, candidates)
		return copied, summary, nil
	}
	windows, err := LoadWindows(database, policy, cameras, forPreviews)
	if err != nil {
		return nil, nil, err
	}
	summary.UsedObjectsFallback = windows.ObjectsFallback

	eligible := make([]mover.Candidate, 0, len(candidates))
	for _, cand := range candidates {
		if !policy.IsAgeEligible(cand.Camera, cand.EndTime, now) {
			continue
		}
		if policy.UsesPinning() {
			if reason := pinReason(cand, policy, windows, now, forPreviews); reason != "" {
				summary.Add(reason, cand.Size)
				continue
			}
		}
		eligible = append(eligible, cand)
	}
	return eligible, summary, nil
}
