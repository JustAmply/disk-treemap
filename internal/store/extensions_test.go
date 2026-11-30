package store

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestExtensionTotalsMatchLegacySnapshots(t *testing.T) {
	st := newTestStore(t)
	root := t.TempDir()
	child := filepath.Join(root, "docs.txt")
	scanID := insertCompletedScan(t, st, root, []Node{
		{Path: root, Name: filepath.Base(root), Kind: "dir", SizeBytes: 15},
		{Path: child, ParentPath: root, Name: "docs.txt", Kind: "dir", SizeBytes: 9},
		{Path: filepath.Join(child, "notes.TXT"), ParentPath: child, Name: "notes.TXT", Kind: "file", SizeBytes: 6},
		{Path: filepath.Join(child, "package.tar.BIN"), ParentPath: child, Name: "package.tar.BIN", Kind: "file", SizeBytes: 3},
		{Path: filepath.Join(root, "README"), ParentPath: root, Name: "README", Kind: "file", SizeBytes: 6},
	})
	want := []ExtensionSummary{
		{Extension: "", Count: 1, TotalBytes: 6},
		{Extension: ".txt", Count: 1, TotalBytes: 6},
		{Extension: ".bin", Count: 1, TotalBytes: 3},
	}
	check := func(t *testing.T) {
		t.Helper()
		items, err := st.SummarizeExtensions(t.Context(), scanID, root, NodeQueryOptions{Limit: 1, Offset: 2})
		if err != nil || !slices.Equal(items, want) {
			t.Fatalf("got %+v, want %+v, error %v", items, want, err)
		}
	}
	check(t)
	if _, err := st.db.ExecContext(t.Context(), `DELETE FROM extension_totals WHERE scan_id=?`, scanID); err != nil {
		t.Fatal(err)
	}
	check(t)
}
