package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCappedLogFile_TruncatesAtCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r1.log")
	f, err := openCappedLogFile(path, 10)
	if err != nil {
		t.Fatalf("openCappedLogFile: %v", err)
	}
	for _, line := range []string{"0123456789", "more past the cap", "still more"} {
		n, err := f.Write([]byte(line))
		if err != nil {
			t.Fatalf("Write(%q): %v", line, err)
		}
		if n != len(line) {
			t.Errorf("Write(%q) = %d, want %d: a capped write must never short-write", line, n, len(line))
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(b)
	if !strings.HasPrefix(got, "0123456789") {
		t.Errorf("file = %q, want it to start with the first write kept whole", got)
	}
	if !strings.HasSuffix(got, deployLogTruncationNote) {
		t.Errorf("file = %q, want it to end with the truncation note", got)
	}
	if strings.Contains(got, "more past the cap") || strings.Contains(got, "still more") {
		t.Errorf("file = %q, want writes past the cap dropped", got)
	}
	if strings.Count(got, deployLogTruncationNote) != 1 {
		t.Errorf("file = %q, want the truncation note written exactly once", got)
	}
}

func TestCappedLogFile_ResumeCountsExistingBytesTowardCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r1.log")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := openCappedLogFile(path, 10)
	if err != nil {
		t.Fatalf("openCappedLogFile: %v", err)
	}
	if _, err := f.Write([]byte("over the cap already")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(b)
	if got != "0123456789"+deployLogTruncationNote {
		t.Errorf("file = %q, want the pre-existing bytes followed by the truncation note", got)
	}
}
