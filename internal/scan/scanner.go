package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"sync"
)

type NodeRecord struct {
	Path             string
	ParentPath       string
	Name             string
	Kind             string
	SizeBytes        int64
	MtimeUnix        int64
	AllocatedBytes   *int64
	DescendantDigest *[sha256.Size]byte
	Incomplete       bool
	Excluded         bool
	Hardlink         bool
}

type Result struct {
	TotalBytes      int64
	TotalNodes      int64
	WarningCount    int64
	Warnings        []Warning
	ExcludedCount   int64
	ExcludePatterns []string
}

type NodeCallback func(NodeRecord) error

type Engine interface {
	Scan(ctx context.Context, cb NodeCallback) (Result, error)
}

type Scanner struct {
	root        string
	fileLimiter *concurrencyLimiter
	dirLimiter  *concurrencyLimiter
	exclusions  []string
}

func New(root string, maxConcurrency int) *Scanner {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	s := &Scanner{root: filepath.Clean(root)}
	if maxConcurrency > 1 {
		s.fileLimiter = newConcurrencyLimiter(maxConcurrency, maxConcurrency)
		s.dirLimiter = newConcurrencyLimiter(maxConcurrency-1, maxConcurrency-1)
	}
	return s
}

type ConcurrencyStats struct {
	Limit int
	InUse int
	Max   int
}

type AdjustableConcurrency interface {
	SetConcurrencyLimit(limit int) int
	ConcurrencyStats() ConcurrencyStats
}

type concurrencyLimiter struct {
	mu        sync.Mutex
	limit     int
	inUse     int
	max       int
	waiting   int
	available chan struct{}
}

func newConcurrencyLimiter(limit, max int) *concurrencyLimiter {
	if max < 0 {
		max = 0
	}
	if limit < 0 {
		limit = 0
	}
	if limit > max {
		limit = max
	}
	return &concurrencyLimiter{limit: limit, max: max, available: make(chan struct{}, 1)}
}

func (l *concurrencyLimiter) Acquire(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	for {
		if err := ctx.Err(); err != nil {
			l.notifyWaiterLocked()
			return err
		}

		if l.inUse < l.limit {
			l.inUse++
			l.notifyWaiterLocked()
			return nil
		}
		l.waiting++
		l.mu.Unlock()

		select {
		case <-l.available:
		case <-ctx.Done():
		}
		l.mu.Lock()
		l.waiting--
	}
}

// Wake one waiter at a time. An awakened waiter passes on the notification
// if capacity remains, including when its context has been cancelled.
func (l *concurrencyLimiter) notifyWaiterLocked() {
	if l.waiting > 0 && l.inUse < l.limit {
		select {
		case l.available <- struct{}{}:
		default:
		}
	}
}

func (l *concurrencyLimiter) TryAcquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inUse >= l.limit {
		return false
	}
	l.inUse++
	return true
}

func (l *concurrencyLimiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inUse > 0 {
		l.inUse--
		l.notifyWaiterLocked()
	}
}

func (l *concurrencyLimiter) SetLimit(limit int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit < 0 {
		limit = 0
	}
	if limit > l.max {
		limit = l.max
	}
	l.limit = limit
	l.notifyWaiterLocked()
	return l.limit
}

func (l *concurrencyLimiter) Stats() ConcurrencyStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return ConcurrencyStats{Limit: l.limit, InUse: l.inUse, Max: l.max}
}

func (s *Scanner) SetConcurrencyLimit(limit int) int {
	if limit < 1 {
		limit = 1
	}
	if s.fileLimiter == nil {
		return 1
	}
	applied := s.fileLimiter.SetLimit(limit)
	if s.dirLimiter != nil {
		s.dirLimiter.SetLimit(applied - 1)
	}
	return applied
}

func (s *Scanner) ConcurrencyStats() ConcurrencyStats {
	if s.fileLimiter == nil {
		return ConcurrencyStats{Limit: 1, Max: 1}
	}
	fileStats := s.fileLimiter.Stats()
	if s.dirLimiter != nil {
		dirStats := s.dirLimiter.Stats()
		fileStats.InUse += dirStats.InUse
	}
	return fileStats
}

func (s *Scanner) Scan(ctx context.Context, cb NodeCallback) (Result, error) {
	if cb == nil {
		return Result{}, errors.New("node callback is required")
	}

	state := newScanState(s.root)
	emit := state.wrap(cb)
	result, err := s.scanNode(ctx, s.root, "", nil, s.dirLimiter, s.fileLimiter, emit, state)
	return Result{
		TotalBytes:      result.sizeBytes,
		TotalNodes:      result.count,
		WarningCount:    int64(len(state.warnings)),
		Warnings:        state.warnings,
		ExcludedCount:   state.excluded,
		ExcludePatterns: append([]string(nil), s.exclusions...),
	}, err
}

