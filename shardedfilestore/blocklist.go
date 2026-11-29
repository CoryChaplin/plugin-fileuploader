package shardedfilestore

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// The blocklist lives in the blocked_hashes table, so that it can be changed
// while the server runs. A row with blocked = 0 marks a file that was
// explicitly unblocked: it is never blocked automatically again.

const (
	blockSourceAuto   = "auto"
	blockSourceConfig = "config"
	blockSourceOld    = "old" // allowed: too long around to be a new campaign
)

// maxTrackedUploads bounds the memory used to count the spread of files. The
// oldest uploads are forgotten first.
const maxTrackedUploads = 200000

type blockState int

const (
	hashUnknown blockState = iota
	hashBlocked
	hashAllowed
)

func (store *ShardedFileStore) blockState(hash []byte) (blockState, error) {
	var blocked bool
	err := store.DBConn.DB.QueryRow(`SELECT blocked FROM blocked_hashes WHERE sha256sum = ?`, hash).Scan(&blocked)
	switch {
	case err == sql.ErrNoRows:
		return hashUnknown, nil
	case err != nil:
		return hashUnknown, err
	case blocked:
		return hashBlocked, nil
	}
	return hashAllowed, nil
}

// addBlockedHash adds a hash that is not in the table yet, and expires the
// uploads of that file that are already stored so the expirer removes them.
func (store *ShardedFileStore) addBlockedHash(hash []byte, source string) error {
	now := time.Now().Unix()
	_, err := store.DBConn.DB.Exec(
		`INSERT INTO blocked_hashes(sha256sum, created_at, blocked, source) VALUES (?, ?, 1, ?)`,
		hash, now, source,
	)
	if err != nil {
		return err
	}

	res, err := store.DBConn.DB.Exec(`
		UPDATE uploads
		SET expires_at = ?
		WHERE sha256sum = ? AND deleted = 0 AND (expires_at IS NULL OR expires_at > ?)
	`, now, hash, now)
	if err != nil {
		return err
	}
	if count, _ := res.RowsAffected(); count > 0 {
		store.log.Info().
			Str("event", "blocked_hash_purge").
			Str("sha256sum", hex.EncodeToString(hash)).
			Int64("uploads", count).
			Msg("Expired existing uploads of a blocked file")
	}
	return nil
}

// ImportBlockedHashes copies the hex encoded sha256 sums listed in the config
// into the blocklist. Hashes already in the table, blocked or unblocked, are
// left as they are.
//
// An invalid entry is logged and skipped rather than failing, so a typo in the
// config cannot take the server down on reload.
func (store *ShardedFileStore) ImportBlockedHashes(hexHashes []string) {
	imported := 0
	for _, hexHash := range hexHashes {
		hexHash = strings.ToLower(strings.TrimSpace(hexHash))
		hash, err := hex.DecodeString(hexHash)
		if err != nil || len(hash) != sha256.Size {
			store.log.Error().
				Str("sha256sum", hexHash).
				Msg("Ignoring invalid sha256 in BlockedHashes")
			continue
		}

		state, err := store.blockState(hash)
		if err == nil && state == hashUnknown {
			if err = store.addBlockedHash(hash, blockSourceConfig); err == nil {
				imported++
			}
		}
		if err != nil {
			store.log.Error().
				Err(err).
				Str("sha256sum", hexHash).
				Msg("Failed to import blocked hash")
		}
	}

	if len(hexHashes) > 0 {
		store.log.Info().
			Str("event", "blocked_hash_import").
			Int("listed", len(hexHashes)).
			Int("imported", imported).
			Msg("BlockedHashes are stored in the database, they can be removed from the config")
	}
}

// allowHash records a hash that is not in the table yet as never to be blocked
// automatically.
func (store *ShardedFileStore) allowHash(hash []byte, source string) error {
	_, err := store.DBConn.DB.Exec(
		`INSERT INTO blocked_hashes(sha256sum, created_at, blocked, source) VALUES (?, ?, 0, ?)`,
		hash, time.Now().Unix(), source,
	)
	return err
}

