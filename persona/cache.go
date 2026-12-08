package persona

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// Cache keeps the results of training work (extraction replies and
// embeddings) by content, so that training again on the same material
// does not pay for the same work twice. Keys are opaque hashes.
type Cache interface {
	Get(ctx context.Context, key string) (value []byte, ok bool, err error)
	Put(ctx context.Context, key string, value []byte) error
}

// FileCache is a Cache in one SQLite file. It is safe for concurrent use
// and can be shared by any number of training runs and personas.
type FileCache struct {
	db *sql.DB
	mu sync.Mutex
}

// OpenCache opens (or creates) a cache file.
func OpenCache(path string) (*FileCache, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(abs)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS cache(k TEXT PRIMARY KEY, v BLOB NOT NULL)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("persona: open cache %s: %w", path, err)
	}
	return &FileCache{db: db}, nil
}

// Get implements Cache.
func (c *FileCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	var v []byte
	err := c.db.QueryRowContext(ctx, `SELECT v FROM cache WHERE k=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return v, err == nil, err
}

// Put implements Cache.
func (c *FileCache) Put(ctx context.Context, key string, value []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.db.ExecContext(ctx, `INSERT INTO cache(k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, value)
	return err
}

// Close releases the file.
func (c *FileCache) Close() error { return c.db.Close() }

// MemoryCache is a Cache in memory, for tests and one-off runs.
type MemoryCache struct {
	mu sync.Mutex
	m  map[string][]byte
}

// Get implements Cache.
func (c *MemoryCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	return v, ok, nil
}

// Put implements Cache.
func (c *MemoryCache) Put(_ context.Context, key string, value []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string][]byte)
	}
	c.m[key] = append([]byte(nil), value...)
	return nil
}

// Len is the number of entries.
func (c *MemoryCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// hashOf is the hex SHA-256 of its parts, separated so that ("ab","c")
// and ("a","bc") differ.
func hashOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
