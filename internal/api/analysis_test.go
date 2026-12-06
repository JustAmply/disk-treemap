package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/justamply/disk-treemap/internal/app"
	"github.com/justamply/disk-treemap/internal/store"
	"github.com/justamply/disk-treemap/internal/testsupport"
)

func TestSnapshotAnalysisAndExports(t *testing.T) {
	t.Parallel()
	root, data := t.TempDir(), t.TempDir()
	cfg := testsupport.TestConfig(root, data)
	st := testsupport.OpenStore(t, data)
	svc := app.NewService(cfg, st)
	mux := http.NewServeMux()
	NewHandler(svc, cfg, "../../web").Register(mux)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := get("/api/v1/scans"); rec.Code != http.StatusOK {
		t.Fatalf("empty scan collection: %d %s", rec.Code, rec.Body.String())
	}
	node := func(name, kind string, size, mtime int64) store.Node {
		p := filepath.Join(root, name)
		parent := filepath.Dir(p)
		if name == "" {
			parent = ""
		}
		return store.Node{Path: p, ParentPath: parent, Name: filepath.Base(p), Kind: kind, SizeBytes: size, MtimeUnix: mtime}
	}
	before := testsupport.CompletedScan(t, st, root, []store.Node{node("", "dir", 30, 1), node("old.txt", "file", 10, 1), node("keep.bin", "file", 20, 1)})
	after := testsupport.CompletedScan(t, st, root, []store.Node{node("", "dir", 70, 1), node("new.txt", "file", 10, 2), node("keep.bin", "file", 30, 1), node("sub", "dir", 30, 1), node("sub/a.TXT", "file", 30, 1)})
	prefix := "/api/v1/scans/" + strconv.FormatInt(after, 10)
	deleteRec := httptest.NewRecorder()
	mux.ServeHTTP(deleteRec, httptest.NewRequest(http.MethodDelete, prefix, nil))
	if deleteRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete snapshot: %d %s", deleteRec.Code, deleteRec.Body.String())
	}
	if rec := get(prefix + "/diff?base_scan_id=1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("diff without base: %d %s", rec.Code, rec.Body.String())
	}
	pathQuery := "path=" + url.QueryEscape(root)
	for _, query := range []string{"offset=-1", "modified_before=-1", "extension=txt", "extension=.a/b"} {
		rec := get(prefix + "/extensions?" + pathQuery + "&" + query)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid filter %s: %d %s", query, rec.Code, rec.Body.String())
		}
	}
	rec := get(prefix + "/explore?" + pathQuery + "&limit=1&offset=1&sort=size_desc")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var view app.FolderViewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Items) != 1 || !view.HasMore || view.NextOffset != 2 || view.Summary.MatchingItemCount != 3 {
		t.Fatalf("page: %+v", view)
	}
	if view.Summary.HasActiveFilters {
		t.Fatal("pagination and sorting must leave the page unfiltered")
	}
	t.Run("date filter bounds the treemap and preserves page totals", func(t *testing.T) {
		rec := get(prefix + "/explore?" + pathQuery + "&modified_before=2&sort=name_asc&limit=1&offset=1")
		if rec.Code != http.StatusOK {
			t.Fatalf("filtered page: %d %s", rec.Code, rec.Body.String())
		}
		var filtered app.FolderViewResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil {
			t.Fatal(err)
		}
		if len(filtered.Items) != 1 || filtered.Items[0].Name != "sub" || filtered.HasMore || filtered.NextOffset != 2 {
			t.Fatalf("filtered page: %+v", filtered)
		}
		summary := filtered.Summary
		if !summary.HasActiveFilters || summary.TotalBytes != 70 || summary.VisibleBytes != 60 || summary.MatchingItemCount != 2 {
			t.Fatalf("filtered summary: %+v", summary)
		}
		if tiles := filtered.Treemap.Children; len(tiles) != 2 || tiles[0].Name != "sub" || len(tiles[0].Children) != 0 || !tiles[1].Synthetic {
			t.Fatalf("filtered treemap: %+v", tiles)
		}
	})
	rec = get(prefix + "/largest?" + pathQuery + "&extension=.txt&modified_before=2&limit=1")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var largest app.LargestResponse
	json.Unmarshal(rec.Body.Bytes(), &largest)
	if len(largest.Items) != 1 || largest.Items[0].Name != "a.TXT" || largest.HasMore {
		t.Fatalf("filtered recursive search: %+v", largest)
	}
	rec = get(prefix + "/extensions?" + pathQuery)
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var groups struct {
		Items []app.ExtensionSummary `json:"items"`
	}
	json.Unmarshal(rec.Body.Bytes(), &groups)
	if len(groups.Items) != 2 || groups.Items[0].Extension != ".txt" || groups.Items[0].Count != 2 || groups.Items[0].TotalBytes != 40 {
		t.Fatalf("groups: %+v", groups)
	}
	rec = get(prefix + "/extensions?path=" + url.QueryEscape(filepath.Join(root, "sub")) + "&extension=.txt&modified_before=2&limit=1&offset=2")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &groups); err != nil || len(groups.Items) != 1 || groups.Items[0] != (app.ExtensionSummary{Extension: ".txt", Count: 1, TotalBytes: 30}) {
		t.Fatalf("filtered subtree groups: %+v, error %v", groups, err)
	}
	rec = get(prefix + "/diff?" + pathQuery + "&base=" + strconv.FormatInt(before, 10))
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var diff app.SnapshotDiff
	json.Unmarshal(rec.Body.Bytes(), &diff)
	changes := map[string]store.SnapshotChange{}
	for _, c := range diff.Items {
		changes[filepath.Base(c.Path)] = c
	}
	if changes["old.txt"].Change != "removed" || changes["new.txt"].Change != "added" || changes["keep.bin"].DeltaBytes != 10 {
		t.Fatalf("diff: %+v", diff)
	}
	rec = get(prefix + "/export?" + pathQuery + "&scope=recursive&format=csv&limit=1")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil || len(records) != 5 {
		t.Fatalf("full export must ignore interactive page limit: %v %v", records, err)
	}
	rec = get(prefix + "/export?" + pathQuery + "&scope=recursive&format=json&extension=.txt")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var export struct {
		Items  []store.Node `json:"items"`
		ScanID int64        `json:"scan_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &export); err != nil {
		t.Fatal(err)
	}
	if len(export.Items) != 2 || export.ScanID != after {
		t.Fatalf("export: %+v", export)
	}
	rec = get("/api/v1/scans")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var history struct {
		Scans []store.ScanRun `json:"scans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Scans) != 2 || history.Scans[0].ID != after || history.Scans[1].ID != before {
		t.Fatalf("history: %+v", history)
	}
	latest := history.Scans[0]
	if latest.Status != store.ScanCompleted || latest.RootPath != root || latest.TotalNodes != 5 || latest.StartedAt == nil || latest.FinishedAt == nil {
		t.Fatalf("incomplete snapshot metadata: %+v", latest)
	}
	st.SetSnapshotRetention(2)
	third := testsupport.CompletedScan(t, st, root, []store.Node{node("", "dir", 0, 1)})
	if _, err := st.PruneOperationalScans(context.Background()); err != nil {
		t.Fatal(err)
	}
	runs, err := st.ListSnapshots(context.Background())
	if err != nil || len(runs) != 2 || runs[0].ID != third || runs[1].ID != after {
		t.Fatalf("retention: %+v %v", runs, err)
	}
}