// ScanSeq provides a modern Go 1.23+ push iterator yielding NodeRecords.
// Iteration can be terminated early by the caller via standard break statements.
func (s *Scanner) ScanSeq(ctx context.Context) iter.Seq2[NodeRecord, error] {
	return func(yield func(NodeRecord, error) bool) {
		scanCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		type scanItem struct {
			rec NodeRecord
			err error
		}

		ch := make(chan scanItem, 64)

		go func() {
			defer close(ch)
			_, err := s.Scan(scanCtx, func(rec NodeRecord) error {
				select {
				case <-scanCtx.Done():
					return scanCtx.Err()
				case ch <- scanItem{rec: rec}:
					return nil
				}
			})
			if err != nil && !errors.Is(err, context.Canceled) {
				select {
				case <-scanCtx.Done():
				case ch <- scanItem{err: err}:
				}
			}
		}()

		for item := range ch {
			if item.err != nil {
				yield(NodeRecord{}, item.err)
				return
			}
			if !yield(item.rec, nil) {
				return
			}
		}
	}
}

func (s *Scanner) scanNode(
	ctx context.Context,
	path, parentPath string,
	entry fs.DirEntry,
	dirLimiter *concurrencyLimiter,
	fileLimiter *concurrencyLimiter,
	emit NodeCallback,
	state *scanState,
) (scannedNode, error) {
	if err := ctx.Err(); err != nil {
		return scannedNode{}, err
	}

	var info fs.FileInfo
	var err error
	if entry != nil {
		if entry.Type()&os.ModeSymlink != 0 {
			return scannedNode{}, nil
		}
		info, err = entry.Info()
	} else {
		info, err = os.Lstat(path)
	}
	if err != nil {
		if isNonFatal(err) {
			state.warn(path, "stat", err)
			return scannedNode{}, nil
		}
		return scannedNode{}, fmt.Errorf("lstat %q: %w", path, err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return scannedNode{}, nil
	}

	node := NodeRecord{
		Path:       path,
		ParentPath: parentPath,
		Name:       filepath.Base(path),
		MtimeUnix:  info.ModTime().Unix(),
	}

	if !info.IsDir() {
		node.Kind = "file"
		node.SizeBytes = info.Size()
		node.AllocatedBytes, node.Hardlink = state.allocation(info)
		return emitScannedNode(emit, node, 1)
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		if isNonFatal(err) {
			state.warn(path, "read_directory", err)
			node.Kind = "dir"
			if allocationSupported() {
				zero := int64(0)
				node.AllocatedBytes = &zero
			}
			return emitScannedNode(emit, node, 1)
		}
		return scannedNode{}, fmt.Errorf("read dir %q: %w", path, err)
	}

	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	// ReadDir orders children by name. Each result stays in that order even
	// when its scan finishes in a different worker.
	children := make([]scannedNode, len(entries))

	apply := func(index int, child scannedNode, applyErr error) {
		if applyErr == nil {
			children[index] = child
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = applyErr
		}
	}

	for i, childEntry := range entries {
		name := childEntry.Name()
		childPath := filepath.Join(path, name)
		if s.isExcluded(childPath, name) {
			kind := "file"
			if childEntry.IsDir() {
				kind = "dir"
			}
			zero := int64(0)
			child, err := emitScannedNode(emit, NodeRecord{Path: childPath, ParentPath: path, Name: name, Kind: kind, AllocatedBytes: &zero, Excluded: true}, 1)
			apply(i, child, err)
			continue
		}

		if childEntry.Type()&os.ModeSymlink != 0 {
			continue
		}

		if fileLimiter != nil && !childEntry.IsDir() {
			if err := fileLimiter.Acquire(ctx); err != nil {
				apply(i, scannedNode{}, err)
				continue
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer fileLimiter.Release()
				child, err := s.scanNode(ctx, childPath, path, childEntry, dirLimiter, fileLimiter, emit, state)
				apply(i, child, err)
			}()
			continue
		}

		spawned := false
		if dirLimiter != nil {
			if dirLimiter.TryAcquire() {
				spawned = true
			}
		}

		if spawned {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer dirLimiter.Release()
				child, err := s.scanNode(ctx, childPath, path, childEntry, dirLimiter, fileLimiter, emit, state)
				apply(i, child, err)
			}()
			continue
		}

		child, err := s.scanNode(ctx, childPath, path, childEntry, dirLimiter, fileLimiter, emit, state)
		apply(i, child, err)
	}

	wg.Wait()
	if firstErr != nil {
		return scannedNode{}, firstErr
	}

	summary := summarizeChildren(children)
	node.Kind = "dir"
	node.SizeBytes = summary.sizeBytes
	if summary.allocationKnown {
		node.AllocatedBytes = &summary.allocatedBytes
	}
	if summary.count != 0 {
		node.DescendantDigest = &summary.digest
	}
	return emitScannedNode(emit, node, summary.count+1)
}

func isNonFatal(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)
}
