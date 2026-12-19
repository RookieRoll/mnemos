// Package logrotate provides a concurrency-safe io.Writer that keeps one
// active log file bounded and rotates it into numbered archives while the
// process keeps running.
package logrotate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Writer appends to path, rotating to path.1..path.<maxArchives> before the
// active file would exceed maxBytes.
type Writer struct {
	mu          sync.Mutex
	path        string
	maxBytes    int64
	maxArchives int
	file        *os.File
	size        int64
}

// New opens path for append. maxBytes must be positive; maxArchives must not
// be negative.
func New(path string, maxBytes int64, maxArchives int) (*Writer, error) {
	if path == "" {
		return nil, errors.New("logrotate: path is required")
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("logrotate: maxBytes must be positive, got %d", maxBytes)
	}
	if maxArchives < 0 {
		return nil, fmt.Errorf("logrotate: maxArchives must not be negative, got %d", maxArchives)
	}
	w := &Writer{path: path, maxBytes: maxBytes, maxArchives: maxArchives}
	w.pruneExcessArchives()
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

// pruneExcessArchives removes stale archives beyond the configured retention so
// a prior larger retention cannot leave extra files in the log directory.
func (w *Writer) pruneExcessArchives() {
	dir := filepath.Dir(w.path)
	prefix := filepath.Base(w.path) + "."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), prefix))
		if err != nil || n <= w.maxArchives {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}

func (w *Writer) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("logrotate: open %s: %w", w.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logrotate: stat %s: %w", w.path, err)
	}
	w.file = f
	w.size = info.Size()
	return nil
}

func (w *Writer) rotate() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			return fmt.Errorf("logrotate: close %s: %w", w.path, err)
		}
		w.file = nil
	}
	if w.maxArchives < 1 {
		if err := os.Remove(w.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("logrotate: remove %s: %w", w.path, err)
		}
	} else {
		oldest := fmt.Sprintf("%s.%d", w.path, w.maxArchives)
		if err := os.Remove(oldest); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("logrotate: remove %s: %w", oldest, err)
		}
		for i := w.maxArchives - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", w.path, i)
			dst := fmt.Sprintf("%s.%d", w.path, i+1)
			if err := os.Rename(src, dst); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("logrotate: rename %s -> %s: %w", src, dst, err)
			}
		}
		if err := os.Rename(w.path, w.path+".1"); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("logrotate: rename %s -> %s.1: %w", w.path, w.path, err)
		}
	}
	return w.open()
}

// Write splits oversized writes so every file stays within maxBytes.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := len(p)
	for len(p) > 0 {
		if w.file == nil {
			if err := w.open(); err != nil {
				return total - len(p), err
			}
		}
		if w.size > 0 && (w.size >= w.maxBytes || w.size+int64(len(p)) > w.maxBytes) {
			if err := w.rotate(); err != nil {
				return total - len(p), err
			}
		}
		space := w.maxBytes - w.size
		chunk := p
		if int64(len(chunk)) > space {
			chunk = chunk[:space]
		}
		n, err := w.file.Write(chunk)
		w.size += int64(n)
		p = p[n:]
		if err != nil {
			return total - len(p), err
		}
		if w.size >= w.maxBytes && len(p) > 0 {
			if err := w.rotate(); err != nil {
				return total - len(p), err
			}
		}
	}
	return total, nil
}

// Close releases the active file handle.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
