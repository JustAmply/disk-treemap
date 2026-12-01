package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	sqliteMaxBindParameters = 32766
	nodeInsertColumnCount   = 7
	nodeRowsPerInsert       = 256
	nodeWriterStageTable    = "node_writer_stage"

	compactKindFile = 1
	compactKindDir  = 2

	stagedKindMask   = 0b11
	stagedIncomplete = 1 << 2
	stagedExcluded   = 1 << 3
	stagedHardlink   = 1 << 4
)

type Store struct {
	db                *sql.DB
	snapshotRetention int
}

type ScanStatus string

const (
	ScanQueued    ScanStatus = "queued"
	ScanRunning   ScanStatus = "running"
	ScanCompleted ScanStatus = "completed"
	ScanFailed    ScanStatus = "failed"
	ScanCancelled ScanStatus = "cancelled"
)

type ScanRun struct {
	ID           int64         `json:"id"`
	StartedAt    *time.Time    `json:"started_at,omitempty"`
	FinishedAt   *time.Time    `json:"finished_at,omitempty"`
	Status       ScanStatus    `json:"status"`
	Error        string        `json:"error,omitempty"`
	RootPath     string        `json:"root_path"`
	TotalBytes   int64         `json:"total_bytes"`
	TotalNodes   int64         `json:"total_nodes"`
	WarningCount int64         `json:"warning_count"`
	Progress     *ScanProgress `json:"progress,omitempty"`
}

type ScanProgress struct {
	CurrentPath  string     `json:"current_path"`
	ScannedNodes int64      `json:"scanned_nodes"`
	ScannedFiles int64      `json:"scanned_files"`
	ScannedDirs  int64      `json:"scanned_dirs"`
	ScannedBytes int64      `json:"scanned_bytes"`
	UpdatedAt    *time.Time `json:"updated_at,omitempty"`
}

type ScanOutcome struct {
	Status       ScanStatus
	FinishedAt   time.Time
	TotalBytes   int64
	TotalNodes   int64
	WarningCount int64
	Error        string
}

type Node struct {
	Path             string             `json:"path"`
	ParentPath       string             `json:"parent_path"`
	Name             string             `json:"name"`
	Kind             string             `json:"type"`
	SizeBytes        int64              `json:"size_bytes"`
	MtimeUnix        int64              `json:"mtime_unix"`
	AllocatedBytes   *int64             `json:"allocated_bytes"`
	DescendantDigest *[sha256.Size]byte `json:"-"`
	Incomplete       bool               `json:"incomplete"`
	Excluded         bool               `json:"excluded"`
	Hardlink         bool               `json:"hardlink"`
}

type NodeQueryOptions struct {
	Offset         int
	Extension      string
	ModifiedBefore int64
	Limit          int
	Query          string
	Kind           string
	MinSize        int64
	Sort           string
}

type ChildAggregate struct {
	Count      int64
	TotalBytes int64
}

type snapshotFolderTotal struct {
	ChildAggregate
	sumUnavailable bool
}

type SnapshotWriter struct {
	tx               *sql.Tx
	insert           *sql.Stmt
	insertArgs       []any
	scanID           int64
	nextNodeID       int64
	pathIDs          map[string]int64
	pendingParents   map[string]struct{}
	folderTotals     map[int64]snapshotFolderTotal
	extensionTotals  map[string]snapshotExtensionTotal
	directoryDigests []directoryDigest
}

type compactNodeRow struct {
	NodeID           int64
	ParentID         sql.NullInt64
	Name             string
	KindCode         int
	SizeBytes        int64
	MtimeUnix        int64
	AllocatedBytes   *int64
	DescendantDigest *[sha256.Size]byte
	Incomplete       bool
	Excluded         bool
	Hardlink         bool
}

