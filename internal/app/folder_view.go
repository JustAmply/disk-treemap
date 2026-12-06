package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/justamply/disk-treemap/internal/pathutil"
	"github.com/justamply/disk-treemap/internal/store"
)

const (
	largestDefaultLimit = 100
	largestMaxLimit     = 1000
)

type FolderViewRequest struct {
	Path string
	store.NodeQueryOptions
}

type ChildrenResponse struct {
	ScanID     int64        `json:"scan_id"`
	Path       string       `json:"path"`
	TotalBytes int64        `json:"total_bytes"`
	Children   []store.Node `json:"children"`
}

type LargestResponse struct {
	HasMore    bool         `json:"has_more"`
	NextOffset int          `json:"next_offset"`
	ScanID     int64        `json:"scan_id"`
	Path       string       `json:"path"`
	Items      []store.Node `json:"items"`
}

type FolderViewSummary struct {
	AllocatedBytes *int64 `json:"allocated_bytes"`
	Incomplete     bool   `json:"incomplete"`
	Excluded       bool   `json:"excluded"`
	Hardlink       bool   `json:"hardlink"`

	Name              string `json:"name"`
	TotalBytes        int64  `json:"total_bytes"`
	VisibleBytes      int64  `json:"visible_bytes"`
	MatchingItemCount int64  `json:"matching_item_count"`
	ReturnedItemCount int    `json:"returned_item_count"`
	VisibleDirCount   int    `json:"visible_dir_count"`
	VisibleFileCount  int    `json:"visible_file_count"`
	HiddenItemCount   int64  `json:"hidden_item_count"`
	HasActiveFilters  bool   `json:"has_active_filters"`
	IsResultTruncated bool   `json:"is_result_truncated"`
}

type FolderViewResponse struct {
	HasMore    bool                  `json:"has_more"`
	NextOffset int                   `json:"next_offset"`
	ScanID     int64                 `json:"scan_id"`
	Path       string                `json:"path"`
	Summary    FolderViewSummary     `json:"summary"`
	Items      []store.Node          `json:"items"`
	Treemap    FolderViewTreemapNode `json:"treemap"`
}

type folderView struct {
	rootPath    string
	maxChildren int
	store       *store.Store
}

func newFolderView(rootPath string, maxChildren int, st *store.Store) *folderView {
	if maxChildren < 1 {
		maxChildren = 1
	}
	return &folderView{
		rootPath:    rootPath,
		maxChildren: maxChildren,
		store:       st,
	}
}

func (v *folderView) children(ctx context.Context, scanID int64, request FolderViewRequest) (ChildrenResponse, error) {
	normalized, err := v.normalize(request, v.maxChildren, v.maxChildren)
	if err != nil {
		return ChildrenResponse{}, err
	}

	node, err := v.store.GetNode(ctx, scanID, normalized.Path)
	if err != nil {
		return ChildrenResponse{}, err
	}
	children, err := v.store.ListChildrenWithOptions(ctx, scanID, normalized.Path, normalized.NodeQueryOptions)
	if err != nil {
		return ChildrenResponse{}, err
	}

	return ChildrenResponse{
		ScanID:     scanID,
		Path:       normalized.Path,
		TotalBytes: node.SizeBytes,
		Children:   children,
	}, nil
}

func (v *folderView) largest(ctx context.Context, scanID int64, request FolderViewRequest) (LargestResponse, error) {
	normalized, err := v.normalize(request, largestMaxLimit, largestDefaultLimit)
	if err != nil {
		return LargestResponse{}, err
	}

	options := normalized.NodeQueryOptions
	options.Limit++
	items, err := v.store.ListLargestInPathWithOptions(ctx, scanID, normalized.Path, options)
	if err != nil {
		return LargestResponse{}, err
	}

	hasMore := len(items) > normalized.Limit
	if hasMore {
		items = items[:normalized.Limit]
	}
	return LargestResponse{
		HasMore:    hasMore,
		NextOffset: normalized.Offset + len(items),
		ScanID:     scanID,
		Path:       normalized.Path,
		Items:      items,
	}, nil
}

