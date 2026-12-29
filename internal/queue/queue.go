// Package queue runs conversions, a few at a time, and looks after the files on disk.
package queue

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Janne6565/convert-backend/internal/engine"
	"github.com/Janne6565/convert-backend/internal/formats"
	"github.com/Janne6565/convert-backend/internal/store"
)

var (
	errCancelled = errors.New("cancelled")
	errDiskFull  = errors.New("disk is filling up")
)

type Queue struct {
	Store                  *store.Store
	DataDir                string
	MinFreeBytes           int64
	Retention              time.Duration
	HeavySlots, LightSlots int
	Log                    *slog.Logger
	// Changed is called whenever something about an owner's files is different.
	Changed func(owner string)

	wake [2]chan struct{}

	mu      sync.Mutex
	running map[string]*job
}

type job struct {
	cancel   context.CancelCauseFunc
	started  time.Time
	progress float64 // negative while unknown
}

func (q *Queue) Init() error {
	q.running = map[string]*job{}
	q.wake = [2]chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}
	if err := os.RemoveAll(q.workDir()); err != nil {
		return err
	}
	for _, dir := range []string{q.workDir(), q.filesDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) workDir() string  { return filepath.Join(q.DataDir, "work") }
func (q *Queue) filesDir() string { return filepath.Join(q.DataDir, "files") }

func (q *Queue) Dir(fileID string) string { return filepath.Join(q.filesDir(), fileID) }

func (q *Queue) Source(f store.File) string {
	format, _ := formats.Get(f.Format)
	return filepath.Join(q.Dir(f.ID), "source."+format.Extensions[0])
}

func (q *Queue) Output(c store.Conversion) string {
	return filepath.Join(q.Dir(c.FileID), "result-"+c.ID)
}

