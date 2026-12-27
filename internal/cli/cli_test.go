package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestParsersAndValidation(t *testing.T) {
	durCases := map[string]float64{"3d": 259200, "36h": 129600, "90m": 5400, "2w": 1209600, "45": 45}
	for in, want := range durCases {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Fatalf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"soon", "3 days", "-1d", "", "d", strings.Repeat("9", 400)} {
		if _, err := ParseDuration(bad); err == nil {
			t.Fatalf("expected ParseDuration(%q) error", bad)
		}
	}
	sizeCases := map[string]SizeSpec{
		"500G": {Kind: "bytes", Value: 500 * (1 << 30)},
		"1.5T": {Kind: "bytes", Value: 1.5 * (1 << 40)},
		"50M":  {Kind: "bytes", Value: 50 * (1 << 20)},
		"1024": {Kind: "bytes", Value: 1024},
		"2KB":  {Kind: "bytes", Value: 2048},
		"20%":  {Kind: "percent", Value: 20},
	}
	for in, want := range sizeCases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Fatalf("ParseSize(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"big", "10X", "", "-5G", "120%", strings.Repeat("9", 400)} {
		if _, err := ParseSize(bad); err == nil {
			t.Fatalf("expected ParseSize(%q) error", bad)
		}
	}
}

func TestCLIExitCodes(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run([]string{"--version"}, &out, &errBuf); code != ExitOK || out.String() != "frigate-tier, version "+Version+"\n" {
		t.Fatalf("version: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	for _, cmd := range []string{"plan", "move", "restore", "verify"} {
		for _, lim := range []string{"0", "-1"} {
			args := []string{cmd, "--db", "missing.db", "--cold", "cold", "--limit", lim}
			if cmd != "verify" {
				args = append(args, "--hot", "hot", "--older-than", "3d")
			}
			out.Reset()
			errBuf.Reset()
			if code := Run(args, &out, &errBuf); code != ExitUsage {
				t.Fatalf("%s --limit %s: code=%d err=%q", cmd, lim, code, errBuf.String())
			}
		}
	}

	for _, tol := range []string{"nan", "inf", "-1"} {
		out.Reset()
		errBuf.Reset()
		if code := Run([]string{"verify", "--db", "missing.db", "--cold", "cold", "--tolerance-mb", tol}, &out, &errBuf); code != ExitUsage {
			t.Fatalf("verify --tolerance-mb %s: code=%d err=%q", tol, code, errBuf.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"move", "--db", "missing.db", "--hot", "h", "--cold", "c", "--older-than", "3d", "--bandwidth-limit", "10%"}, &out, &errBuf); code != ExitUsage {
		t.Fatalf("bandwidth percent: code=%d err=%q", code, errBuf.String())
	}

	// Mutual exclusion checks return exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"plan", "--db", "missing.db", "--hot", "h", "--cold", "c", "--older-than", "3d", "--keep-alerts", "--alerts-older-than", "7d"}, &out, &errBuf); code != ExitUsage {
		t.Fatalf("mutual exclusion: code=%d err=%q", code, errBuf.String())
	}

	// Confirm ordered JSON keys serialize without HTML escaping.
	var buf bytes.Buffer
	writeJSON(&buf, map[string]string{"note": "a<b"})
	if !json.Valid(buf.Bytes()) || strings.Contains(buf.String(), `\u003c`) {
		t.Fatalf("unexpected json encoding: %q", buf.String())
	}
}

func TestResolveSizeRejectsOverflow(t *testing.T) {
	for _, bad := range []SizeSpec{
		{Kind: "bytes", Value: 0x1p64},
		{Kind: "bytes", Value: 1e30},
		{Kind: "bytes", Value: -1},
	} {
		if _, err := resolveSize(bad, t.TempDir()); err == nil {
			t.Fatalf("expected resolveSize(%+v) error", bad)
		}
	}
}
