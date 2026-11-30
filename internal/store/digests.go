package store

import (
	"crypto/sha256"
	"slices"
	"strings"
)

type directoryDigest struct {
	nodeID int64
	sum    [sha256.Size]byte
}

func (w *SnapshotWriter) writeDirectoryDigests() error {
	if len(w.directoryDigests) == 0 {
		return nil
	}
	args := make([]any, 1, 1+2*nodeRowsPerInsert)
	args[0] = w.scanID
	for batch := range slices.Chunk(w.directoryDigests, nodeRowsPerInsert) {
		args = args[:1]
		for i := range batch {
			args = append(args, batch[i].nodeID, batch[i].sum[:])
		}
		query := `INSERT INTO directory_digests(scan_id, node_id, digest) VALUES (?1,?,?)` + strings.Repeat(",(?1,?,?)", len(batch)-1)
		if _, err := w.tx.Exec(query, args...); err != nil {
			return err
		}
	}
	return nil
}
