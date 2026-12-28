package services

import (
	"container/list"
	"sync"
	"time"

	"gonote/internal/models/logger"
)

// Default values for Cache
//
// 注意：DefaultTTL 仅在直接调用 NewCache(capacity, 0) 或 NewNoteService(notesDir)
// （无参构造，用于测试/内部默认）时生效。生产路径由 config.Cache.TTL 控制
// （config.yaml 默认 60 秒，见 config.go 的 applyDefaults），两者是分层默认值，
// 不是重复来源——改动前请确认所有调用点。
const (
	DefaultCapacity        = 1000
	DefaultTTL             = 15 * time.Second
	DefaultCleanupInterval = 30 * time.Second
)

// Cache is a thread-safe LRU cache with TTL support
type Cache struct {
	mu              sync.RWMutex
	items           map[string]*list.Element
	evictList       *list.List
	capacity        int
	ttl             time.Duration
	cleanupInterval time.Duration
	stopMu          sync.Mutex // Protects stopCleanup channel operations
	stopCleanup     chan struct{}
	cleanupDone     chan struct{} // Signaled when cleanup goroutine exits
	cleanupRunning  bool          // Track if cleanup goroutine is running
}

// cacheEntry holds the cached value and expiration time
type cacheEntry struct {
	key       string
	value     interface{}
	expiresAt time.Time
}

// NewCache creates a new Cache with the specified capacity and TTL.
// If capacity is <= 0, DefaultCapacity (1000) is used.
// If ttl is <= 0, DefaultTTL (15 seconds) is used.
// The cleanup goroutine is NOT started by default - call StartCleanup() to enable it.
func NewCache(capacity int, ttl time.Duration) *Cache {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}

	return &Cache{
		items:           make(map[string]*list.Element),
		evictList:       list.New(),
		capacity:        capacity,
		ttl:             ttl,
		cleanupInterval: DefaultCleanupInterval,
		stopCleanup:     make(chan struct{}),
	}
}

// Set stores a value in the cache with the specified key.
// If the cache is at capacity, the least recently used item is evicted.
// Thread-safe for concurrent use.
func (c *Cache) Set(key string, value interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Check if key already exists
	if elem, ok := c.items[key]; ok {
		// Update existing entry
		entry := elem.Value.(*cacheEntry)
		entry.value = value
		entry.expiresAt = time.Now().Add(c.ttl)
		// Move to back (most recently used)
		c.evictList.MoveToBack(elem)
		return
	}

	// Add new entry
	entry := &cacheEntry{
		key:       key,
		value:     value,
		expiresAt: time.Now().Add(c.ttl),
	}
	elem := c.evictList.PushBack(entry)
	c.items[key] = elem

	// Evict if over capacity
	if c.evictList.Len() > c.capacity {
		c.evictOldest()
	}
}

// Get retrieves a value from the cache.
// Returns (value, true) if found and not expired, (nil, false) otherwise.
// Thread-safe for concurrent use.
// Uses RLock for the lookup fast path to avoid serializing concurrent reads
// (I-2); on a hit the entry is promoted (LRU touch) under a short write lock.
func (c *Cache) Get(key string) (interface{}, bool) {
	c.mu.RLock()
	elem, ok := c.items[key]
	if !ok {
		c.mu.RUnlock()
		return nil, false
	}
	entry := elem.Value.(*cacheEntry)
	if time.Now().After(entry.expiresAt) {
		c.mu.RUnlock()
		// Remove expired entry under write lock
		c.mu.Lock()
		if elem, ok = c.items[key]; ok {
			entry = elem.Value.(*cacheEntry)
			if time.Now().After(entry.expiresAt) {
				c.evictList.Remove(elem)
				delete(c.items, key)
			}
		}
		c.mu.Unlock()
		return nil, false
	}
	val := entry.value
	c.mu.RUnlock()

	// LRU touch: move the hit entry to the back (most recently used) so
	// eviction truly evicts the least recently used item instead of behaving
	// like FIFO. The entry is re-looked-up by key because it may have been
	// removed or replaced between releasing the read lock and taking the
	// write lock (never touch the stale elem pointer directly).
	c.mu.Lock()
	if elem, ok := c.items[key]; ok {
		c.evictList.MoveToBack(elem)
	}
	c.mu.Unlock()

	return val, true
}

