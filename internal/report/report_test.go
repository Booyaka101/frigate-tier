package report

import (
	"testing"
	"time"
)

func TestHumanBytesAndFormatTS(t *testing.T) {
	if got := HumanBytes(0); got != "0 B" {
		t.Fatalf("got %q", got)
	}
	if got := HumanBytes(1 << 20); got != "1.0 MB" {
		t.Fatalf("got %q", got)
	}
	if got := HumanBytes(4456448); got != "4.2 MB" {
		t.Fatalf("got %q, want 4.2 MB (round-half-to-even)", got)
	}
	if got := HumanBytes(41_017_802_752); got != "38.2 GB" {
		t.Fatalf("got %q", got)
	}
	epoch := float64(time.Date(2026, 8, 1, 16, 0, 0, 0, time.UTC).Unix())
	if got := FormatTS(epoch); got != "2026-08-01 16:00Z" {
		t.Fatalf("got %q", got)
	}
	empty := PlanTable(nil)
	want := "camera        segments   size      oldest                newest\ntotal                0   0 B"
	if empty != want {
		t.Fatalf("empty table:\ngot:  %q\nwant: %q", empty, want)
	}
}
