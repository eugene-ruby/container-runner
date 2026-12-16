package runner

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type API struct {
	Service *Service
	key     [32]byte
	logger  *slog.Logger
}

func NewAPI(s *Service, key string, logger *slog.Logger) http.Handler {
	a := &API{Service: s, key: sha256.Sum256([]byte("Bearer " + key)), logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", a.health)
	v1 := http.NewServeMux()
	v1.HandleFunc("POST /v1/jobs", a.createJob)
	v1.HandleFunc("GET /v1/jobs", a.listJobs)
	v1.HandleFunc("GET /v1/jobs/{id}", a.getJob)
	v1.HandleFunc("DELETE /v1/jobs/{id}", a.deleteJob)
	v1.HandleFunc("POST /v1/jobs/{id}/containers", a.createContainer)
	v1.HandleFunc("GET /v1/jobs/{id}/containers/{name}", a.getContainer)
	v1.HandleFunc("DELETE /v1/jobs/{id}/containers/{name}", a.deleteContainer)
	v1.HandleFunc("POST /v1/jobs/{id}/containers/{name}/start", a.changeContainer)
	v1.HandleFunc("POST /v1/jobs/{id}/containers/{name}/stop", a.changeContainer)
	v1.HandleFunc("GET /v1/jobs/{id}/containers/{name}/logs", a.logs)
	// The outer dispatch authenticates even unknown /v1 paths. Check the route
	// before ServeHTTP to replace ServeMux's plaintext 404/405 with JSON.
	mux.Handle("/v1/", a.auth(v1))
	mux.Handle("/v1", a.auth(v1))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		a.writeError(w, fail(404, "not_found", "Route not found."))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recover() != nil {
				a.logger.Error("request panic")
				a.writeError(w, fail(500, "internal_error", "Internal server error."))
			}
		}()
		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}
