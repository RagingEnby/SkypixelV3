package mongostore

import (
	"github.com/google/uuid"
	"slices"
	"testing"
)

func TestOtherSeymourPieces(t *testing.T) {
	self := uuid.MustParse("b2104c10-3fd1-4ba4-9f5f-dcfe6026104c")
	same := SeymourPiece{"f554fa61-ef71-4817-964e-fbcf47e3dd7a", "VELVET_TOP_HAT"}
	cross := SeymourPiece{"099f59c0-67db-46b7-b1bc-4fa0bc2f3cfc", "SATIN_TROUSERS"}
	got := otherSeymourPieces(self, []SeymourPiece{
		{self.String(), "VELVET_TOP_HAT"}, {"B2104C103FD14BA49F5FDCFE6026104C", "VELVET_TOP_HAT"},
		{"", "OXFORD_SHOES"}, {uuid.NewString(), "OTHER"}, same, cross, cross,
	})
	if !slices.Equal(got, []SeymourPiece{same, cross}) {
		t.Fatalf("other pieces = %v", got)
	}
}

func TestSeymourRejectsMissingIdentityOrBadHex(t *testing.T) {
	for _, input := range [][2]string{{"", "123456"}, {uuid.Nil.String(), "123456"}, {uuid.NewString(), "ZZZZZZ"}, {uuid.NewString(), "1234"}} {
		if _, err := (&ItemRepository{}).SeymourDuplicates(t.Context(), input[0], input[1]); err == nil {
			t.Errorf("accepted %v", input)
		}
	}
}
