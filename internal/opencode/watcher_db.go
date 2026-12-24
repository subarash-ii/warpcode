package opencode

import (
	"context"
	"crypto/sha1" //nolint:gosec // Fingerprints are dedup keys, not security primitives.
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // Register the pure-Go SQLite driver.

	"github.com/subarash-ii/warpcode/internal/quota"
)

const (
	defaultDBBusyTimeout = 5 * time.Second

	dbMatchCondition = `(
		data LIKE '%provider.free-limit%'
		OR CASE WHEN json_valid(data) THEN
			json_extract(data, '$.status') = 'error'
			AND json_extract(data, '$.code') = 'quota'
		ELSE 0 END
	)`
)

var dbCandidateTables = []string{"session_message", "message"}

// DBWatcherOptions configures a DBWatcher.
type DBWatcherOptions struct {
	// Path is the OpenCode SQLite database file to poll.
	Path string
	// PollInterval is how often the database is queried.
	PollInterval time.Duration
	// DedupWindow bounds how long a row that disappeared from results can
	// reappear without emitting another signal.
	DedupWindow time.Duration
	// BusyTimeout is the SQLite busy timeout; defaults to 5s.
	BusyTimeout time.Duration
	// Logger receives diagnostics. Defaults to slog.Default.
	Logger *slog.Logger
}

// DBWatcher polls the OpenCode SQLite database read-only and emits quota
// signals for rows that indicate quota exhaustion.
type DBWatcher struct {
	path         string
	pollInterval time.Duration
	dedupWindow  time.Duration
	busyTimeout  time.Duration
	logger       *slog.Logger
	now          func() time.Time
}

// NewDBWatcher validates opts and returns a watcher for the configured SQLite
// database.
func NewDBWatcher(opts DBWatcherOptions) (*DBWatcher, error) {
	if opts.Path == "" {
		return nil, errors.New("db watcher: path is required")
	}
	if opts.PollInterval <= 0 {
		return nil, errors.New("db watcher: poll interval must be greater than 0")
	}
	if opts.DedupWindow <= 0 {
		return nil, errors.New("db watcher: dedup window must be greater than 0")
	}
	if opts.BusyTimeout < 0 {
		return nil, errors.New("db watcher: busy timeout must not be negative")
	}
	busyTimeout := opts.BusyTimeout
	if busyTimeout == 0 {
		busyTimeout = defaultDBBusyTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &DBWatcher{
		path:         opts.Path,
		pollInterval: opts.PollInterval,
		dedupWindow:  opts.DedupWindow,
		busyTimeout:  busyTimeout,
		logger:       logger,
		now:          time.Now,
	}, nil
}

// Watch starts polling the database and returns a channel that emits a quota
// signal for every newly observed matching row. The channel is closed when ctx
// is canceled. It returns an error if the database cannot be opened.
func (w *DBWatcher) Watch(ctx context.Context) (<-chan quota.Signal, error) {
	if _, err := os.Stat(w.path); err != nil {
		return nil, fmt.Errorf("opencode db %s: %w", w.path, err)
	}
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(w.path, w.busyTimeout))
	if err != nil {
		return nil, fmt.Errorf("open opencode db %s: %w", w.path, err)
	}
	db.SetMaxOpenConns(1)
	// A locked database is still a usable source: the first poll cycle will
	// skip and log at debug level until the lock is released.
	if err := db.PingContext(ctx); err != nil && !isSQLiteBusy(err) {
		_ = db.Close()
		return nil, fmt.Errorf("open opencode db %s: %w", w.path, err)
	}

	out := make(chan quota.Signal, 16)
	go func() {
		defer close(out)
		defer func() {
			if closeErr := db.Close(); closeErr != nil {
				w.logger.Debug("close opencode db failed", "path", w.path, "err", closeErr)
			}
		}()

		state := &dbPollState{
			watcher: w,
			db:      db,
			seen:    make(map[[sha1.Size]byte]time.Time),
		}
		ticker := time.NewTicker(w.pollInterval)
		defer ticker.Stop()

		state.poll(ctx, out)
		for {
			select {
			case <-ctx.Done():
				state.closeStatements()
				return
			case <-ticker.C:
				state.poll(ctx, out)
			}
		}
	}()
	return out, nil
}

