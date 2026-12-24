package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func okEgressServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ip=1.2.3.4\n"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeOpenCodeFiles(t *testing.T) (logPath, dbPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "opencode.log")
	dbPath = filepath.Join(dir, "opencode.db")
	require.NoError(t, os.WriteFile(logPath, []byte("some log line\n"), 0o600))
	require.NoError(t, os.WriteFile(dbPath, []byte("sqlite"), 0o600))
	return logPath, dbPath
}

func doctorConfig(listenAddr, verifyURL, logPath, dbPath string) string {
	return fmt.Sprintf(`[proxy]
listen_addr = %q
[warp]
verify_url = %q
[opencode]
log_path = %q
db_path = %q
`, listenAddr, verifyURL, logPath, dbPath)
}

func executeDoctor(t *testing.T, cfgPath string) (string, error) {
	t.Helper()
	root := newRootCmd("test")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"doctor", "--config", cfgPath})
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func TestDoctorAllGreenPrintsTable(t *testing.T) {
	srv := okEgressServer(t)
	logPath, dbPath := writeOpenCodeFiles(t)
	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), srv.URL, logPath, dbPath))

	out, err := executeDoctor(t, cfgPath)
	require.NoError(t, err)
	require.Contains(t, out, "CHECK")
	require.Contains(t, out, "STATUS")
	require.Contains(t, out, "config")
	require.Contains(t, out, "proxy port")
	require.Contains(t, out, "opencode log")
	require.Contains(t, out, "opencode db")
	require.Contains(t, out, "egress")
	require.Contains(t, out, "OK")
	require.NotContains(t, out, "FAIL")
	require.NotContains(t, out, "WARN")
}

func TestDoctorMissingLogWithPresentDBIsWarning(t *testing.T) {
	srv := okEgressServer(t)
	_, dbPath := writeOpenCodeFiles(t)
	missingLog := filepath.Join(t.TempDir(), "missing.log")
	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), srv.URL, missingLog, dbPath))

	out, err := executeDoctor(t, cfgPath)
	require.NoError(t, err)
	require.Contains(t, out, "WARN")
	require.NotContains(t, out, "FAIL")
	require.Contains(t, out, "opencode db")
}

func TestDoctorMissingDBFails(t *testing.T) {
	srv := okEgressServer(t)
	logPath, _ := writeOpenCodeFiles(t)
	missingDB := filepath.Join(t.TempDir(), "missing.db")
	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), srv.URL, logPath, missingDB))

	out, err := executeDoctor(t, cfgPath)
	require.Error(t, err)
	require.Contains(t, out, "FAIL")
	require.Contains(t, out, "opencode db")
}

func TestDoctorMissingLogAndDBFails(t *testing.T) {
	srv := okEgressServer(t)
	dir := t.TempDir()
	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), srv.URL, filepath.Join(dir, "no.log"), filepath.Join(dir, "no.db")))

	out, err := executeDoctor(t, cfgPath)
	require.Error(t, err)
	require.Contains(t, out, "FAIL")
}

func TestDoctorProxyPortOccupiedFails(t *testing.T) {
	srv := okEgressServer(t)
	logPath, dbPath := writeOpenCodeFiles(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	cfgPath := writeConfig(t, doctorConfig(occupied.Addr().String(), srv.URL, logPath, dbPath))
	out, err := executeDoctor(t, cfgPath)
	require.Error(t, err)
	require.Contains(t, out, "FAIL")
	require.Contains(t, out, "proxy port")
}

func TestDoctorEgressUnreachableFails(t *testing.T) {
	srv := okEgressServer(t)
	deadURL := srv.URL
	srv.Close()
	logPath, dbPath := writeOpenCodeFiles(t)
	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), deadURL, logPath, dbPath))

	out, err := executeDoctor(t, cfgPath)
	require.Error(t, err)
	require.Contains(t, out, "FAIL")
	require.Contains(t, out, "egress")
}

func TestDoctorConfigParseFailurePrintsFailedConfigRow(t *testing.T) {
	cfgPath := writeConfig(t, "this is not valid toml = [")

	out, err := executeDoctor(t, cfgPath)
	require.Error(t, err)
	require.Contains(t, out, "FAIL")
	require.Contains(t, out, "config")
}

func TestDoctorAutoDetectsOpenCodePaths(t *testing.T) {
	srv := okEgressServer(t)
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	base := filepath.Join(dataHome, "opencode")
	require.NoError(t, os.MkdirAll(filepath.Join(base, "log"), 0o700))
	logPath := filepath.Join(base, "log", "opencode.log")
	dbPath := filepath.Join(base, "opencode.db")
	require.NoError(t, os.WriteFile(logPath, []byte("log\n"), 0o600))
	require.NoError(t, os.WriteFile(dbPath, []byte("db"), 0o600))

	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), srv.URL, "", ""))
	out, err := executeDoctor(t, cfgPath)
	require.NoError(t, err)
	require.Contains(t, out, "OK")
	require.Contains(t, out, logPath)
	require.Contains(t, out, dbPath)
}

func TestDoctorDoesNotRequireLogWhenAutoDetectedButDBPresent(t *testing.T) {
	srv := okEgressServer(t)
	dataHome := t.TempDir()
	isolated := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("HOME", isolated)
	t.Setenv("USERPROFILE", isolated)
	t.Setenv("LOCALAPPDATA", isolated)
	base := filepath.Join(dataHome, "opencode")
	require.NoError(t, os.MkdirAll(base, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(base, "opencode.db"), []byte("db"), 0o600))

	cfgPath := writeConfig(t, doctorConfig(freeAddr(t), srv.URL, "", ""))
	out, err := executeDoctor(t, cfgPath)
	require.NoError(t, err)
	require.Contains(t, out, "WARN")
	require.NotContains(t, out, "FAIL")
	require.True(t, strings.Contains(out, "opencode db"))
}
