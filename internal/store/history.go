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

// VisitFileSizes visits matching descendant files without sorting or reconstructing paths.
func (s *Store) VisitFileSizes(ctx context.Context, scanID int64, path string, opts NodeQueryOptions, visit func(name string, size int64)) error {
	root, id, err := s.resolveNodeID(ctx, scanID, path)
	if err != nil {
		return err
	}
	var query strings.Builder
	args := []any{scanID, id}
	if filepath.Clean(path) == root {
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
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			return err
		}
		visit(name, size)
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

	// Pair children by name under already matched parents. Carry directories and
	// changed entries through the walk so unchanged files need no path or sort work.
	const query = `
		WITH RECURSIVE pairs(path, before_id, after_id, before_kind, after_kind, before_bytes, after_bytes, before_mtime, after_mtime) AS (
			SELECT ?5, b.node_id, a.node_id, b.kind, a.kind, b.size_bytes, a.size_bytes, b.mtime_unix, a.mtime_unix
			FROM (SELECT 1)
			LEFT JOIN nodes b ON b.scan_id=?1 AND b.node_id=?3
			LEFT JOIN nodes a ON a.scan_id=?2 AND a.node_id=?4
			UNION ALL
			SELECT rtrim(p.path, ?6) || ?6 || b.name, b.node_id, a.node_id, b.kind, a.kind,
				b.size_bytes, a.size_bytes, b.mtime_unix, a.mtime_unix
			FROM pairs p
			CROSS JOIN nodes b INDEXED BY idx_nodes_v2_scan_parent_name ON b.scan_id=?1 AND b.parent_id=p.before_id
			LEFT JOIN nodes a INDEXED BY idx_nodes_v2_scan_parent_name ON a.scan_id=?2 AND a.parent_id=p.after_id AND a.name=b.name
			WHERE (p.before_kind=2 OR p.after_kind=2)
				AND (b.kind=2 OR a.kind=2 OR b.kind IS NOT a.kind OR b.size_bytes IS NOT a.size_bytes OR b.mtime_unix IS NOT a.mtime_unix)
			UNION ALL
			SELECT rtrim(p.path, ?6) || ?6 || a.name, NULL, a.node_id, NULL, a.kind, NULL, a.size_bytes, NULL, a.mtime_unix
			FROM pairs p
			CROSS JOIN nodes a INDEXED BY idx_nodes_v2_scan_parent_name ON a.scan_id=?2 AND a.parent_id=p.after_id
			WHERE (p.before_kind=2 OR p.after_kind=2) AND NOT EXISTS (
				SELECT 1 FROM nodes b WHERE b.scan_id=?1 AND b.parent_id=p.before_id AND b.name=a.name
			)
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
