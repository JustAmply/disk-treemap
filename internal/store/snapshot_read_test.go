package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

func TestRootSearchKeepsFilteredOrderAndPaths(t *testing.T) {
	st := newQueryTestStore(t)
	root := t.TempDir()
	a := filepath.Join(root, "first")
	b := filepath.Join(root, "second")
	first := filepath.Join(a, "same.BIN")
	second := filepath.Join(b, "same.BIN")
	other := filepath.Join(a, "other.bin")
	scanID := insertCompletedScan(t, st, root, []Node{
		{Path: root, Name: filepath.Base(root), Kind: "dir", SizeBytes: 120},
		{Path: b, ParentPath: root, Name: "second", Kind: "dir", SizeBytes: 110},
		{Path: second, ParentPath: b, Name: "same.BIN", Kind: "file", SizeBytes: 10, MtimeUnix: 1},
		{Path: filepath.Join(b, "latest.bin"), ParentPath: b, Name: "latest.bin", Kind: "file", SizeBytes: 100, MtimeUnix: 2},
		{Path: a, ParentPath: root, Name: "first", Kind: "dir", SizeBytes: 14},
		{Path: first, ParentPath: a, Name: "same.BIN", Kind: "file", SizeBytes: 10, MtimeUnix: 1},
		{Path: other, ParentPath: a, Name: "other.bin", Kind: "file", SizeBytes: 4, MtimeUnix: 1},
	})
	for _, tt := range []struct {
		sort string
		want []string
	}{
		{"size_desc", []string{first, other}},
		{"size_asc", []string{second, first}},
		{"name_asc", []string{second, first}},
		{"name_desc", []string{first, other}},
		{"invalid", []string{first, other}},
	} {
		t.Run(tt.sort, func(t *testing.T) {
			opts := NodeQueryOptions{Limit: 2, Offset: 1, Extension: ".bin", ModifiedBefore: 2, Sort: tt.sort}
			items, err := st.ListLargestInPathWithOptions(t.Context(), scanID, root, opts)
			if err != nil {
				t.Fatal(err)
			}
			paths := make([]string, 0, len(items))
			for _, item := range items {
				if item.ParentPath != filepath.Dir(item.Path) {
					t.Fatalf("wrong parent: %+v", item)
				}
				paths = append(paths, item.Path)
			}
			if !slices.Equal(paths, tt.want) {
				t.Fatalf("got %q, want %q", paths, tt.want)
			}
		})
	}
}

func TestRootSearchKeepsSuffixMatchingWithExtensionCandidates(t *testing.T) {
	st := newQueryTestStore(t)
	root := t.TempDir()
	nodes := []Node{{Path: root, Name: filepath.Base(root), Kind: "dir"}}
	for _, name := range []string{"package.tar.GZ", "other.gz", "upper.Ä", "lower.ä"} {
		nodes = append(nodes, Node{Path: filepath.Join(root, name), ParentPath: root, Name: name, Kind: "file"})
	}
	scanID := insertCompletedScan(t, st, root, nodes)
	for _, state := range []string{"indexed", "legacy"} {
		t.Run(state, func(t *testing.T) {
			if state == "legacy" {
				if _, err := st.db.ExecContext(t.Context(), `DELETE FROM extension_totals WHERE scan_id=?`, scanID); err != nil {
					t.Fatal(err)
				}
			}
			for _, tt := range []struct{ extension, want string }{
				{".tar.gz", "package.tar.GZ"},
				{".ä", "lower.ä"},
				{".Ä", "upper.Ä"},
				{".absent", ""},
			} {
				items, err := st.ListLargestInPathWithOptions(t.Context(), scanID, root, NodeQueryOptions{Extension: tt.extension})
				if err != nil {
					t.Fatal(err)
				}
				if tt.want == "" && len(items) == 0 {
					continue
				}
				if len(items) != 1 || items[0].Name != tt.want {
					t.Fatalf("extension %q: got %+v, want %q", tt.extension, items, tt.want)
				}
			}
		})
	}
}

func BenchmarkSnapshotReads(b *testing.B) {
	st := newTestStore(b)
	root := b.TempDir()
	scanID := insertCompletedScan(b, st, root, benchmarkSnapshotNodes(root, 60, 100))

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
	st := newTestStore(b)
	root := b.TempDir()
	parent := filepath.Join(root, "dir-010")
	rare := Node{Path: filepath.Join(parent, "asset.uncommon"), ParentPath: parent, Name: "asset.uncommon", Kind: "file"}
	nodes := benchmarkSnapshotNodes(root, 60, 1000)
	scanID := insertCompletedScan(b, st, root, append(nodes, rare))
	for _, tt := range []struct {
		name      string
		extension string
		want      int
	}{
		{"common", ".bin", 101},
		{"rare", ".uncommon", 1},
		{"missing", ".missing", 0},
	} {
		b.Run(tt.name, func(b *testing.B) {
			opts := NodeQueryOptions{Limit: 101, Kind: "file", Extension: tt.extension}
			b.ReportAllocs()
			for b.Loop() {
				items, err := st.ListLargestInPathWithOptions(b.Context(), scanID, root, opts)
				if err != nil || len(items) != tt.want {
					b.Fatalf("got %d entries, want %d, error %v", len(items), tt.want, err)
				}
			}
		})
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