func BenchmarkSnapshotAnalysis(b *testing.B) {
	const dirs, filesPerDir = 12, 2500
	root, data := b.TempDir(), b.TempDir()
	cfg := testsupport.TestConfig(root, data)
	st := testsupport.OpenStore(b, data)
	mux := http.NewServeMux()
	NewHandler(app.NewService(cfg, st), cfg, "../../web").Register(mux)
	nodes := make([]store.Node, 0, 1+dirs*(filesPerDir+1))
	nodes = append(nodes, store.Node{Path: root, Name: filepath.Base(root), Kind: "dir", SizeBytes: dirs * filesPerDir})
	for i := range dirs {
		name := fmt.Sprintf("dir-%02d", i)
		dir := filepath.Join(root, name)
		nodes = append(nodes, store.Node{Path: dir, ParentPath: root, Name: name, Kind: "dir", SizeBytes: filesPerDir})
		for j := range filesPerDir {
			extension := ".bin"
			if j%2 != 0 {
				extension = ".TXT"
			}
			name := fmt.Sprintf("file-%04d%s", j, extension)
			nodes = append(nodes, store.Node{Path: filepath.Join(dir, name), ParentPath: dir, Name: name, Kind: "file", SizeBytes: 1})
		}
	}

	scanID := testsupport.CompletedScan(b, st, root, nodes)
	prefix := fmt.Sprintf("/api/v1/scans/%d/", scanID)
	for _, tt := range []struct{ name, endpoint string }{
		{"extensions-root", "extensions?path=" + url.QueryEscape(root)},
		{"extensions-subtree", "extensions?path=" + url.QueryEscape(filepath.Join(root, "dir-00"))},
		{"export-json", "export?format=json&scope=recursive&path=" + url.QueryEscape(root)},
	} {
		b.Run(tt.name, func(b *testing.B) {
			request := httptest.NewRequest(http.MethodGet, prefix+tt.endpoint, nil)
			var body bytes.Buffer
			b.ReportAllocs()
			for b.Loop() {
				body.Reset()
				rec := httptest.NewRecorder()
				rec.Body = &body
				mux.ServeHTTP(rec, request)
				if rec.Code != http.StatusOK {
					b.Fatalf("got HTTP %d: %s", rec.Code, body.String())
				}
			}
		})
	}
}

func TestDiffAtFilesystemRoot(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	root := filepath.VolumeName(data) + string(filepath.Separator)
	st := testsupport.OpenStore(t, data)
	snapshot := func(size int64) int64 {
		return testsupport.CompletedScan(t, st, root, []store.Node{
			{Path: root, Name: filepath.Base(root), Kind: "dir", SizeBytes: size},
			{Path: filepath.Join(root, "file.bin"), ParentPath: root, Name: "file.bin", Kind: "file", SizeBytes: size},
		})
	}
	before, after := snapshot(10), snapshot(20)
	svc := app.NewService(testsupport.TestConfig(root, data), st)
	diff, err := svc.CompareSnapshots(context.Background(), before, after, app.FolderViewRequest{Path: root})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range diff.Items {
		if item.Path == filepath.Join(root, "file.bin") {
			found = true
			if item.DeltaBytes != 10 {
				t.Fatalf("wrong delta: %+v", item)
			}
		}
	}
	if !found {
		t.Fatalf("filesystem root produced malformed child paths: %+v", diff)
	}
}
