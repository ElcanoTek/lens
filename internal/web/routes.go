// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package web

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ElcanoTek/lens/internal/catalog"
	"github.com/ElcanoTek/lens/internal/categories"
	"github.com/ElcanoTek/lens/internal/cost"
	"github.com/ElcanoTek/lens/internal/i18n"
	"github.com/ElcanoTek/lens/internal/jobs"
	"github.com/ElcanoTek/lens/internal/resultcsv"
)

// methods dispatches one path by HTTP method. GET routes answer HEAD too,
// and an unsupported method gets Starlette's JSON 405.
type methods map[string]http.HandlerFunc

func (m methods) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h, ok := m[r.Method]
	if !ok && r.Method == http.MethodHead {
		h, ok = m[http.MethodGet]
	}
	if !ok {
		allow := make([]string, 0, len(m))
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			if _, has := m[method]; has || (method == http.MethodHead && m[http.MethodGet] != nil) {
				allow = append(allow, method)
			}
		}
		w.Header().Set("Allow", strings.Join(allow, ", "))
		writeDetail(w, http.StatusMethodNotAllowed, "")
		return
	}
	h(w, r)
}

// form is a parsed request body (urlencoded or multipart, never the query
// string, like FastAPI's Form()).
type form url.Values

// maxFormBytes bounds a non-upload form body.
const maxFormBytes = 10 << 20

func parseForm(w http.ResponseWriter, r *http.Request) (form, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "multipart/form-data" {
		if err := r.ParseMultipartForm(maxFormBytes); err != nil {
			return nil, err
		}
		return form(r.MultipartForm.Value), nil
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	return form(r.PostForm), nil
}

// get is a single form field: the last value sent (Starlette's FormData.get)
// with an empty string treated as absent, as FastAPI's Form() does.
func (f form) get(key string) (string, bool) {
	vals := f[key]
	if len(vals) == 0 || vals[len(vals)-1] == "" {
		return "", false
	}
	return vals[len(vals)-1], true
}

func (f form) value(key string) string {
	v, _ := f.get(key)
	return v
}

// list is a repeated form field (List[str] = Form(default=[])).
func (f form) list(key string) []string { return f[key] }

// missingField is FastAPI's 422 for an absent required form field.
func missingField(w http.ResponseWriter, names ...string) {
	detail := make([]map[string]any, 0, len(names))
	for _, name := range names {
		detail = append(detail, map[string]any{
			"type": "missing", "loc": []string{"body", name}, "msg": i18n.T(i18n.Language(w), "Field required"), "input": nil,
		})
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": detail})
}

// redirectWithParams is the 303 back to the dashboard with flash params, in
// the order given.
func redirectWithParams(w http.ResponseWriter, params ...param) {
	query := urlencode(params)
	if query == "" {
		seeOther(w, "/")
		return
	}
	seeOther(w, "/?"+query)
}

// requireAuth answers 401 for a signed-out browser on an action route.
func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.auth.Authenticated(r) {
		return true
	}
	writeDetail(w, http.StatusUnauthorized, "")
	return false
}

// crossOrigin refuses a browser request that says it came from another
// origin: Sec-Fetch-Site other than same-origin/none, or else an Origin
// whose host is not this one. A sibling subdomain is "same-site" for
// SameSite=Lax cookies (the parent-domain elcano_auth among them), so it is
// refused too. Requests with neither header (non-browser clients) pass on to
// the token check.
var crossOrigin = http.NewCrossOriginProtection()

// requireSameOrigin answers 403 for a cross-origin browser POST.
func requireSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if err := crossOrigin.Check(r); err != nil {
		writeDetail(w, http.StatusForbidden, "")
		return false
	}
	return true
}

// action guards a state-changing dashboard route: a signed-in browser
// (401), a same-origin request (403) and this session's CSRF token in the
// form (403), before the handler sees anything. The parsed form stays on
// the request for the handler.
func (s *Server) action(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.requireAuth(w, r) || !requireSameOrigin(w, r) {
			return
		}
		f, err := parseForm(w, r)
		if err != nil || !s.auth.ValidCSRF(r, f.value(csrfField)) {
			writeDetail(w, http.StatusForbidden, "")
			return
		}
		next(w, r)
	}
}

