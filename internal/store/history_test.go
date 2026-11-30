package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

func TestCompareSnapshotsInSubtree(t *testing.T) {
	st := newTestStore(t)
	root := t.TempDir()
	folder := filepath.Join(root, "docs")
	other := filepath.Join(root, "docs-old")
	addedDir := filepath.Join(folder, "new")
	stableDir := filepath.Join(folder, "stable")
	node := func(path, kind string, size, mtime int64) Node {
		parent := filepath.Dir(path)
		if path == root {
			parent = ""
		}
		return Node{Path: path, ParentPath: parent, Name: filepath.Base(path), Kind: kind, SizeBytes: size, MtimeUnix: mtime}
	}
	changed := filepath.Join(folder, "changed")
	gone := filepath.Join(folder, "gone")
	same := filepath.Join(folder, "same")
	touched := filepath.Join(stableDir, "touched")
	kindChange := filepath.Join(folder, "type")
	newFile := filepath.Join(addedDir, "added")
	before := insertCompletedScan(t, st, root, []Node{
		node(root, "dir", 24, 1), node(folder, "dir", 20, 1), node(other, "file", 4, 1),
		node(changed, "file", 4, 1), node(gone, "file", 8, 1), node(same, "file", 6, 1),
		node(stableDir, "dir", 2, 1), node(touched, "file", 2, 1), node(kindChange, "file", 0, 1),
	})
	after := insertCompletedScan(t, st, root, []Node{
		node(root, "dir", 40, 1), node(other, "file", 16, 1), node(folder, "dir", 24, 1),
		node(addedDir, "dir", 8, 2), node(newFile, "file", 8, 2),
		node(stableDir, "dir", 2, 1), node(touched, "file", 2, 2), node(same, "file", 6, 1), node(changed, "file", 8, 1), node(kindChange, "dir", 0, 1),
	})

	want := []SnapshotChange{
		{Path: gone, Kind: "file", Change: "removed", BeforeBytes: 8, DeltaBytes: -8},
		{Path: addedDir, Kind: "dir", Change: "added", AfterBytes: 8, DeltaBytes: 8},
		{Path: newFile, Kind: "file", Change: "added", AfterBytes: 8, DeltaBytes: 8},
		{Path: folder, Kind: "dir", Change: "modified", BeforeBytes: 20, AfterBytes: 24, DeltaBytes: 4},
		{Path: changed, Kind: "file", Change: "modified", BeforeBytes: 4, AfterBytes: 8, DeltaBytes: 4},
		{Path: touched, Kind: "file", Change: "modified", BeforeBytes: 2, AfterBytes: 2},
		{Path: kindChange, Kind: "dir", Change: "modified"},
	}
	for _, tt := range []struct {
		name           string
		baseID, scanID int64
		path           string
		limit, offset  int
		want           []SnapshotChange
	}{
		{"subtree", before, after, folder, 100, 0, want},
		{"page", before, after, folder, 3, 2, want[2:5]},
		{"added subtree", before, after, addedDir, 100, 0, want[1:3]},
		{"unchanged directory metadata", before, after, stableDir, 100, 0, want[5:6]},
		{"removed file", before, after, gone, 100, 0, want[:1]},
		{"no subtree", before, after, filepath.Join(root, "missing"), 100, 0, []SnapshotChange{}},
		{"same snapshot", after, after, folder, 100, 0, []SnapshotChange{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.CompareSnapshots(t.Context(), tt.baseID, tt.scanID, tt.path, tt.limit, tt.offset)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func BenchmarkCompareSnapshots(b *testing.B) {
	st := newTestStoreForBenchmark(b)
	root := b.TempDir()
	makeNodes := func(changed bool) []Node {
		nodes := []Node{{Path: root, Name: filepath.Base(root), Kind: "dir"}}
		for folder := range 60 {
			name := fmt.Sprintf("dir-%02d", folder)
			dir := filepath.Join(root, name)
			nodes = append(nodes, Node{Path: dir, ParentPath: root, Name: name, Kind: "dir"})
			for file := range 100 {
				name := fmt.Sprintf("file-%03d.bin", file)
				size := int64(file)
				if changed && file%3 == 0 {
					size++
				}
				nodes = append(nodes, Node{Path: filepath.Join(dir, name), ParentPath: dir, Name: name, Kind: "file", SizeBytes: size})
			}
		}
		return nodes
	}
	before := insertCompletedScanBenchmark(b, st, root, makeNodes(false))
	after := insertCompletedScanBenchmark(b, st, root, makeNodes(true))

	for _, tt := range []struct {
		name string
		path string
		want int
	}{
		{"root", root, 100},
		{"subtree", filepath.Join(root, "dir-30"), 34},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items, err := st.CompareSnapshots(b.Context(), before, after, tt.path, 100, 0)
				if err != nil || len(items) != tt.want {
					b.Fatalf("got %d changes, want %d, error %v", len(items), tt.want, err)
				}
			}
		})
	}
}
