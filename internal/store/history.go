package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

func (s *Store) SetSnapshotRetention(count int) { s.snapshotRetention = max(1, count) }

func (s *Store) ListSnapshots(ctx context.Context) ([]ScanRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM scan_runs WHERE status='completed' ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	runs := make([]ScanRun, 0, len(ids))
	for _, id := range ids {
		run, err := s.GetScanRun(ctx, id)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// VisitNodes streams matching nodes without applying the interactive page limit.
func (s *Store) VisitNodes(ctx context.Context, scanID int64, path string, recursive bool, opts NodeQueryOptions, visit func(Node) error) error {
	root, id, err := s.resolveNodeID(ctx, scanID, path)
	if err != nil {
		return err
	}
	prefix, err := descendantRelPrefix(root, path)
	if err != nil {
		return err
	}
	q := strings.Builder{}
	q.WriteString(`
		WITH RECURSIVE descendants(node_id,parent_id,name,kind,size_bytes,mtime_unix,allocated_bytes,incomplete,excluded,hardlink,rel_path) AS (
			SELECT node_id,parent_id,name,kind,size_bytes,mtime_unix,allocated_bytes,incomplete,excluded,hardlink,?||name FROM nodes`)
	if recursive {
		q.WriteString(" INDEXED BY idx_nodes_v2_scan_parent_name")
	}
	q.WriteString(" WHERE scan_id=? AND parent_id=?")
	args := []any{prefix, scanID, id}
	if recursive {
		q.WriteString(`
			UNION ALL
			SELECT n.node_id,n.parent_id,n.name,n.kind,n.size_bytes,n.mtime_unix,n.allocated_bytes,n.incomplete,n.excluded,n.hardlink,d.rel_path||?||n.name
			FROM descendants d
			CROSS JOIN nodes n INDEXED BY idx_nodes_v2_scan_parent_name ON n.scan_id=? AND n.parent_id=d.node_id`)
		args = append(args, string(filepath.Separator), scanID)
	}
	q.WriteString(`) SELECT node_id,parent_id,name,kind,size_bytes,mtime_unix,allocated_bytes,incomplete,excluded,hardlink,rel_path FROM descendants WHERE 1=1`)
	appendCompactNodeFilters(&q, &args, opts)
	q.WriteString(" ORDER BY " + normalizeSort(opts.Sort))
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		row, rel, err := scanCompactNodeRowWithRelPath(rows)
		if err != nil {
			return err
		}
		p := filepath.Join(root, rel)
		if err := visit(compactRowToNode(p, compactParentPath(root, p), row)); err != nil {
			return err
		}
	}
	return rows.Err()
}

type SnapshotChange struct {
	Path        string `json:"path"`
	Kind        string `json:"type"`
	Change      string `json:"change"`
	BeforeBytes int64  `json:"before_bytes"`
	AfterBytes  int64  `json:"after_bytes"`
	DeltaBytes  int64  `json:"delta_bytes"`
}

func (s *Store) CompareSnapshots(ctx context.Context, baseID, scanID int64, path string, limit, offset int) ([]SnapshotChange, error) {
	baseNodeID, err := s.comparisonNodeID(ctx, baseID, path)
	if err != nil {
		return nil, err
	}
	scanNodeID, err := s.comparisonNodeID(ctx, scanID, path)
	if err != nil {
		return nil, err
	}

	// Each snapshot has its own node IDs. Group their subtree entries by path.
	// Pin the parent index so a recursive step never scans the entire snapshot.
	const query = `
		WITH RECURSIVE tree(scan_id, node_id, kind, size_bytes, mtime_unix, path) AS (
			SELECT scan_id, node_id, kind, size_bytes, mtime_unix, ?5
			FROM nodes WHERE (scan_id, node_id) IN (VALUES (?1, ?3), (?2, ?4))
			UNION ALL
			SELECT n.scan_id, n.node_id, n.kind, n.size_bytes, n.mtime_unix, rtrim(t.path, ?6) || ?6 || n.name
			FROM tree t JOIN nodes n INDEXED BY idx_nodes_v2_scan_parent_name
				ON n.scan_id=t.scan_id AND n.parent_id=t.node_id
		), pairs AS (
			SELECT path,
				max(CASE WHEN scan_id=?1 THEN kind END) AS before_kind,
				max(CASE WHEN scan_id=?2 THEN kind END) AS after_kind,
				max(CASE WHEN scan_id=?1 THEN size_bytes END) AS before_bytes,
				max(CASE WHEN scan_id=?2 THEN size_bytes END) AS after_bytes,
				max(CASE WHEN scan_id=?1 THEN mtime_unix END) AS before_mtime,
				max(CASE WHEN scan_id=?2 THEN mtime_unix END) AS after_mtime
			FROM tree GROUP BY path
		)
		SELECT path, coalesce(after_kind, before_kind),
			CASE WHEN before_kind IS NULL THEN 'added' WHEN after_kind IS NULL THEN 'removed' ELSE 'modified' END,
			coalesce(before_bytes, 0), coalesce(after_bytes, 0),
			coalesce(after_bytes, 0) - coalesce(before_bytes, 0) AS delta_bytes
		FROM pairs
		WHERE before_kind IS NOT after_kind OR before_bytes IS NOT after_bytes OR before_mtime IS NOT after_mtime
		ORDER BY abs(delta_bytes) DESC, path ASC LIMIT ?7 OFFSET ?8
	`
	rows, err := s.db.QueryContext(ctx, query, baseID, scanID, baseNodeID, scanNodeID, path, string(filepath.Separator), limit, offset)
	if err != nil {
		return nil, fmt.Errorf("compare snapshots: %w", err)
	}
	defer rows.Close()
	items := make([]SnapshotChange, 0)
	for rows.Next() {
		var c SnapshotChange
		var kind int
		if err := rows.Scan(&c.Path, &kind, &c.Change, &c.BeforeBytes, &c.AfterBytes, &c.DeltaBytes); err != nil {
			return nil, err
		}
		c.Kind = compactKindName(kind)
		items = append(items, c)
	}
	return items, rows.Err()
}

func (s *Store) comparisonNodeID(ctx context.Context, scanID int64, path string) (int64, error) {
	root, id, err := s.resolveNodeID(ctx, scanID, path)
	if errors.Is(err, ErrNotFound) {
		// Node IDs start at one, so zero leaves the missing subtree out of the walk.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	// Keep path matching case-sensitive even where filepath.Rel folds the root prefix.
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return 0, err
	}
	if filepath.Join(root, rel) != path {
		return 0, nil
	}
	return id, nil
}
