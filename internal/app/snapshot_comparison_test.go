package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/justamply/disk-treemap/internal/store"
	"github.com/justamply/disk-treemap/internal/testsupport"
)

func TestCompareCapturedSnapshots(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	changedFolder := filepath.Join(root, "changed")
	touchedFolder := filepath.Join(root, "touched")
	file := filepath.Join(changedFolder, "leaf.bin")
	for _, folder := range []string{changedFolder, touchedFolder} {
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "leaf.bin"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testsupport.TestConfig(root, data)
	cfg.SnapshotRetention = 3
	svc := NewService(cfg, testsupport.OpenStore(t, data))
	before := captureSnapshot(t, svc)
	stamp := time.Unix(1_700_000_000, 0)
	for _, path := range []string{file, touchedFolder} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	after := captureSnapshot(t, svc)
	diff, err := svc.CompareSnapshots(t.Context(), before, after, FolderViewRequest{Path: root})
	want := []store.SnapshotChange{
		{Path: file, Kind: "file", Change: "modified", BeforeBytes: 1, AfterBytes: 1},
		{Path: touchedFolder, Kind: "dir", Change: "modified", BeforeBytes: 1, AfterBytes: 1},
	}
	if err != nil || !slices.Equal(diff.Items, want) {
		t.Fatalf("got %+v, want %+v, error %v", diff.Items, want, err)
	}
}

func BenchmarkCompareCapturedSnapshots(b *testing.B) {
	root, data := b.TempDir(), b.TempDir()
	var touchedFile string
	for dir := range 80 {
		folder := filepath.Join(root, fmt.Sprintf("dir-%03d", dir))
		if err := os.Mkdir(folder, 0o755); err != nil {
			b.Fatal(err)
		}
		for i := range 800 {
			file := filepath.Join(folder, fmt.Sprintf("file-%03d.bin", i))
			if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
				b.Fatal(err)
			}
			touchedFile = file
		}
	}
	cfg := testsupport.TestConfig(root, data)
	cfg.SnapshotRetention = 3
	svc := NewService(cfg, testsupport.OpenStore(b, data))
	before := captureSnapshot(b, svc)
	identical := captureSnapshot(b, svc)
	stamp := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(touchedFile, stamp, stamp); err != nil {
		b.Fatal(err)
	}
	changed := captureSnapshot(b, svc)
	for _, tt := range []struct {
		name string
		id   int64
		want int
	}{
		{"identical", identical, 0},
		{"one-change", changed, 1},
	} {
		b.Run(tt.name, func(b *testing.B) {
			request := FolderViewRequest{Path: root}
			b.ReportAllocs()
			for b.Loop() {
				diff, err := svc.CompareSnapshots(b.Context(), before, tt.id, request)
				if err != nil || len(diff.Items) != tt.want || tt.want > 0 && diff.Items[0].Path != touchedFile {
					b.Fatalf("got %+v, want %d changes, error %v", diff, tt.want, err)
				}
			}
		})
	}
	b.Run("capture-next", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			captureSnapshot(b, svc)
		}
	})
}

func captureSnapshot(tb testing.TB, svc *Service) int64 {
	tb.Helper()
	id, err := svc.StartScan(tb.Context())
	if err != nil {
		tb.Fatal(err)
	}
	svc.lifecycleMu.Lock()
	done := svc.activeScanDone
	svc.lifecycleMu.Unlock()
	if done != nil {
		timer := time.NewTimer(90 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			tb.Fatalf("scan %d did not finish", id)
		}
	}
	run, err := svc.GetScanRun(tb.Context(), id)
	if err != nil || run.Status != store.ScanCompleted {
		tb.Fatalf("scan %d status %s, error %q, read error %v", id, run.Status, run.Error, err)
	}
	return id
}
