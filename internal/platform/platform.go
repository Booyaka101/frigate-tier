package platform

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DiskUsage reports filesystem capacity and available space in bytes.
type DiskUsage struct {
	Total uint64
	Free  uint64
}

// ExistingAncestor walks up from path until it finds an existing filesystem entry.
func ExistingAncestor(path string) string {
	current := path
	for {
		if _, err := os.Stat(current); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return current
		}
		current = parent
	}
}

// TerminalWidth returns the column width bounded like Python's safety.indent.
func TerminalWidth() int {
	if cols := strings.TrimSpace(os.Getenv("COLUMNS")); cols != "" {
		if n, err := strconv.Atoi(cols); err == nil && n > 0 {
			return clampWidth(n)
		}
	}
	if n, ok := terminalColumns(); ok && n > 0 {
		return clampWidth(n)
	}
	return 100
}

func clampWidth(n int) int {
	if n < 60 {
		return 60
	}
	if n > 100 {
		return 100
	}
	return n
}
