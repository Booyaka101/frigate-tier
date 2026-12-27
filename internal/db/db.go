package db

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const BusyTimeoutMS = 15000

var (
	// ErrDatabaseBusy signals SQLite remained locked beyond busy_timeout.
	ErrDatabaseBusy = errors.New("database stayed locked past busy_timeout")
	// RequiredMediaTables are the Frigate tables required on every run.
	RequiredMediaTables = []string{"recordings", "previews"}
	// OptionalPolicyTables are read-only tables used for pinning (Frigate 0.14+ for reviewsegment).
	OptionalPolicyTables = []string{"reviewsegment", "event"}
)

// DB wraps an open Frigate SQLite connection without creating or migrating tables.
type DB struct {
	SQL      *sql.DB
	Path     string
	ReadOnly bool
}

// IsBusy reports whether err indicates a SQLite locked or busy condition.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "locked") || strings.Contains(msg, "busy")
}

// WrapBusy converts SQLite locked/busy errors into the friendly ErrDatabaseBusy message.
func WrapBusy(err error) error {
	if err == nil {
		return nil
	}
	if IsBusy(err) {
		return fmt.Errorf(
			"the Frigate database stayed locked for longer than busy_timeout (15s). Frigate is probably mid-write; try again, or run with a smaller --limit.: %w",
			ErrDatabaseBusy,
		)
	}
	return err
}

// FileURI builds an RFC 8089 file: URI safe for paths containing #, ?, %, or spaces.
func FileURI(dbPath string, readOnly bool) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{
		Scheme: "file",
		Path:   slash,
	}
	if readOnly {
		u.RawQuery = fmt.Sprintf("mode=ro&_pragma=busy_timeout(%d)", BusyTimeoutMS)
	} else {
		u.RawQuery = fmt.Sprintf("_pragma=journal_mode(wal)&_pragma=busy_timeout(%d)", BusyTimeoutMS)
	}
	return u.String(), nil
}

// Open opens an existing Frigate SQLite database without altering its schema.
// Read-only opens never use immutable=1 because Frigate may still be writing WAL.
func Open(dbPath string, readOnly bool) (*DB, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("database not found: %s", dbPath)
		}
		return nil, fmt.Errorf("could not open %s: %w", dbPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("database path is a directory: %s", dbPath)
	}
	if !readOnly {
		probe, err := os.OpenFile(dbPath, os.O_RDWR, 0)
		if err != nil {
			return nil, fmt.Errorf("database is not writable: %s (frigate-tier has to UPDATE the path column)", dbPath)
		}
		_ = probe.Close()
	}

	dsn, err := FileURI(dbPath, readOnly)
	if err != nil {
		return nil, fmt.Errorf("could not open %s: %w", dbPath, err)
	}
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("could not open %s: %w", dbPath, err)
	}
	// Single connection keeps WAL/busy_timeout and per-segment transactions deterministic.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	handle := &DB{SQL: sqlDB, Path: dbPath, ReadOnly: readOnly}
	var missing []string
	for _, table := range RequiredMediaTables {
		exists, err := handle.TableExists(table)
		if err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("could not open %s: %w", dbPath, err)
		}
		if !exists {
			missing = append(missing, table)
		}
	}
	if len(missing) > 0 {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("%s has no %s table - is this a Frigate database?", dbPath, strings.Join(missing, ", "))
	}
	return handle, nil
}

// Close closes the underlying SQLite connection.
func (d *DB) Close() error {
	if d == nil || d.SQL == nil {
		return nil
	}
	return d.SQL.Close()
}

// TableExists checks sqlite_master for a table name.
func (d *DB) TableExists(name string) (bool, error) {
	var found string
	err := d.SQL.QueryRow(
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?",
		name,
	).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, WrapBusy(err)
	}
	return true, nil
}

// TableColumns returns the set of column names on tableName, or an empty map if absent.
func (d *DB) TableColumns(tableName string) (map[string]bool, error) {
	exists, err := d.TableExists(tableName)
	if err != nil || !exists {
		return map[string]bool{}, err
	}
	// tableName is always an internal constant (recordings, previews, reviewsegment, event).
	rows, err := d.SQL.Query(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return nil, WrapBusy(err)
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// AvailablePolicyTables reports which optional policy tables exist.
func (d *DB) AvailablePolicyTables() (map[string]bool, error) {
	out := make(map[string]bool, len(OptionalPolicyTables))
	for _, name := range OptionalPolicyTables {
		ok, err := d.TableExists(name)
		if err != nil {
			return nil, err
		}
		out[name] = ok
	}
	return out, nil
}

// SamplePath returns one stored path from table, or empty string if the table is empty.
func (d *DB) SamplePath(table string) (string, error) {
	var sample string
	err := d.SQL.QueryRow(fmt.Sprintf("SELECT path FROM %s LIMIT 1", table)).Scan(&sample)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sample, WrapBusy(err)
}

var timestampLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

// AsEpoch converts a SQLite timestamp column value (numeric epoch or timestamp string) to float64.
func AsEpoch(value any) (float64, bool, error) {
	if value == nil {
		return 0, false, nil
	}
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false, fmt.Errorf("timestamp must be finite, got %v", v)
		}
		return v, true, nil
	case int64:
		return float64(v), true, nil
	case int:
		return float64(v), true, nil
	case []byte:
		return AsEpoch(string(v))
	case string:
		trimmed := strings.TrimSpace(v)
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return 0, false, fmt.Errorf("timestamp must be finite, got %q", v)
			}
			return f, true, nil
		}
		for _, layout := range timestampLayouts {
			if t, err := time.Parse(layout, trimmed); err == nil {
				return float64(t.UnixNano()) / 1e9, true, nil
			}
		}
		return 0, false, fmt.Errorf("cannot parse timestamp %q", v)
	default:
		return 0, false, fmt.Errorf("unsupported timestamp type %T", value)
	}
}