// streamingAction is action for the upload route, whose handler reads the
// multipart body itself and checks the token before reading any file.
func (s *Server) streamingAction(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.requireAuth(w, r) && requireSameOrigin(w, r) {
			next(w, r)
		}
	}
}

// csrfField is the form field carrying the CSRF token.
const csrfField = "csrf_token"

// queryLast is Starlette's request.query_params.get: the last value.
func queryLast(r *http.Request, key string) string {
	if v := r.URL.Query()[key]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isRegular(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// pySuffix is pathlib's PurePath.suffix: "" for "name", ".hidden" and "a.".
func pySuffix(name string) string {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return name[i:]
}

// ---- jobs -----------------------------------------------------------------

func (s *Server) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	f, err := parseForm(w, r)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "")
		return
	}
	inputFile, ok := f.get("input_file")
	if !ok {
		missingField(w, "input_file")
		return
	}
	safeInput, err := jobs.SafeFilename(inputFile)
	if err != nil {
		redirectWithParams(w, param{"error", err.Error()})
		return
	}
	if !exists(filepath.Join(s.dirs.Inputs, safeInput)) {
		seeOther(w, "/?error=Input+file+does+not+exist")
		return
	}
	mode, ok := f.get("mode")
	if !ok {
		mode = jobs.DefaultMode
	}
	if !jobs.ValidMode(mode) {
		seeOther(w, "/?error=Invalid+mode")
		return
	}
	if s.deepModeOff(mode) {
		redirectWithParams(w, param{"error", errDeepModeOff.Error()})
		return
	}

	var cats json.RawMessage
	if raw, ok := f.get("custom_categories"); ok {
		spec, err := categories.Parse(raw)
		if err != nil {
			redirectWithParams(w, param{"error", err.Error()})
			return
		}
		cats, err = json.Marshal(spec)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "")
			return
		}
	}

	// The decision model only matters when custom categories are enabled.
	// The chosen model is always stored, so the run uses what the dashboard
	// showed even if config.json names a different default.
	decModel := ""
	if cats != nil {
		decModel = strings.TrimSpace(f.value("decision_model"))
		if decModel == "" {
			decModel = catalog.RecommendedDecisionModel
		}
	}
	if decModel != "" && decModel != catalog.RecommendedDecisionModel && !s.allowedModel(r, "decision", decModel) {
		seeOther(w, "/?error=Unknown+decision+model")
		return
	}

	model := strings.TrimSpace(f.value("llm_model"))
	if model == catalog.RecommendedModel {
		// The default needs no override flag: the run picks up config and
		// newer defaults automatically.
		model = ""
	} else if model != "" && !s.allowedModel(r, "classify", model) {
		seeOther(w, "/?error=Unknown+model")
		return
	}

	resModel := strings.TrimSpace(f.value("research_model"))
	if resModel == catalog.RecommendedResearchModel {
		resModel = ""
	} else if resModel != "" && !s.allowedModel(r, "research", resModel) {
		seeOther(w, "/?error=Unknown+research+model")
		return
	}

	// The checkbox posts "on" when checked and is absent when unchecked;
	// its hidden companion posts "off", so the last value wins. API clients
	// that omit both keep the server default. config.json is the master
	// switch for both passes, as in the API: a job can only turn one off.
	fallback, hasFallback := f.get("research_fallback")
	deep, hasDeep := f.get("deep_retry")

	// Checked again now that no pruning can delete it before it is queued.
	// Not held from the first check: the catalog lookups above may wait on
	// the network.
	defer s.manager.HoldInputs()()
	if !exists(filepath.Join(s.dirs.Inputs, safeInput)) {
		seeOther(w, "/?error=Input+file+does+not+exist")
		return
	}
	_, err = s.manager.Create(jobs.NewJob{
		InputFile: safeInput, Mode: mode, Name: jobs.NormalizeJobName(f.value("name")),
		LLMModel: model, ResearchFallback: s.cfg.ResearchFallbackEnabled && (!hasFallback || fallback != "off"),
		DeepRetry: s.cfg.DeepRetryEnabled && (!hasDeep || deep != "off"), ResearchModel: resModel,
		CustomCategories: cats, DecisionModel: decModel,
	})
	if err != nil {
		redirectWithParams(w, param{"error", err.Error()})
		return
	}
	seeOther(w, "/?message=Job+queued")
}

