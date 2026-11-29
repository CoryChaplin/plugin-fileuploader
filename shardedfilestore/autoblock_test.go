package shardedfilestore

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/kiwiirc/plugin-fileuploader/db"
)

func TestAutoBlockSparesOldFiles(t *testing.T) {
	log := zerolog.Nop()
	dir := t.TempDir()
	conn := db.ConnectToDB(&log, db.DBConfig{DriverName: "sqlite3", DSN: filepath.Join(dir, "uploads.db")})
	defer conn.DB.Close()
	store := New(dir, 2, time.Hour, time.Hour, nil, nil, conn, &log)

	old := bytes.Repeat([]byte{0xaa}, 32)
	fresh := bytes.Repeat([]byte{0xbb}, 32)
	now := time.Now()
	insert := func(id string, hash []byte, age time.Duration, deleted int) {
		_, err := conn.DB.Exec(
			`INSERT INTO uploads(id, uploader_ip, sha256sum, created_at, expires_at, deleted) VALUES (?, ?, ?, ?, ?, ?)`,
			id, "192.0.2.250", hash, now.Add(-age).Unix(), now.Add(-age).Add(time.Hour).Unix(), deleted,
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert("old-file-first", old, 30*24*time.Hour, 1)
	insert("old-file-recent", old, 2*24*time.Hour, 0)
	insert("fresh-file", fresh, 2*24*time.Hour, 1)

	store.EnableAutoBlock(5, 24*time.Hour, 7*24*time.Hour)

	send := func(hash []byte, from int) bool {
		return store.refuseUpload(hash, 1000, fmt.Sprintf("198.51.100.%d", from))
	}
	for i := 1; i <= 8; i++ {
		if send(old, i) {
			t.Fatalf("old file refused at IP %d", i)
		}
		if got := send(fresh, i); got != (i >= 5) {
			t.Fatalf("fresh file at IP %d: refused = %v", i, got)
		}
	}

	if state, err := store.blockState(old); err != nil || state != hashAllowed {
		t.Fatalf("old file: state = %v, err = %v", state, err)
	}
	if state, err := store.blockState(fresh); err != nil || state != hashBlocked {
		t.Fatalf("fresh file: state = %v, err = %v", state, err)
	}
}
