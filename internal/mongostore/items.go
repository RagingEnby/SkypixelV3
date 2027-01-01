package mongostore

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

const (
	// ItemCacheTTL is how long a cached item stays valid.
	ItemCacheTTL time.Duration = 300 * time.Second
	// ItemCacheLimit is the most items the repository caches.
	ItemCacheLimit int = 512

	itemDatabase   string = "SkyBlock"
	itemCollection string = "itemdb"
)

// SoulRankPipeline counts the souls that match query by the rank of the
// captured player. The result is one document that maps each rank to its
// count, with "NON" for players without a rank.
func SoulRankPipeline(query any) mongo.Pipeline {
	return mongo.Pipeline{
		{{Key: "$match", Value: query}},
		{{Key: "$addFields", Value: bson.D{{Key: "cleaned_player_name", Value: bson.D{{Key: "$let", Value: bson.D{
			{Key: "vars", Value: bson.D{{Key: "parts", Value: bson.D{
				{Key: "$split", Value: bson.A{"$extraAttributes.captured_player", "§"}},
			}}}},
			{Key: "in", Value: bson.D{{Key: "$reduce", Value: bson.D{
				{Key: "input", Value: bson.D{
					{Key: "$slice", Value: bson.A{"$$parts", 1, bson.D{{Key: "$size", Value: "$$parts"}}}},
				}},
				{Key: "initialValue", Value: bson.D{{Key: "$arrayElemAt", Value: bson.A{"$$parts", 0}}}},
				{Key: "in", Value: bson.D{{Key: "$concat", Value: bson.A{
					"$$value",
					bson.D{{Key: "$substrCP", Value: bson.A{
						"$$this",
						1,
						bson.D{{Key: "$subtract", Value: bson.A{bson.D{{Key: "$strLenCP", Value: "$$this"}}, 1}}},
					}}},
				}}}},
			}}}},
		}}}}}}},
		{{Key: "$addFields", Value: bson.D{{Key: "captured_rank", Value: bson.D{{Key: "$let", Value: bson.D{
			{Key: "vars", Value: bson.D{{Key: "words", Value: bson.D{
				{Key: "$split", Value: bson.A{"$cleaned_player_name", " "}},
			}}}},
			{Key: "in", Value: bson.D{{Key: "$cond", Value: bson.D{
				{Key: "if", Value: bson.D{{Key: "$gte", Value: bson.A{bson.D{{Key: "$size", Value: "$$words"}}, 2}}}},
				{Key: "then", Value: bson.D{{Key: "$arrayElemAt", Value: bson.A{"$$words", 0}}}},
				{Key: "else", Value: "NON"},
			}}}},
		}}}}}}},
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: "$captured_rank"},
			{Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}},
		}}},
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: nil},
			{Key: "ranks", Value: bson.D{{Key: "$push", Value: bson.D{{Key: "k", Value: "$_id"}, {Key: "v", Value: "$count"}}}}},
		}}},
		{{Key: "$replaceRoot", Value: bson.D{{Key: "newRoot", Value: bson.D{{Key: "$arrayToObject", Value: "$ranks"}}}}}},
	}
}

// SoulRank is one rank and how many souls were captured from players with it.
type SoulRank struct {
	Rank  string
	Count int64
}

// ItemRepository reads the item database, SkyBlock.itemdb, and caches items
// by UUID. It is safe for concurrent use.
type ItemRepository struct {
	*Collection

	mu       sync.Mutex
	cache    map[string]*list.Element
	order    *list.List
	cacheTTL time.Duration
	limit    int
	// now and findOne are replaced in tests.
	now     func() time.Time
	findOne func(ctx context.Context, filter any) (types.Document, error)
}

type cachedItem struct {
	uuid     string
	item     types.Document
	cachedAt time.Time
}

// ItemRepository returns the item repository on the shared client for uri.
func (p *Clients) ItemRepository(uri string) *ItemRepository {
	repo := &ItemRepository{
		Collection: p.Collection(uri, itemDatabase, itemCollection),
		cache:      make(map[string]*list.Element),
		order:      list.New(),
		cacheTTL:   ItemCacheTTL,
		limit:      ItemCacheLimit,
		now:        time.Now,
	}
	repo.findOne = repo.Collection.FindOne
	return repo
}

// CacheItems stores items by their _id. A stored item moves to the back of
// the eviction order. Items whose _id is not a string are skipped.
func (r *ItemRepository) CacheItems(items []types.Document) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, item := range items {
		uuid, ok := item["_id"].(string)
		if !ok {
			continue
		}
		r.remove(uuid)
		r.cache[uuid] = r.order.PushBack(&cachedItem{uuid: uuid, item: item, cachedAt: now})
	}
	for len(r.cache) > r.limit {
		r.remove(r.order.Front().Value.(*cachedItem).uuid)
	}
}

// remove drops uuid from the cache. The caller holds mu.
func (r *ItemRepository) remove(uuid string) {
	if element, ok := r.cache[uuid]; ok {
		r.order.Remove(element)
		delete(r.cache, uuid)
	}
}

// CachedUUIDs returns the cached UUIDs from oldest to newest.
func (r *ItemRepository) CachedUUIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	uuids := make([]string, 0, len(r.cache))
	for element := r.order.Front(); element != nil; element = element.Next() {
		uuids = append(uuids, element.Value.(*cachedItem).uuid)
	}
	return uuids
}

// GetItem returns the item with this UUID from the cache, or from the
// database when the cached copy is missing or expired. It returns nil when
// no item has the UUID.
func (r *ItemRepository) GetItem(ctx context.Context, uuid string) (types.Document, error) {
	r.mu.Lock()
	if element, ok := r.cache[uuid]; ok {
		cached := element.Value.(*cachedItem)
		if r.now().Sub(cached.cachedAt) < r.cacheTTL {
			r.mu.Unlock()
			return cached.item, nil
		}
	}
	r.remove(uuid)
	r.mu.Unlock()

	item, err := r.findOne(ctx, bson.D{{Key: "_id", Value: uuid}})
	if err != nil {
		return nil, err
	}
	if len(item) > 0 {
		r.CacheItems([]types.Document{item})
	}
	return item, nil
}

// SearchSouls counts souls by captured rank, in the order MongoDB returned
// the ranks. Build the query with the items package's soul search query. It
// returns nil when no soul matches.
func (r *ItemRepository) SearchSouls(ctx context.Context, query any) ([]SoulRank, error) {
	cursor, err := r.Aggregate(ctx, SoulRankPipeline(query))
	if err != nil {
		return nil, err
	}
	defer closeCursor(cursor)
	if !cursor.Next(ctx) {
		return nil, cursor.Err()
	}
	return soulRanks(cursor.Current)
}

// soulRanks reads the counts from the pipeline's result document.
func soulRanks(raw bson.Raw) ([]SoulRank, error) {
	var doc bson.D
	if err := bson.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	ranks := make([]SoulRank, 0, len(doc))
	for _, field := range doc {
		var count int64
		switch value := field.Value.(type) {
		case int32:
			count = int64(value)
		case int64:
			count = value
		case float64:
			count = int64(value)
		default:
			return nil, fmt.Errorf("the soul count for %s is a %T", field.Key, field.Value)
		}
		ranks = append(ranks, SoulRank{Rank: field.Key, Count: count})
	}
	return ranks, nil
}