func (v *folderView) read(ctx context.Context, scanID int64, request FolderViewRequest) (FolderViewResponse, error) {
	normalized, err := v.normalize(request, v.maxChildren, v.maxChildren)
	if err != nil {
		return FolderViewResponse{}, err
	}

	page, err := v.store.ReadFolderPage(ctx, scanID, normalized.Path, normalized.NodeQueryOptions)
	if err != nil {
		return FolderViewResponse{}, err
	}

	summary := summarizeFolderView(page)
	treemap, err := v.buildTreemap(ctx, scanID, page)
	if err != nil {
		return FolderViewResponse{}, err
	}

	return FolderViewResponse{
		HasMore:    int64(normalized.Offset+len(page.Items)) < page.Totals.Count,
		NextOffset: normalized.Offset + len(page.Items),
		ScanID:     scanID,
		Path:       normalized.Path,
		Summary:    summary,
		Items:      page.Items,
		Treemap:    treemap,
	}, nil
}

func (v *folderView) normalize(request FolderViewRequest, maxLimit, defaultLimit int) (FolderViewRequest, error) {
	path, err := pathutil.NormalizeWithinRoot(v.rootPath, request.Path)
	if err != nil {
		return FolderViewRequest{}, err
	}
	request.Path = path
	request.Extension = strings.ToLower(strings.TrimSpace(request.Extension))
	if request.Extension != "" && (!strings.HasPrefix(request.Extension, ".") || strings.ContainsAny(request.Extension, `/\`)) {
		return FolderViewRequest{}, fmt.Errorf("%w: extension must start with a dot and contain no path separators", ErrInvalidInput)
	}
	if request.Offset < 0 || request.ModifiedBefore < 0 {
		return FolderViewRequest{}, fmt.Errorf("%w: offset and modified_before must be nonnegative", ErrInvalidInput)
	}
	request.Query = strings.TrimSpace(request.Query)
	request.Kind = strings.TrimSpace(request.Kind)
	request.Sort = strings.TrimSpace(request.Sort)

	if request.Limit <= 0 {
		request.Limit = defaultLimit
	}
	if request.Limit > maxLimit {
		request.Limit = maxLimit
	}

	switch request.Kind {
	case "", "file", "dir":
	default:
		return FolderViewRequest{}, fmt.Errorf("%w: unsupported type filter %q", ErrInvalidInput, request.Kind)
	}

	switch request.Sort {
	case "", "size_desc", "size_asc", "name_asc", "name_desc":
	default:
		return FolderViewRequest{}, fmt.Errorf("%w: unsupported sort %q", ErrInvalidInput, request.Sort)
	}
	if request.Sort == "" {
		request.Sort = "size_desc"
	}
	if request.MinSize < 0 {
		return FolderViewRequest{}, fmt.Errorf("%w: min_size must be >= 0", ErrInvalidInput)
	}
	return request, nil
}

func summarizeFolderView(page store.FolderPage) FolderViewSummary {
	current := page.Folder
	summary := FolderViewSummary{
		AllocatedBytes:    current.AllocatedBytes,
		Incomplete:        current.Incomplete,
		Excluded:          current.Excluded,
		Hardlink:          current.Hardlink,
		Name:              current.Name,
		TotalBytes:        current.SizeBytes,
		VisibleBytes:      page.Totals.TotalBytes,
		MatchingItemCount: page.Totals.Count,
		ReturnedItemCount: len(page.Items),
		HiddenItemCount:   max(page.Totals.Count-int64(len(page.Items)), 0),
		HasActiveFilters:  page.HasActiveFilters,
	}
	summary.IsResultTruncated = summary.HiddenItemCount > 0
	for _, item := range page.Items {
		switch item.Kind {
		case "dir":
			summary.VisibleDirCount++
		case "file":
			summary.VisibleFileCount++
		}
	}
	return summary
}
