package opencode

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
)

const sessionMessageSchema = `
CREATE TABLE session_message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	type TEXT NOT NULL,
	data TEXT NOT NULL
)`

const legacyMessageSchema = `
CREATE TABLE message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	data TEXT NOT NULL
)`

const insertFreeLimitSessionMessage = `
INSERT INTO session_message (id, session_id, type, data)
VALUES (
	'msg_1',
	'ses_1',
	'assistant',
	'{"role":"assistant","error":{"type":"provider.free-limit","message":"Free usage limit reached"}}'
)`

func createDBFixture(t *testing.T, statements ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, stmt := range statements {
		_, err := db.Exec(stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	return path
}

func watchDB(t *testing.T, w *DBWatcher) <-chan quota.Signal {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := w.Watch(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case _, ok := <-ch:
				if !ok {
					return
				}
			case <-deadline:
				t.Error("db watcher channel did not close after context cancellation")
				return
			}
		}
	})
	return ch
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestDBWatcherEmitsSignalForFreeLimitRow(t *testing.T) {
	path := createDBFixture(t, sessionMessageSchema, insertFreeLimitSessionMessage)

	w, err := NewDBWatcher(DBWatcherOptions{
		Path:         path,
		PollInterval: 100 * time.Millisecond,
		DedupWindow:  time.Minute,
	})
	require.NoError(t, err)
	ch := watchDB(t, w)

	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, quota.ReasonDBMatch, sig.Reason)
	require.Equal(t, "db", sig.Source)
	require.Contains(t, sig.Raw, "provider.free-limit")
	require.False(t, sig.At.IsZero())

	// Repeated polls of the same row must not emit again.
	expectNoSignal(t, ch, 350*time.Millisecond)
}

func TestDBWatcherEmitsSignalForLegacyMessageTable(t *testing.T) {
	path := createDBFixture(t,
		legacyMessageSchema,
		`INSERT INTO message (id, session_id, time_created, data)
		 VALUES ('msg_1', 'ses_1', 1, '{"role":"assistant","error":{"type":"provider.free-limit"}}')`,
	)

	w, err := NewDBWatcher(DBWatcherOptions{
		Path:         path,
		PollInterval: 100 * time.Millisecond,
		DedupWindow:  time.Minute,
	})
	require.NoError(t, err)
	ch := watchDB(t, w)

	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, quota.ReasonDBMatch, sig.Reason)
	require.Contains(t, sig.Raw, "provider.free-limit")
	expectNoSignal(t, ch, 300*time.Millisecond)
}

func TestDBWatcherEmitsSignalForStatusErrorQuotaCodeRow(t *testing.T) {
	path := createDBFixture(t,
		sessionMessageSchema,
		`INSERT INTO session_message (id, session_id, type, data)
		 VALUES ('msg_quota', 'ses_1', 'assistant', '{"status":"error","code":"quota","message":"quota exceeded"}')`,
	)

	w, err := NewDBWatcher(DBWatcherOptions{
		Path:         path,
		PollInterval: 100 * time.Millisecond,
		DedupWindow:  time.Minute,
	})
	require.NoError(t, err)
	ch := watchDB(t, w)

	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, quota.ReasonDBMatch, sig.Reason)
	require.Contains(t, sig.Raw, `"code":"quota"`)
}

func TestDBWatcherSwallowsSQLiteBusyAndRecovers(t *testing.T) {
	path := createDBFixture(t, sessionMessageSchema, insertFreeLimitSessionMessage)

	blocker, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Close() })
	blockConn, err := blocker.Conn(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = blockConn.Close() })
	_, err = blockConn.ExecContext(context.Background(), "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = blockConn.ExecContext(context.Background(), "ROLLBACK") })

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	w, err := NewDBWatcher(DBWatcherOptions{
		Path:         path,
		PollInterval: 100 * time.Millisecond,
		DedupWindow:  time.Minute,
		BusyTimeout:  100 * time.Millisecond,
		Logger:       logger,
	})
	require.NoError(t, err)
	ch := watchDB(t, w)

	require.Eventually(t, func() bool {
		text := logs.String()
		return strings.Contains(text, "level=DEBUG") && strings.Contains(text, "SQLITE_BUSY")
	}, 5*time.Second, 20*time.Millisecond, "expected SQLITE_BUSY to be logged at debug level")

	_, err = blockConn.ExecContext(context.Background(), "ROLLBACK")
	require.NoError(t, err)
	require.NoError(t, blockConn.Close())
	require.NoError(t, blocker.Close())

	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, quota.ReasonDBMatch, sig.Reason)
	require.Contains(t, sig.Raw, "provider.free-limit")
}

func TestNewDBWatcherRejectsInvalidOptions(t *testing.T) {
	tests := []struct {
		name string
		opts DBWatcherOptions
	}{
		{
			name: "missing path",
			opts: DBWatcherOptions{PollInterval: time.Second, DedupWindow: time.Minute},
		},
		{
			name: "non-positive poll interval",
			opts: DBWatcherOptions{Path: "opencode.db", DedupWindow: time.Minute},
		},
		{
			name: "non-positive dedup window",
			opts: DBWatcherOptions{Path: "opencode.db", PollInterval: time.Second},
		},
		{
			name: "negative busy timeout",
			opts: DBWatcherOptions{Path: "opencode.db", PollInterval: time.Second, DedupWindow: time.Minute, BusyTimeout: -time.Second},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewDBWatcher(tc.opts)
			require.Error(t, err)
		})
	}
}

func TestDBWatcherWatchMissingFileFails(t *testing.T) {
	w, err := NewDBWatcher(DBWatcherOptions{
		Path:         filepath.Join(t.TempDir(), "missing.db"),
		PollInterval: time.Second,
		DedupWindow:  time.Minute,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err = w.Watch(ctx)
	require.Error(t, err)
}
