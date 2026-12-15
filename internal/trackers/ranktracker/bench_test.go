package ranktracker

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	benchPlayers = 5000
	benchNew     = 50
)

// benchRanks are the special ranks the fixture spreads its players over.
func benchRanks() []string {
	return []string{"youtube", "staff", "pig_plus_plus_plus", "innit", "events", "mojang", "mcp"}
}

// benchFixture builds the poll that testdata/bench_poll.py times in Python:
// 5000 saved players spread over the special ranks, and rank lists with 50
// rank changes, 50 name changes, 50 removals, and 50 new players.
func benchFixture(tb testing.TB) (*store.Map[PlayerRank], string) {
	tb.Helper()
	ranks := benchRanks()
	uuid := func(i int) string { return fmt.Sprintf("%032x", i) }
	before := store.NewMap[PlayerRank](benchPlayers)
	lists := store.NewMap[[]Player](len(ranks))
	for _, rank := range ranks {
		lists.Set(rank, nil)
	}
	add := func(rank string, player Player) {
		players, _ := lists.Get(rank)
		lists.Set(rank, append(players, player))
	}
	for i := range benchPlayers {
		rank := ranks[i%len(ranks)]
		name := fmt.Sprintf("Player%d", i)
		before.Set(uuid(i), PlayerRank{Rank: rank, Name: name})
		switch i % 100 {
		case 1:
			add(ranks[(i+1)%len(ranks)], Player{ID: uuid(i), Name: name})
		case 2:
			add(rank, Player{ID: uuid(i), Name: fmt.Sprintf("Renamed%d", i)})
		case 3:
			// Left out of the lists, so the poll removes the player.
		default:
			add(rank, Player{ID: uuid(i), Name: name})
		}
	}
	for i := benchPlayers; i < benchPlayers+benchNew; i++ {
		add(ranks[i%len(ranks)], Player{ID: uuid(i), Name: fmt.Sprintf("Player%d", i)})
	}
	body, err := json.Marshal(lists)
	if err != nil {
		tb.Fatal(err)
	}
	return before, string(body)
}

func benchSubs() *subscriptions.Subscriptions {
	return rankSubs(
		section("youtube", channel(1, "<@&11>"), channel(2, "")),
		section("staff", channel(2, "<@&22>"), channel(3, "<@&33>")),
		section("mojang", channel(4, "")),
		section("special", channel(5, "<@&55>"), channel(1, "<@&99>")),
	)
}

// BenchmarkPoll times one poll over the fixture: fetching and decoding the
// lists over loopback HTTP, diffing them against the saved ranks, building
// the alerts, and saving the state with its alerts.
func BenchmarkPoll(b *testing.B) {
	before, lists := benchFixture(b)
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		e := newEnv(b, envOptions{subs: benchSubs()})
		e.api.json(listsPath, lists)
		e.tracker.data.ResetLocal(before.Clone())
		b.StartTimer()
		if _, err := e.tracker.Poll(ctx); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if i == 0 {
			alerts := queued(b, e.db)
			b.Logf("%d alerts queued, %d players saved", len(alerts), e.tracker.Data().Len())
		}
	}
}

// BenchmarkPlayerRanks times the fetch and decode part of a poll.
func BenchmarkPlayerRanks(b *testing.B) {
	_, lists := benchFixture(b)
	e := newEnv(b, envOptions{subs: benchSubs()})
	e.api.json(listsPath, lists)
	ctx := context.Background()
	for b.Loop() {
		e.ranks.Invalidate()
		if _, err := e.ranks.PlayerRanks(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