// allowedModel warms the catalog and checks a non-default pick against it.
func (s *Server) allowedModel(r *http.Request, kind, id string) bool {
	s.catalog.Get(r.Context())
	return s.catalog.Allowed(kind, id)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	err := s.manager.Cancel(r.PathValue("id"))
	switch {
	case errors.Is(err, jobs.ErrUnknownJob):
		seeOther(w, "/?error=Unknown+job")
	case err != nil:
		redirectWithParams(w, param{"error", err.Error()})
	default:
		seeOther(w, "/?message=Cancellation+requested")
	}
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	err := s.manager.Pause(r.PathValue("id"))
	switch {
	case errors.Is(err, jobs.ErrUnknownJob):
		seeOther(w, "/?error=Unknown+job")
	case err != nil:
		redirectWithParams(w, param{"error", err.Error()})
	default:
		seeOther(w, "/?message=Job+paused")
	}
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	front := false
	if f, err := parseForm(w, r); err == nil {
		front = f.value("front") == "on" || f.value("front") == "1" || f.value("front") == "true"
	}
	err := s.manager.Resume(r.PathValue("id"), front)
	switch {
	case errors.Is(err, jobs.ErrUnknownJob):
		seeOther(w, "/?error=Unknown+job")
	case err != nil:
		redirectWithParams(w, param{"error", err.Error()})
	default:
		seeOther(w, "/?message=Job+resumed")
	}
}

func (s *Server) handlePrioritize(w http.ResponseWriter, r *http.Request) {
	pos := 1
	if f, err := parseForm(w, r); err == nil {
		if raw, ok := f.get("position"); ok {
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
				pos = n
			}
		}
	}
	err := s.manager.Prioritize(r.PathValue("id"), pos)
	switch {
	case errors.Is(err, jobs.ErrUnknownJob):
		seeOther(w, "/?error=Unknown+job")
	case err != nil:
		redirectWithParams(w, param{"error", err.Error()})
	default:
		seeOther(w, "/?message=Job+moved+to+front+of+queue")
	}
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	err := s.manager.Delete(r.PathValue("id"))
	switch {
	case errors.Is(err, jobs.ErrUnknownJob):
		seeOther(w, "/?error=Unknown+job")
	case err != nil:
		redirectWithParams(w, param{"error", err.Error()})
	default:
		seeOther(w, "/?message=Job+deleted")
	}
}

// ---- files ----------------------------------------------------------------

type uploadOutcome struct {
	filename string
	payload  []byte
	failure  string
}

