CREATE TABLE sessions (
    session_id    BLOB PRIMARY KEY,
    resume_token  BLOB NOT NULL,
    role          TEXT NOT NULL,
    peer_id       BLOB NOT NULL,
    direction     TEXT NOT NULL,
    chunk_size    INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    state         TEXT NOT NULL,
    total_bytes   INTEGER NOT NULL,
    done_bytes    INTEGER NOT NULL
);
CREATE TABLE files (
    session_id    BLOB NOT NULL,
    file_id       INTEGER NOT NULL,
    rel_path      TEXT NOT NULL,
    size          INTEGER NOT NULL,
    file_hash     BLOB NOT NULL,
    state         TEXT NOT NULL,
    tmp_path      TEXT,
    PRIMARY KEY (session_id, file_id)
);
CREATE TABLE chunks (
    session_id    BLOB NOT NULL,
    file_id       INTEGER NOT NULL,
    base          INTEGER NOT NULL,
    word_count    INTEGER NOT NULL,
    bitmap        BLOB NOT NULL,
    PRIMARY KEY (session_id, file_id, base)
);
CREATE TABLE trusted_devices (
    device_id     BLOB PRIMARY KEY,
    pk            BLOB NOT NULL,
    name          TEXT NOT NULL,
    paired_at     INTEGER NOT NULL,
    last_seen     INTEGER,
    auto_accept   INTEGER NOT NULL DEFAULT 0,
    recv_dir      TEXT
);
