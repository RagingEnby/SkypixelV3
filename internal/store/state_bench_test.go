package store

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// benchRank has the shape of a rank tracker value. The rank tracker's own
// type lives in a package that imports this one.
type benchRank struct {
	Rank string `json:"rank"`
	Name string `json:"name"`
}

const benchRankPlayers int = 5000

// benchRankState builds a ranks row of benchRankPlayers players, the same
// data docs/go-rewrite/swarm/bench/bench_state.py saves in Python.
func benchRankState() *Map[benchRank] {
	ranks := []string{"youtube", "staff", "pig_plus_plus_plus", "innit", "events", "mojang", "mcp"}
	data := NewMap[benchRank](benchRankPlayers)
	for i := range benchRankPlayers {
		data.Set(fmt.Sprintf("%032x", i), benchRank{Rank: ranks[i%len(ranks)], Name: fmt.Sprintf("Player%d", i)})
	}
	return data
}

// benchRawState is benchRankState with json.RawMessage values, the value
// type of trackers that keep free-form JSON.
func benchRawState(tb testing.TB) *Map[json.RawMessage] {
	tb.Helper()
	data := NewMap[json.RawMessage](benchRankPlayers)
	for key, value := range benchRankState().All() {
		raw, err := json.Marshal(value)
		if err != nil {
			tb.Fatal(err)
		}
		data.Set(key, raw)
	}
	return data
}

// benchAlerts returns n alerts with one small embed each, about what a busy
// rank poll queues.
func benchAlerts(n int) []Alert {
	alerts := make([]Alert, n)
	for i := range alerts {
		alerts[i] = Alert{ChannelID: int64(1000 + i%4), Embeds: []*discordgo.MessageEmbed{{
			Title:       "Rank Change",
			Description: fmt.Sprintf("`Player%d` went from `youtube` to `staff`", i),
			Color:       0x55ff55,
			Footer:      &discordgo.MessageEmbedFooter{Text: "SkypixelV3"},
		}}}
	}
	return alerts
}

// BenchmarkEncodePythonJSON times encoding the ranks row as the state table
// stores it.
func BenchmarkEncodePythonJSON(b *testing.B) {
	b.Run("ranks", func(b *testing.B) {
		data := benchRankState()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := EncodePythonJSON(data, 0); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("raw", func(b *testing.B) {
		data := benchRawState(b)
		b.ReportAllocs()
		for b.Loop() {
			if _, err := EncodePythonJSON(data, 0); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkStateReplace times saving the ranks row through State.Replace:
// encoding it and writing it to SQLite in one transaction, with and without
// alerts.
func BenchmarkStateReplace(b *testing.B) {
	ctx := context.Background()
	for _, alertCount := range []int{0, 200} {
		b.Run(fmt.Sprintf("ranks/alerts=%d", alertCount), func(b *testing.B) {
			db, err := Open(ctx, filepath.Join(b.TempDir(), "skypixel.db"), "", slog.New(slog.DiscardHandler))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = db.Close() })
			state, err := NewState[benchRank](ctx, db, "ranks")
			if err != nil {
				b.Fatal(err)
			}
			data := benchRankState()
			alerts := benchAlerts(alertCount)
			b.ReportAllocs()
			for b.Loop() {
				if err := state.Replace(ctx, data, alerts); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