// Free returns the free bytes on the disk that holds the data.
func (q *Queue) Free() (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(q.DataDir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// HasRoom says whether another upload of that size fits, counting what running uploads still need.
func (q *Queue) HasRoom(ctx context.Context, size int64) (bool, error) {
	free, err := q.Free()
	if err != nil {
		return false, err
	}
	uploads, err := q.Store.Uploading(ctx)
	if err != nil {
		return false, err
	}
	for _, f := range uploads {
		free -= f.Size - q.Uploaded(f)
	}
	return free-size >= q.MinFreeBytes, nil
}

// Uploaded is the number of bytes on disk, which is the only truth about an unfinished upload.
func (q *Queue) Uploaded(f store.File) int64 {
	if f.Ready {
		return f.Size
	}
	info, err := os.Stat(q.Source(f))
	if err != nil {
		return 0
	}
	return info.Size()
}

// Wake makes the workers look for new conversions.
func (q *Queue) Wake() {
	for _, c := range q.wake {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Progress returns how far a running conversion is, if the tool tells, and when it began.
func (q *Queue) Progress(id string) (fraction float64, known bool, started time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if j := q.running[id]; j != nil {
		return max(j.progress, 0), j.progress >= 0, j.started
	}
	return 0, false, time.Time{}
}

// Stop ends running conversions that were deleted from the store.
func (q *Queue) Stop(ids ...string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range ids {
		if j := q.running[id]; j != nil {
			j.cancel(errCancelled)
		}
	}
}

// DeleteFile removes a file, its results and whatever is still working on it.
func (q *Queue) DeleteFile(ctx context.Context, f store.File) error {
	ids, err := q.Store.DeleteFile(ctx, f.ID)
	if err != nil {
		return err
	}
	q.Stop(ids...)
	q.Changed(f.Owner)
	return os.RemoveAll(q.Dir(f.ID))
}

// Run works until ctx ends and returns once all tools have stopped.
func (q *Queue) Run(ctx context.Context) error {
	if err := q.Store.Recover(ctx); err != nil {
		return err
	}
	var wg sync.WaitGroup
	wg.Go(func() { q.lane(ctx, true, q.HeavySlots) })
	wg.Go(func() { q.lane(ctx, false, q.LightSlots) })
	wg.Go(func() { q.watchDisk(ctx) })
	wg.Go(func() { q.housekeeping(ctx) })
	wg.Wait()
	return nil
}

func (q *Queue) lane(ctx context.Context, heavy bool, slots int) {
	wake := q.wake[1]
	if heavy {
		wake = q.wake[0]
	}
	free := make(chan struct{}, slots)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case free <- struct{}{}:
		case <-ctx.Done():
			return
		}
		c, err := q.Store.Next(ctx, heavy)
		if err != nil && ctx.Err() == nil {
			q.Log.Error("could not take the next conversion", "error", err)
		}
		if c == nil {
			<-free
			select {
			case <-wake:
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
				return
			}
			continue
		}
		wg.Go(func() {
			defer func() { <-free }()
			q.convert(ctx, *c)
		})
	}
}

func (q *Queue) convert(ctx context.Context, c store.Conversion) {
	jobCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	j := &job{cancel: cancel, started: time.Now(), progress: -1}
	q.mu.Lock()
	q.running[c.ID] = j
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		delete(q.running, c.ID)
		q.mu.Unlock()
	}()
	log := q.Log.With("conversion", c.ID, "target", c.Target)

	// Reading the file after registering closes the gap in which a deletion would go unnoticed.
	f, err := q.Store.ByID(ctx, c.FileID)
	if err != nil {
		return
	}
	defer func() { q.Changed(f.Owner) }()
	q.Changed(f.Owner)

	work := filepath.Join(q.workDir(), c.ID)
	defer os.RemoveAll(work)
	res, err := q.run(jobCtx, j, f, c, work)
	switch cause := context.Cause(jobCtx); {
	case ctx.Err() != nil:
		// Shutting down. The next process starts it again.
		if err := q.Store.Requeue(context.WithoutCancel(ctx), c.ID); err != nil {
			log.Error("could not requeue", "error", err)
		}
		return
	case errors.Is(cause, errCancelled):
		return
	case errors.Is(cause, errDiskFull):
		err = &engine.Error{Code: engine.StorageFull, Detail: cause.Error()}
	}

	c.Status, c.OutExt, c.OutSize, c.OutCount = store.Done, res.Ext, res.Size, res.Count
	if err == nil {
		err = os.Rename(res.Path, q.Output(c))
	}
	if err != nil {
		var known *engine.Error
		c.Status, c.Error = store.Failed, string(engine.Internal)
		if errors.As(err, &known) {
			c.Error = string(known.Code)
		}
		log.Warn("conversion failed", "format", f.Format, "error", err)
	} else {
		log.Info("conversion done", "format", f.Format, "bytes", res.Size, "seconds", time.Since(j.started).Seconds())
	}
	if err := q.Store.Finish(ctx, c, time.Now().Add(q.Retention)); err != nil {
		os.Remove(q.Output(c))
		if !errors.Is(err, store.ErrNotFound) {
			log.Error("could not store the outcome", "error", err)
		}
	}
}

func (q *Queue) run(ctx context.Context, j *job, f store.File, c store.Conversion, work string) (engine.Result, error) {
	from, _ := formats.Get(f.Format)
	target, ok := from.Target(c.Target)
	if !ok {
		return engine.Result{}, errors.New("target no longer exists")
	}
	if err := os.Mkdir(work, 0o700); err != nil {
		return engine.Result{}, err
	}
	source, err := filepath.Abs(q.Source(f))
	if err != nil {
		return engine.Result{}, err
	}
	if work, err = filepath.Abs(work); err != nil {
		return engine.Result{}, err
	}
	_, base, _ := formats.ByName(f.Name)
	var last time.Time
	return engine.Convert(ctx, engine.Job{
		Source: source, From: from, Target: target, Options: c.Options, WorkDir: work, Name: base,
		Progress: func(v float64) {
			q.mu.Lock()
			j.progress = v
			q.mu.Unlock()
			if time.Since(last) > time.Second {
				last = time.Now()
				q.Changed(f.Owner)
			}
		},
	})
}

// watchDisk stops everything before a runaway conversion fills the disk of the whole server.
func (q *Queue) watchDisk(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		free, err := q.Free()
		if err != nil || free >= q.MinFreeBytes/2 {
			continue
		}
		q.mu.Lock()
		if len(q.running) > 0 {
			q.Log.Error("disk is filling up, stopping all conversions", "free", free)
		}
		for _, j := range q.running {
			j.cancel(errDiskFull)
		}
		q.mu.Unlock()
	}
}

func (q *Queue) housekeeping(ctx context.Context) {
	if err := q.removeOrphans(ctx); err != nil {
		q.Log.Error("could not remove orphans", "error", err)
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if err := q.Expire(ctx, time.Now()); err != nil && ctx.Err() == nil {
			q.Log.Error("housekeeping failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (q *Queue) Expire(ctx context.Context, now time.Time) error {
	files, err := q.Store.Expired(ctx, now)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := q.DeleteFile(ctx, f); err != nil {
			return err
		}
	}
	return q.Store.PurgeDeleted(ctx, now.AddDate(0, 0, -7))
}

// removeOrphans deletes contents that lost their row, for example in a crash.
func (q *Queue) removeOrphans(ctx context.Context) error {
	entries, err := os.ReadDir(q.filesDir())
	if err != nil {
		return err
	}
	// Directories are made after their row, so reading the rows second cannot miss a new one.
	alive, err := q.Store.Alive(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !alive[e.Name()] {
			if err := os.RemoveAll(q.Dir(e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *Queue) RemoveOutput(c store.Conversion) { os.Remove(q.Output(c)) }
