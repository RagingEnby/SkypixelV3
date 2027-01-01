package mongostore

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// testRepository returns a repository on a closed port with a fake clock and
// a fake database read.
func testRepository(t *testing.T) (*ItemRepository, *time.Time, *[]any) {
	t.Helper()
	repo := newCountingClients(t, nil).ItemRepository(closedPortURI)
	now := time.Unix(1_700_000_000, 0)
	repo.now = func() time.Time { return now }
	var lookups []any
	repo.findOne = func(_ context.Context, filter any) (types.Document, error) {
		lookups = append(lookups, filter)
		return nil, nil
	}
	return repo, &now, &lookups
}

func TestItemRepositoryUsesTheItemDatabase(t *testing.T) {
	repo, _, _ := testRepository(t)
	if repo.DBName() != "SkyBlock" || repo.Name() != "itemdb" {
		t.Errorf("collection = %s.%s", repo.DBName(), repo.Name())
	}
	if repo.limit != 512 || repo.cacheTTL != 300*time.Second {
		t.Errorf("limit = %d, ttl = %v", repo.limit, repo.cacheTTL)
	}
}

// Python: test_item_cache_has_a_size_limit_and_expires.
func TestItemCacheHasASizeLimitAndExpires(t *testing.T) {
	repo, now, lookups := testRepository(t)
	repo.limit = 2
	repo.CacheItems([]types.Document{{"_id": "a"}, {"_id": "b"}, {"_id": "c"}})
	if got := repo.CachedUUIDs(); !reflect.DeepEqual(got, []string{"b", "c"}) {
		t.Errorf("cache = %v", got)
	}
	repo.findOne = func(_ context.Context, filter any) (types.Document, error) {
		*lookups = append(*lookups, filter)
		return types.Document{"_id": "b", "fresh": true}, nil
	}
	item, err := repo.GetItem(t.Context(), "b")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(item, types.Document{"_id": "b"}) || len(*lookups) != 0 {
		t.Errorf("item = %v, lookups = %v", item, *lookups)
	}
	*now = now.Add(repo.cacheTTL)
	fresh, err := repo.GetItem(t.Context(), "b")
	if err != nil {
		t.Fatal(err)
	}
	if fresh["fresh"] != true {
		t.Errorf("item = %v", fresh)
	}
	if want := []any{bson.D{{Key: "_id", Value: "b"}}}; !reflect.DeepEqual(*lookups, want) {
		t.Errorf("lookups = %v", *lookups)
	}
}

func TestRecachingAnItemMovesItToTheBack(t *testing.T) {
	repo, _, _ := testRepository(t)
	repo.limit = 2
	repo.CacheItems([]types.Document{{"_id": "a"}, {"_id": "b"}})
	repo.CacheItems([]types.Document{{"_id": "a", "v": 2}, {"_id": "c"}, {"_id": 5}})
	if got := repo.CachedUUIDs(); !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Errorf("cache = %v", got)
	}
}

func TestMissingItemIsNotCached(t *testing.T) {
	repo, _, lookups := testRepository(t)
	for range 2 {
		item, err := repo.GetItem(t.Context(), "missing")
		if item != nil || err != nil {
			t.Errorf("GetItem = %v, %v", item, err)
		}
	}
	if len(*lookups) != 2 || len(repo.CachedUUIDs()) != 0 {
		t.Errorf("lookups = %d, cache = %v", len(*lookups), repo.CachedUUIDs())
	}
}

func TestItemLookupErrorReachesTheCaller(t *testing.T) {
	repo, _, _ := testRepository(t)
	failure := errors.New("server selection timeout")
	repo.findOne = func(context.Context, any) (types.Document, error) { return nil, failure }
	if _, err := repo.GetItem(t.Context(), "a"); !errors.Is(err, failure) {
		t.Errorf("err = %v", err)
	}
}

// Python: test_soul_pipeline_keeps_the_query_and_rank_grouping.
func TestSoulPipelineKeepsTheQueryAndRankGrouping(t *testing.T) {
	query := bson.D{{Key: "itemId", Value: "CAKE_SOUL"}}
	pipeline := SoulRankPipeline(query)
	if want := (bson.D{{Key: "$match", Value: query}}); !reflect.DeepEqual(pipeline[0], want) {
		t.Errorf("pipeline[0] = %v", pipeline[0])
	}
	want := bson.D{{Key: "$group", Value: bson.D{
		{Key: "_id", Value: "$captured_rank"},
		{Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}},
	}}}
	if !reflect.DeepEqual(pipeline[3], want) {
		t.Errorf("pipeline[3] = %v", pipeline[3])
	}
}

// pythonSoulPipeline is json.dumps(soul_rank_pipeline({"itemId": "CAKE_SOUL"}),
// separators=(",", ":"), ensure_ascii=False) from the Python bot.
const pythonSoulPipeline string = `[{"$match":{"itemId":"CAKE_SOUL"}},{"$addFields":{"cleaned_player_name":{"$let":` +
	`{"vars":{"parts":{"$split":["$extraAttributes.captured_player","§"]}},"in":{"$reduce":{"input":{"$slice":` +
	`["$$parts",1,{"$size":"$$parts"}]},"initialValue":{"$arrayElemAt":["$$parts",0]},"in":{"$concat":["$$value",` +
	`{"$substrCP":["$$this",1,{"$subtract":[{"$strLenCP":"$$this"},1]}]}]}}}}}}},{"$addFields":{"captured_rank":` +
	`{"$let":{"vars":{"words":{"$split":["$cleaned_player_name"," "]}},"in":{"$cond":{"if":{"$gte":[{"$size":` +
	`"$$words"},2]},"then":{"$arrayElemAt":["$$words",0]},"else":"NON"}}}}}},{"$group":{"_id":"$captured_rank",` +
	`"count":{"$sum":1}}},{"$group":{"_id":null,"ranks":{"$push":{"k":"$_id","v":"$count"}}}},{"$replaceRoot":` +
	`{"newRoot":{"$arrayToObject":"$ranks"}}}]`

func TestSoulPipelineMatchesPython(t *testing.T) {
	encoded, err := bson.MarshalExtJSON(
		bson.D{{Key: "p", Value: SoulRankPipeline(bson.D{{Key: "itemId", Value: "CAKE_SOUL"}})}}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"p":` + pythonSoulPipeline + `}`; string(encoded) != want {
		t.Errorf("pipeline =\n%s\nwant\n%s", encoded, want)
	}
}

func TestSoulRanksKeepTheResultOrder(t *testing.T) {
	raw, err := bson.Marshal(bson.D{
		{Key: "[MVP+]", Value: int32(3)}, {Key: "NON", Value: int64(5)}, {Key: "[VIP]", Value: 1.0},
	})
	if err != nil {
		t.Fatal(err)
	}
	ranks, err := soulRanks(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []SoulRank{{"[MVP+]", 3}, {"NON", 5}, {"[VIP]", 1}}
	if !reflect.DeepEqual(ranks, want) {
		t.Errorf("ranks = %v", ranks)
	}
	raw, _ = bson.Marshal(bson.D{{Key: "NON", Value: "x"}})
	if _, err := soulRanks(raw); err == nil {
		t.Error("a count that is not a number was accepted")
	}
}