// handleUpload accepts one or more input files. Each file is capped at
// MaxUploadBytes while it is read, so an oversized upload is refused
// without buffering it.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	reader, err := r.MultipartReader()
	if err != nil {
		missingField(w, "destination", "file")
		return
	}
	limitMB := s.maxUpload / (1024 * 1024)
	destination, haveDestination := "", false
	var outcomes []uploadOutcome
	var stored []string
	seenFile := false
	tokenOK := false
	pending := 0 // bytes of files read before the destination field
	store := func(o uploadOutcome) uploadOutcome {
		// o.filename passed ValidateInputFilename in readUpload; re-derive
		// the path from the sanitizer here so the write is visibly contained.
		name, err := jobs.SafeFilename(o.filename)
		if err != nil {
			o.failure = err.Error()
			return o
		}
		path := filepath.Join(s.dirs.Inputs, name)
		// Overwriting an old file renews it; a pruning must not delete it
		// for the age it had before.
		defer s.manager.HoldInputs()()
		if err := os.WriteFile(path, o.payload, 0o644); err != nil { //nolint:gosec // the library is operator-readable
			o.failure = err.Error()
			return o
		}
		// Pre-compute the content breakdown now so the file library renders
		// its counts immediately on reload.
		s.dirs.Breakdown(path)
		stored = append(stored, o.filename)
		o.payload = nil
		return o
	}
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeDetail(w, http.StatusBadRequest, "")
			return
		}
		_, params, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		field := part.FormName()
		rawName, isFile := params["filename"]
		if isFile && !tokenOK {
			// The page sends its token first; a file ahead of a valid
			// token is never read, let alone stored.
			writeDetail(w, http.StatusForbidden, "")
			return
		}
		switch {
		case field == csrfField && !isFile:
			value, _ := io.ReadAll(io.LimitReader(part, 256))
			tokenOK = tokenOK || s.auth.ValidCSRF(r, string(value))
		case field == "destination" && !isFile:
			value, _ := io.ReadAll(io.LimitReader(part, 4096))
			destination, haveDestination = string(value), true
		case field == "file" && isFile && haveDestination && destination != "inputs":
			seenFile = true // refused below; don't read it
		case field == "file" && isFile:
			seenFile = true
			o := s.readUpload(part, rawName, limitMB)
			switch {
			case o.failure != "":
			case haveDestination:
				o = store(o)
			case pending+len(o.payload) > s.maxUpload:
				// Files ahead of the destination field are held until it
				// arrives; cap what is held so a crafted form cannot pile
				// up unbounded uploads in memory (browsers send the
				// destination first, and then nothing is held at all).
				o = uploadOutcome{filename: rawName, failure: "the destination field must precede the files"}
			default:
				pending += len(o.payload)
			}
			outcomes = append(outcomes, o)
		}
		_, _ = io.Copy(io.Discard, part)
		_ = part.Close()
	}
	if !tokenOK {
		writeDetail(w, http.StatusForbidden, "")
		return
	}
	if !haveDestination || destination == "" || !seenFile {
		var missing []string
		if !haveDestination || destination == "" {
			missing = append(missing, "destination")
		}
		if !seenFile {
			missing = append(missing, "file")
		}
		missingField(w, missing...)
		return
	}
	if destination != "inputs" {
		redirectWithParams(w, param{"files_error", "Only input uploads are allowed"}, param{"files_scope", "inputs"})
		return
	}
	var failed []string
	for i, o := range outcomes {
		if o.failure == "" && o.payload != nil {
			// The destination field came after this file; store it now.
			o = store(o)
			outcomes[i] = o
		}
		if o.failure != "" {
			name := strings.TrimSpace(o.filename)
			if name == "" {
				name = "unnamed-file"
			}
			failed = append(failed, fmt.Sprintf("%s (%s)", name, i18n.Message(i18n.Language(w), o.failure)))
		}
	}
	params := []param{{"files_scope", "inputs"}}
	switch len(stored) {
	case 0:
	case 1:
		params = append(params, param{"files_message", i18n.T(i18n.Language(w), "Uploaded {0}", stored[0])})
	default:
		params = append(params, param{"files_message", i18n.T(i18n.Language(w), "Uploaded {0} files", len(stored))})
	}
	if len(failed) > 0 {
		params = append(params, param{"files_error", i18n.T(i18n.Language(w), "Skipped: {0}", strings.Join(failed[:min(3, len(failed))], "; "))})
	} else if len(stored) == 0 {
		params = append(params, param{"files_error", "No files uploaded"})
	}
	redirectWithParams(w, params...)
}

