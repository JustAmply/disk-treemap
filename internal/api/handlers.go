package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/justamply/disk-treemap/internal/app"
	"github.com/justamply/disk-treemap/internal/config"
	"github.com/justamply/disk-treemap/internal/pathutil"
	"github.com/justamply/disk-treemap/internal/store"
)

type Handler struct {
	svc        *app.Service
	cfg        config.Config
	staticFS   http.Handler
	staticRoot string
}

func NewHandler(svc *app.Service, cfg config.Config, staticDir string) *Handler {
	return &Handler{
		svc:        svc,
		cfg:        cfg,
		staticFS:   http.FileServer(http.Dir(staticDir)),
		staticRoot: staticDir,
	}
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/health", h.handleHealth)
	mux.HandleFunc("/api/v1/config", h.handleConfig)
	mux.HandleFunc("/api/v1/scans", h.handleScans)
	mux.HandleFunc("/api/v1/scans/", h.handleScanRoutes)
	mux.HandleFunc("/", h.handleStatic)
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	current, err := h.svc.GetCurrentScanRun(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	latestCompleted, err := h.svc.GetLatestCompletedScanRun(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot_retention":        h.cfg.SnapshotRetention,
		"scan_exclusions":           h.cfg.ScanExclusions,
		"analyze_root":              h.cfg.AnalyzeRoot,
		"listen_addr":               h.cfg.ListenAddr,
		"data_dir":                  h.cfg.DataDir,
		"scan_profile":              h.cfg.ScanProfile,
		"scan_progress_interval_ms": int(h.cfg.ScanProgressInterval / time.Millisecond),
		"scan_timeout_seconds":      int(h.cfg.ScanTimeout.Seconds()),
		"max_children_per_query":    h.cfg.MaxChildrenPerQuery,
		"current_scan":              current,
		"latest_completed_scan":     latestCompleted,
	})
}

func (h *Handler) handleScans(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		scans, err := h.svc.ListSnapshots(r.Context())
		if err != nil {
			h.handleDomainError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"scans": scans})
		return
	}

	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	h.handleStartScan(w, r)
}

type folderRoute func(*Handler, http.ResponseWriter, *http.Request, int64, app.FolderViewRequest)

var folderRoutes = map[string]folderRoute{
	"children":   (*Handler).handleGetChildren,
	"diff":       (*Handler).handleDiff,
	"explore":    (*Handler).handleGetFolderView,
	"export":     (*Handler).handleExport,
	"extensions": (*Handler).handleExtensions,
	"largest":    (*Handler).handleGetLargest,
}

func (h *Handler) handleStartScan(w http.ResponseWriter, r *http.Request) {
	scanID, err := h.svc.StartScan(r.Context())
	if err != nil {
		if errors.Is(err, app.ErrScanRunning) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"scan_id": scanID})
}

func (h *Handler) handleScanRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/scans/")
	rest = strings.Trim(rest, "/")
	if rest == "" {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	parts := strings.Split(rest, "/")
	scanID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid scan id")
		return
	}

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleGetScan(w, r, scanID)
		return
	}
	if len(parts) != 2 {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	if route, ok := folderRoutes[parts[1]]; ok {
		h.serveFolderRoute(w, r, scanID, route)
		return
	}

	switch parts[1] {
	case "diagnostics":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		details, err := h.svc.GetScanDiagnostics(r.Context(), scanID)
		if err != nil {
			h.handleDomainError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, details)
	case "cancel":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err := h.svc.CancelScan(scanID); err != nil {
			h.handleDomainError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "cancelling"})
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func (h *Handler) handleGetScan(w http.ResponseWriter, r *http.Request, scanID int64) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	run, err := h.svc.GetScanRun(r.Context(), scanID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "scan not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, run)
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
	limit, err := parseIntQuery(r, "limit", 0)
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	minSize, err := parseInt64Query(r, "min_size", 0)
	if err != nil {
		return app.FolderViewRequest{}, err
	}

	offset, err := parseIntQuery(r, "offset", 0)
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	modifiedBefore, err := parseInt64Query(r, "modified_before", 0)
	if err != nil {
		return app.FolderViewRequest{}, err
	}
	return app.FolderViewRequest{
		Offset:         offset,
		Extension:      r.URL.Query().Get("extension"),
		ModifiedBefore: modifiedBefore,
		Path:           r.URL.Query().Get("path"),
		Limit:          limit,
		Query:          r.URL.Query().Get("q"),
		Kind:           r.URL.Query().Get("type"),
		MinSize:        minSize,
		Sort:           r.URL.Query().Get("sort"),
	}, nil
}

func (h *Handler) handleDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pathutil.ErrPathNotAbsolute), errors.Is(err, pathutil.ErrPathOutsideRoot):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, app.ErrInvalidInput):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, app.ErrScanRunning), errors.Is(err, app.ErrScanNotActive):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "not found")
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	if r.URL.Path == "/" {
		http.ServeFile(w, r, filepath.Join(h.staticRoot, "index.html"))
		return
	}

	if r.URL.Path == "/history" || r.URL.Path == "/history/" {
		http.Redirect(w, r, "/", http.StatusMovedPermanently)
		return
	}

	h.staticFS.ServeHTTP(w, r)
}

func parseIntQuery(r *http.Request, key string, defaultValue int) (int, error) {
	v := strings.TrimSpace(r.URL.Query().Get(key))
	if v == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return 0, errors.New("invalid " + key)
	}
	return parsed, nil
}

func parseInt64Query(r *http.Request, key string, defaultValue int64) (int64, error) {
	v := strings.TrimSpace(r.URL.Query().Get(key))
	if v == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, errors.New("invalid " + key)
	}
	return parsed, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
