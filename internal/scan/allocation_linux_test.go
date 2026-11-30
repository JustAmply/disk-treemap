//go:build linux

package scan

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSparseAllocationAndHardlinks(t *testing.T) {
	root := t.TempDir()
	filename := filepath.Join(root, "sparse.bin")
	f, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(8 << 20); err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "nested")
	if err = os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(nested, "alias.bin")
	if err = os.Link(filename, alias); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	nodes := map[string]NodeRecord{}
	result, err := New(root, 4).Scan(context.Background(), func(n NodeRecord) error { mu.Lock(); defer mu.Unlock(); nodes[n.Path] = n; return nil })
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	allocated, _, _, _ := allocatedFile(info)
	if nodes[root].AllocatedBytes == nil || *nodes[root].AllocatedBytes != allocated {
		t.Fatalf("root allocation not deduplicated: %+v expected %d", nodes[root], allocated)
	}
	if allocated >= info.Size() {
		t.Fatal("sparse file allocation unexpectedly equals logical length")
	}
	if result.TotalBytes != 2*info.Size() {
		t.Fatal("logical size should retain both entries")
	}
	for _, path := range []string{filename, alias} {
		if !nodes[path].Hardlink {
			t.Fatal("missing hardlink marker")
		}
	}
	if nodes[nested].AllocatedBytes == nil || nodes[alias].AllocatedBytes == nil || *nodes[nested].AllocatedBytes != *nodes[alias].AllocatedBytes {
		t.Fatalf("nested allocation differs from its only file: %+v %+v", nodes[nested], nodes[alias])
	}
}
