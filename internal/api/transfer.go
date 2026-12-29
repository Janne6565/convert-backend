package api

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/Janne6565/convert-backend/internal/store"
)

// upload appends a chunk. Whatever arrived before a connection broke is kept, and the client asks
// for the file to learn where to go on.
func (s *Server) upload(w http.ResponseWriter, r *http.Request, user string) error {
	lock, _ := s.uploads.LoadOrStore(r.PathValue("id"), &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	if !mu.TryLock() {
		return newProblem(http.StatusConflict, "upload_busy", "Another request is still uploading this file")
	}
	defer mu.Unlock()
	f, err := s.Store.Get(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.uploads.Delete(r.PathValue("id"))
		return err
	}
	offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil {
		return newProblem(http.StatusBadRequest, "invalid_offset", "Upload-Offset is missing or not a number")
	}
	have := s.Queue.Uploaded(f)
	if f.Ready || offset != have {
		w.Header().Set("Upload-Offset", strconv.FormatInt(have, 10))
		return newProblem(http.StatusConflict, "wrong_offset", fmt.Sprintf("The next byte is %d", have))
	}
	if r.ContentLength > f.Size-have {
		return newProblem(http.StatusBadRequest, "too_long", "More data than announced")
	}
	if err := os.MkdirAll(s.Queue.Dir(f.ID), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(s.Queue.Source(f), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(r.Body, f.Size-have))
	if err := out.Close(); copyErr == nil {
		copyErr = err
	}
	ctx := contextWithoutCancel(r)
	// Deleted while the chunk was running: the directory was made anew by us.
	if _, err := s.Store.Get(ctx, user, f.ID); err != nil {
		os.RemoveAll(s.Queue.Dir(f.ID))
		return err
	}
	if n > 0 {
		if err := s.Store.Touch(ctx, f.ID, time.Now().Add(s.Retention)); err != nil {
			return err
		}
	}
	have += n
	if have == f.Size {
		if err := s.Store.MarkReady(ctx, f.ID); err != nil {
			return err
		}
		s.uploads.Delete(f.ID)
		s.Queue.Wake()
	}
	s.Notify(user)
	if errors.Is(copyErr, syscall.ENOSPC) {
		return newProblem(http.StatusInsufficientStorage, "storage_full", "The server ran out of room")
	}
	if copyErr != nil {
		return newProblem(http.StatusBadRequest, "interrupted", "The connection broke")
	}
	return respond(w, http.StatusOK, map[string]int64{"uploaded": have})
}

func (s *Server) download(w http.ResponseWriter, r *http.Request, user string) error {
	f, c, err := s.Store.FileOfConversion(r.Context(), user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if c.Status != store.Done {
		return newProblem(http.StatusConflict, "not_done", "The conversion is not finished")
	}
	in, err := os.Open(s.Queue.Output(c))
	if err != nil {
		return err
	}
	defer in.Close()
	attachment(w, resultName(f, c), "application/octet-stream")
	// ServeContent answers range requests, so a broken download can continue.
	w.Header().Set("ETag", `"`+c.ID+`"`)
	http.ServeContent(w, r, "", time.Time{}, in)
	return nil
}

// downloadAll streams results as one ZIP: the ones asked for, or everything that is finished.
func (s *Server) downloadAll(w http.ResponseWriter, r *http.Request, user string) error {
	wanted := r.URL.Query()["conversion"]
	files, err := s.Store.List(r.Context(), user)
	if err != nil {
		return err
	}
	type entry struct {
		name string
		c    store.Conversion
	}
	var entries []entry
	used := map[string]bool{}
	for _, f := range slices.Backward(files) {
		for _, c := range f.Conversions {
			if c.Status != store.Done || len(wanted) > 0 && !slices.Contains(wanted, c.ID) {
				continue
			}
			full := resultName(f, c)
			name, base := full, full[:len(full)-len(c.OutExt)-1]
			for i := 2; used[name]; i++ {
				name = fmt.Sprintf("%s (%d).%s", base, i, c.OutExt)
			}
			used[name] = true
			entries = append(entries, entry{name, c})
		}
	}
	if len(entries) == 0 {
		return newProblem(http.StatusNotFound, "nothing_done", "No finished conversions")
	}
	attachment(w, "converted "+time.Now().Format("2006-01-02")+".zip", "application/zip")
	z := zip.NewWriter(w)
	for _, e := range entries {
		in, err := os.Open(s.Queue.Output(e.c))
		if err == nil {
			var out io.Writer
			modified := e.c.CreatedAt
			if e.c.FinishedAt != nil {
				modified = *e.c.FinishedAt
			}
			out, err = z.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store, Modified: modified})
			if err == nil {
				_, err = io.Copy(out, in)
			}
			in.Close()
		}
		if err != nil {
			// The status is sent already. Cutting the connection makes the browser report a failed
			// download, where ending normally would leave a ZIP that looks complete.
			if r.Context().Err() == nil {
				s.Log.Error("zip download failed", "error", err)
			}
			panic(http.ErrAbortHandler)
		}
	}
	return z.Close()
}
