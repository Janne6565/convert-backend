// Package store is the SQLite persistence layer. File contents live next to it on disk.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Janne6565/convert-backend/internal/formats"
)

var (
	ErrNotFound = errors.New("not found")
	ErrGone     = errors.New("already deleted")
)

//go:embed schema.sql
var schemaV1 string

// migrations run in order, PRAGMA user_version counts them. Append only.
var migrations = []string{schemaV1}

type Status string

const (
	Waiting Status = "waiting" // for the upload
	Queued  Status = "queued"
	Running Status = "running"
	Done    Status = "done"
	Failed  Status = "failed"
)

type File struct {
	ID, Owner, Name, Format string
	Size                    int64
	Ready                   bool
	CreatedAt, ExpiresAt    time.Time
	Conversions             []Conversion
}

type Conversion struct {
	ID, FileID, Target string
	Options            formats.Options
	Heavy              bool
	Status             Status
	Error              string
	Attempts           int
	OutExt             string
	OutSize            int64
	OutCount           int
	CreatedAt          time.Time
	FinishedAt         *time.Time
	// QueuePosition starts at 1 and is 0 when not queued.
	QueuePosition int
}

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	s := &Store{db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) migrate() error {
	return s.tx(context.Background(), func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(migrations) {
			return fmt.Errorf("database is at version %d, this build knows %d", version, len(migrations))
		}
		for ; version < len(migrations); version++ {
			if _, err := tx.Exec(migrations[version]); err != nil {
				return fmt.Errorf("version %d: %w", version+1, err)
			}
			if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CreateFile(ctx context.Context, f File) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO files (id, owner, name, format, size, created_at, expires_at) VALUES (?,?,?,?,?,?,?)`,
		f.ID, f.Owner, f.Name, f.Format, f.Size, f.CreatedAt.UnixMilli(), f.ExpiresAt.UnixMilli())
	return err
}

// List returns the owner's files, newest first.
func (s *Store) List(ctx context.Context, owner string) ([]File, error) {
	return s.files(ctx, "owner = ? AND deleted_at IS NULL", owner)
}

// Get returns ErrGone for a file that existed and was deleted, by a person or by the clock.
func (s *Store) Get(ctx context.Context, owner, id string) (File, error) {
	fs, err := s.files(ctx, "owner = ? AND id = ? AND deleted_at IS NULL", owner, id)
	if err != nil {
		return File{}, err
	}
	if len(fs) == 1 {
		return fs[0], nil
	}
	var n int
	err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM files WHERE owner = ? AND id = ?", owner, id).Scan(&n)
	if err == nil && n > 0 {
		return File{}, ErrGone
	}
	return File{}, errors.Join(err, ErrNotFound)
}

// ByID ignores the owner. For the queue only.
func (s *Store) ByID(ctx context.Context, id string) (File, error) {
	fs, err := s.files(ctx, "id = ? AND deleted_at IS NULL", id)
	if err != nil {
		return File{}, err
	}
	if len(fs) == 0 {
		return File{}, ErrNotFound
	}
	return fs[0], nil
}

// FileOfConversion returns the file and the conversion inside it.
func (s *Store) FileOfConversion(ctx context.Context, owner, id string) (File, Conversion, error) {
	var fileID string
	err := s.db.QueryRowContext(ctx, `SELECT f.id FROM conversions c JOIN files f ON f.id = c.file_id WHERE c.id = ? AND f.owner = ?`, id, owner).Scan(&fileID)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, Conversion{}, ErrNotFound
	}
	if err != nil {
		return File{}, Conversion{}, err
	}
	f, err := s.Get(ctx, owner, fileID)
	if err != nil {
		return File{}, Conversion{}, err
	}
	for _, c := range f.Conversions {
		if c.ID == id {
			return f, c, nil
		}
	}
	return File{}, Conversion{}, ErrNotFound
}

func (s *Store) files(ctx context.Context, where string, args ...any) ([]File, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, owner, name, format, size, ready, created_at, expires_at FROM files WHERE `+where+` ORDER BY created_at DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []File
	index := map[string]int{}
	for rows.Next() {
		var f File
		var created, expires int64
		if err := rows.Scan(&f.ID, &f.Owner, &f.Name, &f.Format, &f.Size, &f.Ready, &created, &expires); err != nil {
			return nil, err
		}
		f.CreatedAt, f.ExpiresAt = time.UnixMilli(created), time.UnixMilli(expires)
		index[f.ID] = len(out)
		out = append(out, f)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	rows.Close()

	conv, err := s.db.QueryContext(ctx, `
		SELECT id, file_id, target, options, heavy, status, error, attempts, out_ext, out_size, out_count, created_at, finished_at,
		  CASE WHEN status = 'queued' THEN (SELECT count(*) FROM conversions q WHERE q.status = 'queued' AND q.heavy = c.heavy AND q.seq <= c.seq) ELSE 0 END
		FROM conversions c WHERE file_id IN (SELECT id FROM files WHERE `+where+`) ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	defer conv.Close()
	for conv.Next() {
		var c Conversion
		var options string
		var created int64
		var finished *int64
		if err := conv.Scan(&c.ID, &c.FileID, &c.Target, &options, &c.Heavy, &c.Status, &c.Error, &c.Attempts, &c.OutExt, &c.OutSize, &c.OutCount, &created, &finished, &c.QueuePosition); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(options), &c.Options); err != nil {
			return nil, err
		}
		c.CreatedAt = time.UnixMilli(created)
		if finished != nil {
			t := time.UnixMilli(*finished)
			c.FinishedAt = &t
		}
		if i, ok := index[c.FileID]; ok {
			out[i].Conversions = append(out[i].Conversions, c)
		}
	}
	return out, conv.Err()
}

func (s *Store) Touch(ctx context.Context, id string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE files SET expires_at = ? WHERE id = ?", expires.UnixMilli(), id)
	return err
}

// MarkReady ends the upload and releases a conversion that waited for it.
func (s *Store) MarkReady(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE files SET ready = 1 WHERE id = ?", id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE conversions SET status = 'queued' WHERE file_id = ? AND status = 'waiting'", id)
		return err
	})
}

