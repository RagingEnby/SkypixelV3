package ranktracker

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// decodeListsSlow is the encoding/json path of fetchLists, which decides
// every body parsePlainLists does not take.
func decodeListsSlow(body []byte) (*Lists, bool) {
	wire, err := decodeObject[[]*wirePlayer](body)
	if err != nil || wire.Len() == 0 {
		return nil, false
	}
	lists := store.NewMap[[]Player](wire.Len())
	for rank, players := range wire.All() {
		converted, ok := toPlayers(players)
		if !ok {
			return nil, false
		}
		lists.Set(rank, converted)
	}
	return lists, true
}

// checkPlainLists fails when parsePlainLists takes a body and returns
// something other than what encoding/json returns for it.
func checkPlainLists(t *testing.T, body []byte) bool {
	t.Helper()
	fast, ok := parsePlainLists(body)
	if !ok {
		return false
	}
	slow, slowOK := decodeListsSlow(body)
	if !slowOK {
		t.Fatalf("parsePlainLists took %q, which encoding/json rejects", body)
	}
	if !reflect.DeepEqual(fast.Keys(), slow.Keys()) {
		t.Fatalf("ranks of %q = %v, want %v", body, fast.Keys(), slow.Keys())
	}
	for rank, players := range slow.All() {
		got, _ := fast.Get(rank)
		if !reflect.DeepEqual(got, players) {
			t.Fatalf("players of %q in %q = %v, want %v", rank, body, got, players)
		}
	}
	return true
}

// TestPlainListsMatchEncodingJSON checks the fast path against the
// encoding/json path on the bench fixture and on bodies it must leave to
// encoding/json.
func TestPlainListsMatchEncodingJSON(t *testing.T) {
	_, fixture := benchFixture(t)
	var indented map[string]json.RawMessage
	if err := json.Unmarshal([]byte(fixture), &indented); err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(indented, " ", "\t")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		body string
		fast bool
	}{
		{fixture, true},
		{string(pretty) + "\r\n", true},
		{`{"youtube":[]}`, true},
		{`{"youtube":[{"name":"N","id":"a"}],"staff":[{"id":"b","name":"é ☃"}]}`, true},
		{`{}`, false},
		{`[]`, false},
		{`{"youtube":null}`, false},
		{`{"youtube":[null]}`, false},
		{`{"youtube":[{"id":"a"}]}`, false},
		{`{"youtube":[{"id":"a","name":null}]}`, false},
		{`{"youtube":[{"id":"a","name":1}]}`, false},
		{`{"youtube":[{"id":"a","name":"N","extra":"x"}]}`, false},
		{`{"youtube":[{"id":"a","id":"b","name":"N"}]}`, false},
		{`{"youtube":[],"youtube":[{"id":"a","name":"N"}]}`, false},
		{"{\"youtube\":[{\"id\":\"a\",\"name\":\"N\\u00e9\"}]}", false},
		{`{"you\"tube":[]}`, false},
		{"{\"youtube\":[{\"id\":\"a\",\"name\":\"\xff\"}]}", false},
		{"{\"youtube\":[{\"id\":\"a\",\"name\":\"\t\"}]}", false},
		{`{"youtube":[]} x`, false},
		{`{"youtube":[],}`, false},
		{`{"youtube":[{"id":"a","name":"N"},]}`, false},
		{`{"youtube":[`, false},
	}
	for _, tc := range cases {
		if got := checkPlainLists(t, []byte(tc.body)); got != tc.fast {
			t.Errorf("parsePlainLists(%.60q) took it = %v, want %v", tc.body, got, tc.fast)
		}
	}
}

// FuzzPlainLists checks that every body the fast path takes decodes the
// same way through encoding/json.
func FuzzPlainLists(f *testing.F) {
	f.Add([]byte(`{"youtube":[{"id":"a","name":"N"}],"staff":[]}`))
	f.Add([]byte(` { "a" : [ { "name" : "x" , "id" : "y" } ] } `))
	f.Add([]byte(`{"a":[{"id":"a\"","name":"N"}]}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		checkPlainLists(t, body)
	})
}

// BenchmarkDecodeLists times decoding the bench fixture's rank lists body
// without the HTTP round trip, through the fast path and through
// encoding/json.
func BenchmarkDecodeLists(b *testing.B) {
	_, fixture := benchFixture(b)
	body := []byte(fixture)
	b.Run("plain", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := parsePlainLists(body); !ok {
				b.Fatal("the fixture did not take the fast path")
			}
		}
	})
	b.Run("encoding_json", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := decodeListsSlow(body); !ok {
				b.Fatal("the fixture did not decode")
			}
		}
	})
}
