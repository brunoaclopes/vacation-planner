package ai

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func testCache(t *testing.T) *Cache {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "c.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewCache(db)
}

func TestCacheAsksOnce(t *testing.T) {
	c := testCache(t)
	cfg := Config{Provider: ProviderOpenAICompatible, Model: "m"}
	key := c.Key(cfg, "suggestions", "prompt")
	var calls int32
	fn := func(ctx context.Context) (string, error) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(50 * time.Millisecond)
		return "answer", nil
	}

	if _, ok := c.Get(key); ok {
		t.Fatal("empty cache returned a hit")
	}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ { // concurrent identical requests share one call
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := c.Do(context.Background(), key, fn); err != nil || v != "answer" {
				t.Errorf("got %q %v", v, err)
			}
		}()
	}
	wg.Wait()
	c.Do(context.Background(), key, fn) // later request: from the database
	if calls != 1 {
		t.Errorf("AI called %d times, want 1", calls)
	}
	if v, ok := c.Get(key); !ok || v != "answer" {
		t.Errorf("Get after Do: %q %v", v, ok)
	}
	if c.Key(cfg, "suggestions", "other") == key || c.Key(Config{Model: "x"}, "suggestions", "prompt") == key {
		t.Error("different prompt or model must give a different key")
	}
}

func TestCacheDoesNotStoreErrorsAndCancels(t *testing.T) {
	c := testCache(t)
	key := c.Key(Config{}, "smart", "p")
	if _, err := c.Do(context.Background(), key, func(context.Context) (string, error) { return "", errors.New("down") }); err == nil {
		t.Fatal("want error")
	}
	if _, ok := c.Get(key); ok {
		t.Fatal("errors must not be cached")
	}

	// The only requester leaves: the running AI call is cancelled.
	cancelled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	c.Do(ctx, key, func(callCtx context.Context) (string, error) {
		<-callCtx.Done()
		close(cancelled)
		return "", callCtx.Err()
	})
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("AI call was not cancelled")
	}
}
