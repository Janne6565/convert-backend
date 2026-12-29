CREATE TABLE files (
  id         TEXT PRIMARY KEY,
  owner      TEXT NOT NULL,
  name       TEXT NOT NULL,
  format     TEXT NOT NULL,
  size       INTEGER NOT NULL,
  ready      INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  deleted_at INTEGER
);
CREATE INDEX files_owner ON files(owner, created_at);

CREATE TABLE conversions (
  id          TEXT PRIMARY KEY,
  file_id     TEXT NOT NULL REFERENCES files(id) ON DELETE CASCADE,
  seq         INTEGER NOT NULL,
  target      TEXT NOT NULL,
  options     TEXT NOT NULL,
  heavy       INTEGER NOT NULL,
  status      TEXT NOT NULL,
  error       TEXT NOT NULL DEFAULT '',
  attempts    INTEGER NOT NULL DEFAULT 0,
  out_ext     TEXT NOT NULL DEFAULT '',
  out_size    INTEGER NOT NULL DEFAULT 0,
  out_count   INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  finished_at INTEGER
);
CREATE INDEX conversions_file ON conversions(file_id);
CREATE INDEX conversions_queue ON conversions(status, heavy, seq);