// readUpload validates one file part. On failure, filename holds the raw
// name the browser sent (for the error message).
func (s *Server) readUpload(part io.Reader, rawName string, limitMB int) uploadOutcome {
	fail := func(msg string) uploadOutcome { return uploadOutcome{filename: rawName, failure: msg} }
	filename, err := jobs.ValidateInputFilename(rawName)
	if err != nil {
		return fail(err.Error())
	}
	payload, err := io.ReadAll(io.LimitReader(part, int64(s.maxUpload)+1))
	if err != nil {
		return fail(err.Error())
	}
	if len(payload) == 0 {
		return fail("Uploaded file is empty")
	}
	if len(payload) > s.maxUpload {
		return fail(fmt.Sprintf("File exceeds %d MB limit", limitMB))
	}
	if err := jobs.VerifyInputPayload(filename, payload); err != nil {
		return fail(err.Error())
	}
	return uploadOutcome{filename: filename, payload: payload}
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	f, err := parseForm(w, r)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "")
		return
	}
	destination, ok1 := f.get("destination")
	filename, ok2 := f.get("filename")
	newName, ok3 := f.get("new_name")
	if !ok1 || !ok2 || !ok3 {
		var missing []string
		for _, kv := range []struct {
			name string
			ok   bool
		}{{"destination", ok1}, {"filename", ok2}, {"new_name", ok3}} {
			if !kv.ok {
				missing = append(missing, kv.name)
			}
		}
		missingField(w, missing...)
		return
	}
	scope := param{"files_scope", destination}
	if destination != "inputs" {
		redirectWithParams(w, param{"files_error", "Only input files can be renamed"}, scope)
		return
	}
	safeOld, err := jobs.SafeFilename(filename)
	if err != nil {
		redirectWithParams(w, param{"files_error", err.Error()}, scope)
		return
	}
	cleanedNew, err := jobs.SafeFilename(newName)
	if err != nil {
		redirectWithParams(w, param{"files_error", err.Error()}, scope)
		return
	}
	// Keep the original extension if the new name doesn't carry one: users
	// renaming "Q1 list (3).csv" to "JPMC allowlist" shouldn't have to
	// remember the suffix.
	if pySuffix(cleanedNew) == "" {
		cleanedNew += pySuffix(safeOld)
	}
	safeNew, err := jobs.ValidateInputFilename(cleanedNew)
	if err != nil {
		redirectWithParams(w, param{"files_error", err.Error()}, scope)
		return
	}
	oldPath := filepath.Join(s.dirs.Inputs, safeOld)
	newPath := filepath.Join(s.dirs.Inputs, safeNew)
	if !isRegular(oldPath) {
		redirectWithParams(w, param{"files_error", "File not found"}, scope)
		return
	}
	if safeNew == safeOld {
		redirectWithParams(w, param{"files_message", "Name unchanged"}, scope)
		return
	}
	if exists(newPath) {
		redirectWithParams(w, param{"files_error", i18n.T(i18n.Language(w), "A file named {0} already exists", safeNew)}, scope)
		return
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		redirectWithParams(w, param{"files_error", err.Error()}, scope)
		return
	}
	redirectWithParams(w, param{"files_message", i18n.T(i18n.Language(w), "Renamed to {0}", safeNew)}, scope)
}

func (s *Server) dirFor(destination string) (string, bool) {
	switch destination {
	case "inputs":
		return s.dirs.Inputs, true
	case "outputs":
		return s.dirs.Outputs, true
	}
	return "", false
}

// downloadTypes are the Content-Types Starlette's FileResponse sent.
var downloadTypes = map[string]string{
	".csv":  "text/csv; charset=utf-8",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".json": "application/json",
	".log":  "text/plain; charset=utf-8",
	".txt":  "text/plain; charset=utf-8",
	".zip":  "application/zip",
}

