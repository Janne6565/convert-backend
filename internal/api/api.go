// Package api is the HTTP interface. Its contract is openapi.yaml.
package api

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Janne6565/convert-backend/internal/engine"
	"github.com/Janne6565/convert-backend/internal/formats"
	"github.com/Janne6565/convert-backend/internal/queue"
	"github.com/Janne6565/convert-backend/internal/store"
)

//go:embed openapi.yaml
var openAPI []byte

type Server struct {
	Store     *store.Store
	Queue     *queue.Queue
	Retention time.Duration
	DevUser   string
	Log       *slog.Logger

	uploads sync.Map // file id to *sync.Mutex
	hub     hub
}

type problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
}

func (p *problem) Error() string { return p.Code }

func newProblem(status int, code, title string) error { return &problem{status, code, title} }

type handler func(w http.ResponseWriter, r *http.Request, user string) error

func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	handle := func(pattern string, h handler) {
		api.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// Only Traefik can reach this port, and it overwrites the header with Authentik's answer.
			user := r.Header.Get("X-authentik-username")
			if user == "" {
				user = s.DevUser
			}
			err := newProblem(http.StatusUnauthorized, "not_signed_in", "Not signed in")
			if user != "" {
				err = h(w, r, user)
			}
			if err != nil {
				s.fail(w, r, err)
			}
		})
	}
	handle("GET /api/v1/me", s.me)
	handle("GET /api/v1/formats", s.formats)
	handle("GET /api/v1/files", s.listFiles)
	handle("POST /api/v1/files", s.createFile)
	handle("GET /api/v1/files/{id}", s.getFile)
	handle("DELETE /api/v1/files/{id}", s.deleteFile)
	handle("PATCH /api/v1/files/{id}/content", s.upload)
	handle("POST /api/v1/files/{id}/conversions", s.createConversion)
	handle("DELETE /api/v1/conversions/{id}", s.deleteConversion)
	handle("GET /api/v1/conversions/{id}/result", s.download)
	handle("GET /api/v1/results", s.downloadAll)
	handle("GET /api/v1/events", s.events)
	api.HandleFunc("GET /api/v1/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(openAPI)
	})

	root := http.NewServeMux()
	// The session is a cookie, so requests that other sites cause are refused.
	root.Handle("/api/", http.NewCrossOriginProtection().Handler(api))
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Store.Ping(r.Context()); err != nil {
			http.Error(w, "database", http.StatusServiceUnavailable)
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		root.ServeHTTP(w, r)
	})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var p *problem
	switch {
	case errors.As(err, &p):
	case errors.Is(err, store.ErrNotFound):
		p = &problem{http.StatusNotFound, "not_found", "Not found"}
	case errors.Is(err, store.ErrGone):
		p = &problem{http.StatusGone, "deleted", "Already deleted"}
	case r.Context().Err() != nil:
		return
	default:
		s.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		p = &problem{http.StatusInternalServerError, "internal", "Something went wrong"}
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	json.NewEncoder(w).Encode(p)
}

func respond(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return newProblem(http.StatusBadRequest, "invalid_request", err.Error())
	}
	return nil
}

type fileView struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Format      string           `json:"format"`
	Kind        formats.Kind     `json:"kind"`
	Size        int64            `json:"size"`
	Uploaded    int64            `json:"uploaded"`
	CreatedAt   time.Time        `json:"createdAt"`
	ExpiresAt   time.Time        `json:"expiresAt"`
	Conversions []conversionView `json:"conversions"`
}

type conversionView struct {
	ID            string          `json:"id"`
	Target        string          `json:"target"`
	Options       formats.Options `json:"options"`
	Status        store.Status    `json:"status"`
	QueuePosition *int            `json:"queuePosition"`
	Progress      *float64        `json:"progress"`
	SecondsLeft   *int            `json:"secondsLeft"`
	Error         *string         `json:"error"`
	Result        *resultView     `json:"result"`
	CreatedAt     time.Time       `json:"createdAt"`
	FinishedAt    *time.Time      `json:"finishedAt"`
}

type resultView struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Count int    `json:"count"`
}

func (s *Server) view(f store.File) fileView {
	format, _ := formats.Get(f.Format)
	v := fileView{
		ID: f.ID, Name: f.Name, Format: f.Format, Kind: format.Kind, Size: f.Size, Uploaded: s.Queue.Uploaded(f),
		CreatedAt: f.CreatedAt.UTC(), ExpiresAt: f.ExpiresAt.UTC(), Conversions: []conversionView{},
	}
	for _, c := range f.Conversions {
		cv := conversionView{ID: c.ID, Target: c.Target, Options: c.Options, Status: c.Status, CreatedAt: c.CreatedAt.UTC()}
		if c.FinishedAt != nil {
			t := c.FinishedAt.UTC()
			cv.FinishedAt = &t
		}
		switch c.Status {
		case store.Queued:
			cv.QueuePosition = &c.QueuePosition
		case store.Running:
			if p, known, started := s.Queue.Progress(c.ID); known {
				p = float64(int(p*1000)) / 1000
				cv.Progress = &p
				if spent := time.Since(started).Seconds(); p > 0.01 && spent > 3 {
					left := int(spent/p - spent)
					cv.SecondsLeft = &left
				}
			}
		case store.Failed:
			cv.Error = &c.Error
		case store.Done:
			cv.Result = &resultView{resultName(f, c), c.OutSize, c.OutCount}
		}
		v.Conversions = append(v.Conversions, cv)
	}
	return v
}

