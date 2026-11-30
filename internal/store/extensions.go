package store

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
)

// Keep materialization bounded for snapshots with many distinct extensions.
const snapshotExtensionLimit = 4096

// Store node IDs only for rare extensions. Common extensions can still use the
// sorted size index to find a page without sorting a large candidate set.
const indexedExtensionFileLimit = 128

type ExtensionSummary struct {
	Extension  string `json:"extension"`
	Count      int64  `json:"count"`
	TotalBytes int64  `json:"total_bytes"`
}

type snapshotExtensionTotal struct {
	ChildAggregate
	nodeIDs []byte
}

func fileExtension(name string) string { return strings.ToLower(filepath.Ext(name)) }

func addExtensionTotal(groups map[string]ChildAggregate, ext string, size int64) {
	total := groups[ext]
	total.Count++
	total.TotalBytes += size
	groups[ext] = total
}

func (w *SnapshotWriter) recordExtension(name string, size, nodeID int64) {
	ext := fileExtension(name)
	total, present := w.extensionTotals[ext]
	if len(w.extensionTotals) >= snapshotExtensionLimit {
		if !present {
			w.extensionTotals = nil
			return
		}
	}
	total.Count++
	total.TotalBytes += size
	if total.Count <= indexedExtensionFileLimit {
		total.nodeIDs = binary.AppendUvarint(total.nodeIDs, uint64(nodeID))
	} else {
		total.nodeIDs = nil
	}
	w.extensionTotals[ext] = total
}

func (w *SnapshotWriter) writeExtensionTotals() error {
	if w.extensionTotals == nil {
		return nil
	}
	stmt, err := w.tx.Prepare(`INSERT INTO extension_totals(scan_id, extension, file_count, total_bytes, node_ids) VALUES(?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for ext, total := range w.extensionTotals {
		if _, err := stmt.Exec(w.scanID, ext, total.Count, total.TotalBytes, total.nodeIDs); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) initExtensionCandidates(ctx context.Context) error {
	exists, err := s.tableHasColumn(ctx, "extension_totals", "node_ids")
	if err != nil || exists {
		return err
	}
	_, err = s.db.ExecContext(ctx, `ALTER TABLE extension_totals ADD COLUMN node_ids BLOB`)
	return err
}

func extensionSearchKey(extension string) string {
	if !strings.HasPrefix(extension, ".") || strings.ContainsAny(extension, `/\`) {
		return ""
	}
	// Compound suffixes use the final extension as a superset. The SQL search
	// still checks the full suffix and SQLite's case-folding semantics.
	return strings.ToLower(extension[strings.LastIndexByte(extension, '.'):])
}

func decodeExtensionNodeIDs(payload []byte, count int64) ([]int64, error) {
	if count < 1 || count > indexedExtensionFileLimit {
		return nil, fmt.Errorf("invalid snapshot extension node count: %d", count)
	}
	ids := make([]int64, 0, count)
	for len(payload) > 0 {
		id, n := binary.Uvarint(payload)
		if n <= 0 || id == 0 || id > math.MaxInt64 {
			return nil, fmt.Errorf("invalid snapshot extension node ID")
		}
		ids = append(ids, int64(id))
		payload = payload[n:]
	}
	if int64(len(ids)) != count {
		return nil, fmt.Errorf("snapshot extension has %d indexed nodes, expected %d", len(ids), count)
	}
	return ids, nil
}

func (s *Store) SummarizeExtensions(ctx context.Context, scanID int64, path string, opts NodeQueryOptions) ([]ExtensionSummary, error) {
	root, id, err := s.resolveNodeID(ctx, scanID, path)
	if err != nil {
		return nil, err
	}
	atRoot := filepath.Clean(path) == root
	if atRoot && opts.Query == "" && opts.Extension == "" && opts.MinSize <= 0 && opts.ModifiedBefore <= 0 {
		items, available, err := s.readExtensionTotals(ctx, scanID)
		if available || err != nil {
			return items, err
		}
	}
	var query strings.Builder
	args := []any{scanID, id}
	if atRoot {
		query.WriteString(`SELECT name, size_bytes FROM nodes WHERE scan_id=? AND node_id<>?`)
	} else {
		query.WriteString(`
			WITH RECURSIVE descendants(node_id, name, kind, size_bytes, mtime_unix) AS (
				SELECT node_id, name, kind, size_bytes, mtime_unix
				FROM nodes INDEXED BY idx_nodes_v2_scan_parent_name WHERE scan_id=?1 AND parent_id=?2
				UNION ALL
				SELECT n.node_id, n.name, n.kind, n.size_bytes, n.mtime_unix
				FROM descendants d
				CROSS JOIN nodes n INDEXED BY idx_nodes_v2_scan_parent_name ON n.scan_id=?1 AND n.parent_id=d.node_id
				WHERE d.kind=2
			)
			SELECT name, size_bytes FROM descendants WHERE 1=1
		`)
	}
	opts.Kind = "file"
	appendCompactNodeFilters(&query, &args, opts)
	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make(map[string]ChildAggregate)
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			return nil, err
		}
		addExtensionTotal(groups, fileExtension(name), size)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items := make([]ExtensionSummary, 0, len(groups))
	for ext, total := range groups {
		items = append(items, ExtensionSummary{Extension: ext, Count: total.Count, TotalBytes: total.TotalBytes})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].TotalBytes != items[j].TotalBytes {
			return items[i].TotalBytes > items[j].TotalBytes
		}
		return items[i].Extension < items[j].Extension
	})
	return items, nil
}

func (s *Store) readExtensionTotals(ctx context.Context, scanID int64) ([]ExtensionSummary, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT extension, file_count, total_bytes FROM extension_totals
		WHERE scan_id=? ORDER BY total_bytes DESC, extension`, scanID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]ExtensionSummary, 0)
	available := false
	for rows.Next() {
		var item ExtensionSummary
		if err := rows.Scan(&item.Extension, &item.Count, &item.TotalBytes); err != nil {
			return nil, false, err
		}
		available = true
		// The extensionless row also records a complete tally for a snapshot with no files.
		if item.Count > 0 {
			items = append(items, item)
		}
	}
	return items, available, rows.Err()
}
