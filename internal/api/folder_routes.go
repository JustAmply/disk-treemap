package api

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/justamply/disk-treemap/internal/app"
	"github.com/justamply/disk-treemap/internal/pathutil"
	"github.com/justamply/disk-treemap/internal/store"
)

type folderRoute func(*Handler, http.ResponseWriter, *http.Request, int64, app.FolderViewRequest)

var folderRoutes = map[string]folderRoute{
	"children":   (*Handler).handleGetChildren,
	"diff":       (*Handler).handleDiff,
	"explore":    (*Handler).handleGetFolderView,
	"export":     (*Handler).handleExport,
	"extensions": (*Handler).handleExtensions,
	"largest":    (*Handler).handleGetLargest,
}

func (h *Handler) serveFolderRoute(w http.ResponseWriter, r *http.Request, scanID int64, route folderRoute) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	request, err := parseFolderViewRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	request.Path, err = pathutil.NormalizeWithinRoot(h.cfg.AnalyzeRoot, request.Path)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}
	route(h, w, r, scanID, request)
}

func (h *Handler) handleGetChildren(w http.ResponseWriter, r *http.Request, scanID int64, request app.FolderViewRequest) {
	resp, err := h.svc.GetChildren(r.Context(), scanID, request)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleGetFolderView(w http.ResponseWriter, r *http.Request, scanID int64, request app.FolderViewRequest) {
	resp, err := h.svc.GetFolderView(r.Context(), scanID, request)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleGetLargest(w http.ResponseWriter, r *http.Request, scanID int64, request app.FolderViewRequest) {
	resp, err := h.svc.GetLargest(r.Context(), scanID, request)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func parseFolderViewRequest(r *http.Request) (app.FolderViewRequest, error) {
	query := r.URL.Query()
	limit, err := parseIntQuery(query, "limit")
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	minSize, err := parseInt64Query(query, "min_size")
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	offset, err := parseIntQuery(query, "offset")
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	modifiedBefore, err := parseInt64Query(query, "modified_before")
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	return app.FolderViewRequest{
		Path: query.Get("path"),
		NodeQueryOptions: store.NodeQueryOptions{
			Offset:         offset,
			Extension:      query.Get("extension"),
			ModifiedBefore: modifiedBefore,
			Limit:          limit,
			Query:          query.Get("q"),
			Kind:           query.Get("type"),
			MinSize:        minSize,
			Sort:           query.Get("sort"),
		},
	}, nil
}

func parseIntQuery(query url.Values, key string) (int, error) {
	v := strings.TrimSpace(query.Get(key))
	if v == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return 0, errors.New("invalid " + key)
	}
	return parsed, nil
}

func parseInt64Query(query url.Values, key string) (int64, error) {
	v := strings.TrimSpace(query.Get(key))
	if v == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, errors.New("invalid " + key)
	}
	return parsed, nil
}
