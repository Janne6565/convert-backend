// Package engine turns one file into another by running the usual command line tools.
//
// The tools parse files from other people, so every one of them runs in a sandbox (see Sandbox)
// and only ever sees names chosen here, never the name a person gave the file.
package engine

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Janne6565/convert-backend/internal/formats"
)

// Code says why a conversion failed. The frontend has a text for each.
type Code string

const (
	Damaged     Code = "damaged"
	Password    Code = "password_protected"
	Timeout     Code = "timeout"
	StorageFull Code = "storage_full"
	NoAudio     Code = "no_audio"
	NoText      Code = "no_text"
	NoSuchPage  Code = "no_such_page"
	TrimBeyond  Code = "trim_beyond_end"
	Internal    Code = "internal"
)

type Error struct {
	Code   Code
	Detail string // for the log
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Detail }

func fail(code Code, format string, args ...any) error {
	return &Error{code, fmt.Sprintf(format, args...)}
}

type Job struct {
	Source  string // absolute path, named source.<extension>
	From    formats.Format
	Target  formats.Target
	Options formats.Options
	WorkDir string // absolute, empty, on the same disk as the result
	Name    string // display name without extension, for entries in a ZIP
	// Progress receives 0 to 1. Only audio and video report it.
	Progress func(fraction float64)
}

type Result struct {
	Path  string
	Ext   string
	Size  int64
	Count int // more than 1 means Path is a ZIP of that many files
}

// Heavy conversions share fewer slots.
func Heavy(from formats.Format, t formats.Target) bool { return t.Options == formats.VideoOptions }

func limit(j Job) time.Duration {
	switch {
	case j.Target.Options == formats.VideoOptions:
		return 24 * time.Hour
	case j.Target.Options == formats.AudioOptions, j.From.Kind == formats.Archive:
		return 3 * time.Hour
	default:
		return 15 * time.Minute
	}
}

// Convert writes the result below j.WorkDir. The caller removes that directory afterwards.
func Convert(ctx context.Context, j Job) (Result, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, limit(j))
	defer cancel()
	r := &run{Job: j, ctx: ctx, out: filepath.Join(j.WorkDir, "out")}
	if err := os.Mkdir(r.out, 0o700); err != nil {
		return Result{}, err
	}
	err := r.convert()
	if parent.Err() != nil {
		return Result{}, context.Cause(parent)
	}
	if ctx.Err() != nil {
		return Result{}, fail(Timeout, "stopped after %s", limit(j))
	}
	if err != nil {
		return Result{}, err
	}
	return r.collect()
}

type run struct {
	Job
	ctx context.Context
	out string
}

func (r *run) convert() error {
	switch {
	case r.Target.Options == formats.VideoOptions:
		return r.video()
	case r.Target.Options == formats.AudioOptions:
		return r.audio()
	case r.From.Kind == formats.Image:
		return r.image()
	case r.From.Kind == formats.Archive:
		return r.archive()
	case r.From.ID == "pdf":
		return r.pdf()
	default:
		return r.document()
	}
}

// target is the path of the usual single output.
func (r *run) target() string { return filepath.Join(r.out, "source."+r.Target.ID) }

// collect returns the one file in the output directory, or packs several into a ZIP.
func (r *run) collect() (Result, error) {
	var files []string
	err := filepath.WalkDir(r.out, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		return Result{}, err
	}
	if len(files) == 0 {
		return Result{}, fail(Damaged, "the tool reported success but wrote nothing")
	}
	res := Result{Path: files[0], Ext: r.Target.ID, Count: len(files)}
	if len(files) > 1 {
		res.Path, res.Ext = filepath.Join(r.WorkDir, "result.zip"), "zip"
		if err := r.pack(res.Path, files); err != nil {
			return Result{}, err
		}
	}
	info, err := os.Stat(res.Path)
	if err != nil {
		return Result{}, err
	}
	res.Size = info.Size()
	return res, nil
}

func (r *run) pack(path string, files []string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	z := zip.NewWriter(f)
	for _, file := range files {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		name, err := filepath.Rel(r.out, file)
		if err != nil {
			return err
		}
		if rest, ok := strings.CutPrefix(name, "source"); ok {
			name = r.Name + rest
		}
		method := zip.Store // images are compressed already
		if r.Target.ID == "tiff" || r.Target.ID == "csv" {
			method = zip.Deflate
		}
		w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: time.Now()})
		if err != nil {
			return err
		}
		in, err := os.Open(file)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, in)
		in.Close()
		if err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	return f.Close()
}

// classify turns the output of a failed tool into something a person can act on.
func classify(err error, output string) error {
	var known *Error
	if errors.As(err, &known) {
		return err
	}
	lower := strings.ToLower(output)
	for _, p := range []struct {
		text string
		code Code
	}{
		{"no space left", StorageFull},
		{"incorrect password", Password}, {"passphrase", Password}, {"password", Password}, {"encrypted", Password}, {"decryption", Password},
	} {
		if strings.Contains(lower, p.text) {
			return fail(p.code, "%v: %s", err, tail(output))
		}
	}
	return fail(Damaged, "%v: %s", err, tail(output))
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 600 {
		s = s[len(s)-600:]
	}
	return s
}

func or[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}
