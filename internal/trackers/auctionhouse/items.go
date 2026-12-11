package auctionhouse

import (
	"context"
	"errors"
	"hash/maphash"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
)

// DefaultItemCacheSize is how many decoded items each generation of the item
// cache holds. Up to twice as many are kept.
const DefaultItemCacheSize int = 4096

// decodedItem is one auction's item. ok is false for missing or malformed
// item data, where Python's decode_items returned None.
type decodedItem struct {
	item nbt.Compound
	ok   bool
}

// itemCache keeps recently decoded items by auction ID. An auction comes back
// when someone bids on it and again when it ends, with the same item bytes,
// so the cache saves decoding it each time. Entries match only when the item
// bytes hash the same, so changed bytes are decoded again.
//
// The cache has two generations. Lookups check both and move a hit to the
// newer one. When the newer one is full, the older one is dropped.
type itemCache struct {
	mu       sync.Mutex
	limit    int
	seed     maphash.Seed
	current  map[string]cachedItem
	previous map[string]cachedItem
}

type cachedItem struct {
	hash uint64
	size int
	item nbt.Compound
}

// newItemCache returns a cache, or nil when limit is not positive.
func newItemCache(limit int) *itemCache {
	if limit <= 0 {
		return nil
	}
	return &itemCache{
		limit:   limit,
		seed:    maphash.MakeSeed(),
		current: make(map[string]cachedItem),
	}
}

func (c *itemCache) key(itemBytes string) (uint64, int) {
	return maphash.String(c.seed, itemBytes), len(itemBytes)
}

func (c *itemCache) get(id, itemBytes string) (nbt.Compound, bool) {
	if c == nil {
		return nil, false
	}
	hash, size := c.key(itemBytes)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.current[id]
	if !ok {
		if entry, ok = c.previous[id]; ok {
			c.store(id, entry)
		}
	}
	if !ok || entry.hash != hash || entry.size != size {
		return nil, false
	}
	return entry.item, true
}

func (c *itemCache) put(id, itemBytes string, item nbt.Compound) {
	if c == nil {
		return
	}
	hash, size := c.key(itemBytes)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(id, cachedItem{hash: hash, size: size, item: item})
}

// store adds an entry to the newer generation. The caller holds c.mu.
func (c *itemCache) store(id string, entry cachedItem) {
	if _, ok := c.current[id]; !ok && len(c.current) >= c.limit {
		c.previous = c.current
		c.current = make(map[string]cachedItem, c.limit)
	}
	c.current[id] = entry
}

// decodeItems returns each auction's item, as Python's decode_items does:
// missing item data or an *nbt.ItemDecodeError gives a not-ok item. Any other
// decode error stops the batch and is returned. idKey names the field that
// identifies the auction for the cache. Items not in the cache are decoded
// in parallel.
func (t *Tracker) decodeItems(ctx context.Context, auctions []*auction, idKey string) ([]decodedItem, error) {
	items := make([]decodedItem, len(auctions))
	type job struct {
		index     int
		id        string
		itemBytes string
	}
	var jobs []job
	for i, record := range auctions {
		value, ok := lookup(record.doc, "item_bytes")
		itemBytes, isText := value.(string)
		if !ok || !isText {
			// Python's KeyError, or decode's error for data that is not text.
			continue
		}
		id, _ := lookup(record.doc, idKey)
		key, _ := id.(string)
		if key != "" {
			if item, hit := t.items.get(key, itemBytes); hit {
				items[i] = decodedItem{item: item, ok: true}
				continue
			}
		}
		jobs = append(jobs, job{index: i, id: key, itemBytes: itemBytes})
	}
	if len(jobs) == 0 {
		return items, nil
	}
	err := parallel(ctx, len(jobs), func(n int) error {
		job := jobs[n]
		item, err := t.decode(job.itemBytes)
		var decodeErr *nbt.ItemDecodeError
		switch {
		case errors.As(err, &decodeErr):
		case err != nil:
			return err
		default:
			items[job.index] = decodedItem{item: item, ok: true}
			if job.id != "" {
				t.items.put(job.id, job.itemBytes, item)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// parallel runs work for each index below n on up to GOMAXPROCS
// goroutines. It stops at the first error or when ctx ends, and returns
// that error. A panic in work counts as an error, a *safego.PanicError.
func parallel(ctx context.Context, n int, work func(i int) error) error {
	var next atomic.Int64
	var failed atomic.Pointer[error]
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), n) {
		wg.Go(func() {
			var err error
			// Deferred calls run in reverse order, so Recover fills err
			// before this call records it.
			defer func() {
				if err != nil {
					failed.CompareAndSwap(nil, &err)
				}
			}()
			defer safego.Recover(&err)
			for ctx.Err() == nil && failed.Load() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if err = work(i); err != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		return *err
	}
	return ctx.Err()
}
