package mongostore

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// SeymourPiece identifies a distinct physical item, independent of auction listings.
type SeymourPiece struct {
	UUID   string `bson:"_id"`
	ItemID string `bson:"itemId"`
}

// SeymourDuplicates looks across all four slots. Missing identity must never
// cause the current piece to be reported as its own duplicate.
func (r *ItemRepository) SeymourDuplicates(ctx context.Context, itemUUID, code string) ([]SeymourPiece, error) {
	self, err := uuid.Parse(itemUUID)
	if err != nil || self == uuid.Nil {
		return nil, fmt.Errorf("invalid Seymour item UUID")
	}
	if _, err := hex.DecodeString(code); err != nil || len(code) != 6 {
		return nil, fmt.Errorf("invalid Seymour colour")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	collection, err := r.Collection.Collection()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(constants.SeymourIDs))
	for id := range constants.SeymourIDs {
		ids = append(ids, id)
	}
	// Keep colour as the selective wildcard index lookup. A second indexed
	// predicate on itemId makes the planner consider scanning whole item types.
	filter := bson.M{"colour": strings.ToUpper(code), "$expr": bson.M{"$in": bson.A{"$itemId", ids}}}
	cursor, err := collection.Find(ctx, filter, options.Find().SetProjection(bson.M{"itemId": 1}))
	if err != nil {
		return nil, err
	}
	defer closeCursor(cursor)
	var pieces []SeymourPiece
	if err := cursor.All(ctx, &pieces); err != nil {
		return nil, err
	}
	return otherSeymourPieces(self, pieces), nil
}

func otherSeymourPieces(self uuid.UUID, pieces []SeymourPiece) []SeymourPiece {
	seen := map[uuid.UUID]bool{self: true}
	var other []SeymourPiece
	for _, piece := range pieces {
		id, err := uuid.Parse(piece.UUID)
		if err != nil || id == uuid.Nil || seen[id] {
			continue
		}
		if _, ok := constants.SeymourIDs[piece.ItemID]; !ok {
			continue
		}
		seen[id] = true
		other = append(other, piece)
	}
	return other
}