// AddConversion queues a conversion and drops unfinished and failed ones of the same file, whose
// ids it returns. Finished results stay.
func (s *Store) AddConversion(ctx context.Context, c Conversion) (replaced []string, err error) {
	options, err := json.Marshal(c.Options)
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var ready bool
		err := tx.QueryRowContext(ctx, "SELECT ready FROM files WHERE id = ? AND deleted_at IS NULL", c.FileID).Scan(&ready)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if replaced, err = deleteIDs(ctx, tx, "DELETE FROM conversions WHERE file_id = ? AND status <> 'done' RETURNING id", c.FileID); err != nil {
			return err
		}
		status := Waiting
		if ready {
			status = Queued
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO conversions (id, file_id, seq, target, options, heavy, status, created_at)
			VALUES (?, ?, (SELECT coalesce(max(seq), 0) + 1 FROM conversions), ?, ?, ?, ?, ?)`,
			c.ID, c.FileID, c.Target, string(options), c.Heavy, status, c.CreatedAt.UnixMilli())
		return err
	})
	return replaced, err
}

func deleteIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) DeleteConversion(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM conversions WHERE id = ?", id)
	return err
}

// DeleteFile keeps the bare row for a while, so an old link can say "deleted" instead of "unknown".
func (s *Store) DeleteFile(ctx context.Context, id string) (conversions []string, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if conversions, err = deleteIDs(ctx, tx, "DELETE FROM conversions WHERE file_id = ? RETURNING id", id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE files SET deleted_at = ?, name = '' WHERE id = ?", time.Now().UnixMilli(), id)
		return err
	})
	return conversions, err
}

// Next starts the oldest queued conversion of a lane, or returns nil.
func (s *Store) Next(ctx context.Context, heavy bool) (*Conversion, error) {
	var id, fileID string
	err := s.db.QueryRowContext(ctx, `UPDATE conversions SET status = 'running', attempts = attempts + 1
		WHERE id = (SELECT id FROM conversions WHERE status = 'queued' AND heavy = ? ORDER BY seq LIMIT 1)
		RETURNING id, file_id`, heavy).Scan(&id, &fileID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := s.ByID(ctx, fileID)
	if err != nil {
		return nil, err
	}
	for _, c := range f.Conversions {
		if c.ID == id {
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

// Finish stores the outcome. ErrNotFound means the conversion was cancelled meanwhile.
func (s *Store) Finish(ctx context.Context, c Conversion, expires time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE conversions SET status = ?, error = ?, out_ext = ?, out_size = ?, out_count = ?, finished_at = ? WHERE id = ?`,
			c.Status, c.Error, c.OutExt, c.OutSize, c.OutCount, time.Now().UnixMilli(), c.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, "UPDATE files SET expires_at = ? WHERE id = ?", expires.UnixMilli(), c.FileID)
		return err
	})
}

// Requeue gives a conversion back after a clean shutdown, which does not count as an attempt.
func (s *Store) Requeue(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE conversions SET status = 'queued', attempts = attempts - 1 WHERE id = ? AND status = 'running'", id)
	return err
}

// Recover handles conversions that were running when the process died. One that has died with it
// twice probably caused it, so it fails instead of taking the server down again.
func (s *Store) Recover(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE conversions SET status = 'failed', error = 'interrupted', finished_at = ? WHERE status = 'running' AND attempts >= 2", time.Now().UnixMilli()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE conversions SET status = 'queued' WHERE status = 'running'")
		return err
	})
}

// Expired lists files whose time is up and that nothing is working on.
func (s *Store) Expired(ctx context.Context, now time.Time) ([]File, error) {
	return s.files(ctx, `deleted_at IS NULL AND expires_at < ? AND NOT EXISTS
		(SELECT 1 FROM conversions a WHERE a.file_id = files.id AND a.status IN ('queued', 'running'))`, now.UnixMilli())
}

func (s *Store) PurgeDeleted(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM files WHERE deleted_at < ?", before.UnixMilli())
	return err
}

// Alive returns the ids of all files that still have contents on disk.
func (s *Store) Alive(ctx context.Context) (map[string]bool, error) {
	fs, err := s.files(ctx, "deleted_at IS NULL")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, f := range fs {
		ids[f.ID] = true
	}
	return ids, nil
}

// Uploading returns all unfinished uploads, to reserve the space they still need.
func (s *Store) Uploading(ctx context.Context) ([]File, error) {
	return s.files(ctx, "deleted_at IS NULL AND ready = 0")
}
