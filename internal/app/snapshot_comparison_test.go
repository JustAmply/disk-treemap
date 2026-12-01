package app

import (
	"crypto/sha256"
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
	const folderCount, fileCount = 80, 800
	cfg := testsupport.TestConfig(root, data)
	cfg.SnapshotRetention = 3
	st := testsupport.OpenStore(b, data)
	svc := NewService(cfg, st)
	nodes := benchmarkComparisonNodes(root, folderCount, fileCount)
	touchedFile := nodes[len(nodes)-1].Path
	var base, identical, changed int64
	seed := func(b *testing.B, id *int64) int64 {
		b.Helper()
		if *id == 0 {
			rows := nodes
			if id != &base {
				rows = slices.Clone(nodes)
				if id == &changed {
					rows[0].DescendantDigest = &[sha256.Size]byte{3}
					rows[len(rows)-fileCount-1].DescendantDigest = &[sha256.Size]byte{4}
					rows[len(rows)-1].MtimeUnix++
				}
				// Simulate different node IDs in separate snapshots.
				slices.Reverse(rows)
			}
			*id = testsupport.CompletedScan(b, st, root, rows)
		}
		return *id
	}
	for _, tt := range []struct {
		name string
		id   *int64
		want int
	}{
		{"identical", &identical, 0},
		{"one-change", &changed, 1},
	} {
		b.Run(tt.name, func(b *testing.B) {
			before := seed(b, &base)
			after := seed(b, tt.id)
			request := FolderViewRequest{Path: root}
			b.ReportAllocs()
			for b.Loop() {
				diff, err := svc.CompareSnapshots(b.Context(), before, after, request)
				if err != nil || len(diff.Items) != tt.want || tt.want > 0 && diff.Items[0].Path != touchedFile {
					b.Fatalf("got %+v, want %d changes, error %v", diff, tt.want, err)
				}
			}
		})
	}
	captureReady := false
	b.Run("capture-next", func(b *testing.B) {
		if !captureReady {
			for _, node := range nodes[1:] {
				var err error
				if node.Kind == "dir" {
					err = os.Mkdir(node.Path, 0o755)
				} else {
					err = os.WriteFile(node.Path, []byte("x"), 0o644)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			// Start at the retention limit so each timed capture prunes a snapshot.
			seed(b, &base)
			seed(b, &identical)
			seed(b, &changed)
			// Completed captures initialize the planner statistics used by pruning.
			if err := st.OptimizeStorage(b.Context(), false); err != nil {
				b.Fatal(err)
			}
			captureReady = true
		}
		b.ReportAllocs()
		for b.Loop() {
			captureSnapshot(b, svc)
		}
	})
}

func benchmarkComparisonNodes(root string, folders, files int) []store.Node {
	// The comparison only uses equality of digests. The integration test
	// above covers generating them from real directory contents.
	rootDigest, folderDigest := &[sha256.Size]byte{1}, &[sha256.Size]byte{2}
	nodes := make([]store.Node, 0, 1+folders*(1+files))
	nodes = append(nodes, store.Node{Path: root, Name: filepath.Base(root), Kind: "dir", SizeBytes: int64(folders * files), DescendantDigest: rootDigest})
	fileNames := make([]string, files)
	for i := range fileNames {
		fileNames[i] = fmt.Sprintf("file-%03d.bin", i)
	}
	for i := range folders {
		name := fmt.Sprintf("dir-%03d", i)
		folder := filepath.Join(root, name)
		nodes = append(nodes, store.Node{Path: folder, ParentPath: root, Name: name, Kind: "dir", SizeBytes: int64(files), DescendantDigest: folderDigest})
		for _, name := range fileNames {
			nodes = append(nodes, store.Node{Path: filepath.Join(folder, name), ParentPath: folder, Name: name, Kind: "file", SizeBytes: 1})
		}
	}
	return nodes
}

func captureSnapshot(tb testing.TB, svc *Service) int64 {
	tb.Helper()
	id, err := svc.StartScan(tb.Context())
	if err != nil {
		tb.Fatal(err)
	}
	run := waitForScanRun(tb, svc, id, 90*time.Second)
	if run.Status != store.ScanCompleted {
		tb.Fatalf("scan %d status %s, error %q", id, run.Status, run.Error)
	}
	return id
}
