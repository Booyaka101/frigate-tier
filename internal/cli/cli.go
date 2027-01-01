package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/mover"
	"github.com/Booyaka101/frigate-tier/internal/platform"
	"github.com/Booyaka101/frigate-tier/internal/policy"
	"github.com/Booyaka101/frigate-tier/internal/report"
	"github.com/Booyaka101/frigate-tier/internal/safety"
	"github.com/Booyaka101/frigate-tier/internal/syncscan"
)

// Version matches the release tag.
const Version = "2.1.0"

const (
	ExitOK          = 0
	ExitFailure     = 1
	ExitUsage       = 2
	ExitRefused     = 3
	ExitInterrupted = 130

	// Frigate stores round(bytes / 2**20, 2); epsilon absorbs float representation noise.
	SizeEpsilonMB = 1e-9
)

var (
	coldWriteCodes = map[string]bool{
		"unverified-container-path": true,
		"cold-under-media-root":     true,
	}
	durationRe    = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*([smhdw]?)\s*$`)
	durationUnits = map[string]float64{"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800, "": 1}
	sizeRe        = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*([KMGT]?)B?\s*(%?)\s*$`)
	sizeUnits     = map[string]float64{"": 1, "B": 1, "K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40}
)

// SizeSpec represents either an absolute byte count or a filesystem percentage.
type SizeSpec struct {
	Kind  string // "bytes" or "percent"
	Value float64
}

// ParseDuration parses a duration string with optional s, m, h, d, or w suffix.
func ParseDuration(text string) (float64, error) {
	m := durationRe.FindStringSubmatch(text)
	if m == nil {
		return 0, fmt.Errorf("%q is not a duration. Use a number with s, m, h, d or w, for example 3d or 36h.", text)
	}
	num, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, errors.New("duration must be finite")
		}
		return 0, fmt.Errorf("%q is not a duration.", text)
	}
	val := num * durationUnits[strings.ToLower(m[2])]
	if math.IsInf(val, 0) || math.IsNaN(val) {
		return 0, errors.New("duration must be finite")
	}
	return val, nil
}

// ParseSize parses a binary byte size (K, M, G, T, optional B) or percentage (0..100%).
func ParseSize(text string) (SizeSpec, error) {
	m := sizeRe.FindStringSubmatch(text)
	if m == nil {
		return SizeSpec{}, fmt.Errorf("%q is not a size. Use a number with K, M, G or T, or a percentage, for example 500G or 20%%.", text)
	}
	num, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return SizeSpec{}, errors.New("size must be finite")
		}
		return SizeSpec{}, fmt.Errorf("%q is not a size.", text)
	}
	unit := strings.ToUpper(m[2])
	if m[3] != "" {
		if unit != "" || num < 0 || num > 100 || math.IsNaN(num) || math.IsInf(num, 0) {
			return SizeSpec{}, fmt.Errorf("%q is not a percentage between 0 and 100", text)
		}
		return SizeSpec{Kind: "percent", Value: num}, nil
	}
	size := num * sizeUnits[unit]
	if math.IsInf(size, 0) || math.IsNaN(size) {
		return SizeSpec{}, errors.New("size must be finite")
	}
	return SizeSpec{Kind: "bytes", Value: size}, nil
}

// ParseCameraOlderThan parses repeatable CAMERA=DURATION overrides.
func ParseCameraOlderThan(specs []string) (map[string]float64, error) {
	out := make(map[string]float64, len(specs))
	for _, spec := range specs {
		cam, durText, ok := strings.Cut(spec, "=")
		cam = strings.TrimSpace(cam)
		if !ok || cam == "" || strings.TrimSpace(durText) == "" {
			return nil, fmt.Errorf("bad --camera-older-than %q, expected CAMERA=DURATION (for example front_door=3d)", spec)
		}
		if _, dup := out[cam]; dup {
			return nil, fmt.Errorf("duplicate --camera-older-than for camera %q", cam)
		}
		dur, err := ParseDuration(durText)
		if err != nil {
			return nil, err
		}
		out[cam] = dur
	}
	return out, nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type optionalString struct {
	val string
	set bool
}

func (o *optionalString) String() string { return o.val }
func (o *optionalString) Set(v string) error {
	o.val = v
	o.set = true
	return nil
}

type optionalInt struct {
	val int
	set bool
}

func (o *optionalInt) String() string {
	if !o.set {
		return ""
	}
	return strconv.Itoa(o.val)
}

func (o *optionalInt) Set(v string) error {
	n, err := strconv.Atoi(v)
	if err != nil {
		return fmt.Errorf("%q is not a valid integer", v)
	}
	if n < 1 {
		return fmt.Errorf("%d is not in the range x>=1", n)
	}
	o.val = n
	o.set = true
	return nil
}

type nonNegFloat struct {
	val float64
}

func (f *nonNegFloat) String() string { return strconv.FormatFloat(f.val, 'g', -1, 64) }
func (f *nonNegFloat) Set(v string) error {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return errors.New("must be finite and nonnegative")
	}
	f.val = n
	return nil
}

