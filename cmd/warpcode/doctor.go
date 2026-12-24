package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/config"
)

type doctorOptions struct {
	configPath string
}

type checkStatus string

const (
	statusOK   checkStatus = "OK"
	statusWarn checkStatus = "WARN"
	statusFail checkStatus = "FAIL"
)

type checkResult struct {
	Name   string
	Status checkStatus
	Detail string
}

func newDoctorCmd() *cobra.Command {
	opts := &doctorOptions{}
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run pre-flight checks for config, proxy port, OpenCode files and egress",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(cmd.Context(), cmd.OutOrStdout(), opts.configPath)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "path to the TOML config file")
	return cmd
}

func runDoctor(ctx context.Context, out io.Writer, configPath string) error {
	cfg, err := config.Load(config.Flags{ConfigPath: configPath})
	if err != nil {
		checks := []checkResult{{Name: "config", Status: statusFail, Detail: err.Error()}}
		_ = renderChecks(out, checks)
		return fmt.Errorf("doctor failed: config: %w", err)
	}

	checks := []checkResult{{Name: "config", Status: statusOK, Detail: "loaded"}}
	checks = append(checks, checkProxyPort(cfg.Proxy.ListenAddr))
	checks = append(checks, checkOpenCodeFiles(cfg.OpenCode)...)
	checks = append(checks, checkEgress(ctx, cfg.Warp.VerifyURL))

	if err := renderChecks(out, checks); err != nil {
		return err
	}
	for _, c := range checks {
		if c.Status == statusFail {
			return errors.New("doctor: one or more checks failed")
		}
	}
	return nil
}

func renderChecks(out io.Writer, checks []checkResult) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "CHECK\tSTATUS\tDETAIL"); err != nil {
		return err
	}
	for _, c := range checks {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\n", c.Name, c.Status, c.Detail); err != nil {
			return err
		}
	}
	return w.Flush()
}

func checkProxyPort(addr string) checkResult {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return checkResult{Name: "proxy port", Status: statusFail, Detail: err.Error()}
	}
	_ = ln.Close()
	return checkResult{Name: "proxy port", Status: statusOK, Detail: addr + " is free"}
}

func checkOpenCodeFiles(cfg config.OpenCodeConfig) []checkResult {
	candidates := opencodeCandidateDirs()

	logPath := cfg.LogPath
	if logPath == "" {
		logPath = findOpenCodeFile(candidates, filepath.Join("log", "opencode.log"))
	}
	dbPath := cfg.DBPath
	if dbPath == "" {
		dbPath = findOpenCodeFile(candidates, "opencode.db")
	}

	logResult := checkReadableFile("opencode log", logPath, candidates, filepath.Join("log", "opencode.log"))
	dbResult := checkReadableFile("opencode db", dbPath, candidates, "opencode.db")

	// A missing log is acceptable as long as the DB source is usable:
	// the watcher can fall back to DB polling.
	if logResult.Status == statusFail && dbResult.Status == statusOK && logAbsent(logPath) {
		logResult.Status = statusWarn
		logResult.Detail = "not found; falling back to OpenCode DB watcher"
	}
	return []checkResult{logResult, dbResult}
}

func logAbsent(path string) bool {
	if path == "" {
		return true
	}
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func checkReadableFile(name, path string, candidates []string, rel string) checkResult {
	if path == "" {
		return checkResult{Name: name, Status: statusFail, Detail: missingFileDetail(candidates, rel)}
	}
	f, err := os.Open(path)
	if err != nil {
		return checkResult{Name: name, Status: statusFail, Detail: fmt.Sprintf("%s: %v", path, err)}
	}
	defer func() { _ = f.Close() }()
	var buf [1]byte
	_, err = f.Read(buf[:])
	if err != nil && !errors.Is(err, io.EOF) {
		return checkResult{Name: name, Status: statusFail, Detail: fmt.Sprintf("%s: %v", path, err)}
	}
	return checkResult{Name: name, Status: statusOK, Detail: path}
}

func missingFileDetail(candidates []string, rel string) string {
	searched := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		searched = append(searched, filepath.Join(dir, rel))
	}
	if len(searched) == 0 {
		return "not found (no auto-detection candidates available)"
	}
	return "not found (searched " + strings.Join(searched, ", ") + ")"
}

func opencodeCandidateDirs() []string {
	var dirs []string
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		dirs = append(dirs, filepath.Join(v, "opencode"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "opencode"))
		dirs = append(dirs, filepath.Join(home, "Library", "Application Support", "opencode"))
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		dirs = append(dirs, filepath.Join(v, "opencode"))
	}
	return dirs
}

func findOpenCodeFile(candidates []string, rel string) string {
	for _, dir := range candidates {
		path := filepath.Join(dir, rel)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func checkEgress(ctx context.Context, verifyURL string) checkResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, verifyURL, nil)
	if err != nil {
		return checkResult{Name: "egress", Status: statusFail, Detail: err.Error()}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return checkResult{Name: "egress", Status: statusFail, Detail: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return checkResult{Name: "egress", Status: statusFail, Detail: fmt.Sprintf("%s: HTTP %d", verifyURL, resp.StatusCode)}
	}
	return checkResult{Name: "egress", Status: statusOK, Detail: fmt.Sprintf("%s: HTTP %d", verifyURL, resp.StatusCode)}
}