// Delete removes an item from the cache.
// Thread-safe for concurrent use.
func (c *Cache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		return
	}

	c.evictList.Remove(elem)
	delete(c.items, key)
}

// Clear removes all items from the cache.
// Thread-safe for concurrent use.
func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.items = make(map[string]*list.Element)
	c.evictList.Init()
}

// Len returns the number of items in the cache (including expired ones).
// Thread-safe for concurrent use.
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.items)
}

// evictOldest removes the least recently used item from the cache.
// Must be called with the lock held.
func (c *Cache) evictOldest() {
	elem := c.evictList.Front()
	if elem != nil {
		c.evictList.Remove(elem)
		entry := elem.Value.(*cacheEntry)
		delete(c.items, entry.key)
	}
}

// StartCleanup starts a background goroutine that periodically removes expired entries.
// The cleanup runs every cleanupInterval (default 30 seconds).
// Safe to call multiple times - only one cleanup goroutine will run.
func (c *Cache) StartCleanup() {
	c.stopMu.Lock()
	if c.cleanupRunning {
		c.stopMu.Unlock()
		return // Already running
	}
	c.stopCleanup = make(chan struct{})
	c.cleanupDone = make(chan struct{})
	c.cleanupRunning = true
	c.stopMu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				// Last-resort guard: log the panic. Per-tick recovery below
				// normally keeps the goroutine alive; this only catches a
				// panic outside the tick handler itself.
				logger.Errorf("[cache] cleanup goroutine panic: %v", r)
			}
		}()
		ticker := time.NewTicker(c.cleanupInterval)
		defer ticker.Stop()

		for {
			select {
			case <-c.stopCleanup:
				// Signal that we're done
				close(c.cleanupDone)
				return
			case <-ticker.C:
				c.runCleanupSafely()
			}
		}
	}()
}

// runCleanupSafely runs a single cleanup pass, recovering from any panic so
// the cleanup goroutine keeps running for the lifetime of the cache instead
// of silently dying (which also left StopCleanup waiting on its 5s timeout).
func (c *Cache) runCleanupSafely() {
	defer func() {
		if r := recover(); r != nil {
			logger.Errorf("[cache] cleanup pass panic recovered: %v", r)
		}
	}()
	c.cleanup()
}

// StopCleanup stops the background cleanup goroutine.
// Call this when shutting down the application.
// Safe to call multiple times.
// After stopping, you can call StartCleanup() again to restart.
func (c *Cache) StopCleanup() {
	c.stopMu.Lock()
	if !c.cleanupRunning {
		c.stopMu.Unlock()
		return // Not running, nothing to do
	}

	// Close stop channel to signal goroutine to exit
	close(c.stopCleanup)
	cleanupDone := c.cleanupDone
	c.stopMu.Unlock()

	// Wait for goroutine to exit (with timeout to prevent deadlock)
	select {
	case <-cleanupDone:
		// Goroutine exited
	case <-time.After(5 * time.Second):
		// Timeout, but we still mark as stopped
	}

	// Mark as stopped after goroutine has exited
	c.stopMu.Lock()
	c.cleanupRunning = false
	c.stopMu.Unlock()
}

// cleanup removes all expired entries from the cache.
// Called periodically by the background goroutine.
func (c *Cache) cleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	for _, elem := range c.items {
		entry := elem.Value.(*cacheEntry)
		if now.After(entry.expiresAt) {
			c.evictList.Remove(elem)
			delete(c.items, entry.key)
		}
	}
}
