package app

import (
	"context"
	"fmt"

	"github.com/justamply/disk-treemap/internal/store"
)

const (
	folderViewExpandedDirLimit = 12
	folderViewBranchLimit      = 14
	folderViewDescendantBudget = 240
	folderViewSyntheticMinByte = 1
)

type FolderViewTreemapNode struct {
	AllocatedBytes *int64 `json:"allocated_bytes"`
	Incomplete     bool   `json:"incomplete"`
	Excluded       bool   `json:"excluded"`
	Hardlink       bool   `json:"hardlink"`

	Name            string                  `json:"name"`
	Path            string                  `json:"path,omitempty"`
	Type            string                  `json:"type"`
	SizeBytes       int64                   `json:"size_bytes"`
	Clickable       bool                    `json:"clickable"`
	Synthetic       bool                    `json:"synthetic,omitempty"`
	HiddenItemCount int64                   `json:"hidden_item_count,omitempty"`
	Children        []FolderViewTreemapNode `json:"children,omitempty"`
}

func (v *folderView) buildTreemap(
	ctx context.Context,
	scanID int64,
	page store.FolderPage,
) (FolderViewTreemapNode, error) {
	root := toFolderViewTreemapNode(page.Folder)
	root.Clickable = false
	visibleItemLimit := min(len(page.Items), folderViewDescendantBudget)
	if page.Totals.Count > int64(visibleItemLimit) && visibleItemLimit == folderViewDescendantBudget {
		visibleItemLimit--
	}
	root.Children = make([]FolderViewTreemapNode, 0, visibleItemLimit+1)

	var renderedBytes int64
	for _, item := range page.Items[:visibleItemLimit] {
		root.Children = append(root.Children, toFolderViewTreemapNode(item))
		renderedBytes += item.SizeBytes
	}

	hiddenRootItems := page.Totals.Count - int64(visibleItemLimit)
	hiddenRootBytes := page.Totals.TotalBytes - renderedBytes
	if hiddenRootBytes < 0 {
		hiddenRootBytes = 0
	}
	if hiddenRootItems > 0 {
		root.Children = append(root.Children, buildSyntheticFolderViewNode(hiddenRootItems, hiddenRootBytes))
	}

	if page.HasActiveFilters || len(root.Children) == 0 {
		return root, nil
	}

	remainingBudget := folderViewDescendantBudget - len(root.Children)
	if remainingBudget <= 1 {
		return root, nil
	}

	expandedDirs := 0
	for idx := range root.Children {
		child := &root.Children[idx]
		if child.Type != "dir" || child.Synthetic {
			continue
		}
		if expandedDirs >= folderViewExpandedDirLimit || remainingBudget <= 1 {
			break
		}

		aggregate, err := v.store.AggregateChildrenWithOptions(ctx, scanID, child.Path, store.NodeQueryOptions{})
		if err != nil {
			return FolderViewTreemapNode{}, err
		}
		if aggregate.Count == 0 {
			continue
		}

		branchLimit := min(folderViewBranchLimit, remainingBudget)
		if aggregate.Count > int64(branchLimit) && branchLimit == remainingBudget {
			branchLimit--
		}
		if branchLimit < 1 {
			break
		}
		grandchildren, err := v.store.ListChildrenWithOptions(ctx, scanID, child.Path, store.NodeQueryOptions{
			Limit: branchLimit,
			Sort:  "size_desc",
		})
		if err != nil {
			return FolderViewTreemapNode{}, err
		}
		if len(grandchildren) == 0 {
			continue
		}

		child.Children = make([]FolderViewTreemapNode, 0, len(grandchildren)+1)
		var renderedGrandchildBytes int64
		for _, grandchild := range grandchildren {
			child.Children = append(child.Children, toFolderViewTreemapNode(grandchild))
			renderedGrandchildBytes += grandchild.SizeBytes
		}

		hiddenGrandchildren := aggregate.Count - int64(len(grandchildren))
		hiddenGrandchildBytes := child.SizeBytes - renderedGrandchildBytes
		if hiddenGrandchildBytes < 0 {
			hiddenGrandchildBytes = 0
		}
		if hiddenGrandchildren > 0 {
			child.Children = append(child.Children, buildSyntheticFolderViewNode(hiddenGrandchildren, hiddenGrandchildBytes))
		}

		expandedDirs++
		remainingBudget -= len(child.Children)
	}

	return root, nil
}

func toFolderViewTreemapNode(node store.Node) FolderViewTreemapNode {
	return FolderViewTreemapNode{
		AllocatedBytes: node.AllocatedBytes,
		Incomplete:     node.Incomplete,
		Excluded:       node.Excluded,
		Hardlink:       node.Hardlink,
		Name:           node.Name,
		Path:           node.Path,
		Type:           node.Kind,
		SizeBytes:      node.SizeBytes,
		Clickable:      node.Kind == "dir",
	}
}

func buildSyntheticFolderViewNode(hiddenCount, hiddenBytes int64) FolderViewTreemapNode {
	if hiddenBytes < folderViewSyntheticMinByte {
		hiddenBytes = folderViewSyntheticMinByte
	}

	label := "remaining item"
	if hiddenCount != 1 {
		label = "remaining items"
	}

	return FolderViewTreemapNode{
		Name:            fmt.Sprintf("%d %s", hiddenCount, label),
		Type:            "group",
		SizeBytes:       hiddenBytes,
		Clickable:       false,
		Synthetic:       true,
		HiddenItemCount: hiddenCount,
	}
}