func Open(dbPath string) (*Store, error) {
	path := (&url.URL{Path: filepath.ToSlash(dbPath)}).EscapedPath()
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Init(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err != nil {
		return fmt.Errorf("enable incremental auto vacuum: %w", err)
	}

	schema := []string{
		`CREATE TABLE IF NOT EXISTS scan_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			started_at TEXT,
			finished_at TEXT,
			status TEXT NOT NULL,
			error TEXT NOT NULL DEFAULT '',
			root_path TEXT NOT NULL,
			total_bytes INTEGER NOT NULL DEFAULT 0,
			total_nodes INTEGER NOT NULL DEFAULT 0,
			warning_count INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_scan_runs_status_id ON scan_runs(status, id DESC);`,
	}

	for _, stmt := range schema {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("init scan schema: %w", err)
		}
	}

	if err := s.prepareCompactNodeSchema(ctx); err != nil {
		return err
	}

	nodeSchema := []string{
		`CREATE TABLE IF NOT EXISTS nodes (
			scan_id INTEGER NOT NULL,
			node_id INTEGER NOT NULL,
			parent_id INTEGER,
			name TEXT NOT NULL,
			kind INTEGER NOT NULL CHECK(kind IN (1,2)),
			size_bytes INTEGER NOT NULL,
			mtime_unix INTEGER NOT NULL,
			allocated_bytes INTEGER,
			incomplete INTEGER NOT NULL DEFAULT 0,
			excluded INTEGER NOT NULL DEFAULT 0,
			hardlink INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (scan_id, node_id),
			FOREIGN KEY (scan_id) REFERENCES scan_runs(id) ON DELETE CASCADE,
			FOREIGN KEY (scan_id, parent_id) REFERENCES nodes(scan_id, node_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
		) WITHOUT ROWID;`,
		`CREATE INDEX IF NOT EXISTS idx_nodes_v2_scan_parent_size ON nodes(scan_id, parent_id, size_bytes DESC, name);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_nodes_v2_scan_parent_name ON nodes(scan_id, parent_id, name);`,
		`CREATE INDEX IF NOT EXISTS idx_nodes_v2_scan_size ON nodes(scan_id, size_bytes DESC, name);`,
		`CREATE TABLE IF NOT EXISTS folder_totals (
			scan_id INTEGER NOT NULL REFERENCES scan_runs(id) ON DELETE CASCADE,
			parent_id INTEGER NOT NULL,
			item_count INTEGER NOT NULL,
			total_bytes INTEGER NOT NULL,
			PRIMARY KEY (scan_id, parent_id)
		) WITHOUT ROWID;`,
		`CREATE TABLE IF NOT EXISTS extension_totals (
			scan_id INTEGER NOT NULL REFERENCES scan_runs(id) ON DELETE CASCADE,
			extension TEXT NOT NULL,
			file_count INTEGER NOT NULL,
			total_bytes INTEGER NOT NULL,
			node_ids BLOB,
			PRIMARY KEY (scan_id, extension)
		) WITHOUT ROWID;`,
		`CREATE TABLE IF NOT EXISTS directory_digests (
			scan_id INTEGER NOT NULL REFERENCES scan_runs(id) ON DELETE CASCADE,
			node_id INTEGER NOT NULL,
			digest BLOB NOT NULL,
			PRIMARY KEY (scan_id, node_id)
		) WITHOUT ROWID;`,
	}

	for _, stmt := range nodeSchema {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("init compact node schema: %w", err)
		}
	}
	if err := s.initNodeMetadata(ctx); err != nil {
		return err
	}
	if err := s.initExtensionCandidates(ctx); err != nil {
		return fmt.Errorf("init extension candidates: %w", err)
	}
	if err := s.initScanDiagnostics(ctx); err != nil {
		return err
	}
	if err := s.discardLegacyRuns(ctx); err != nil {
		return err
	}
	return nil
}

func (s *Store) prepareCompactNodeSchema(ctx context.Context) error {
	nodesExists, err := s.tableExists(ctx, "nodes")
	if err != nil {
		return err
	}
	legacyExists, err := s.tableExists(ctx, "legacy_nodes")
	if err != nil {
		return err
	}
	if !nodesExists {
		return nil
	}

	hasNodeID, err := s.tableHasColumn(ctx, "nodes", "node_id")
	if err != nil {
		return err
	}
	if hasNodeID {
		return nil
	}

	if legacyExists {
		return errors.New("cannot migrate legacy nodes: both nodes and legacy_nodes tables exist")
	}

	if _, err := s.db.ExecContext(ctx, `ALTER TABLE nodes RENAME TO legacy_nodes`); err != nil {
		return fmt.Errorf("rename legacy nodes table: %w", err)
	}
	return nil
}

func (s *Store) discardLegacyRuns(ctx context.Context) error {
	exists, err := s.tableExists(ctx, "legacy_nodes")
	if err != nil || !exists {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin legacy cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM scan_runs WHERE id IN (SELECT DISTINCT scan_id FROM legacy_nodes)`); err != nil {
		return fmt.Errorf("delete legacy scan runs: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE legacy_nodes`); err != nil {
		return fmt.Errorf("drop legacy nodes: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit legacy cleanup: %w", err)
	}
	return nil
}

func (s *Store) QueueRun(ctx context.Context, rootPath string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO scan_runs(status, root_path) VALUES(?, ?)`, ScanQueued, rootPath)
	if err != nil {
		return 0, fmt.Errorf("insert scan run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("scan id: %w", err)
	}
	return id, nil
}

func (s *Store) StartRun(ctx context.Context, scanID int64, startedAt time.Time) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE scan_runs
		SET status=?, started_at=?
		WHERE id=? AND status=?
	`, ScanRunning, startedAt.UTC().Format(time.RFC3339Nano), scanID, ScanQueued)
	if err != nil {
		return fmt.Errorf("mark running: %w", err)
	}
	return requireTransition(result, scanID, string(ScanQueued), string(ScanRunning))
}

