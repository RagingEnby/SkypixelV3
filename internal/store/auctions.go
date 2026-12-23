package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// auctionSchema creates the tables that keep the Current Bid field of posted
// auction alerts up to date. The Python bot does not have them and ignores
// them, so they are not part of Schema and do not change SchemaVersion.
//
// auction_bids holds the highest known bid of each auction that has an
// alert. auction_messages holds each posted message and the bid it shows. A
// message needs an edit while its bid is behind the auction's, so a bid seen
// before the message is posted, or while Discord is down, is not lost.
const auctionSchema string = `
CREATE TABLE IF NOT EXISTS auction_bids (
    auction_id TEXT PRIMARY KEY,
    bid INTEGER NOT NULL,
    bidder TEXT NOT NULL DEFAULT '',
    bid_at INTEGER NOT NULL DEFAULT 0,
    ends_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS auction_messages (
    message_id INTEGER PRIMARY KEY,
    channel_id INTEGER NOT NULL,
    auction_id TEXT NOT NULL,
    shown INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_try REAL NOT NULL DEFAULT 0,
    embeds TEXT NOT NULL
);
`

// AuctionBid is the highest bid of one auction. The JSON form is saved in
// the outbox payload.
type AuctionBid struct {
	AuctionID string `json:"id"`
	// Bid is 0 when nobody has bid.
	Bid int64 `json:"bid"`
	// Bidder is the UUID of the player who made the bid. Empty means unknown.
	Bidder string `json:"bidder,omitempty"`
	// BidAt is the time of the bid in milliseconds. 0 means unknown.
	BidAt int64 `json:"bid_at,omitempty"`
	// EndsAt is the end time in milliseconds. A late bid moves it. 0 means
	// unknown.
	EndsAt int64 `json:"ends_at"`
}

// AuctionMessage is a posted auction alert.
type AuctionMessage struct {
	MessageID int64
	// ChannelID is the channel or thread that holds the message.
	ChannelID int64
	AuctionID string
	// Shown is the bid that the message shows.
	Shown  int64
	Embeds []json.RawMessage
}

// BidEdit is a posted message that shows an older bid.
type BidEdit struct {
	MessageID int64
	ChannelID int64
	Shown     int64
	Bid       int64
	Bidder    string
	BidAt     int64
	Attempts  int
	// Embeds is the message's embed list as JSON.
	Embeds []byte
}

func createAuctionTables(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, auctionSchema); err != nil {
		return fmt.Errorf("create the auction tables: %w", err)
	}
	return nil
}

// followAuction starts following an auction in the transaction that saves
// its alert.
func followAuction(ctx context.Context, tx *sql.Tx, auction AuctionBid) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO auction_bids (auction_id, bid, bidder, bid_at, ends_at) VALUES (?, ?, ?, ?, ?) "+
			"ON CONFLICT (auction_id) DO UPDATE SET bid = max(bid, excluded.bid), "+
			"bidder = iif(bid < excluded.bid, excluded.bidder, bidder), bid_at = iif(bid < excluded.bid, excluded.bid_at, bid_at), "+
			"ends_at = max(ends_at, excluded.ends_at)",
		auction.AuctionID, auction.Bid, auction.Bidder, auction.BidAt, auction.EndsAt)
	if err != nil {
		return fmt.Errorf("follow auction %s: %w", auction.AuctionID, err)
	}
	return nil
}

// BidsSaved receives a value when a posted message may show an old bid. It
// holds at most one value, like AlertsSaved.
func (db *DB) BidsSaved() <-chan struct{} { return db.bids }

func (db *DB) notifyBids() {
	select {
	case db.bids <- struct{}{}:
	default:
	}
}

// FollowedAuctions returns the IDs of the followed auctions that end at or
// after the given time in milliseconds.
func (db *DB) FollowedAuctions(ctx context.Context, endsAfter int64) (map[string]struct{}, error) {
	rows, err := db.sql.QueryContext(ctx, "SELECT auction_id FROM auction_bids WHERE ends_at >= ?", endsAfter)
	if err != nil {
		return nil, fmt.Errorf("read the followed auctions: %w", err)
	}
	defer rows.Close()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read the followed auctions: %w", err)
		}
		ids[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the followed auctions: %w", err)
	}
	return ids, nil
}

