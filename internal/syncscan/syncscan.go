package syncscan

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Booyaka101/frigate-tier/internal/db"
	"github.com/Booyaka101/frigate-tier/internal/mover"
	"github.com/Booyaka101/frigate-tier/internal/report"
	"github.com/Booyaka101/frigate-tier/internal/safety"
)

// SafetyThreshold matches Frigate's frigate/util/media.py SAFETY_THRESHOLD.
const SafetyThreshold = 0.5

// SyncScan holds the read-only comparison between database rows and disk files for one media root.
type SyncScan struct {
	Media       string
	Root        string
	Rows        int
	Files       int
	OrphanRows  []string
	OrphanFiles []string
	Partials    []string
}

func (s *SyncScan) RowRatio() float64 {
	if s.Rows == 0 {
		return 0
	}
	return float64(len(s.OrphanRows)) / float64(s.Rows)
}

func (s *SyncScan) FileRatio() float64 {
	if s.Files == 0 {
		return 0
	}
	return float64(len(s.OrphanFiles)) / float64(s.Files)
}

func (s *SyncScan) WouldDelete() int {
	return len(s.OrphanRows) + len(s.OrphanFiles)
}

// WouldAbort reports whether either deletion ratio exceeds Frigate's 50% safety abort threshold.
func (s *SyncScan) WouldAbort() bool {
	return s.RowRatio() > SafetyThreshold || s.FileRatio() > SafetyThreshold
}

// Payload is the JSON shape emitted by sync-report.
type Payload struct {
	Media         string   `json:"media"`
	Root          string   `json:"root"`
	Rows          int      `json:"rows"`
	Files         int      `json:"files"`
	OrphanRows    []string `json:"orphan_rows"`
	OrphanFiles   []string `json:"orphan_files"`
	StalePartials []string `json:"stale_partials"`
	RowRatio      float64  `json:"row_ratio"`
	FileRatio     float64  `json:"file_ratio"`
	WouldDelete   int      `json:"would_delete"`
	WouldAbort    bool     `json:"would_abort"`
}

// ToPayload converts a SyncScan into its JSON payload.
func (s *SyncScan) ToPayload() Payload {
	return Payload{
		Media:         s.Media,
		Root:          s.Root,
		Rows:          s.Rows,
		Files:         s.Files,
		OrphanRows:    s.OrphanRows,
		OrphanFiles:   s.OrphanFiles,
		StalePartials: s.Partials,
		RowRatio:      report.RoundDecimals(s.RowRatio(), 4),
		FileRatio:     report.RoundDecimals(s.FileRatio(), 4),
		WouldDelete:   s.WouldDelete(),
		WouldAbort:    s.WouldAbort(),
	}
}

func recordingFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		files = append(files, p)
		return nil
	})
	return files, err
}

func previewFiles(root string) ([]string, error) {
	// sync_previews only lists CLIPS_DIR/previews/<camera>/*.mp4, one level deep.
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var files []string
	for _, cam := range entries {
		camPath := filepath.Join(root, cam.Name())
		info, err := os.Stat(camPath)
		if err != nil || !info.IsDir() {
			continue
		}
		items, err := os.ReadDir(camPath)
		if err != nil {
			return nil, err
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
		for _, item := range items {
			matched, _ := path.Match("*.mp4", item.Name())
			if !matched {
				continue
			}
			full := filepath.Join(camPath, item.Name())
			finfo, err := os.Stat(full)
			if err == nil && finfo.Mode().IsRegular() {
				files = append(files, full)
			}
		}
	}
	return files, nil
}

// Scan compares every row of media's table against files under root without modifying disk or DB.
func Scan(database *db.DB, media, root string, pathMap safety.PathMap) (*SyncScan, error) {
	result := &SyncScan{
		Media:       media,
		Root:        root,
		OrphanRows:  []string{},
		OrphanFiles: []string{},
		Partials:    []string{},
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("media root is missing or not a directory: %s", root)
	}

	rows, err := database.SQL.Query(fmt.Sprintf("SELECT path FROM %s", media))
	if err != nil {
		return nil, db.WrapBusy(err)
	}
	stored := map[string]struct{}{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return nil, err
		}
		stored[p] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return nil, db.WrapBusy(err)
	}
	if err := rows.Err(); err != nil {
		return nil, db.WrapBusy(err)
	}
	result.Rows = len(stored)

	// Unlike recordings sync, previews sync only deletes orphan files, not rows.
	if media == "recordings" {
		dbPaths := make([]string, 0, len(stored))
		for p := range stored {
			dbPaths = append(dbPaths, p)
		}
		sort.Strings(dbPaths)
		for _, dbPath := range dbPaths {
			local := pathMap.FromDB(dbPath)
			if _, err := os.Stat(local); err != nil {
				if errors.Is(err, os.ErrPermission) {
					return nil, fmt.Errorf("cannot inspect %s: %w", local, err)
				}
				result.OrphanRows = append(result.OrphanRows, dbPath)
			}
		}
	}

	var files []string
	if media == "recordings" {
		files, err = recordingFiles(root)
	} else {
		files, err = previewFiles(root)
	}
	if err != nil {
		return nil, err
	}
	for _, local := range files {
		if strings.HasSuffix(filepath.Base(local), mover.PartSuffix) {
			result.Partials = append(result.Partials, local)
		}
		result.Files++
		if _, ok := stored[pathMap.ToDB(local)]; !ok {
			result.OrphanFiles = append(result.OrphanFiles, local)
		}
	}
	sort.Strings(result.OrphanFiles)
	sort.Strings(result.Partials)
	return result, nil
}

func tally(label string, count int, ratio float64) string {
	return fmt.Sprintf("  %-50s%6d  (%.1f%%)", label, count, ratio*100)
}

// Render formats scan results into the human-readable sync-report output.
func Render(scans []*SyncScan) []string {
	var lines []string
	total := 0
	for _, s := range scans {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, fmt.Sprintf("%s: %d rows, %d files under %s", s.Media, s.Rows, s.Files, s.Root))
		if s.Media == "recordings" {
			lines = append(lines, tally("rows whose file is missing (sync deletes the row):", len(s.OrphanRows), s.RowRatio()))
		}
		lines = append(lines, tally("files with no row (sync unlinks the file):", len(s.OrphanFiles), s.FileRatio()))
		if len(s.Partials) > 0 {
			lines = append(lines, fmt.Sprintf("  %-50s%6d", "leftover frigate-tier .part files:", len(s.Partials)))
		}
		if s.WouldAbort() {
			lines = append(lines, safety.Indent(
				"Over the 50% threshold, so a normal media sync would abort rather than delete. That usually means a wrong path, not genuinely missing media.",
				"  ",
			))
		}
		total += s.WouldDelete()
	}
	lines = append(lines, "")
	if total == 0 {
		lines = append(lines, "media sync would delete nothing")
	} else {
		lines = append(lines, fmt.Sprintf("media sync would delete %d items", total))
	}
	return lines
}