func (s *Store) FinishRun(ctx context.Context, scanID int64, outcome ScanOutcome) error {
	if outcome.Status != ScanCompleted && outcome.Status != ScanFailed && outcome.Status != ScanCancelled {
		return fmt.Errorf("finish scan: invalid terminal status %q", outcome.Status)
	}
	allowedStatus := ScanRunning
	expectedStatus := string(ScanRunning)
	if outcome.Status != ScanCompleted {
		allowedStatus = ScanQueued
		expectedStatus = "queued or running"
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE scan_runs
		SET status=?, finished_at=?, total_bytes=?, total_nodes=?, warning_count=?, error=?
		WHERE id=? AND (status=? OR (?<>? AND status=?))
	`, outcome.Status, outcome.FinishedAt.UTC().Format(time.RFC3339Nano), outcome.TotalBytes, outcome.TotalNodes, outcome.WarningCount, outcome.Error, scanID, allowedStatus, outcome.Status, ScanCompleted, ScanRunning)
	if err != nil {
		return fmt.Errorf("complete scan: %w", err)
	}
	return requireTransition(result, scanID, expectedStatus, string(outcome.Status))
}

func requireTransition(result sql.Result, scanID int64, from, to string) error {
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check scan transition: %w", err)
	}
	if changed != 1 {
		return fmt.Errorf("%w: scan %d from %s to %s", ErrInvalidScanTransition, scanID, from, to)
	}
	return nil
}

func (s *Store) FailInterruptedScans(ctx context.Context, finishedAt time.Time) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM scan_runs WHERE status IN ('queued', 'running') ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("select interrupted scans: %w", err)
	}
	defer rows.Close()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan interrupted id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate interrupted scans: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	finished := finishedAt.UTC().Format(time.RFC3339Nano)
	message := "scan interrupted before completion; start a new scan"
	for start := 0; start < len(ids); start += sqliteMaxBindParameters {
		end := start + sqliteMaxBindParameters
		if end > len(ids) {
			end = len(ids)
		}

		chunk := ids[start:end]
		query := `UPDATE scan_runs SET status='failed', finished_at=?, error=? WHERE id IN (` + strings.Join(makePlaceholders(len(chunk)), ",") + `)`
		args := make([]any, 0, len(chunk)+2)
		args = append(args, finished, message)
		for _, id := range chunk {
			args = append(args, id)
		}

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return nil, fmt.Errorf("fail interrupted scans: %w", err)
		}
	}

	return ids, nil
}

func (s *Store) BeginSnapshot(ctx context.Context, scanID int64) (*SnapshotWriter, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.`+nodeWriterStageTable); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("drop stale node writer stage: %w", err)
	}
	// The final node table enforces uniqueness when the snapshot is published.
	if _, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE `+nodeWriterStageTable+` (
			node_id INTEGER NOT NULL,
			parent_id INTEGER,
			name TEXT NOT NULL,
			attributes INTEGER NOT NULL,
			size_bytes INTEGER NOT NULL,
			mtime_unix INTEGER NOT NULL,
			allocated_bytes INTEGER
		)
	`); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("create node writer stage: %w", err)
	}
	return &SnapshotWriter{
		tx:              tx,
		insertArgs:      make([]any, 0, nodeRowsPerInsert*nodeInsertColumnCount),
		scanID:          scanID,
		nextNodeID:      1,
		pathIDs:         map[string]int64{},
		pendingParents:  map[string]struct{}{},
		folderTotals:    map[int64]snapshotFolderTotal{},
		extensionTotals: map[string]snapshotExtensionTotal{"": {}},
	}, nil
}

func (w *SnapshotWriter) Write(ctx context.Context, nodes []Node) error {
	if len(nodes) == 0 {
		return nil
	}

	stored := make([]compactNodeRow, 0, len(nodes))
	for _, node := range nodes {
		kindCode, err := compactKindCode(node.Kind)
		if err != nil {
			return err
		}
		nodeID := w.idForPath(node.Path, false)

		var parentID sql.NullInt64
		if node.ParentPath != "" {
			parentID = sql.NullInt64{Int64: w.idForPath(node.ParentPath, true), Valid: true}
		}
		stored = append(stored, compactNodeRow{
			NodeID:           nodeID,
			ParentID:         parentID,
			Name:             node.Name,
			KindCode:         kindCode,
			SizeBytes:        node.SizeBytes,
			MtimeUnix:        node.MtimeUnix,
			AllocatedBytes:   node.AllocatedBytes,
			DescendantDigest: node.DescendantDigest,
			Incomplete:       node.Incomplete,
			Excluded:         node.Excluded,
			Hardlink:         node.Hardlink,
		})
	}

	return w.writeCompactRows(ctx, stored)
}

func (w *SnapshotWriter) idForPath(path string, parentReference bool) int64 {
	if id, ok := w.pathIDs[path]; ok {
		if !parentReference {
			delete(w.pendingParents, path)
		}
		return id
	}
	id := w.nextNodeID
	w.nextNodeID++
	w.pathIDs[path] = id
	if parentReference {
		w.pendingParents[path] = struct{}{}
	}
	return id
}

func (w *SnapshotWriter) writeCompactRows(ctx context.Context, nodes []compactNodeRow) error {
	for chunk := range slices.Chunk(nodes, nodeRowsPerInsert) {
		if err := w.writeCompactChunk(ctx, chunk); err != nil {
			return err
		}
		for _, node := range chunk {
			if node.KindCode == compactKindDir && node.DescendantDigest != nil {
				w.directoryDigests = append(w.directoryDigests, directoryDigest{nodeID: node.NodeID, sum: *node.DescendantDigest})
			}
			if !node.ParentID.Valid {
				continue
			}
			if node.KindCode == compactKindFile && w.extensionTotals != nil {
				w.recordExtension(node.Name, node.SizeBytes, node.NodeID)
			}
			parentID := node.ParentID.Int64
			total := w.folderTotals[parentID]
			total.Count++
			// Use SQLite's original SUM for sizes outside the cacheable range.
			if node.SizeBytes < 0 || node.SizeBytes > math.MaxInt64-total.TotalBytes {
				total.sumUnavailable = true
			} else {
				total.TotalBytes += node.SizeBytes
			}
			w.folderTotals[parentID] = total
		}
	}

	return nil
}

func (w *SnapshotWriter) writeCompactChunk(ctx context.Context, nodes []compactNodeRow) error {
	args := w.insertArgs[:0]
	for _, node := range nodes {
		attributes := node.KindCode
		if node.Incomplete {
			attributes |= stagedIncomplete
		}
		if node.Excluded {
			attributes |= stagedExcluded
		}
		if node.Hardlink {
			attributes |= stagedHardlink
		}
		args = append(args, node.NodeID, nullableNullInt64(node.ParentID), node.Name, attributes, node.SizeBytes, node.MtimeUnix, node.AllocatedBytes)
	}
	defer clear(args)

	var err error
	if len(nodes) == nodeRowsPerInsert {
		// Reuse one statement across adaptive write-batch sizes. The
		// transaction closes it on publish or discard.
		if w.insert == nil {
			w.insert, err = w.tx.PrepareContext(ctx, nodeInsertSQL(nodeRowsPerInsert))
			if err != nil {
				return fmt.Errorf("prepare compact node insert: %w", err)
			}
		}
		_, err = w.insert.ExecContext(ctx, args...)
	} else {
		_, err = w.tx.ExecContext(ctx, nodeInsertSQL(len(nodes)), args...)
	}
	if err != nil {
		return fmt.Errorf("insert compact node batch (%d): %w", len(nodes), err)
	}

	return nil
}

func nodeInsertSQL(rows int) string {
	const values = "(?,?,?,?,?,?,?)"
	return `INSERT INTO ` + nodeWriterStageTable +
		`(node_id, parent_id, name, attributes, size_bytes, mtime_unix, allocated_bytes) VALUES ` +
		values + strings.Repeat(","+values, rows-1)
}

func (w *SnapshotWriter) writeFolderTotals() error {
	const columns = 4
	args := make([]any, 0, nodeRowsPerInsert*columns)
	flush := func() error {
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(args)/columns), ",")
		_, err := w.tx.Exec(`INSERT INTO folder_totals(scan_id, parent_id, item_count, total_bytes) VALUES `+values, args...)
		args = args[:0]
		return err
	}
	for parentID, total := range w.folderTotals {
		if total.sumUnavailable {
			continue
		}
		args = append(args, w.scanID, parentID, total.Count, total.TotalBytes)
		if len(args) == cap(args) {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if len(args) > 0 {
		return flush()
	}
	return nil
}

func (w *SnapshotWriter) Publish() error {
	if w == nil {
		return nil
	}
	for path := range w.pendingParents {
		_ = w.tx.Rollback()
		return fmt.Errorf("parent path %q was not written", path)
	}
	if _, err := w.tx.Exec(`
		INSERT INTO nodes(scan_id, node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink)
		SELECT ?, node_id, parent_id, name, attributes & ?, size_bytes, mtime_unix, allocated_bytes,
			(attributes & ?) <> 0, (attributes & ?) <> 0, (attributes & ?) <> 0
		FROM `+nodeWriterStageTable+`
		ORDER BY node_id
	`, w.scanID, stagedKindMask, stagedIncomplete, stagedExcluded, stagedHardlink); err != nil {
		_ = w.tx.Rollback()
		return fmt.Errorf("materialize staged nodes: %w", err)
	}
	if err := w.writeFolderTotals(); err != nil {
		_ = w.tx.Rollback()
		return fmt.Errorf("write snapshot folder totals: %w", err)
	}
	if err := w.writeExtensionTotals(); err != nil {
		_ = w.tx.Rollback()
		return fmt.Errorf("write snapshot extension totals: %w", err)
	}
	if err := w.writeDirectoryDigests(); err != nil {
		_ = w.tx.Rollback()
		return fmt.Errorf("write snapshot directory digests: %w", err)
	}
	if _, err := w.tx.Exec(`DROP TABLE IF EXISTS temp.` + nodeWriterStageTable); err != nil {
		_ = w.tx.Rollback()
		return fmt.Errorf("drop node writer stage: %w", err)
	}
	return w.tx.Commit()
}

func (w *SnapshotWriter) Discard() error {
	if w == nil {
		return nil
	}
	return w.tx.Rollback()
}

func (s *Store) GetScanRun(ctx context.Context, scanID int64) (ScanRun, error) {
	var run ScanRun
	var startedAt, finishedAt sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, started_at, finished_at, status, error, root_path, total_bytes, total_nodes, warning_count
		FROM scan_runs WHERE id=?
	`, scanID).Scan(&run.ID, &startedAt, &finishedAt, &run.Status, &run.Error, &run.RootPath, &run.TotalBytes, &run.TotalNodes, &run.WarningCount)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ScanRun{}, ErrNotFound
		}
		return ScanRun{}, fmt.Errorf("get scan run: %w", err)
	}
	attachScanTimestamps(&run, startedAt, finishedAt)
	return run, nil
}

