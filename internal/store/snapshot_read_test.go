package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

func BenchmarkSnapshotReads(b *testing.B) {
	st := newTestStoreForBenchmark(b)
	root := b.TempDir()
	scanID := insertCompletedScanBenchmark(b, st, root, benchmarkSnapshotNodes(root, 60, 100))

	for _, tt := range []struct {
		name string
		path string
		want int
	}{
		{"root-search", root, 101},
		{"subtree-search", filepath.Join(root, "dir-000"), 50},
	} {
		b.Run(tt.name, func(b *testing.B) {
			opts := NodeQueryOptions{Limit: 101, Kind: "file", Extension: ".bin"}
			b.ReportAllocs()
			for b.Loop() {
				items, err := st.ListLargestInPathWithOptions(b.Context(), scanID, tt.path, opts)
				if err != nil || len(items) != tt.want {
					b.Fatalf("got %d entries, want %d, error %v", len(items), tt.want, err)
				}
			}
		})
	}

	b.Run("recursive-export", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			count := 0
			err := st.VisitNodes(b.Context(), scanID, root, true, NodeQueryOptions{}, func(Node) error {
				count++
				return nil
			})
			if err != nil || count != 6060 {
				b.Fatalf("got %d entries, want 6060, error %v", count, err)
			}
		}
	})
}

func BenchmarkSearchLargeSnapshotRoot(b *testing.B) {
	st := newTestStoreForBenchmark(b)
	root := b.TempDir()
	scanID := insertCompletedScanBenchmark(b, st, root, benchmarkSnapshotNodes(root, 60, 1000))
	opts := NodeQueryOptions{Limit: 101, Kind: "file", Extension: ".bin"}
	b.ReportAllocs()
	for b.Loop() {
		items, err := st.ListLargestInPathWithOptions(b.Context(), scanID, root, opts)
		if err != nil || len(items) != opts.Limit {
			b.Fatalf("got %d entries, want %d, error %v", len(items), opts.Limit, err)
		}
	}
}

func benchmarkSnapshotNodes(root string, dirs, filesPerDir int) []Node {
	nodes := make([]Node, 0, 1+dirs*(1+filesPerDir))
	nodes = append(nodes, Node{Path: root, Name: filepath.Base(root), Kind: "dir"})
	for d := range dirs {
		name := fmt.Sprintf("dir-%03d", d)
		dir := filepath.Join(root, name)
		nodes = append(nodes, Node{Path: dir, ParentPath: root, Name: name, Kind: "dir"})
		for f := range filesPerDir {
			extension := ".bin"
			if f%2 != 0 {
				extension = ".txt"
			}
			name := fmt.Sprintf("file-%03d%s", f, extension)
			size := int64((d+1)*(f+1) + 1)
			nodes = append(nodes, Node{Path: filepath.Join(dir, name), ParentPath: dir, Name: name, Kind: "file", SizeBytes: size})
		}
	}
	return nodes
}
