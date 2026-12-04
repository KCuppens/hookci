package deploy

import (
	"os"
	"path/filepath"
)

// deployLogTruncationNote ends a deploy run's log file once it is cut at its
// cap, matching logpipe's note for a check job's log.
const deployLogTruncationNote = "\n[hookci: log truncated]\n"

// cappedLogFile is where a deploy run's full log is kept on disk, appended
// to across retries of the same run (bytes already in the file count toward
// the cap, like logpipe.New's job log). Past the cap it writes a truncation
// note once and drops everything after it. A write error is kept and later
// writes are dropped too; it is never returned to the caller, since the log
// file is best effort and must never fail the run.
type cappedLogFile struct {
	f        *os.File
	maxBytes int64
	written  int64
	full     bool
}

// openCappedLogFile creates path's directory (0700) and opens path for
// appending (0600), capped at maxBytes.
func openCappedLogFile(path string, maxBytes int64) (*cappedLogFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &cappedLogFile{f: f, maxBytes: maxBytes, written: fi.Size()}, nil
}

// Write always reports p written in full: the file is best effort, so a cap
// or an earlier write error never short-writes to a sibling io.MultiWriter.
func (c *cappedLogFile) Write(p []byte) (int, error) {
	n := len(p)
	if c.full {
		return n, nil
	}
	b := p
	if c.written+int64(len(b)) > c.maxBytes {
		c.full = true
		b = []byte(deployLogTruncationNote)
	}
	written, err := c.f.Write(b)
	c.written += int64(written)
	if err != nil {
		c.full = true // best effort: stop touching the file, never fail the run
	}
	return n, nil
}

func (c *cappedLogFile) Close() error {
	return c.f.Close()
}