func sqliteReadOnlyDSN(path string, busyTimeout time.Duration) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slash,
		RawQuery: fmt.Sprintf("mode=ro&_query_only=true&_busy_timeout=%d", busyTimeout.Milliseconds()),
	}
	return u.String()
}

type namedStmt struct {
	table string
	stmt  *sql.Stmt
}

type dbPollState struct {
	watcher *DBWatcher
	db      *sql.DB
	stmts   []namedStmt
	seen    map[[sha1.Size]byte]time.Time
}

func (s *dbPollState) poll(ctx context.Context, out chan<- quota.Signal) {
	if err := s.ensurePrepared(ctx); err != nil {
		s.logPollError(err)
		if !isSQLiteBusy(err) {
			s.closeStatements()
		}
		return
	}

	type matchedRow struct {
		fingerprint [sha1.Size]byte
		raw         string
	}
	now := s.watcher.now()
	var matched []matchedRow
	current := make(map[[sha1.Size]byte]struct{})
	for _, ns := range s.stmts {
		rows, err := ns.stmt.QueryContext(ctx)
		if err != nil {
			s.logPollError(err)
			if !isSQLiteBusy(err) {
				s.closeStatements()
			}
			return
		}
		for rows.Next() {
			var id, data string
			if scanErr := rows.Scan(&id, &data); scanErr != nil {
				_ = rows.Close()
				s.watcher.logger.Warn("opencode db row scan failed", "path", s.watcher.path, "err", scanErr)
				return
			}
			fp := dbFingerprint(ns.table, id, data)
			current[fp] = struct{}{}
			matched = append(matched, matchedRow{fingerprint: fp, raw: data})
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			s.logPollError(rowsErr)
			if !isSQLiteBusy(rowsErr) {
				s.closeStatements()
			}
			return
		}
		_ = rows.Close()
	}

	for fp, last := range s.seen {
		if _, ok := current[fp]; ok {
			continue
		}
		if now.Sub(last) >= s.watcher.dedupWindow {
			delete(s.seen, fp)
		}
	}
	for _, row := range matched {
		if _, ok := s.seen[row.fingerprint]; ok {
			s.seen[row.fingerprint] = now
			continue
		}
		s.seen[row.fingerprint] = now
		s.watcher.logger.Debug("quota db row matched", "source", "db", "raw", row.raw)
		sig := quota.Signal{
			Reason: quota.ReasonDBMatch,
			Raw:    row.raw,
			At:     now,
			Source: "db",
		}
		select {
		case out <- sig:
		case <-ctx.Done():
			return
		}
	}
}

func (s *dbPollState) ensurePrepared(ctx context.Context) error {
	if len(s.stmts) > 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('session_message', 'message')`)
	if err != nil {
		return err
	}
	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, table := range dbCandidateTables {
		if !present[table] {
			continue
		}
		query := fmt.Sprintf("SELECT id, data FROM %s WHERE %s", table, dbMatchCondition)
		stmt, err := s.db.PrepareContext(ctx, query)
		if err != nil {
			s.closeStatements()
			return err
		}
		s.stmts = append(s.stmts, namedStmt{table: table, stmt: stmt})
	}
	return nil
}

func (s *dbPollState) closeStatements() {
	for _, ns := range s.stmts {
		if err := ns.stmt.Close(); err != nil {
			s.watcher.logger.Debug("close opencode db statement failed", "table", ns.table, "err", err)
		}
	}
	s.stmts = nil
}

func (s *dbPollState) logPollError(err error) {
	if isSQLiteBusy(err) {
		s.watcher.logger.Debug("opencode db poll skipped: database busy", "path", s.watcher.path, "err", err)
		return
	}
	s.watcher.logger.Warn("opencode db poll failed", "path", s.watcher.path, "err", err)
}

func dbFingerprint(table, id, data string) [sha1.Size]byte {
	return sha1.Sum([]byte(string(quota.ReasonDBMatch) + "|" + table + "|" + id + "|" + data))
}

func isSQLiteBusy(err error) bool {
	var coder interface{ Code() int }
	if errors.As(err, &coder) {
		return coder.Code()&0xff == 5 // SQLITE_BUSY
	}
	return strings.Contains(err.Error(), "SQLITE_BUSY")
}
