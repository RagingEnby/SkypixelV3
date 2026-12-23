package mongostore

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestOtherSeymourPieces(t *testing.T) {
	self := uuid.MustParse("b2104c10-3fd1-4ba4-9f5f-dcfe6026104c")
	same := SeymourPiece{UUID: "f554fa61-ef71-4817-964e-fbcf47e3dd7a", ItemID: "VELVET_TOP_HAT"}
	cross := SeymourPiece{UUID: "099f59c0-67db-46b7-b1bc-4fa0bc2f3cfc", ItemID: "SATIN_TROUSERS"}
	got := otherSeymourPieces(self, []SeymourPiece{
		{UUID: self.String(), ItemID: "VELVET_TOP_HAT"}, {UUID: "B2104C103FD14BA49F5FDCFE6026104C", ItemID: "VELVET_TOP_HAT"},
		{UUID: "", ItemID: "OXFORD_SHOES"}, {UUID: uuid.NewString(), ItemID: "OTHER"}, same, cross, cross,
	})
	if !slices.Equal(got, []SeymourPiece{same, cross}) {
		t.Fatalf("other pieces = %v", got)
	}
}

func TestReadSeymourPiece(t *testing.T) {
	for _, tc := range []struct {
		doc  bson.M
		want SeymourPiece
	}{
		{
			bson.M{"_id": "id", "itemId": "OXFORD_SHOES", "currentOwner": bson.M{"playerUuid": "owner"}, "start": int64(1690306063200), "lastChecked": int64(1690332931800)},
			SeymourPiece{UUID: "id", ItemID: "OXFORD_SHOES", OwnerUUID: "owner", Since: 1690306063200, LastSeen: 1690332931800},
		},
		{
			bson.M{"_id": "id", "itemId": "OXFORD_SHOES", "currentOwner": "owner", "start": bson.M{}},
			SeymourPiece{UUID: "id", ItemID: "OXFORD_SHOES"},
		},
	} {
		raw, err := bson.Marshal(tc.doc)
		if err != nil {
			t.Fatal(err)
		}
		if got := readSeymourPiece(raw); got != tc.want {
			t.Errorf("got %+v, want %+v", got, tc.want)
		}
	}
}

func TestSeymourRejectsMissingIdentityOrBadHex(t *testing.T) {
	for _, input := range [][2]string{{"", "123456"}, {uuid.Nil.String(), "123456"}, {uuid.NewString(), "ZZZZZZ"}, {uuid.NewString(), "1234"}} {
		if _, err := (&ItemRepository{}).SeymourDuplicates(t.Context(), input[0], input[1]); err == nil {
			t.Errorf("accepted %v", input)
		}
	}
}