// Run executes the CLI and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	return RunContext(context.Background(), args, stdout, stderr)
}

// RunContext executes the CLI with cancellation propagated into relocation passes.
func RunContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printRootHelp(stdout)
		return ExitOK
	}
	if args[0] == "--version" {
		fmt.Fprintf(stdout, "frigate-tier, version %s\n", Version)
		return ExitOK
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "plan":
		return runRelocation(ctx, cmd, rest, false, stdout, stderr)
	case "move":
		return runRelocation(ctx, cmd, rest, false, stdout, stderr)
	case "restore":
		return runRelocation(ctx, cmd, rest, true, stdout, stderr)
	case "verify":
		return runVerify(rest, stdout, stderr)
	case "sync-report":
		return runSyncReport(rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Usage: frigate-tier [OPTIONS] COMMAND [ARGS]...\nTry 'frigate-tier --help' for help.\n\nError: No such command '%s'.\n", cmd)
		return ExitUsage
	}
}

func printRootHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage: frigate-tier [OPTIONS] COMMAND [ARGS]...

  Move old Frigate recordings to slower storage, keeping them playable.

Options:
  --version   Show the version and exit.
  -h, --help  Show this message and exit.

Commands:
  move         Move segments from the hot tier to the cold tier.
  plan         Show what would move, without touching anything.
  restore      Move segments back from the cold tier to the hot tier.
  sync-report  Show what Frigate's media sync would delete, without deleting anything.
  verify       Check every row under the cold root still has its file, at its recorded size.`)
}

type mediaPass struct {
	media string
	hot   string
	cold  string
}

func (p mediaPass) roots(restore bool) (string, string) {
	if restore {
		return p.cold, p.hot
	}
	return p.hot, p.cold
}

func runRelocation(ctx context.Context, cmd string, args []string, restore bool, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbPath          string
		media           = "recordings"
		cameras         stringList
		limit           optionalInt
		prefixes        stringList
		asJSON          bool
		hot             string
		cold            string
		previewHot      string
		previewCold     string
		olderThan       optionalString
		keepAlerts      bool
		keepDetections  bool
		keepRetained    bool
		alertsOlderThan optionalString
		detsOlderThan   optionalString
		padSeconds      = nonNegFloat{val: 10.0}
		cameraOlderThan stringList
		untilFree       optionalString
		minFreeOnCold   optionalString
		bandwidthLimit  optionalString
		commit          bool
		iKnow           bool
		progressEvery   = 500
	)

	fs.StringVar(&dbPath, "db", "", "Path to frigate.db (normally /config/frigate.db).")
	fs.StringVar(&media, "media", "recordings", "Which table and tree to work on (previews|recordings|all).")
	fs.Var(&cameras, "camera", "Limit to a camera. Repeatable.")
	fs.Var(&limit, "limit", "Stop after this many segments.")
	fs.Var(&prefixes, "db-path-prefix", "Rewrite paths written to the database (LOCAL=DATABASE). Repeatable.")
	fs.BoolVar(&asJSON, "json", false, "Print a JSON report.")
	fs.StringVar(&hot, "hot", "", "Hot tier root directory.")
	fs.StringVar(&cold, "cold", "", "Cold tier root directory.")
	fs.StringVar(&previewHot, "preview-hot", "", "Preview tree, required by --media all.")
	fs.StringVar(&previewCold, "preview-cold", "", "Where preview clips go, required by --media all.")
	fs.Var(&olderThan, "older-than", "Only segments that ended longer ago than this, for example 3d.")

	if !restore {
		fs.BoolVar(&keepAlerts, "keep-alerts", false, "Keep segments overlapping alert review segments indefinitely.")
		fs.BoolVar(&keepDetections, "keep-detections", false, "Keep segments overlapping alert or detection review segments indefinitely.")
		fs.BoolVar(&keepRetained, "keep-retained", false, "Keep segments overlapping retained events indefinitely.")
		fs.Var(&alertsOlderThan, "alerts-older-than", "Keep alert-overlapping segments hot until older than DURATION.")
		fs.Var(&detsOlderThan, "detections-older-than", "Keep detection-overlapping (and alert-overlapping) segments hot until older than DURATION.")
		fs.Var(&padSeconds, "pad-seconds", "Seconds to pad around each review segment or retained event.")
		fs.Var(&cameraOlderThan, "camera-older-than", "Override --older-than for one camera (CAMERA=DURATION). Repeatable.")
		fs.Var(&untilFree, "until-free", "Stop once hot filesystem has this much free (500G or 20%).")
		fs.Var(&minFreeOnCold, "min-free-on-cold", "Refuse move unless cold tier keeps this much free afterwards.")
	}
	if cmd == "move" || restore {
		fs.Var(&bandwidthLimit, "bandwidth-limit", "Cap the write rate to the cold tier, for example 50M.")
		fs.BoolVar(&commit, "commit", false, "Actually move the files. Without it this is a dry run.")
		fs.BoolVar(&iKnow, "i-know", false, "Acknowledge the overridable safety findings and proceed anyway.")
		fs.IntVar(&progressEvery, "progress-every", 500, "Print progress every N segments.")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: Got unexpected extra argument (%s)\n", strings.Join(fs.Args(), " "))
		return ExitUsage
	}
	if dbPath == "" || hot == "" || cold == "" || (!restore && !olderThan.set) {
		fmt.Fprintln(stderr, "Error: Missing required option (--db, --hot, --cold, and --older-than for plan/move).")
		return ExitUsage
	}
	if media != "recordings" && media != "previews" && media != "all" {
		fmt.Fprintf(stderr, "Error: Invalid value for '--media': %q is not one of 'previews', 'recordings', 'all'.\n", media)
		return ExitUsage
	}

	pathMap, err := safety.ParsePathMap(prefixes)
	if err != nil {
		return emitError(stdout, stderr, asJSON, ExitFailure, err)
	}
	var passes []mediaPass
	if media == "all" {
		if previewHot == "" || previewCold == "" {
			fmt.Fprintln(stderr, "Error: --media all needs --preview-hot and --preview-cold, because preview clips live under clips/previews and not under the recordings root.")
			return ExitUsage
		}
		passes = []mediaPass{
			{media: "recordings", hot: hot, cold: cold},
			{media: "previews", hot: previewHot, cold: previewCold},
		}
	} else {
		passes = []mediaPass{{media: media, hot: hot, cold: cold}}
	}

	now := float64(time.Now().UnixNano()) / 1e9
	var olderSec *float64
	var before *float64
	if olderThan.set {
		d, err := ParseDuration(olderThan.val)
		if err != nil {
			fmt.Fprintf(stderr, "Error: Invalid value for '--older-than': %s\n", err)
			return ExitUsage
		}
		olderSec = &d
		b := now - d
		before = &b
	}

	var pol policy.TierPolicy
	if !restore {
		if keepAlerts && alertsOlderThan.set {
			fmt.Fprintln(stderr, "Error: --keep-alerts and --alerts-older-than are mutually exclusive.")
			return ExitUsage
		}
		if keepDetections && detsOlderThan.set {
			fmt.Fprintln(stderr, "Error: --keep-detections and --detections-older-than are mutually exclusive.")
			return ExitUsage
		}
		if keepDetections && alertsOlderThan.set {
			fmt.Fprintln(stderr, "Error: --keep-detections already pins alerts indefinitely and cannot be combined with --alerts-older-than.")
			return ExitUsage
		}
		camOverrides, err := ParseCameraOlderThan(cameraOlderThan)
		if err != nil {
			fmt.Fprintf(stderr, "Error: %s\n", err)
			return ExitUsage
		}
		pol = policy.TierPolicy{
			OlderThan:       olderSec,
			CameraOlderThan: camOverrides,
			KeepAlerts:      keepAlerts,
			KeepDetections:  keepDetections,
			KeepRetained:    keepRetained,
			PadSeconds:      padSeconds.val,
		}
		if alertsOlderThan.set {
			d, err := ParseDuration(alertsOlderThan.val)
			if err != nil {
				fmt.Fprintf(stderr, "Error: Invalid value for '--alerts-older-than': %s\n", err)
				return ExitUsage
			}
			pol.AlertsOlderThan = &d
		}
		if detsOlderThan.set {
			d, err := ParseDuration(detsOlderThan.val)
			if err != nil {
				fmt.Fprintf(stderr, "Error: Invalid value for '--detections-older-than': %s\n", err)
				return ExitUsage
			}
			pol.DetectionsOlderThan = &d
		}
	}

	var freeTarget, coldFloor *SizeSpec
	if untilFree.set {
		s, err := ParseSize(untilFree.val)
		if err != nil {
			fmt.Fprintf(stderr, "Error: --until-free: %s\n", err)
			return ExitUsage
		}
		freeTarget = &s
	}
	if minFreeOnCold.set {
		s, err := ParseSize(minFreeOnCold.val)
		if err != nil {
			fmt.Fprintf(stderr, "Error: --min-free-on-cold: %s\n", err)
			return ExitUsage
		}
		coldFloor = &s
	}
	var limiter *mover.RateLimiter
	if bandwidthLimit.set {
		s, err := ParseSize(bandwidthLimit.val)
		if err != nil {
			fmt.Fprintf(stderr, "Error: --bandwidth-limit: %s\n", err)
			return ExitUsage
		}
		if s.Kind != "bytes" {
			fmt.Fprintln(stderr, "Error: --bandwidth-limit takes a size, not a percentage")
			return ExitUsage
		}
		limiter = mover.NewRateLimiter(s.Value)
	}

	// Audit every pass before touching anything so --media all cannot half-run.
	var findings []safety.Finding
	for _, job := range passes {
		for _, f := range safety.AuditRoots(job.hot, job.cold, pathMap, job.media).Findings {
			if !(restore && coldWriteCodes[f.Code]) {
				findings = append(findings, f)
			}
		}
	}
	if commit {
		var blocking []safety.Finding
		for _, f := range findings {
			if !(iKnow && f.Overridable) {
				blocking = append(blocking, f)
			}
		}
		if len(blocking) > 0 {
			return emitRefusal(stdout, stderr, asJSON, blocking)
		}
	} else {
		for _, f := range findings {
			fmt.Fprintln(stderr, f.Render(false))
		}
	}

	var lock *platform.Lock
	if commit {
		if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
			if _, openErr := db.Open(dbPath, false); openErr != nil {
				return emitError(stdout, stderr, asJSON, ExitFailure, openErr)
			}
		}
		var err error
		lock, err = platform.AcquireWriterLock(dbPath)
		if err != nil {
			return emitError(stdout, stderr, asJSON, ExitFailure, err)
		}
		defer lock.Close()
	}

	database, err := db.Open(dbPath, !commit)
	if err != nil {
		return emitError(stdout, stderr, asJSON, ExitFailure, err)
	}
	defer database.Close()

	if !restore && pol.UsesPinning() {
		if _, err := policy.ValidatePolicyTables(database, pol); err != nil {
			return emitError(stdout, stderr, asJSON, ExitFailure, err)
		}
	}

	payloads := make([]any, 0, len(passes))
	worst := ExitOK
	interrupted := false
	for _, job := range passes {
		if commit && ctx.Err() != nil {
			interrupted = true
			worst = ExitInterrupted
			if !asJSON {
				fmt.Fprintln(stderr, "interrupted: stopped cleanly at segment boundary")
			}
			break
		}
		code, payload, err := runOnePass(database, job, pathMap, passParams{
			ctx:           ctx,
			before:        before,
			now:           now,
			pol:           pol,
			cameras:       cameras,
			limit:         limit,
			commit:        commit,
			iKnow:         iKnow,
			asJSON:        asJSON,
			restore:       restore,
			progressEvery: progressEvery,
			freeTarget:    freeTarget,
			coldFloor:     coldFloor,
			limiter:       limiter,
			labelled:      len(passes) > 1,
		}, stdout, stderr)
		if err != nil {
			return emitError(stdout, stderr, asJSON, ExitFailure, err)
		}
		payloads = append(payloads, payload)
		if code > worst {
			worst = code
		}
		if code == ExitInterrupted {
			interrupted = true
			break
		}
	}

	if asJSON {
		var doc any
		if len(passes) == 1 {
			if len(payloads) == 1 {
				doc = payloads[0]
			} else {
				doc = struct {
					Interrupted bool `json:"interrupted"`
					ExitCode    int  `json:"exit_code"`
				}{Interrupted: true, ExitCode: ExitInterrupted}
			}
		} else {
			doc = struct {
				Media       string `json:"media"`
				Interrupted bool   `json:"interrupted,omitempty"`
				Passes      []any  `json:"passes"`
			}{Media: "all", Interrupted: interrupted, Passes: payloads}
		}
		writeJSON(stdout, doc)
	}
	return worst
}

type passParams struct {
	ctx           context.Context
	before        *float64
	now           float64
	pol           policy.TierPolicy
	cameras       []string
	limit         optionalInt
	commit        bool
	iKnow         bool
	asJSON        bool
	restore       bool
	progressEvery int
	freeTarget    *SizeSpec
	coldFloor     *SizeSpec
	limiter       *mover.RateLimiter
	labelled      bool
}

func runOnePass(database *db.DB, job mediaPass, pathMap safety.PathMap, p passParams, stdout, stderr io.Writer) (int, any, error) {
	sourceRoot, destRoot := job.roots(p.restore)
	dbRoot := pathMap.ToDB(sourceRoot)
	if p.labelled && !p.asJSON {
		fmt.Fprintf(stdout, "== %s ==\n", job.media)
	}

	policyActive := !p.restore && p.pol.Active()
	sqlBefore := p.before
	if !p.restore && p.pol.HasAgeOverrides() {
		sqlBefore = p.pol.SQLBefore(p.now, p.cameras)
	}
	selectOpts := mover.SelectOptions{
		Before:   sqlBefore,
		Cameras:  p.cameras,
		Limit:    p.limit.val,
		HasLimit: !policyActive && p.limit.set,
	}
	rows, err := mover.SelectRows(database, job.media, dbRoot, selectOpts)
	if err != nil {
		return ExitFailure, nil, err
	}
	if !p.restore && p.pol.HasAgeOverrides() {
		filtered := rows[:0]
		for _, r := range rows {
			if p.pol.IsAgeEligible(r.Camera, r.EndTime, p.now) {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	}
	candidates, err := mover.Scan(rows, pathMap)
	if err != nil {
		return ExitFailure, nil, err
	}

	var pinned *policy.PinnedSummary
	if !p.restore && p.pol.UsesPinning() {
		candidates, pinned, err = policy.EvaluatePolicy(database, candidates, p.pol, p.now, p.cameras, job.media == "previews")
		if err != nil {
			return ExitFailure, nil, err
		}
	} else {
		pinned = policy.NewPinnedSummary()
	}
	showPinned := !p.restore && (p.pol.UsesPinning() || pinned.Segments() > 0)
	var jsonPinned *report.PinnedJSON
	if !p.restore {
		jsonPinned = report.BuildPinnedJSON(pinned)
	}

	if p.freeTarget != nil {
		if mover.SameFilesystem(sourceRoot, destRoot) {
			f := safety.Finding{
				Severity: safety.SeverityWarning,
				Code:     "one-filesystem",
				Summary:  "both tiers are on the same filesystem.",
				Detail:   fmt.Sprintf("%s and %s share a device, so moving between them frees no space and --until-free can never be satisfied.", sourceRoot, destRoot),
			}
			fmt.Fprintln(stderr, f.Render(false))
		}
		available, err := mover.FreeBytes(sourceRoot)
		if err != nil {
			return ExitFailure, nil, err
		}
		target, err := resolveSize(*p.freeTarget, sourceRoot)
		if err != nil {
			return ExitFailure, nil, err
		}
		candidates = mover.TrimToFreeTarget(candidates, available, target)
		if available >= target {
			note := fmt.Sprintf("%s already free on %s, nothing to move", report.HumanBytes(float64(available)), sourceRoot)
			echoEmpty(stdout, note, p.asJSON, !p.commit, showPinned, pinned)
			return ExitOK, report.EmptyJSON{Segments: 0, Cameras: []report.CameraJSON{}, Note: note, Pinned: jsonPinned}, nil
		}
	}

	if policyActive && p.limit.set && len(candidates) > p.limit.val {
		candidates = candidates[:p.limit.val]
	}

	if len(candidates) == 0 {
		var note string
		if pinned.Segments() > 0 {
			note = fmt.Sprintf("all %d eligible segments are pinned by policy, nothing to move", pinned.Segments())
		} else {
			flagName := "--hot"
			if p.restore {
				flagName = "--cold"
			}
			note, err = noRowsHint(database, []string{job.media}, dbRoot, pathMap, flagName, pathMap.ToDB(destRoot))
			if err != nil {
				return ExitFailure, nil, err
			}
		}
		echoEmpty(stdout, note, p.asJSON, !p.commit, showPinned, pinned)
		return ExitOK, report.EmptyJSON{Segments: 0, Cameras: []report.CameraJSON{}, Note: note, Pinned: jsonPinned}, nil
	}

	if shortfall := coldHeadroom(candidates, destRoot, p.coldFloor); shortfall != nil {
		blocked := p.commit && !p.iKnow
		fmt.Fprintln(stderr, shortfall.Render(blocked))
		if blocked {
			fmt.Fprintln(stderr, "nothing was moved. Pass --i-know to go ahead anyway.")
			return ExitRefused, report.RefusedJSON{Segments: len(candidates), Refused: shortfall.Message(), Pinned: jsonPinned}, nil
		}
	}

	direction := "move"
	if p.restore {
		direction = "restore"
	}
	if !p.commit {
		var pForJSON *policy.PinnedSummary
		if !p.restore {
			pForJSON = pinned
		}
		payload := report.CandidatesPayload(candidates, direction, job.media, pForJSON)
		if !p.asJSON {
			fmt.Fprintln(stdout, report.PlanTable(candidates))
			if showPinned {
				fmt.Fprintln(stdout, report.PinnedSummaryLine(pinned))
			}
			if note := report.MissingNote(candidates); note != "" {
				fmt.Fprintln(stderr, note)
			}
			fmt.Fprintln(stdout, "dry run - nothing moved")
		}
		return ExitOK, payload, nil
	}

	if note := report.MissingNote(candidates); note != "" && !p.asJSON {
		fmt.Fprintln(stderr, note)
	}
	var pForJSON *policy.PinnedSummary
	if !p.restore {
		pForJSON = pinned
	}
	var swept []string
	var relReport *mover.RelocationReport
	if p.ctx.Err() != nil {
		relReport = &mover.RelocationReport{
			PrunedDirs:      []string{},
			OrphanedSources: []string{},
			Interrupted:     true,
		}
	} else {
		swept = mover.SweepStaleParts(mover.DestinationDirs(candidates, sourceRoot, destRoot), time.Hour)
		if len(swept) > 0 && !p.asJSON {
			fmt.Fprintf(stdout, "removed %d stale .part files from an earlier run\n", len(swept))
		}

		var onProgress func(int, int)
		if !p.asJSON {
			onProgress = func(done, total int) {
				fmt.Fprintf(stdout, "  %d/%d segments\n", done, total)
			}
		}
		relReport, err = mover.Relocate(database, job.media, candidates, sourceRoot, destRoot, pathMap, mover.RelocateOptions{
			Context:       p.ctx,
			OnProgress:    onProgress,
			ProgressEvery: p.progressEvery,
			Limiter:       p.limiter,
		})
		if err != nil {
			return ExitFailure, nil, err
		}
	}

	payload := report.MovePayload(relReport, direction, job.media, swept, pForJSON)
	if !p.asJSON {
		for _, line := range report.FailureLines(relReport, 20) {
			fmt.Fprintln(stderr, line)
		}
		if len(relReport.PrunedDirs) > 0 {
			fmt.Fprintf(stdout, "pruned %d empty directories\n", len(relReport.PrunedDirs))
		}
		fmt.Fprintln(stdout, report.MoveSummary(relReport))
		if relReport.Interrupted {
			fmt.Fprintln(stderr, "interrupted: stopped cleanly at segment boundary")
		}
		if showPinned {
			fmt.Fprintln(stdout, report.PinnedSummaryLine(pinned))
		}
	}
	if relReport.Interrupted {
		return ExitInterrupted, payload, nil
	}
	if relReport.Failures() > 0 {
		return ExitFailure, payload, nil
	}
	return ExitOK, payload, nil
}

func echoEmpty(stdout io.Writer, note string, asJSON, table, showPinned bool, pinned *policy.PinnedSummary) {
	if asJSON {
		return
	}
	if table {
		fmt.Fprintln(stdout, report.PlanTable(nil))
	}
	if showPinned && pinned != nil {
		fmt.Fprintln(stdout, report.PinnedSummaryLine(pinned))
	}
	fmt.Fprintln(stdout, note)
}

func resolveSize(spec SizeSpec, root string) (uint64, error) {
	if spec.Kind == "bytes" {
		if math.IsNaN(spec.Value) || math.IsInf(spec.Value, 0) || spec.Value < 0 || spec.Value >= 0x1p64 {
			return 0, fmt.Errorf("size %g exceeds supported uint64 byte range", spec.Value)
		}
		return uint64(spec.Value), nil
	}
	total, err := mover.TotalBytes(root)
	if err != nil {
		return 0, err
	}
	scaled := float64(total) * spec.Value / 100.0
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled < 0 || scaled >= 0x1p64 {
		return 0, fmt.Errorf("resolved percentage %g%% exceeds supported uint64 byte range", spec.Value)
	}
	return uint64(scaled), nil
}

func coldHeadroom(candidates []mover.Candidate, destRoot string, floor *SizeSpec) *safety.Finding {
	var payload uint64
	for _, c := range candidates {
		if c.Size > 0 {
			payload += uint64(c.Size)
		}
	}
	available, err := mover.FreeBytes(destRoot)
	if err != nil {
		return &safety.Finding{
			Severity:    safety.SeverityError,
			Code:        "cold-space-unknown",
			Summary:     "cannot read the free space on the cold tier.",
			Detail:      fmt.Sprintf("%s: %s", destRoot, err),
			Overridable: true,
		}
	}
	var wanted uint64
	if floor != nil {
		wanted, err = resolveSize(*floor, destRoot)
		if err != nil {
			return &safety.Finding{
				Severity:    safety.SeverityError,
				Code:        "cold-space-unknown",
				Summary:     "cannot read the free space on the cold tier.",
				Detail:      fmt.Sprintf("%s: %s", destRoot, err),
				Overridable: true,
			}
		}
	}
	if available >= payload && available-payload >= wanted {
		return nil
	}
	floorText := ""
	if wanted > 0 {
		floorText = fmt.Sprintf(", leaving less than the %s floor", report.HumanBytes(float64(wanted)))
	}
	return &safety.Finding{
		Severity: safety.SeverityError,
		Code:     "cold-tier-too-small",
		Summary:  "the cold tier does not have room for this move.",
		Detail: fmt.Sprintf(
			"%s has %s free and this move would write %s%s. Narrow it with --limit, a longer --older-than or --until-free.",
			destRoot, report.HumanBytes(float64(available)), report.HumanBytes(float64(payload)), floorText,
		),
		Overridable: true,
	}
}

func noRowsHint(database *db.DB, tables []string, dbRoot string, pathMap safety.PathMap, flagName, destination string) (string, error) {
	hint := fmt.Sprintf("no rows under %s", dbRoot)
	if destination != "" {
		for _, table := range tables {
			existing, err := mover.SelectRows(database, table, destination, mover.SelectOptions{Limit: 1, HasLimit: true})
			if err != nil {
				return "", err
			}
			if len(existing) > 0 {
				return fmt.Sprintf("%s; the rows already sit under %s, nothing to do", hint, destination), nil
			}
		}
	}
	for _, table := range tables {
		sample, err := database.SamplePath(table)
		if err != nil {
			return "", err
		}
		if sample != "" {
			fix := fmt.Sprintf("check %s, or add --db-path-prefix", flagName)
			if !pathMap.Empty() {
				fix = "check the LOCAL side of --db-path-prefix"
			}
			return fmt.Sprintf("%s. The database stores paths like %s, so %s.", hint, sample, fix), nil
		}
	}
	return hint, nil
}

func runVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbPath      string
		cold        string
		cameras     stringList
		limit       optionalInt
		prefixes    stringList
		toleranceMB = nonNegFloat{val: 0.0}
		asJSON      bool
	)
	fs.StringVar(&dbPath, "db", "", "Path to frigate.db.")
	fs.StringVar(&cold, "cold", "", "Cold tier root directory.")
	fs.Var(&cameras, "camera", "Limit to a camera. Repeatable.")
	fs.Var(&limit, "limit", "Stop after this many segments per table.")
	fs.Var(&prefixes, "db-path-prefix", "Rewrite paths written to the database (LOCAL=DATABASE). Repeatable.")
	fs.Var(&toleranceMB, "tolerance-mb", "Allowed difference between the recorded segment_size and the file.")
	fs.BoolVar(&asJSON, "json", false, "Print a JSON report.")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: Got unexpected extra argument (%s)\n", strings.Join(fs.Args(), " "))
		return ExitUsage
	}
	if dbPath == "" || cold == "" {
		fmt.Fprintln(stderr, "Error: Missing required option (--db, --cold).")
		return ExitUsage
	}

	pathMap, err := safety.ParsePathMap(prefixes)
	if err != nil {
		return emitError(stdout, stderr, asJSON, ExitFailure, err)
	}
	database, err := db.Open(dbPath, true)
	if err != nil {
		return emitError(stdout, stderr, asJSON, ExitFailure, err)
	}
	defer database.Close()

	dbRoot := pathMap.ToDB(filepath.Clean(cold))
	checked := 0
	hint := ""
	problems := []report.VerifyProblem{}
	allowed := math.Max(toleranceMB.val, SizeEpsilonMB)

	for _, table := range db.RequiredMediaTables {
		rows, err := mover.SelectRows(database, table, dbRoot, mover.SelectOptions{
			Cameras:  cameras,
			Limit:    limit.val,
			HasLimit: limit.set,
		})
		if err != nil {
			return emitError(stdout, stderr, asJSON, ExitFailure, err)
		}
		for _, row := range rows {
			checked++
			local := pathMap.FromDB(row.Path)
			info, err := os.Stat(local)
			if err != nil {
				problems = append(problems, verifyStatProblem(row.Path, local, err))
				continue
			}
			if !info.Mode().IsRegular() {
				problems = append(problems, report.VerifyProblem{
					DBPath: row.Path, LocalPath: local, Kind: "not-a-file", Detail: fmt.Sprintf("not a regular file: %s", local),
				})
				continue
			}
			if table != "recordings" || !row.HasSegSize || row.SegmentSize == 0 {
				continue
			}
			actualMB := report.RoundDecimals(float64(info.Size())/float64(1<<20), 2)
			if math.Abs(actualMB-row.SegmentSize) > allowed {
				problems = append(problems, report.VerifyProblem{
					DBPath:    row.Path,
					LocalPath: local,
					Kind:      "size-mismatch",
					Detail:    fmt.Sprintf("database says %s MB, file is %s MB", report.FormatPyFloat(row.SegmentSize), report.FormatPyFloat(actualMB)),
				})
			}
		}
	}
	if checked == 0 {
		hint, err = noRowsHint(database, db.RequiredMediaTables, dbRoot, pathMap, "--cold", "")
		if err != nil {
			return emitError(stdout, stderr, asJSON, ExitFailure, err)
		}
	}

	if asJSON {
		writeJSON(stdout, struct {
			Cold     string                 `json:"cold"`
			DBRoot   string                 `json:"db_root"`
			Checked  int                    `json:"checked"`
			Note     string                 `json:"note"`
			Problems []report.VerifyProblem `json:"problems"`
		}{Cold: cold, DBRoot: dbRoot, Checked: checked, Note: hint, Problems: problems})
	} else {
		for _, line := range report.VerifyLines(problems, 20) {
			fmt.Fprintln(stderr, line)
		}
		if checked == 0 {
			fmt.Fprintf(stdout, "nothing to verify: %s\n", hint)
		} else {
			fmt.Fprintf(stdout, "checked %d rows under %s, %d problems\n", checked, dbRoot, len(problems))
		}
	}
	if len(problems) > 0 {
		return ExitFailure
	}
	return ExitOK
}

func runSyncReport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sync-report", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbPath         string
		recordingsRoot string
		previewsRoot   string
		prefixes       stringList
		asJSON         bool
	)
	fs.StringVar(&dbPath, "db", "", "Path to frigate.db.")
	fs.StringVar(&recordingsRoot, "recordings-root", "", "Frigate's recordings root, as this machine sees it.")
	fs.StringVar(&previewsRoot, "previews-root", "", "Frigate's clips/previews root, as this machine sees it.")
	fs.Var(&prefixes, "db-path-prefix", "Rewrite paths written to the database (LOCAL=DATABASE). Repeatable.")
	fs.BoolVar(&asJSON, "json", false, "Print a JSON report.")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: Got unexpected extra argument (%s)\n", strings.Join(fs.Args(), " "))
		return ExitUsage
	}
	if dbPath == "" || recordingsRoot == "" {
		fmt.Fprintln(stderr, "Error: Missing required option (--db, --recordings-root).")
		return ExitUsage
	}

	pathMap, err := safety.ParsePathMap(prefixes)
	if err != nil {
		return emitError(stdout, stderr, asJSON, ExitFailure, err)
	}
	database, err := db.Open(dbPath, true)
	if err != nil {
		return emitError(stdout, stderr, asJSON, ExitFailure, err)
	}
	defer database.Close()

	roots := []struct{ media, root string }{{"recordings", recordingsRoot}}
	if previewsRoot != "" {
		roots = append(roots, struct{ media, root string }{"previews", previewsRoot})
	}
	scans := make([]*syncscan.SyncScan, 0, len(roots))
	for _, r := range roots {
		s, err := syncscan.Scan(database, r.media, r.root, pathMap)
		if err != nil {
			return emitError(stdout, stderr, asJSON, ExitFailure, err)
		}
		scans = append(scans, s)
	}

	totalDelete := 0
	for _, s := range scans {
		totalDelete += s.WouldDelete()
	}
	if asJSON {
		payloads := make([]syncscan.Payload, len(scans))
		for i, s := range scans {
			payloads[i] = s.ToPayload()
		}
		writeJSON(stdout, struct {
			Scans       []syncscan.Payload `json:"scans"`
			WouldDelete int                `json:"would_delete"`
		}{Scans: payloads, WouldDelete: totalDelete})
	} else {
		for _, line := range syncscan.Render(scans) {
			fmt.Fprintln(stdout, line)
		}
	}
	if totalDelete > 0 {
		return ExitFailure
	}
	return ExitOK
}

func verifyStatProblem(dbPath, local string, err error) report.VerifyProblem {
	if errors.Is(err, os.ErrPermission) {
		return report.VerifyProblem{
			DBPath:    dbPath,
			LocalPath: local,
			Kind:      "permission-denied",
			Detail:    fmt.Sprintf("cannot inspect %s: %s", local, err),
		}
	}
	return report.VerifyProblem{
		DBPath:    dbPath,
		LocalPath: local,
		Kind:      "missing",
		Detail:    fmt.Sprintf("no file at %s", local),
	}
}

func emitError(stdout, stderr io.Writer, asJSON bool, code int, err error) int {
	fmt.Fprintf(stderr, "error: %s\n", err)
	if asJSON {
		writeJSON(stdout, struct {
			Error    string `json:"error"`
			ExitCode int    `json:"exit_code"`
		}{Error: err.Error(), ExitCode: code})
	}
	return code
}

func emitRefusal(stdout, stderr io.Writer, asJSON bool, findings []safety.Finding) int {
	for _, f := range findings {
		fmt.Fprintln(stderr, f.Render(true))
	}
	fmt.Fprintln(stderr, "nothing was moved.")
	if asJSON {
		writeJSON(stdout, struct {
			Refused  bool             `json:"refused"`
			ExitCode int              `json:"exit_code"`
			Findings []safety.Finding `json:"findings"`
		}{Refused: true, ExitCode: ExitRefused, Findings: findings})
	}
	return ExitRefused
}

func writeJSON(w io.Writer, value any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(value)
}
