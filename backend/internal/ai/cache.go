package ai

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
	"sync"
)

// Cache keeps AI answers in the database, keyed by a hash of everything that shapes the
// answer (provider, server, model and the full prompt). The same question is therefore asked
// once, whichever browser or device asks, and survives restarts. Identical requests that
// arrive while one is running share that call; the call is cancelled only when every
// requester has gone.
type Cache struct {
	db       *sql.DB
	mu       sync.Mutex
	inflight map[string]*call
}

type call struct {
	done    chan struct{}
	result  string
	err     error
	waiters int
	cancel  context.CancelFunc
}

// NewCache creates the cache table if needed.
func NewCache(db *sql.DB) *Cache {
	db.Exec(`CREATE TABLE IF NOT EXISTS ai_cache (
		key TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		content TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	return &Cache{db: db, inflight: map[string]*call{}}
}

// Key builds the cache key for a request.
func (c *Cache) Key(cfg Config, kind string, prompt ...string) string {
	h := sha256.New()
	for _, part := range append([]string{kind, cfg.Provider, cfg.BaseURL, cfg.Model}, prompt...) {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return kind + ":" + hex.EncodeToString(h.Sum(nil))
}

// Get returns a cached answer without calling the AI.
func (c *Cache) Get(key string) (string, bool) {
	var content string
	if err := c.db.QueryRow(`SELECT content FROM ai_cache WHERE key = ?`, key).Scan(&content); err != nil {
		return "", false
	}
	return content, true
}

// Do returns the cached answer for key, or runs fn once and stores its answer.
func (c *Cache) Do(ctx context.Context, key string, fn func(context.Context) (string, error)) (string, error) {
	if v, ok := c.Get(key); ok {
		return v, nil
	}

	c.mu.Lock()
	cl, running := c.inflight[key]
	if !running {
		callCtx, cancel := context.WithCancel(context.Background())
		cl = &call{done: make(chan struct{}), cancel: cancel}
		c.inflight[key] = cl
		go func() {
			defer cancel()
			cl.result, cl.err = fn(callCtx)
			if cl.err == nil {
				c.store(key, cl.result)
			}
			c.mu.Lock()
			delete(c.inflight, key)
			c.mu.Unlock()
			close(cl.done)
		}()
	}
	cl.waiters++
	c.mu.Unlock()

	select {
	case <-cl.done:
		return cl.result, cl.err
	case <-ctx.Done():
		c.mu.Lock()
		cl.waiters--
		if cl.waiters == 0 {
			cl.cancel() // nobody wants the answer any more: free the AI server
		}
		c.mu.Unlock()
		return "", ctx.Err()
	}
}

func (c *Cache) store(key, content string) {
	kind := key[:strings.IndexByte(key, ':')]
	c.db.Exec(`INSERT OR REPLACE INTO ai_cache (key, kind, content) VALUES (?, ?, ?)`, key, kind, content)
	c.db.Exec(`DELETE FROM ai_cache WHERE created_at < datetime('now', '-60 days')`)
}
