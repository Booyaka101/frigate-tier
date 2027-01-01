//go:build !windows

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func runEntrypointStub(t *testing.T, args []string, extraEnv map[string]string) (int, string, [][]string) {
	t.Helper()
	binDir := t.TempDir()
	capture := filepath.Join(binDir, "calls.txt")
	stub := filepath.Join(binDir, "frigate-tier")
	script := `#!/bin/sh
cmd="${1:-}"
{
  printf '%s' "$cmd"
  shift
  for a in "$@"; do
    printf '\037%s' "$a"
  done
  printf '\n'
} >> "$CAPTURE"
if [ -n "${FAIL_MOVE:-}" ] && [ "$cmd" = "move" ]; then
  exit "$FAIL_MOVE"
fi
if [ -n "${FAIL_VERIFY:-}" ] && [ "$cmd" = "verify" ]; then
  exit "$FAIL_VERIFY"
fi
if [ -n "${FAIL_SYNC:-}" ] && [ "$cmd" = "sync-report" ]; then
  exit "$FAIL_SYNC"
fi
exit 0
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	entrypoint := filepath.Join("..", "..", "docker-entrypoint.sh")
	cmd := exec.Command("sh", append([]string{entrypoint}, args...)...)
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+4)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "FRIGATE_TIER_") {
			env = append(env, entry)
		}
	}
	env = append(env,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CAPTURE="+capture,
		"FRIGATE_TIER_COLD=/cold archive",
		"FRIGATE_TIER_INTERVAL=0",
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatal(err)
		}
	}
	var calls [][]string
	if data, rerr := os.ReadFile(capture); rerr == nil {
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			if line != "" {
				calls = append(calls, strings.Split(line, "\x1f"))
			}
		}
	}
	return code, string(out), calls
}

func TestEntrypointPOSIXRunner(t *testing.T) {
	code, out, calls := runEntrypointStub(t, nil, map[string]string{
		"FRIGATE_TIER_PREVIEW_HOT":      "/hot previews",
		"FRIGATE_TIER_PREVIEW_COLD":     "/cold previews",
		"FRIGATE_TIER_VERIFY":           "1",
		"FRIGATE_TIER_SYNC_REPORT":      "1",
		"FRIGATE_TIER_DB_PATH_PREFIX":   "/archive=/media/archive /previews=/media/previews",
		"FRIGATE_TIER_UNTIL_FREE":       "20%",
		"FRIGATE_TIER_MIN_FREE_ON_COLD": "1G",
		"FRIGATE_TIER_BANDWIDTH_LIMIT":  "50M",
		"FRIGATE_TIER_ARGS":             "--camera *",
	})
	if code != 0 {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if len(calls) != 4 || calls[0][0] != "move" || calls[1][0] != "verify" || calls[2][0] != "verify" || calls[3][0] != "sync-report" {
		t.Fatalf("unexpected calls: %+v", calls)
	}
	if !slices.Contains(calls[0], "--commit") || !slices.Contains(calls[0], "*") || !slices.Contains(calls[0], "/cold archive") {
		t.Fatalf("unexpected move args: %v", calls[0])
	}

	// Incomplete preview root pair fails cleanly without calling CLI.
	code, out, calls = runEntrypointStub(t, nil, map[string]string{"FRIGATE_TIER_PREVIEW_HOT": "/previews"})
	if code != 1 || !strings.Contains(out, "Set both") || len(calls) != 0 {
		t.Fatalf("incomplete preview pair: code=%d out=%q calls=%v", code, out, calls)
	}

	// Failure exit code preserved even when verify succeeds.
	code, _, calls = runEntrypointStub(t, nil, map[string]string{"FAIL_MOVE": "3", "FRIGATE_TIER_VERIFY": "1"})
	if code != 3 || len(calls) != 2 {
		t.Fatalf("preserve exit code: code=%d calls=%v", code, calls)
	}

	// Highest-severity exit code wins across move, verify, and sync-report.
	code, _, calls = runEntrypointStub(t, nil, map[string]string{"FAIL_MOVE": "3", "FAIL_VERIFY": "1", "FRIGATE_TIER_VERIFY": "1"})
	if code != 3 || len(calls) != 2 {
		t.Fatalf("refusal must beat failure: code=%d calls=%v", code, calls)
	}
	code, _, calls = runEntrypointStub(t, nil, map[string]string{"FAIL_MOVE": "1", "FAIL_VERIFY": "3", "FRIGATE_TIER_VERIFY": "1"})
	if code != 3 || len(calls) != 2 {
		t.Fatalf("later refusal must beat earlier failure: code=%d calls=%v", code, calls)
	}
	code, _, calls = runEntrypointStub(t, nil, map[string]string{"FAIL_SYNC": "1", "FRIGATE_TIER_SYNC_REPORT": "1"})
	if code != 1 || len(calls) != 2 {
		t.Fatalf("sync-report failure must be preserved: code=%d calls=%v", code, calls)
	}

	// Explicit args bypass loop.
	code, _, calls = runEntrypointStub(t, []string{"--help"}, map[string]string{"FRIGATE_TIER_COLD": ""})
	if code != 0 || len(calls) != 1 || calls[0][0] != "--help" {
		t.Fatalf("explicit args: code=%d calls=%v", code, calls)
	}
}

func TestEntrypointSIGTERMStopsSleepPromptly(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "frigate-tier")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	entrypoint := filepath.Join("..", "..", "docker-entrypoint.sh")
	cmd := exec.Command("sh", entrypoint)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FRIGATE_TIER_COLD=/cold",
		"FRIGATE_TIER_INTERVAL=60",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "sleeping 60s") {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("entrypoint did not enter sleep; out=%q", out.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	sent := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected clean exit on SIGTERM, got %v (out=%q)", err, out.String())
		}
		if elapsed := time.Since(sent); elapsed > 2*time.Second {
			t.Fatalf("SIGTERM stop took too long: %s", elapsed)
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("entrypoint hung on SIGTERM (out=%q)", out.String())
	}
}
