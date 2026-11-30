package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestScannerComputesDirectorySizesAndSkipsSymlinks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSizedFile(t, filepath.Join(root, "dir", "a.bin"), 10)
	writeSizedFile(t, filepath.Join(root, "root.bin"), 20)

	symlinkSupported := true
	if err := os.Symlink(filepath.Join(root, "root.bin"), filepath.Join(root, "root.link")); err != nil {
		symlinkSupported = false
	}

	s := New(root, 4)
	nodes := make(map[string]NodeRecord)
	var nodesMu sync.Mutex
	result, err := s.Scan(context.Background(), func(node NodeRecord) error {
		nodesMu.Lock()
		defer nodesMu.Unlock()
		nodes[node.Path] = node
		return nil
	})
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}

	if got := nodes[filepath.Join(root, "dir")].SizeBytes; got != 10 {
		t.Fatalf("expected dir size 10, got %d", got)
	}
	if got := nodes[root].SizeBytes; got != 30 {
		t.Fatalf("expected root size 30, got %d", got)
	}
	if result.TotalNodes != 4 {
		t.Fatalf("expected 4 nodes, got %d", result.TotalNodes)
	}
	if symlinkSupported {
		if _, ok := nodes[filepath.Join(root, "root.link")]; ok {
			t.Fatalf("expected symlink node to be skipped")
		}
	}
}

func TestScannerPermissionDeniedIsNonFatal(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("permission behavior is not portable on windows")
	}

	root := t.TempDir()
	secret := filepath.Join(root, "secret")
	if err := os.Mkdir(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSizedFile(t, filepath.Join(secret, "hidden.bin"), 16)

	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	defer func() {
		_ = os.Chmod(secret, 0o700)
	}()

	s := New(root, 2)
	result, err := s.Scan(context.Background(), func(node NodeRecord) error { return nil })
	if err != nil {
		t.Fatalf("expected non-fatal permission handling, got %v", err)
	}
	if result.WarningCount == 0 {
		t.Skip("environment did not produce a permission warning")
	}
}

func TestScannerAllowsConcurrentCallbacks(t *testing.T) {
	for _, tt := range []struct {
		name     string
		adaptive bool
	}{
		{name: "fixed"},
		{name: "increase while blocked", adaptive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeSizedFile(t, filepath.Join(root, "first.bin"), 1)
			writeSizedFile(t, filepath.Join(root, "second.bin"), 1)
			scanner := New(root, 2)
			if tt.adaptive && scanner.SetConcurrencyLimit(1) != 1 {
				t.Fatal("could not set initial limit to one")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := scanner.Scan(ctx, func(node NodeRecord) error {
					if node.Kind != "file" {
						return nil
					}
					entered <- struct{}{}
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				done <- err
			}()
			for i := 0; i < 2; i++ {
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("scan stopped before the callbacks overlapped: %v", err)
				case <-ctx.Done():
					t.Fatal("file callbacks did not overlap")
				}
				if i == 0 && tt.adaptive && scanner.SetConcurrencyLimit(2) != 2 {
					t.Fatal("could not raise the limit while a callback was blocked")
				}
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("scan did not finish after releasing callbacks")
			}
		})
	}
}

func TestScannerStopsAfterCancellationFromChildCallback(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	first := filepath.Join(root, "first.bin")
	writeSizedFile(t, first, 1)
	writeSizedFile(t, filepath.Join(root, "second.bin"), 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var visited []string
	_, err := New(root, 1).Scan(ctx, func(node NodeRecord) error {
		visited = append(visited, node.Path)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(visited) != 1 || visited[0] != first {
		t.Fatalf("expected cancellation after %q, got paths %v, error %v", first, visited, err)
	}
}

func TestConcurrencyLimiterWakesWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := newConcurrencyLimiter(0, 3)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelled := make(chan error, 1)
		go func() { cancelled <- limiter.Acquire(ctx) }()

		acquired := make(chan error, 3)
		for range 3 {
			go func() { acquired <- limiter.Acquire(context.Background()) }()
		}
		synctest.Wait()
		startedAt := time.Now()
		limiter.SetLimit(3)
		cancel()
		if err := <-cancelled; err == nil {
			limiter.Release()
		} else if !errors.Is(err, context.Canceled) {
			t.Fatalf("acquire returned %v", err)
		}
		for range 3 {
			if err := <-acquired; err != nil {
				t.Fatal(err)
			}
		}
		go func() { acquired <- limiter.Acquire(context.Background()) }()
		synctest.Wait()
		limiter.Release()
		if err := <-acquired; err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(startedAt); elapsed != 0 {
			t.Fatalf("waking waiters advanced the clock by %s", elapsed)
		}
	})
}

func BenchmarkScan(b *testing.B) {
	for _, shape := range []struct {
		name string
		dirs int
	}{
		{name: "wide", dirs: 1},
		{name: "nested", dirs: 16},
	} {
		b.Run(shape.name, func(b *testing.B) {
			const fileCount = 1024
			root := b.TempDir()
			for dirIndex := range shape.dirs {
				dir := root
				if shape.dirs > 1 {
					dir = filepath.Join(root, fmt.Sprintf("dir-%d", dirIndex))
					if err := os.Mkdir(dir, 0o755); err != nil {
						b.Fatal(err)
					}
				}
				for i := range fileCount / shape.dirs {
					writeSizedFile(b, filepath.Join(dir, fmt.Sprintf("file-%d.bin", i)), 1)
				}
			}
			for _, concurrency := range []int{1, 16} {
				b.Run(fmt.Sprintf("concurrency-%d", concurrency), func(b *testing.B) {
					benchmarkScan(b, New(root, concurrency), fileCount)
				})
			}
		})
	}
}

func BenchmarkScanAtAdaptiveLimitOne(b *testing.B) {
	const fileCount = 256
	root := b.TempDir()
	for i := range fileCount {
		writeSizedFile(b, filepath.Join(root, fmt.Sprintf("file-%d.bin", i)), 1)
	}
	scanner := New(root, 16)
	scanner.SetConcurrencyLimit(1)
	benchmarkScan(b, scanner, fileCount)
}

func benchmarkScan(b *testing.B, scanner *Scanner, fileCount int64) {
	ctx := context.Background()
	for b.Loop() {
		result, err := scanner.Scan(ctx, func(NodeRecord) error { return nil })
		if err != nil || result.TotalBytes != fileCount {
			b.Fatalf("scan result %+v, error %v", result, err)
		}
	}
}

func writeSizedFile(t testing.TB, path string, size int) {
	t.Helper()
	data := make([]byte, size)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write file %s: %v", path, err)
	}
}

func TestScanner_ScanSeq(t *testing.T) {
	tmp := t.TempDir()
	writeSizedFile(t, filepath.Join(tmp, "a.txt"), 100)
	writeSizedFile(t, filepath.Join(tmp, "b.txt"), 200)

	s := New(tmp, 2)
	ctx := context.Background()

	var records []NodeRecord
	for rec, err := range s.ScanSeq(ctx) {
		if err != nil {
			t.Fatalf("unexpected iterator error: %v", err)
		}
		records = append(records, rec)
	}

	if len(records) < 2 {
		t.Fatalf("expected at least 2 records, got %d", len(records))
	}

	// Test early break support
	breakCount := 0
	for _, err := range s.ScanSeq(ctx) {
		if err != nil {
			t.Fatalf("unexpected error before break: %v", err)
		}
		breakCount++
		if breakCount == 1 {
			break
		}
	}
	if breakCount != 1 {
		t.Fatalf("expected early break after 1 record, got %d", breakCount)
	}
}
