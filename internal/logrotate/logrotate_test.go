package logrotate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestWriterRotatesContinuouslyAndBoundsEveryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.log")
	const maxBytes = 256
	const maxArchives = 5
	w, err := New(path, maxBytes, maxArchives)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	var all bytes.Buffer
	line := []byte(strings.Repeat("a", 50) + "\n")
	// 60 lines * 51 bytes = 3060 bytes > 256*6 = 1536: old archives must drop
	// while the newest data stays bounded.
	for i := 0; i < 60; i++ {
		if _, err := w.Write(line); err != nil {
			t.Fatal(err)
		}
		all.Write(line)
		if i == 20 {
			// Rotation must have happened while the writer was still open.
			if _, err := os.Stat(path + ".1"); err != nil {
				t.Fatalf("no archive during active run: %v", err)
			}
		}
	}
	for _, candidate := range []string{path, path + ".1", path + ".2", path + ".3", path + ".4", path + ".5"} {
		info, err := os.Stat(candidate)
		if err != nil {
			t.Fatalf("stat %s: %v", candidate, err)
		}
		if info.Size() > maxBytes {
			t.Fatalf("%s size=%d exceeds cap %d", candidate, info.Size(), maxBytes)
		}
	}
	if _, err := os.Stat(path + ".6"); !os.IsNotExist(err) {
		t.Fatalf("unexpected archive .6: %v", err)
	}
	active, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newest, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	oldestSize, err := os.Stat(path + ".5")
	if err != nil || oldestSize.Size() == 0 {
		t.Fatalf("oldest archive missing or empty: %v", oldestSize)
	}
	// The newest lines are preserved across active/.1; older lines were dropped.
	tail := string(active) + string(newest)
	if !strings.Contains(tail, strings.Repeat("a", 50)) {
		t.Fatalf("newest log records missing: %q", tail)
	}
	if len(tail) == 0 || len(all.Bytes()) != 60*len(line) {
		t.Fatalf("unexpected totals")
	}
}

func TestWriterKeepsAllBytesUntilArchiveLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.log")
	const maxBytes = 128
	const maxArchives = 5
	w, err := New(path, maxBytes, maxArchives)
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer
	chunk := []byte(strings.Repeat("b", 30) + "\n") // 31 bytes
	for i := 0; i < 10; i++ {                       // 310 bytes < 6*128
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
		all.Write(chunk)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for i := maxArchives; i >= 1; i-- {
		data, err := os.ReadFile(filepath.Join(dir, "service.log."+string(rune('0'+i))))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		got.Write(data)
	}
	active, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got.Write(active)
	if !bytes.Equal(got.Bytes(), all.Bytes()) {
		t.Fatalf("rotated contents differ: got %d bytes want %d bytes", got.Len(), all.Len())
	}
}

func TestWriterConcurrentWritesStayBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.log")
	const maxBytes = 300
	w, err := New(path, maxBytes, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			line := []byte(strings.Repeat("c", 20) + "\n")
			for i := 0; i < 100; i++ {
				if _, err := w.Write(line); err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	for _, candidate := range []string{path, path + ".1", path + ".2", path + ".3", path + ".4", path + ".5"} {
		info, err := os.Stat(candidate)
		if err != nil {
			t.Fatalf("stat %s: %v", candidate, err)
		}
		if info.Size() > maxBytes {
			t.Fatalf("%s size=%d exceeds cap %d", candidate, info.Size(), maxBytes)
		}
	}
}

func TestWriterPrunesStaleArchivesBeyondLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.log")
	for _, suffix := range []string{".1", ".5", ".6", ".9"} {
		if err := os.WriteFile(path+suffix, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w, err := New(path, 128, 5)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	for _, suffix := range []string{".6", ".9"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("stale archive %s not pruned: %v", suffix, err)
		}
	}
	for _, suffix := range []string{".1", ".5"} {
		if _, err := os.Stat(path + suffix); err != nil {
			t.Fatalf("kept archive %s missing: %v", suffix, err)
		}
	}
}

func TestWriterRejectsInvalidConfiguration(t *testing.T) {
	if _, err := New("", 10, 1); err == nil {
		t.Fatal("accepted empty path")
	}
	if _, err := New(filepath.Join(t.TempDir(), "x.log"), 0, 1); err == nil {
		t.Fatal("accepted zero maxBytes")
	}
	if _, err := New(filepath.Join(t.TempDir(), "x.log"), 10, -1); err == nil {
		t.Fatal("accepted negative maxArchives")
	}
}