func (a *API) auth(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], a.key[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="container-runner"`)
			a.writeError(w, fail(401, "unauthorized", "A valid Bearer API key is required."))
			return
		}
		_, pattern := mux.Handler(r)
		if pattern == "" {
			status := 404
			code := "not_found"
			message := "Route not found."
			probe := r.Clone(r.Context())
			for _, method := range []string{"GET", "POST", "DELETE"} {
				probe.Method = method
				if _, p := mux.Handler(probe); p != "" {
					status = 405
					code = "method_not_allowed"
					message = "Method not allowed."
					break
				}
			}
			a.writeError(w, fail(status, code, message))
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}
func (a *API) writeError(w http.ResponseWriter, e error) {
	f := &Fault{500, "internal_error", "Internal server error."}
	var known *Fault
	switch {
	case errors.As(e, &known):
		f = known
	case errors.Is(e, ErrOwnership):
		f = &Fault{409, "ownership_mismatch", "Docker resource ownership or identity does not match the registration."}
	case errors.Is(e, ErrMissing):
		f = &Fault{409, "resource_missing", "A registered Docker resource is missing. Inspect the Job and request cleanup."}
	case errors.Is(e, context.DeadlineExceeded), errors.Is(e, context.Canceled):
		f = &Fault{504, "operation_interrupted", "Operation was interrupted. Inspect the Job before retrying."}
	default:
		f = &Fault{502, "dependency_error", "Operation failed. Inspect the Job for partial state before retrying."}
	}
	if f.Status >= 500 {
		a.logger.Warn("request failed", "code", f.Code, "status", f.Status)
	}
	writeJSON(w, f.Status, map[string]any{"error": map[string]string{"code": f.Code, "message": f.Message}})
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if ct := strings.Split(r.Header.Get("Content-Type"), ";")[0]; strings.TrimSpace(ct) != "application/json" {
		return fail(415, "unsupported_media_type", "Content-Type must be application/json.")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024*1024)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return invalid("Body must be a JSON object with supported fields (maximum 1 MiB).")
	}
	var extra any
	if e := d.Decode(&extra); !errors.Is(e, io.EOF) {
		return invalid("Body must contain exactly one JSON object.")
	}
	return nil
}
func jobID(r *http.Request) (string, error) { return normalizeUUID(r.PathValue("id")) }
func routeIDs(r *http.Request) (string, string, error) {
	id, e := jobID(r)
	if e != nil {
		return "", "", e
	}
	n := r.PathValue("name")
	if !validName(n) {
		return "", "", invalid("Invalid container name.")
	}
	return id, n, nil
}
func (a *API) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	db := a.Service.Store.DB.PingContext(ctx) == nil
	engine := a.Service.Engine.Health(ctx) == nil
	status := 200
	if !db || !engine {
		status = 503
	}
	writeJSON(w, status, map[string]bool{"healthy": db && engine, "sqlite": db, "docker": engine})
}
func (a *API) createJob(w http.ResponseWriter, r *http.Request) {
	var in JobInput
	if e := decode(w, r, &in); e != nil {
		a.writeError(w, e)
		return
	}
	j, e := a.Service.CreateJob(r.Context(), in)
	if e != nil {
		a.writeError(w, e)
		return
	}
	w.Header().Set("Location", "/v1/jobs/"+j.PublicID)
	writeJSON(w, 201, j)
}
func (a *API) getJob(w http.ResponseWriter, r *http.Request) {
	id, e := jobID(r)
	if e != nil {
		a.writeError(w, e)
		return
	}
	j, e := a.Service.Get(r.Context(), id)
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 200, j)
}
func (a *API) deleteJob(w http.ResponseWriter, r *http.Request) {
	id, e := jobID(r)
	if e == nil {
		e = a.Service.DeleteJob(r.Context(), id)
	}
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 204, nil)
}
func (a *API) createContainer(w http.ResponseWriter, r *http.Request) {
	id, e := jobID(r)
	if e != nil {
		a.writeError(w, e)
		return
	}
	var in ContainerInput
	if e = decode(w, r, &in); e != nil {
		a.writeError(w, e)
		return
	}
	c, e := a.Service.CreateContainer(r.Context(), id, in)
	if e != nil {
		a.writeError(w, e)
		return
	}
	w.Header().Set("Location", "/v1/jobs/"+id+"/containers/"+c.Name)
	writeJSON(w, 201, c)
}
func (a *API) getContainer(w http.ResponseWriter, r *http.Request) {
	id, n, e := routeIDs(r)
	if e != nil {
		a.writeError(w, e)
		return
	}
	c, e := a.Service.GetContainer(r.Context(), id, n)
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 200, c)
}
func (a *API) deleteContainer(w http.ResponseWriter, r *http.Request) {
	id, n, e := routeIDs(r)
	if e == nil {
		e = a.Service.DeleteContainer(r.Context(), id, n)
	}
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 204, nil)
}
func (a *API) changeContainer(w http.ResponseWriter, r *http.Request) {
	id, n, e := routeIDs(r)
	if e != nil {
		a.writeError(w, e)
		return
	}
	action := "start"
	if strings.HasSuffix(r.URL.Path, "/stop") {
		action = "stop"
	}
	c, e := a.Service.ChangeContainer(r.Context(), id, n, action)
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 200, c)
}
func (a *API) logs(w http.ResponseWriter, r *http.Request) {
	id, n, e := routeIDs(r)
	if e != nil {
		a.writeError(w, e)
		return
	}
	tail := 1000
	for k := range r.URL.Query() {
		if k != "tail" {
			a.writeError(w, invalid("Only the tail query parameter is supported."))
			return
		}
	}
	if v := r.URL.Query().Get("tail"); v != "" {
		tail, e = strconv.Atoi(v)
		if e != nil || tail < 1 || tail > 10000 {
			a.writeError(w, invalid("tail must be from 1 to 10000."))
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	out, e := a.Service.ContainerLogs(ctx, id, n, tail)
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 200, out)
}
func (a *API) listJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for k := range q {
		if k != "status" && k != "limit" && k != "offset" {
			a.writeError(w, invalid("Supported filters are status, limit and offset."))
			return
		}
	}
	status := q.Get("status")
	switch status {
	case "", "creating", "active", "deleting", "deleted":
	default:
		a.writeError(w, invalid("Invalid status filter."))
		return
	}
	limit, offset := 50, 0
	var e error
	if v := q.Get("limit"); v != "" {
		limit, e = strconv.Atoi(v)
		if e != nil || limit < 1 || limit > 100 {
			a.writeError(w, invalid("limit must be from 1 to 100."))
			return
		}
	}
	if v := q.Get("offset"); v != "" {
		offset, e = strconv.Atoi(v)
		if e != nil || offset < 0 || offset > 2147483647 {
			a.writeError(w, invalid("offset must be from 0 to 2147483647."))
			return
		}
	}
	ids, e := a.Service.Store.ids(r.Context(), status, limit+1, offset)
	if e != nil {
		a.writeError(w, e)
		return
	}
	more := len(ids) > limit
	if more {
		ids = ids[:limit]
	}
	items := []Job{}
	for _, id := range ids {
		j, e := a.Service.Get(r.Context(), id)
		if e != nil {
			var f *Fault
			if errors.As(e, &f) && f.Status == 404 {
				continue
			}
			a.writeError(w, e)
			return
		}
		items = append(items, j)
	}
	findings, e := a.Service.Store.findings(r.Context(), "")
	if e != nil {
		a.writeError(w, e)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "limit": limit, "offset": offset, "has_more": more, "reconciliation_findings": findings})
}
