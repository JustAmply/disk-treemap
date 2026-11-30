package scan

import (
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

type Warning struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
	Message   string `json:"message"`
}

// ValidateExclusions accepts slash-separated root-relative globs. A pattern
// without a slash matches a basename at any depth; ** is not supported.
func ValidateExclusions(patterns []string) error {
	for _, pattern := range patterns {
		if pattern == "" || strings.Contains(pattern, "\\") || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "**") || filepath.IsAbs(pattern) {
			return fmt.Errorf("invalid exclusion pattern %q: use relative slash-separated globs", pattern)
		}
		for _, part := range strings.Split(pattern, "/") {
			if part == ".." || part == "." || part == "" {
				return fmt.Errorf("invalid exclusion pattern %q", pattern)
			}
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("invalid exclusion pattern %q: %w", pattern, err)
		}
	}
	return nil
}

func (s *Scanner) SetExclusions(patterns []string) error {
	if err := ValidateExclusions(patterns); err != nil {
		return err
	}
	s.exclusions = append([]string(nil), patterns...)
	return nil
}

func (s *Scanner) isExcluded(filename, name string) bool {
	var relative string
	for _, pattern := range s.exclusions {
		candidate := name
		if strings.Contains(pattern, "/") {
			if relative == "" {
				relative, _ = filepath.Rel(s.root, filename)
				relative = filepath.ToSlash(relative)
			}
			candidate = relative
		}
		if matched, _ := path.Match(pattern, candidate); matched {
			return true
		}
	}
	return false
}

type scanState struct {
	mu          sync.Mutex
	hasWarnings atomic.Bool
	root        string
	warnings    []Warning
	incomplete  map[string]bool
	identities  map[fileIdentity]struct{}
	excluded    int64
}

func newScanState(root string) *scanState {
	return &scanState{root: root, incomplete: make(map[string]bool), identities: make(map[fileIdentity]struct{})}
}
func (s *scanState) warn(filename, operation string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.warnings = append(s.warnings, Warning{filename, operation, err.Error()})
	for current := filename; ; current = filepath.Dir(current) {
		s.incomplete[current] = true
		if current == s.root || filepath.Dir(current) == current {
			break
		}
	}
	s.hasWarnings.Store(true)
}
func (s *scanState) allocation(info fs.FileInfo) (*int64, bool) {
	bytes, identity, linked, supported := allocatedFile(info)
	if !supported {
		return nil, false
	}
	if linked {
		s.mu.Lock()
		if _, seen := s.identities[identity]; seen {
			bytes = 0
		} else {
			s.identities[identity] = struct{}{}
		}
		s.mu.Unlock()
	}
	return &bytes, linked
}
func (s *scanState) wrap(callback NodeCallback) NodeCallback {
	return func(node NodeRecord) error {
		if !node.Excluded && !s.hasWarnings.Load() {
			return callback(node)
		}
		s.mu.Lock()
		node.Incomplete = s.incomplete[node.Path]
		if node.Excluded {
			s.excluded++
		}
		s.mu.Unlock()
		return callback(node)
	}
}
