package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"sync"
)

type NodeRecord struct {
	Path           string
	ParentPath     string
	Name           string
	Kind           string
	SizeBytes      int64
	MtimeUnix      int64
	AllocatedBytes *int64
	Incomplete     bool
	Excluded       bool
	Hardlink       bool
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
	totalBytes, totalNodes, _, err := s.scanNode(ctx, s.root, "", nil, nil, s.dirLimiter, s.fileLimiter, emit, state)
	return Result{
		TotalBytes:      totalBytes,
		TotalNodes:      totalNodes,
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
	knownInfo fs.FileInfo,
	dirLimiter *concurrencyLimiter,
	fileLimiter *concurrencyLimiter,
	emit NodeCallback,
	state *scanState,
) (int64, int64, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, err
	}

	var info fs.FileInfo
	var err error
	if knownInfo != nil {
		info = knownInfo
	} else if entry != nil {
		if entry.Type()&os.ModeSymlink != 0 {
			return 0, 0, 0, nil
		}
		info, err = entry.Info()
	} else {
		info, err = os.Lstat(path)
	}
	if err != nil {
		if isNonFatal(err) {
			state.warn(path, "stat", err)
			return 0, 0, 1, nil
		}
		return 0, 0, 0, fmt.Errorf("lstat %q: %w", path, err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return 0, 0, 0, nil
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
		if err := emit(node); err != nil {
			return 0, 0, 0, err
		}
		return node.SizeBytes, 1, 0, nil
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		if isNonFatal(err) {
			state.warn(path, "read_directory", err)
			node.Kind = "dir"
			node.SizeBytes = 0
			if emitErr := emit(node); emitErr != nil {
				return 0, 0, 0, emitErr
			}
			return 0, 1, 1, nil
		}
		return 0, 0, 0, fmt.Errorf("read dir %q: %w", path, err)
	}

	var totalSize int64
	var totalNodes int64
	var warningCount int64
	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup

	apply := func(sz, n, warnings int64, applyErr error) {
		mu.Lock()
		defer mu.Unlock()
		if applyErr != nil {
			if firstErr == nil {
				firstErr = applyErr
			}
			return
		}
		totalSize += sz
		totalNodes += n
		warningCount += warnings
	}

	for _, entry := range entries {
		childPath := filepath.Join(path, entry.Name())
		childEntry := entry
		if s.isExcluded(childPath) {
			kind := "file"
			if childEntry.IsDir() {
				kind = "dir"
			}
			if err := emit(NodeRecord{Path: childPath, ParentPath: path, Name: childEntry.Name(), Kind: kind, Excluded: true}); err != nil {
				apply(0, 0, 0, err)
			} else {
				apply(0, 1, 0, nil)
			}
			continue
		}

		if childEntry.Type()&os.ModeSymlink != 0 {
			continue
		}

		if fileLimiter != nil && !childEntry.IsDir() {
			if err := fileLimiter.Acquire(ctx); err != nil {
				apply(0, 0, 0, ctx.Err())
				continue
			}

			wg.Add(1)
			go func(p string, e fs.DirEntry) {
				defer wg.Done()
				defer fileLimiter.Release()

				info, infoErr := e.Info()
				if infoErr != nil {
					if isNonFatal(infoErr) {
						state.warn(p, "stat", infoErr)
						apply(0, 0, 1, nil)
						return
					}
					apply(0, 0, 0, fmt.Errorf("lstat %q: %w", p, infoErr))
					return
				}

				if info.Mode()&os.ModeSymlink != 0 {
					return
				}

				if info.IsDir() {
					sz, n, w, childErr := s.scanNode(ctx, p, path, e, info, dirLimiter, fileLimiter, emit, state)
					apply(sz, n, w, childErr)
					return
				}

				sz, n, w, childErr := s.scanNode(ctx, p, path, e, info, dirLimiter, fileLimiter, emit, state)
				apply(sz, n, w, childErr)
			}(childPath, childEntry)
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
			go func(p string, e fs.DirEntry) {
				defer wg.Done()
				defer dirLimiter.Release()
				sz, n, w, childErr := s.scanNode(ctx, p, path, e, nil, dirLimiter, fileLimiter, emit, state)
				apply(sz, n, w, childErr)
			}(childPath, childEntry)
			continue
		}

		sz, n, w, childErr := s.scanNode(ctx, childPath, path, childEntry, nil, dirLimiter, fileLimiter, emit, state)
		apply(sz, n, w, childErr)
	}

	wg.Wait()
	if firstErr != nil {
		return 0, 0, 0, firstErr
	}

	node.Kind = "dir"
	node.SizeBytes = totalSize
	if err := emit(node); err != nil {
		return 0, 0, 0, err
	}

	return totalSize, totalNodes + 1, warningCount, nil
}

func isNonFatal(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)
}