// SaveBids raises the bids and end times of followed auctions. Auctions that
// are not followed are ignored, and a bid never goes down, so saving an old
// snapshot again changes nothing.
func (db *DB) SaveBids(ctx context.Context, bids []AuctionBid) error {
	if len(bids) == 0 {
		return nil
	}
	var changed int64
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, bid := range bids {
			result, err := tx.ExecContext(ctx,
				"UPDATE auction_bids SET bid = max(bid, ?1), ends_at = max(ends_at, ?2), "+
					"bidder = iif(bid < ?1, ?4, bidder), bid_at = iif(bid < ?1, ?5, bid_at) "+
					"WHERE auction_id = ?3 AND (bid < ?1 OR ends_at < ?2)",
				bid.Bid, bid.EndsAt, bid.AuctionID, bid.Bidder, bid.BidAt)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			changed += count
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save auction bids: %w", err)
	}
	if changed > 0 {
		db.notifyBids()
	}
	return nil
}

// MarkAuctionSent records that Discord accepted an auction alert, and the
// message it became, in one transaction.
func (db *DB) MarkAuctionSent(ctx context.Context, id int64, now float64, message AuctionMessage) error {
	embeds, err := json.Marshal(message.Embeds)
	if err != nil {
		return fmt.Errorf("encode the embeds of message %d: %w", message.MessageID, err)
	}
	err = db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := db.runHook(PointUpdate, ""); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE outbox SET sent_at = ? WHERE id = ?", now, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO auction_messages (message_id, channel_id, auction_id, shown, embeds) VALUES (?, ?, ?, ?, ?)",
			message.MessageID, message.ChannelID, message.AuctionID, message.Shown, string(embeds))
		return err
	})
	if err != nil {
		return err
	}
	// The auction may have a newer bid than the alert was built with.
	db.notifyBids()
	return nil
}

// DueBidEdits returns the messages that show an old bid and whose next try
// is at or before now, oldest message first.
func (db *DB) DueBidEdits(ctx context.Context, now float64) ([]BidEdit, error) {
	rows, err := db.sql.QueryContext(ctx,
		"SELECT m.message_id, m.channel_id, m.shown, b.bid, b.bidder, b.bid_at, m.attempts, m.embeds "+
			"FROM auction_messages m JOIN auction_bids b ON b.auction_id = m.auction_id "+
			"WHERE m.shown < b.bid AND m.next_try <= ? ORDER BY m.message_id", now)
	if err != nil {
		return nil, fmt.Errorf("read due bid edits: %w", err)
	}
	defer rows.Close()
	var edits []BidEdit
	for rows.Next() {
		var edit BidEdit
		if err := rows.Scan(&edit.MessageID, &edit.ChannelID, &edit.Shown, &edit.Bid, &edit.Bidder, &edit.BidAt, &edit.Attempts, &edit.Embeds); err != nil {
			return nil, fmt.Errorf("read due bid edits: %w", err)
		}
		edits = append(edits, edit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read due bid edits: %w", err)
	}
	return edits, nil
}

// MarkBidShown records the bid that a message now shows.
func (db *DB) MarkBidShown(ctx context.Context, messageID, bid int64) error {
	return db.update(ctx, "UPDATE auction_messages SET shown = ?, attempts = 0, next_try = 0 WHERE message_id = ?", bid, messageID)
}

// MarkBidEditFailed records a failed edit and when to try again.
func (db *DB) MarkBidEditFailed(ctx context.Context, messageID int64, attempts int, nextTry float64) error {
	return db.update(ctx, "UPDATE auction_messages SET attempts = ?, next_try = ? WHERE message_id = ?", attempts, nextTry, messageID)
}

// DeleteAuctionMessage stops editing a message.
func (db *DB) DeleteAuctionMessage(ctx context.Context, messageID int64) error {
	return db.update(ctx, "DELETE FROM auction_messages WHERE message_id = ?", messageID)
}

// PruneAuctions forgets the auctions that ended before the given time in
// milliseconds, and their messages. An auction with a message that still
// shows an old bid is kept until it ended before behindBefore. Nothing is
// forgotten while an alert waits to be sent, because its message may need a
// bid that is already saved.
func (db *DB) PruneAuctions(ctx context.Context, before, behindBefore int64) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM auction_bids WHERE ends_at < ? "+
				"AND (ends_at < ? OR auction_id NOT IN (SELECT m.auction_id FROM auction_messages m "+
				"JOIN auction_bids b ON b.auction_id = m.auction_id WHERE m.shown < b.bid)) "+
				"AND NOT EXISTS (SELECT 1 FROM outbox WHERE sent_at IS NULL AND dead = 0)",
			before, behindBefore); err != nil {
			return fmt.Errorf("forget ended auctions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM auction_messages WHERE auction_id NOT IN (SELECT auction_id FROM auction_bids)"); err != nil {
			return fmt.Errorf("forget the messages of ended auctions: %w", err)
		}
		return nil
	})
}