// contentDisposition is Starlette's FileResponse header: a plain quoted
// filename when it needs no escaping, RFC 5987 otherwise.
func contentDisposition(filename string) string {
	quoted := pyQuote(filename, "/")
	if quoted != filename {
		return "attachment; filename*=utf-8''" + quoted
	}
	return `attachment; filename="` + filename + `"`
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	destination := r.PathValue("destination")
	dir, ok := s.dirFor(destination)
	if !ok {
		writeDetail(w, http.StatusNotFound, "")
		return
	}
	safeName, err := jobs.SafeFilename(r.PathValue("filename"))
	if err != nil || jobs.IsPrivateOutput(destination, safeName) {
		writeDetail(w, http.StatusNotFound, "")
		return
	}
	path := filepath.Join(dir, safeName)
	file, err := os.Open(path) //nolint:gosec // sanitized name inside a managed directory
	if err != nil {
		writeDetail(w, http.StatusNotFound, "")
		return
	}
	defer func() { _ = file.Close() }()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		writeDetail(w, http.StatusNotFound, "")
		return
	}
	ctype, ok := downloadTypes[strings.ToLower(pySuffix(safeName))]
	if !ok {
		ctype = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", contentDisposition(safeName))
	if redact := withoutSpend(destination, safeName); redact != nil {
		serveWithoutCost(w, r, file, redact)
		return
	}
	http.ServeContent(w, r, safeName, st.ModTime(), file)
}

// serveWithoutCost streams a managed file through redact. The response is a
// new representation of the file, so it carries no Last-Modified (a client
// holding a pre-change copy must not get a 304 that keeps the cost) and is
// not cached; Range requests get the whole file.
func serveWithoutCost(w http.ResponseWriter, r *http.Request, file io.Reader, redact copyFunc) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := redact(w, file); err != nil {
		logger.Warn("download: " + err.Error())
	}
}

// copyFunc copies a file's download representation from src to dst.
type copyFunc func(dst io.Writer, src io.Reader) (int64, error)

// withoutSpend is how a managed file is downloaded without the OpenRouter
// spend it records (the file on disk keeps it): results CSVs lose their
// Cost_USD column and run logs their spend line. nil for every other file,
// which is served as is.
func withoutSpend(destination, filename string) copyFunc {
	if destination != "outputs" {
		return nil
	}
	switch strings.ToLower(pySuffix(filename)) {
	case ".csv":
		return resultcsv.Copy
	case ".log":
		return cost.CopyWithoutSpend
	}
	return nil
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	f, err := parseForm(w, r)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "")
		return
	}
	destination, ok1 := f.get("destination")
	filename, ok2 := f.get("filename")
	if !ok1 || !ok2 {
		var missing []string
		if !ok1 {
			missing = append(missing, "destination")
		}
		if !ok2 {
			missing = append(missing, "filename")
		}
		missingField(w, missing...)
		return
	}
	scope := param{"files_scope", destination}
	dir, ok := s.dirFor(destination)
	if !ok {
		redirectWithParams(w, param{"files_error", "Invalid destination"}, scope)
		return
	}
	safeName, err := jobs.SafeFilename(filename)
	if err != nil {
		redirectWithParams(w, param{"files_error", err.Error()}, scope)
		return
	}
	path := filepath.Join(dir, safeName)
	if jobs.IsProtectedOutput(destination, safeName) || !isRegular(path) {
		redirectWithParams(w, param{"files_error", "File not found"}, scope)
		return
	}
	if err := os.Remove(path); err != nil {
		redirectWithParams(w, param{"files_error", err.Error()}, scope)
		return
	}
	if destination == "outputs" && strings.HasSuffix(safeName, "_progress.json") {
		jobs.RemoveProgressCache(path)
	}
	redirectWithParams(w, param{"files_message", i18n.T(i18n.Language(w), "Deleted {0}", safeName)}, scope)
}

// selectedFiles resolves a batch selection to existing regular files,
// silently skipping unsafe names and the job-state file.
// selectedFiles resolves the requested names to existing files in dir,
// leaving out any whose sanitised name refused reports. The check runs on
// the name as it resolves on disk: "x!progress.json" or a trailing space
// sanitises to a name a check on the raw input would not see.
func selectedFiles(dir string, names []string, refused func(safeName string) bool) []string {
	var out []string
	for _, name := range names {
		safeName, err := jobs.SafeFilename(name)
		if err != nil || refused(safeName) {
			continue
		}
		if path := filepath.Join(dir, safeName); isRegular(path) {
			out = append(out, path)
		}
	}
	return out
}

