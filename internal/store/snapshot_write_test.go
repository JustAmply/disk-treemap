package store

import (
	"slices"
	"testing"
	"time"
)

func BenchmarkWriteSnapshot(b *testing.B) {
	root := b.TempDir()
	nodes := benchmarkSnapshotNodes(root, 60, 1000)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		st := newTestStoreForBenchmark(b)
		id, err := st.QueueRun(ctx, root)
		if err != nil {
			b.Fatal(err)
		}
		if err := st.StartRun(ctx, id, time.Now()); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()

		writer, err := st.BeginSnapshot(ctx, id)
		if err != nil {
			b.Fatal(err)
		}
		for batch := range slices.Chunk(nodes, 2048) {
			if err := writer.Write(ctx, batch); err != nil {
				_ = writer.Discard()
				b.Fatal(err)
			}
		}
		if err := writer.Publish(); err != nil {
			b.Fatal(err)
		}

		b.StopTimer()
		if err := st.Close(); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}