func (s *Store) GetLatestScanRun(ctx context.Context) (*ScanRun, error) {
	return s.getLatestScanRun(ctx, "")
}

func (s *Store) GetLatestCompletedScanRun(ctx context.Context) (*ScanRun, error) {
	return s.getLatestScanRun(ctx, ScanCompleted)
}

func (s *Store) getLatestScanRun(ctx context.Context, status ScanStatus) (*ScanRun, error) {
	query := `
		SELECT id, started_at, finished_at, status, error, root_path, total_bytes, total_nodes, warning_count
		FROM scan_runs
	`
	args := make([]any, 0, 1)
	if status != "" {
		query += ` WHERE status=?`
		args = append(args, status)
	}
	query += ` ORDER BY id DESC LIMIT 1`

	var run ScanRun
	var startedAt, finishedAt sql.NullString
	err := s.db.QueryRowContext(ctx, query, args...).Scan(
		&run.ID,
		&startedAt,
		&finishedAt,
		&run.Status,
		&run.Error,
		&run.RootPath,
		&run.TotalBytes,
		&run.TotalNodes,
		&run.WarningCount,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get latest scan run: %w", err)
	}
	attachScanTimestamps(&run, startedAt, finishedAt)
	return &run, nil
}

func (s *Store) PruneOperationalScans(ctx context.Context) ([]int64, error) {
	var latestID sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM scan_runs ORDER BY id DESC LIMIT 1`).Scan(&latestID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get latest scan id: %w", err)
	}

	keepIDs := map[int64]struct{}{}
	if latestID.Valid {
		keepIDs[latestID.Int64] = struct{}{}
	}
	retained, err := s.db.QueryContext(ctx, `SELECT id FROM scan_runs WHERE status='completed' ORDER BY id DESC LIMIT ?`, max(1, s.snapshotRetention))
	if err != nil {
		return nil, err
	}
	for retained.Next() {
		var id int64
		if err := retained.Scan(&id); err != nil {
			retained.Close()
			return nil, err
		}
		keepIDs[id] = struct{}{}
	}
	err = retained.Err()
	retained.Close()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id FROM scan_runs ORDER BY id DESC`)
	if err != nil {
		return nil, fmt.Errorf("select scan runs to prune: %w", err)
	}
	defer rows.Close()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan prune id: %w", err)
		}
		if _, keep := keepIDs[id]; !keep {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate prune ids: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin prune tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for start := 0; start < len(ids); start += sqliteMaxBindParameters {
		end := start + sqliteMaxBindParameters
		if end > len(ids) {
			end = len(ids)
		}

		chunk := ids[start:end]
		query := `DELETE FROM scan_runs WHERE id IN (` + strings.Join(makePlaceholders(len(chunk)), ",") + `)`
		args := make([]any, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return nil, fmt.Errorf("delete pruned scan runs: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit prune tx: %w", err)
	}

	return ids, nil
}

func (s *Store) OptimizeStorage(ctx context.Context, forceVacuum bool) error {
	if _, err := s.db.ExecContext(ctx, `PRAGMA optimize`); err != nil {
		return fmt.Errorf("optimize sqlite planner stats: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("truncate wal checkpoint: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA incremental_vacuum`); err != nil {
		return fmt.Errorf("incremental vacuum: %w", err)
	}
	if forceVacuum {
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return fmt.Errorf("vacuum sqlite database: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return fmt.Errorf("post-vacuum wal checkpoint: %w", err)
		}
	}
	return nil
}

func (s *Store) GetNode(ctx context.Context, scanID int64, path string) (Node, error) {
	rootPath, nodeID, err := s.resolveNodeID(ctx, scanID, path)
	if err != nil {
		return Node{}, err
	}
	return s.getNodeByID(ctx, scanID, nodeID, rootPath, path)
}

func (s *Store) getNodeByID(ctx context.Context, scanID, nodeID int64, rootPath, path string) (Node, error) {
	row, err := s.getCompactNodeRow(ctx, scanID, nodeID)
	if err != nil {
		return Node{}, err
	}

	cleanPath := filepath.Clean(path)
	return compactRowToNode(cleanPath, compactParentPath(rootPath, cleanPath), row), nil
}

func (s *Store) ReadFolderPage(ctx context.Context, scanID int64, path string, opts NodeQueryOptions) (Node, []Node, ChildAggregate, error) {
	rootPath, id, err := s.resolveNodeID(ctx, scanID, path)
	if err != nil {
		return Node{}, nil, ChildAggregate{}, err
	}
	items, err := s.listChildrenByID(ctx, scanID, id, path, opts)
	if err != nil {
		return Node{}, nil, ChildAggregate{}, err
	}
	total, err := s.aggregateChildrenByID(ctx, scanID, id, opts)
	if err != nil {
		return Node{}, nil, ChildAggregate{}, err
	}
	// Read the folder last so a concurrent prune cannot yield an empty page.
	folder, err := s.getNodeByID(ctx, scanID, id, rootPath, path)
	if err != nil {
		return Node{}, nil, ChildAggregate{}, err
	}
	return folder, items, total, nil
}

func (s *Store) AggregateChildrenWithOptions(ctx context.Context, scanID int64, parentPath string, opts NodeQueryOptions) (ChildAggregate, error) {
	_, parentID, err := s.resolveNodeID(ctx, scanID, parentPath)
	if err != nil {
		return ChildAggregate{}, err
	}
	return s.aggregateChildrenByID(ctx, scanID, parentID, opts)
}

func (s *Store) aggregateChildrenByID(ctx context.Context, scanID, parentID int64, opts NodeQueryOptions) (ChildAggregate, error) {
	const liveAggregate = `
		SELECT COUNT(*), COALESCE(SUM(size_bytes), 0)
		FROM nodes
		WHERE scan_id=?1 AND parent_id=?2
	`

	var filters strings.Builder
	args := []any{scanID, parentID}
	appendCompactNodeFilters(&filters, &args, opts)
	query := liveAggregate + filters.String()
	if filters.Len() == 0 {
		// LIMIT lets SQLite skip the live aggregate on a cached hit. Older
		// snapshots and empty folders still use the indexed parent lookup.
		query = `SELECT item_count, total_bytes FROM folder_totals WHERE scan_id=?1 AND parent_id=?2 UNION ALL ` + liveAggregate + ` LIMIT 1`
	}

	var agg ChildAggregate
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&agg.Count, &agg.TotalBytes); err != nil {
		return ChildAggregate{}, fmt.Errorf("aggregate children: %w", err)
	}

	return agg, nil
}

func (s *Store) ListChildrenWithOptions(ctx context.Context, scanID int64, parentPath string, opts NodeQueryOptions) ([]Node, error) {
	_, parentID, err := s.resolveNodeID(ctx, scanID, parentPath)
	if err != nil {
		return nil, err
	}
	return s.listChildrenByID(ctx, scanID, parentID, parentPath, opts)
}

func (s *Store) listChildrenByID(ctx context.Context, scanID, parentID int64, parentPath string, opts NodeQueryOptions) ([]Node, error) {
	if opts.Limit <= 0 {
		opts.Limit = 500
	}

	sortClause := normalizeSort(opts.Sort)
	query := strings.Builder{}
	query.WriteString(`
		SELECT node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink
		FROM nodes
		WHERE scan_id=? AND parent_id=?
	`)

	args := []any{scanID, parentID}
	appendCompactNodeFilters(&query, &args, opts)

	query.WriteString(" ORDER BY ")
	query.WriteString(sortClause)
	query.WriteString(" LIMIT ? OFFSET ?")
	args = append(args, opts.Limit, opts.Offset)

	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list children: %w", err)
	}
	defer rows.Close()

	cleanParentPath := filepath.Clean(parentPath)
	items := make([]Node, 0)
	for rows.Next() {
		row, err := scanCompactNodeRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan child row: %w", err)
		}
		childPath := filepath.Join(cleanParentPath, row.Name)
		items = append(items, compactRowToNode(childPath, cleanParentPath, row))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate children: %w", err)
	}
	return items, nil
}

func (s *Store) ListLargestInPathWithOptions(ctx context.Context, scanID int64, basePath string, opts NodeQueryOptions) ([]Node, error) {
	if opts.Limit <= 0 {
		opts.Limit = 100
	}

	root, err := s.lookupSnapshotRoot(ctx, scanID, extensionSearchKey(opts.Extension))
	var baseID int64
	if err == nil {
		baseID, err = s.resolveSnapshotPath(ctx, scanID, root, basePath)
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return []Node{}, nil
		}
		return nil, err
	}

	var query string
	var args []any
	rootPath := root.path
	if filepath.Clean(basePath) == rootPath {
		if root.extensionCount.Valid && root.extensionCount.Int64 == 0 {
			return []Node{}, nil
		}
		var candidates []int64
		if len(root.extensionIDs) != 0 {
			candidates, err = decodeExtensionNodeIDs(root.extensionIDs, root.extensionCount.Int64)
			if err != nil {
				return nil, err
			}
		}
		query, args = largestAtRootQuery(scanID, baseID, opts, candidates)
	} else {
		baseRelPrefix, err := descendantRelPrefix(rootPath, basePath)
		if err != nil {
			return nil, err
		}
		query, args = largestInSubtreeQuery(scanID, baseID, baseRelPrefix, opts)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list largest: %w", err)
	}
	defer rows.Close()

	items := make([]Node, 0)
	for rows.Next() {
		row, relPath, err := scanCompactNodeRowWithRelPath(rows)
		if err != nil {
			return nil, fmt.Errorf("scan largest row: %w", err)
		}
		path := filepath.Join(rootPath, relPath)
		items = append(items, compactRowToNode(path, compactParentPath(rootPath, path), row))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate largest rows: %w", err)
	}
	return items, nil
}

func largestAtRootQuery(scanID, rootID int64, opts NodeQueryOptions, candidateIDs []int64) (string, []any) {
	// A snapshot is one tree. Use the scan-wide size index to find the page
	// before reconstructing paths for its entries.
	sortClause := normalizeSort(opts.Sort)
	var query strings.Builder
	query.WriteString(`
		WITH RECURSIVE candidates AS (
			SELECT node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink
			FROM nodes
	`)
	if len(candidateIDs) > 0 {
		// Use direct primary-key lookups for the small candidate set.
		query.WriteString(" NOT INDEXED")
	}
	query.WriteString(" WHERE scan_id=?1 AND node_id<>?2")
	args := []any{scanID, rootID}
	if len(candidateIDs) > 0 {
		query.WriteString(" AND node_id IN (" + strings.Join(makePlaceholders(len(candidateIDs)), ",") + ")")
		for _, id := range candidateIDs {
			args = append(args, id)
		}
	}
	appendCompactNodeFilters(&query, &args, opts)
	query.WriteString(" ORDER BY " + sortClause + " LIMIT ? OFFSET ?")
	query.WriteString(`
		), paths(node_id, ancestor_id, rel_path) AS (
			SELECT node_id, parent_id, name FROM candidates
			UNION ALL
			SELECT p.node_id, n.parent_id, n.name || ? || p.rel_path
			FROM paths p JOIN nodes n ON n.scan_id=?1 AND n.node_id=p.ancestor_id
			WHERE p.ancestor_id<>?2
		)
		SELECT node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink, rel_path
		FROM candidates JOIN paths USING (node_id)
		WHERE ancestor_id=?2
		ORDER BY ` + sortClause)
	args = append(args, opts.Limit, opts.Offset, string(filepath.Separator))
	return query.String(), args
}

func largestInSubtreeQuery(scanID, baseID int64, baseRelPrefix string, opts NodeQueryOptions) (string, []any) {
	sortClause := normalizeSort(opts.Sort)
	query := strings.Builder{}
	// Drive the recursion from each discovered parent. Without statistics SQLite
	// can choose to scan all nodes in the snapshot on each recursive step.
	query.WriteString(`
		WITH RECURSIVE descendants(node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink, rel_path) AS (
			SELECT node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink, ? || name
			FROM nodes INDEXED BY idx_nodes_v2_scan_parent_name
			WHERE scan_id=? AND parent_id=?
			UNION ALL
			SELECT n.node_id, n.parent_id, n.name, n.kind, n.size_bytes, n.mtime_unix, n.allocated_bytes, n.incomplete, n.excluded, n.hardlink, d.rel_path || ? || n.name
			FROM descendants d
			CROSS JOIN nodes n INDEXED BY idx_nodes_v2_scan_parent_name ON n.scan_id=? AND n.parent_id=d.node_id
		)
		SELECT node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink, rel_path
		FROM descendants
		WHERE 1=1
	`)

	separator := string(filepath.Separator)
	args := []any{baseRelPrefix, scanID, baseID, separator, scanID}
	appendCompactNodeFilters(&query, &args, opts)

	query.WriteString(" ORDER BY ")
	query.WriteString(sortClause)
	query.WriteString(" LIMIT ? OFFSET ?")
	args = append(args, opts.Limit, opts.Offset)
	return query.String(), args
}

type snapshotRoot struct {
	path           string
	id             int64
	extensionCount sql.NullInt64
	extensionIDs   []byte
}

func (s *Store) lookupSnapshotRoot(ctx context.Context, scanID int64, extension string) (snapshotRoot, error) {
	const rootSource = `
		FROM scan_runs r JOIN nodes n ON n.scan_id=r.id AND n.parent_id IS NULL
	`
	var root snapshotRoot
	var err error
	if extension == "" {
		err = s.db.QueryRowContext(ctx, `SELECT r.root_path, n.node_id`+rootSource+`WHERE r.id=? LIMIT 1`, scanID).Scan(&root.path, &root.id)
	} else {
		// A complete tally can prove absence. A missing tally or candidate
		// list leaves the regular search available for older snapshots.
		err = s.db.QueryRowContext(ctx, `
			SELECT r.root_path, n.node_id,
				CASE WHEN complete.scan_id IS NOT NULL THEN COALESCE(ext.file_count, 0) END, ext.node_ids`+rootSource+`
			LEFT JOIN extension_totals complete ON complete.scan_id=r.id AND complete.extension=''
			LEFT JOIN extension_totals ext ON ext.scan_id=r.id AND ext.extension=?2
			WHERE r.id=?1 LIMIT 1
		`, scanID, extension).Scan(&root.path, &root.id, &root.extensionCount, &root.extensionIDs)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return snapshotRoot{}, ErrNotFound
	}
	if err != nil {
		return snapshotRoot{}, fmt.Errorf("get snapshot root: %w", err)
	}
	root.path = filepath.Clean(root.path)
	return root, nil
}

func (s *Store) resolveNodeID(ctx context.Context, scanID int64, requestedPath string) (string, int64, error) {
	root, err := s.lookupSnapshotRoot(ctx, scanID, "")
	if err != nil {
		return "", 0, err
	}
	id, err := s.resolveSnapshotPath(ctx, scanID, root, requestedPath)
	return root.path, id, err
}

func (s *Store) resolveSnapshotPath(ctx context.Context, scanID int64, root snapshotRoot, requestedPath string) (int64, error) {
	cleanRequested := filepath.Clean(requestedPath)
	rel, err := filepath.Rel(root.path, cleanRequested)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return 0, ErrNotFound
	}

	if rel == "." {
		return root.id, nil
	}

	currentID := root.id
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		if name == "" || name == "." {
			continue
		}
		var nextID int64
		err := s.db.QueryRowContext(ctx, `
			SELECT node_id FROM nodes
			WHERE scan_id=? AND parent_id=? AND name=?
		`, scanID, currentID, name).Scan(&nextID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, ErrNotFound
			}
			return 0, fmt.Errorf("resolve node path: %w", err)
		}
		currentID = nextID
	}

	return currentID, nil
}

func (s *Store) getCompactNodeRow(ctx context.Context, scanID, nodeID int64) (compactNodeRow, error) {
	var row compactNodeRow
	err := s.db.QueryRowContext(ctx, `
		SELECT node_id, parent_id, name, kind, size_bytes, mtime_unix, allocated_bytes, incomplete, excluded, hardlink
		FROM nodes WHERE scan_id=? AND node_id=?
	`, scanID, nodeID).Scan(&row.NodeID, &row.ParentID, &row.Name, &row.KindCode, &row.SizeBytes, &row.MtimeUnix, &row.AllocatedBytes, &row.Incomplete, &row.Excluded, &row.Hardlink)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return compactNodeRow{}, ErrNotFound
		}
		return compactNodeRow{}, fmt.Errorf("get compact node: %w", err)
	}
	return row, nil
}

func scanCompactNodeRow(rows *sql.Rows) (compactNodeRow, error) {
	var row compactNodeRow
	err := rows.Scan(&row.NodeID, &row.ParentID, &row.Name, &row.KindCode, &row.SizeBytes, &row.MtimeUnix, &row.AllocatedBytes, &row.Incomplete, &row.Excluded, &row.Hardlink)
	return row, err
}

func scanCompactNodeRowWithRelPath(rows *sql.Rows) (compactNodeRow, string, error) {
	var row compactNodeRow
	var relPath string
	err := rows.Scan(&row.NodeID, &row.ParentID, &row.Name, &row.KindCode, &row.SizeBytes, &row.MtimeUnix, &row.AllocatedBytes, &row.Incomplete, &row.Excluded, &row.Hardlink, &relPath)
	return row, relPath, err
}

func compactRowToNode(path, parentPath string, row compactNodeRow) Node {
	return Node{
		Path:           filepath.Clean(path),
		ParentPath:     parentPath,
		Name:           row.Name,
		Kind:           compactKindName(row.KindCode),
		SizeBytes:      row.SizeBytes,
		MtimeUnix:      row.MtimeUnix,
		AllocatedBytes: row.AllocatedBytes,
		Incomplete:     row.Incomplete,
		Excluded:       row.Excluded,
		Hardlink:       row.Hardlink,
	}
}

func compactParentPath(rootPath, path string) string {
	cleanRoot := filepath.Clean(rootPath)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanRoot {
		return ""
	}
	return filepath.Dir(cleanPath)
}

func descendantRelPrefix(rootPath, basePath string) (string, error) {
	cleanRoot := filepath.Clean(rootPath)
	cleanBase := filepath.Clean(basePath)
	if cleanRoot == cleanBase {
		return "", nil
	}
	rel, err := filepath.Rel(cleanRoot, cleanBase)
	if err != nil {
		return "", fmt.Errorf("relative descendant prefix: %w", err)
	}
	return rel + string(filepath.Separator), nil
}

func nullableNullInt64(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func compactKindCode(kind string) (int, error) {
	switch kind {
	case "file":
		return compactKindFile, nil
	case "dir":
		return compactKindDir, nil
	default:
		return 0, fmt.Errorf("unsupported node kind %q", kind)
	}
}

func compactKindName(kindCode int) string {
	switch kindCode {
	case compactKindFile:
		return "file"
	case compactKindDir:
		return "dir"
	default:
		return ""
	}
}

func appendCompactNodeFilters(query *strings.Builder, args *[]any, opts NodeQueryOptions) {
	if opts.Extension != "" {
		query.WriteString(" AND kind=1 AND lower(substr(name, -length(?)))=?")
		*args = append(*args, opts.Extension, opts.Extension)
	}
	if opts.ModifiedBefore > 0 {
		query.WriteString(" AND mtime_unix<?")
		*args = append(*args, opts.ModifiedBefore)
	}

	if opts.Kind == "file" || opts.Kind == "dir" {
		kindCode, _ := compactKindCode(opts.Kind)
		query.WriteString(" AND kind=?")
		*args = append(*args, kindCode)
	}
	if opts.Query != "" {
		query.WriteString(" AND lower(name) LIKE ?")
		*args = append(*args, "%"+strings.ToLower(opts.Query)+"%")
	}
	if opts.MinSize > 0 {
		query.WriteString(" AND size_bytes>=?")
		*args = append(*args, opts.MinSize)
	}
}

func normalizeSort(sort string) string {
	switch sort {
	case "size_asc":
		return "size_bytes ASC, name ASC, node_id ASC"
	case "name_asc":
		return "name ASC, node_id ASC"
	case "name_desc":
		return "name DESC, node_id ASC"
	case "size_desc", "":
		return "size_bytes DESC, name ASC, node_id ASC"
	default:
		return "size_bytes DESC, name ASC, node_id ASC"
	}
}

func (s *Store) tableExists(ctx context.Context, name string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&count); err != nil {
		return false, fmt.Errorf("check table %s: %w", name, err)
	}
	return count > 0, nil
}

func (s *Store) tableHasColumn(ctx context.Context, table, column string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("table info %s: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name string
		var typ string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return false, fmt.Errorf("scan table info %s: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate table info %s: %w", table, err)
	}
	return false, nil
}

func attachScanTimestamps(run *ScanRun, startedAt, finishedAt sql.NullString) {
	if startedAt.Valid {
		t, err := time.Parse(time.RFC3339Nano, startedAt.String)
		if err == nil {
			run.StartedAt = &t
		}
	}
	if finishedAt.Valid {
		t, err := time.Parse(time.RFC3339Nano, finishedAt.String)
		if err == nil {
			run.FinishedAt = &t
		}
	}
}

func makePlaceholders(n int) []string {
	items := make([]string, n)
	for i := 0; i < n; i++ {
		items[i] = "?"
	}
	return items
}

var (
	ErrNotFound              = errors.New("not found")
	ErrInvalidScanTransition = errors.New("invalid scan transition")
)