func (s *Server) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	f, err := parseForm(w, r)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "")
		return
	}
	destination, ok := f.get("destination")
	if !ok {
		missingField(w, "destination")
		return
	}
	scope := param{"files_scope", destination}
	dir, ok := s.dirFor(destination)
	if !ok {
		redirectWithParams(w, param{"files_error", "Invalid destination"}, scope)
		return
	}
	names := f.list("filenames")
	if len(names) == 0 {
		redirectWithParams(w, param{"files_error", "No files selected"}, scope)
		return
	}
	deleted := 0
	protected := func(name string) bool { return jobs.IsProtectedOutput(destination, name) }
	for _, path := range selectedFiles(dir, names, protected) {
		if os.Remove(path) == nil {
			if destination == "outputs" && strings.HasSuffix(path, "_progress.json") {
				jobs.RemoveProgressCache(path)
			}
			deleted++
		}
	}
	message := i18n.T(i18n.Language(w), "Deleted {0} files", deleted)
	if deleted == 1 {
		message = i18n.T(i18n.Language(w), "Deleted 1 file")
	}
	redirectWithParams(w, param{"files_message", message}, scope)
}

// handleBatchDownload streams a zip of the selection straight to the
// client.
func (s *Server) handleBatchDownload(w http.ResponseWriter, r *http.Request) {
	f, err := parseForm(w, r)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "")
		return
	}
	destination, ok := f.get("destination")
	if !ok {
		missingField(w, "destination")
		return
	}
	dir, ok := s.dirFor(destination)
	if !ok {
		writeDetail(w, http.StatusNotFound, "")
		return
	}
	names := f.list("filenames")
	if len(names) == 0 {
		writeDetail(w, http.StatusBadRequest, "No files selected")
		return
	}
	selected := selectedFiles(dir, names, func(name string) bool { return jobs.IsPrivateOutput(destination, name) })
	if len(selected) == 0 {
		writeDetail(w, http.StatusNotFound, "No valid files found")
		return
	}
	stamp := s.now().UTC().Format("20060102150405")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="lens_%s_%s.zip"`, destination, stamp))
	w.WriteHeader(http.StatusOK)
	bundle := zip.NewWriter(w)
	for _, path := range selected {
		if err := addToZip(bundle, path, withoutSpend(destination, filepath.Base(path))); err != nil {
			logger.Warn("batch download: " + err.Error())
		}
	}
	if err := bundle.Close(); err != nil {
		logger.Warn("batch download: " + err.Error())
	}
}

func addToZip(bundle *zip.Writer, path string, redact copyFunc) error {
	file, err := os.Open(path) //nolint:gosec // path from selectedFiles
	if err != nil {
		// Deleted between selection and archiving; skip it.
		return nil //nolint:nilerr // a vanished file is skipped, as before
	}
	defer func() { _ = file.Close() }()
	st, err := file.Stat()
	if err != nil {
		return err
	}
	header, err := zip.FileInfoHeader(st)
	if err != nil {
		return err
	}
	header.Name = filepath.Base(path)
	header.Method = zip.Deflate
	dst, err := bundle.CreateHeader(header)
	if err != nil {
		return err
	}
	if redact != nil {
		_, err = redact(dst, file)
		return err
	}
	_, err = io.Copy(dst, file)
	return err
}

// ---- live status ----------------------------------------------------------

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type liveJob struct {
	ID            string  `json:"id"`
	Name          any     `json:"name"`
	Status        string  `json:"status"`
	Mode          string  `json:"mode"`
	InputFile     string  `json:"input_file"`
	CreatedAt     string  `json:"created_at"`
	StartedAt     any     `json:"started_at"`
	FinishedAt    any     `json:"finished_at"`
	PausedSeconds float64 `json:"paused_seconds"`
	Error         any     `json:"error"`
	ReturnCode    *int    `json:"return_code"`
}

type liveResponse struct {
	Job      *liveJob       `json:"job"`
	Progress map[string]any `json:"progress"`
	LogLines []string       `json:"log_lines"`
	Message  string         `json:"message"`
}

func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	id := queryLast(r, "job_id")
	if id == "" {
		id = s.manager.CurrentID()
	}
	if id == "" {
		writeJSON(w, http.StatusOK, liveResponse{Progress: map[string]any{}, LogLines: []string{}, Message: "No active job right now"})
		return
	}
	job, ok := s.manager.Get(id)
	if !ok {
		writeDetail(w, http.StatusNotFound, "Unknown job")
		return
	}
	progress := map[string]any{}
	logLines := []string{}
	if job.ProgressFile != "" {
		progress = dashboardProgress(filepath.Join(s.dirs.Outputs, job.ProgressFile))
	}
	if job.LogFile != "" {
		logLines = cost.WithoutSpendLines(jobs.TailLines(filepath.Join(s.dirs.Outputs, job.LogFile), 50))
	}
	writeJSON(w, http.StatusOK, liveResponse{
		Job: &liveJob{
			ID: job.ID, Name: nullable(job.Name), Status: job.Status, Mode: job.Mode, InputFile: job.InputFile,
			CreatedAt: job.CreatedAt, StartedAt: nullable(job.StartedAt), FinishedAt: nullable(job.FinishedAt),
			PausedSeconds: job.PausedSeconds, Error: nullable(job.Error), ReturnCode: job.ReturnCode,
		},
		Progress: progress, LogLines: logLines, Message: "ok",
	})
}

type queueItem struct {
	ID            string         `json:"id"`
	Name          any            `json:"name"`
	Status        string         `json:"status"`
	StartedAt     any            `json:"started_at"`
	FinishedAt    any            `json:"finished_at"`
	PausedSeconds float64        `json:"paused_seconds"`
	QueuePosition int            `json:"queue_position"`
	OutputFile    any            `json:"output_file"`
	LogFile       any            `json:"log_file"`
	CategoryFile  any            `json:"category_file"`
	Progress      map[string]any `json:"progress"`
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	list := s.manager.List()
	items := make([]queueItem, 0, len(list))
	for _, job := range list {
		progress := map[string]any{}
		if job.ProgressFile != "" {
			progress = dashboardProgress(filepath.Join(s.dirs.Outputs, job.ProgressFile))
		}
		pos := 0
		if job.Status == jobs.StatusQueued {
			pos = s.manager.QueuePosition(job.ID)
		}
		catFile := ""
		if job.HasCategories() {
			candidate := job.ID + "_output.csv.categories.json"
			if isRegular(filepath.Join(s.dirs.Outputs, candidate)) {
				catFile = candidate
			}
		}
		items = append(items, queueItem{
			ID: job.ID, Name: nullable(job.Name), Status: job.Status,
			StartedAt: nullable(job.StartedAt), FinishedAt: nullable(job.FinishedAt),
			PausedSeconds: job.PausedSeconds, QueuePosition: pos,
			OutputFile: nullable(job.OutputFile), LogFile: nullable(job.LogFile), CategoryFile: nullable(catFile),
			Progress: progress,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": items, "message": "ok"})
}

type healthResponse struct {
	Status   string `json:"status"`
	Time     string `json:"time"`
	AuthMode string `json:"auth_mode"`
}

// handleHealth is the public readiness probe. The provider was built (and
// central auth fully validated) at startup, so a 200 here means sign-in can
// work.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status: "ok", Time: s.now().UTC().Format("2006-01-02T15:04:05.000000+00:00"), AuthMode: s.auth.Mode(),
	})
}

// ---- sign-in --------------------------------------------------------------

// handleSignedOut is deliberately public and identity-free. Redirecting
// back to / would start central SSO immediately while the Auth cookie is
// still valid, making the local logout appear ineffective, so the page also
// points at the account page, the one place the Auth session itself ends.
func (s *Server) handleSignedOut(w http.ResponseWriter, r *http.Request) {
	s.render(w, "signed_out.html", struct {
		Nonce      string
		AccountURL string
	}{Nonce(r), s.auth.AccountURL()})
}

// ---- helpers shared with the spool ----------------------------------------

// marshalSpec renders validated categories for jobs.NewJob.
func marshalSpec(spec *categories.Spec) (json.RawMessage, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(raw)), nil
}