// uploadedBefore reports whether the file was already uploaded before t. It
// stops at the first such upload, so it stays cheap for files sent thousands
// of times.
func (store *ShardedFileStore) uploadedBefore(hash []byte, t time.Time) (bool, error) {
	var found int
	err := store.DBConn.DB.QueryRow(
		`SELECT 1 FROM uploads WHERE sha256sum = ? AND created_at < ? LIMIT 1`,
		hash, t.Unix(),
	).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// EnableAutoBlock blocks a file once it has been uploaded from distinctIPs
// different IPs within window, with hardly any IP sending it twice. Files first
// uploaded more than maxFileAge ago are spared (0 spares none). It must be
// called before the store is copied by UseIn.
func (store *ShardedFileStore) EnableAutoBlock(distinctIPs int, window, maxFileAge time.Duration) {
	if distinctIPs <= 0 || window <= 0 {
		return
	}
	if distinctIPs < 2 {
		store.log.Error().
			Int("distinctIPs", distinctIPs).
			Msg("AutoBlock.DistinctIPs must be at least 2, automatic blocking stays disabled")
		return
	}

	store.maxFileAge = maxFileAge
	store.spread = newSpreadTracker(distinctIPs, window, maxTrackedUploads)
	if err := store.loadRecentUploads(window); err != nil {
		store.log.Error().
			Err(err).
			Msg("Failed to load recent uploads for automatic blocking, counting starts from now")
	}
}

// loadRecentUploads restores the counters after a restart or a reload.
func (store *ShardedFileStore) loadRecentUploads(window time.Duration) error {
	since := time.Now().Add(-window).Unix()

	// Filtering on expires_at (always later than created_at) uses
	// idx_uploads_expiry, which only reads recent rows. deleted is listed so
	// that index applies.
	rows, err := store.DBConn.DB.Query(`
		SELECT sha256sum, uploader_ip, created_at
		FROM uploads
		WHERE deleted IN (0, 1) AND expires_at > ?
	`, since)
	if err != nil {
		return err
	}
	defer rows.Close()

	var recent []trackedUpload
	for rows.Next() {
		var hash []byte
		var ip sql.NullString
		var createdAt sql.NullInt64
		if err := rows.Scan(&hash, &ip, &createdAt); err != nil {
			return err
		}
		if len(hash) == 0 || ip.String == "" || createdAt.Int64 <= since {
			continue
		}
		recent = append(recent, trackedUpload{string(hash), ipKey(ip.String), time.Unix(createdAt.Int64, 0)})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	sort.Slice(recent, func(i, j int) bool { return recent[i].at.Before(recent[j].at) })
	for _, upload := range recent {
		store.spread.add(upload.hash, upload.ip, upload.at)
	}
	return nil
}

// refuseUpload reports whether the file of a completed upload must be
// rejected, blocking it first if its spread calls for it.
func (store *ShardedFileStore) refuseUpload(hash []byte, size int64, ip string) bool {
	state, err := store.blockState(hash)
	if err != nil {
		store.log.Error().
			Err(err).
			Msg("Failed to check the blocklist")
		return false
	}
	if state != hashUnknown {
		return state == hashBlocked
	}

	// empty files are failed uploads, not spam
	if store.spread == nil || size == 0 || ip == "" {
		return false
	}

	uploads, ips, spreading := store.spread.add(string(hash), ipKey(ip), time.Now())
	if !spreading {
		return false
	}

	// Spam campaigns use fresh images. A file that has been around for long and
	// is suddenly sent by many people is a popular one.
	if store.maxFileAge > 0 {
		old, err := store.uploadedBefore(hash, time.Now().Add(-store.maxFileAge))
		if err != nil {
			store.log.Error().
				Err(err).
				Str("sha256sum", hex.EncodeToString(hash)).
				Msg("Failed to check the age of a file, not blocking it")
			return false
		}
		if old {
			// recorded so that its next uploads are not checked again
			if err := store.allowHash(hash, blockSourceOld); err != nil {
				store.log.Error().
					Err(err).
					Str("sha256sum", hex.EncodeToString(hash)).
					Msg("Failed to allow an old file")
			}
			store.log.Info().
				Str("event", "auto_block_spared").
				Str("sha256sum", hex.EncodeToString(hash)).
				Int("uploads", uploads).
				Int("distinctIPs", ips).
				Msg("Not blocking a widely shared old file")
			return false
		}
	}

	if err := store.addBlockedHash(hash, blockSourceAuto); err != nil {
		store.log.Error().
			Err(err).
			Str("sha256sum", hex.EncodeToString(hash)).
			Msg("Failed to block a file automatically")
		return false
	}
	store.log.Warn().
		Str("event", "auto_block").
		Str("sha256sum", hex.EncodeToString(hash)).
		Int("uploads", uploads).
		Int("distinctIPs", ips).
		Msg("Blocked a file uploaded from too many IPs")
	return true
}

// ipKey is what counts as one source: an IPv4 address, or an IPv6 /64 since a
// single connection usually has a whole one to pick addresses from.
func ipKey(addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil || ip.To4() != nil {
		return addr
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}

type trackedUpload struct {
	hash string
	ip   string
	at   time.Time
}

type hashSpread struct {
	uploads int
	ips     map[string]int // uploads per IP
}

// spreadTracker counts, over a sliding window, how many uploads and distinct
// IPs each file has. It is kept in memory to spare the disk.
type spreadTracker struct {
	mu          sync.Mutex
	distinctIPs int
	window      time.Duration
	maxUploads  int
	queue       []trackedUpload // oldest first
	files       map[string]*hashSpread
}

func newSpreadTracker(distinctIPs int, window time.Duration, maxUploads int) *spreadTracker {
	return &spreadTracker{
		distinctIPs: distinctIPs,
		window:      window,
		maxUploads:  maxUploads,
		files:       make(map[string]*hashSpread),
	}
}

// add records an upload and returns the counts for its file. spreading is true
// when the file reached the distinct IP threshold with hardly any repeats: a
// botnet sends a file once per IP, while people sharing a popular file tend to
// send it again.
func (t *spreadTracker) add(hash, ip string, at time.Time) (uploads, ips int, spreading bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	cutoff := at.Add(-t.window)
	for len(t.queue) > 0 && (len(t.queue) >= t.maxUploads || t.queue[0].at.Before(cutoff)) {
		t.forgetOldest()
	}

	file := t.files[hash]
	if file == nil {
		file = &hashSpread{ips: make(map[string]int)}
		t.files[hash] = file
	}
	file.uploads++
	file.ips[ip]++
	t.queue = append(t.queue, trackedUpload{hash, ip, at})

	uploads, ips = file.uploads, len(file.ips)
	// at most 1.2 uploads per IP
	spreading = ips >= t.distinctIPs && uploads*5 <= ips*6
	return
}

func (t *spreadTracker) forgetOldest() {
	old := t.queue[0]
	t.queue = t.queue[1:]

	file := t.files[old.hash]
	file.uploads--
	if file.ips[old.ip]--; file.ips[old.ip] == 0 {
		delete(file.ips, old.ip)
	}
	if file.uploads == 0 {
		delete(t.files, old.hash)
	}
}