func resultName(f store.File, c store.Conversion) string {
	_, base, _ := formats.ByName(f.Name)
	return base + "." + c.OutExt
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, user string) error {
	name := r.Header.Get("X-authentik-name")
	if name == "" {
		name = user
	}
	return respond(w, http.StatusOK, map[string]string{
		"username": user, "name": name, "signOutUrl": "/outpost.goauthentik.io/sign_out",
	})
}

func (s *Server) formats(w http.ResponseWriter, r *http.Request, user string) error {
	return respond(w, http.StatusOK, formats.All())
}

type snapshot struct {
	AcceptingUploads bool       `json:"acceptingUploads"`
	Files            []fileView `json:"files"`
}

func (s *Server) snapshot(ctx context.Context, user string) (snapshot, error) {
	files, err := s.Store.List(ctx, user)
	if err != nil {
		return snapshot{}, err
	}
	room, err := s.Queue.HasRoom(ctx, 0)
	if err != nil {
		return snapshot{}, err
	}
	out := snapshot{AcceptingUploads: room, Files: []fileView{}}
	for _, f := range files {
		out.Files = append(out.Files, s.view(f))
	}
	return out, nil
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request, user string) error {
	snap, err := s.snapshot(r.Context(), user)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, snap)
}

type conversionRequest struct {
	Target  string          `json:"target"`
	Options formats.Options `json:"options"`
}

// cleanName drops directories and control characters. Everything else is the person's business.
func cleanName(name string) string {
	name = path.Base(strings.ReplaceAll(strings.ToValidUTF8(name, ""), `\`, "/"))
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
}

func (s *Server) createFile(w http.ResponseWriter, r *http.Request, user string) error {
	var req struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	name := cleanName(req.Name)
	if len(name) > 1000 || utf8.RuneCountInString(name) == 0 {
		return newProblem(http.StatusBadRequest, "invalid_name", "The name is empty or too long")
	}
	if req.Size <= 0 {
		return newProblem(http.StatusBadRequest, "empty_file", "The file is empty")
	}
	format, _, ok := formats.ByName(name)
	if !ok {
		return newProblem(http.StatusUnsupportedMediaType, "unknown_format", "Format not recognised")
	}
	room, err := s.Queue.HasRoom(r.Context(), req.Size)
	if err != nil {
		return err
	}
	if !room {
		return newProblem(http.StatusInsufficientStorage, "storage_full", "The server has no room for this file")
	}
	now := time.Now()
	f := store.File{
		ID: rand.Text(), Owner: user, Name: name, Format: format.ID, Size: req.Size,
		CreatedAt: now, ExpiresAt: now.Add(s.Retention),
	}
	if err := s.Store.CreateFile(r.Context(), f); err != nil {
		return err
	}
	s.Notify(user)
	return respond(w, http.StatusCreated, s.view(f))
}

func (s *Server) getFile(w http.ResponseWriter, r *http.Request, user string) error {
	f, err := s.Store.Get(r.Context(), user, r.PathValue("id"))
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, s.view(f))
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request, user string) error {
	f, err := s.Store.Get(r.Context(), user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := s.Queue.DeleteFile(r.Context(), f); err != nil {
		return err
	}
	s.uploads.Delete(f.ID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) createConversion(w http.ResponseWriter, r *http.Request, user string) error {
	var req conversionRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	f, err := s.Store.Get(r.Context(), user, r.PathValue("id"))
	if err != nil {
		return err
	}
	format, _ := formats.Get(f.Format)
	target, ok := format.Target(req.Target)
	if !ok {
		return newProblem(http.StatusBadRequest, "unknown_target", format.Label+" cannot become "+req.Target)
	}
	if err := req.Options.Validate(target.Options); err != nil {
		return newProblem(http.StatusBadRequest, "invalid_options", err.Error())
	}
	replaced, err := s.Store.AddConversion(r.Context(), store.Conversion{
		ID: rand.Text(), FileID: f.ID, Target: target.ID, Options: req.Options,
		Heavy: engine.Heavy(format, target), CreatedAt: time.Now(),
	})
	if err != nil {
		return err
	}
	s.Queue.Stop(replaced...)
	s.Queue.Wake()
	s.Notify(user)
	if f, err = s.Store.Get(r.Context(), user, f.ID); err != nil {
		return err
	}
	return respond(w, http.StatusCreated, s.view(f))
}

func (s *Server) deleteConversion(w http.ResponseWriter, r *http.Request, user string) error {
	_, c, err := s.Store.FileOfConversion(r.Context(), user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := s.Store.DeleteConversion(r.Context(), c.ID); err != nil {
		return err
	}
	s.Queue.Stop(c.ID)
	s.Queue.RemoveOutput(c)
	s.Notify(user)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func attachment(w http.ResponseWriter, name, contentType string) {
	w.Header().Set("Content-Type", contentType)
	// FormatMediaType encodes umlauts and emoji the way browsers expect (RFC 5987).
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Security-Policy", "sandbox")
}
