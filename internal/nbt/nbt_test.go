package nbt

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// These tests port tests/test_nbt.py. The payloads are built with a small
// NBT writer, the way the Python tests build them with nbt.NBTFile.

type tagWriter struct{ bytes.Buffer }

func (w *tagWriter) name(text string) {
	_ = binary.Write(w, binary.BigEndian, uint16(len(text)))
	w.WriteString(text)
}

func (w *tagWriter) header(kind byte, name string) {
	w.WriteByte(kind)
	w.name(name)
}

func (w *tagWriter) int32(value int32) { _ = binary.Write(w, binary.BigEndian, value) }

func gzipBase64(t *testing.T, data []byte) string {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

// stringItem returns a root compound whose "i" list holds one compound
// with a single string field.
func stringItem(t *testing.T, key, value string) string {
	t.Helper()
	var w tagWriter
	w.header(tagCompound, "")
	w.header(tagList, "i")
	w.WriteByte(tagCompound)
	w.int32(1)
	w.header(tagString, key)
	w.name(value)
	w.WriteByte(tagEnd)
	w.WriteByte(tagEnd)
	return gzipBase64(t, w.Bytes())
}

func TestNonCompoundItemsHaveAClearError(t *testing.T) {
	var w tagWriter
	w.header(tagCompound, "")
	w.header(tagList, "i")
	w.WriteByte(tagInt)
	w.int32(1)
	w.int32(1)
	w.WriteByte(tagEnd)
	_, err := DecodeSingle(gzipBase64(t, w.Bytes()))
	if !errors.Is(err, ErrNotItemList) {
		t.Fatalf("error = %v, want %v", err, ErrNotItemList)
	}
}

func TestListOfEndTagsIsADecodeError(t *testing.T) {
	data := []byte("\x0a\x00\x00\x09\x00\x01i\x00\x00\x00\x00\x01\x00")
	_, err := DecodeSingle(gzipBase64(t, data))
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("error = %v, want %v", err, ErrMalformed)
	}
}

func TestInvalidBase64CharactersAreRejected(t *testing.T) {
	var w tagWriter
	w.header(tagCompound, "")
	w.header(tagList, "i")
	w.WriteByte(tagCompound)
	w.int32(0)
	w.WriteByte(tagEnd)
	encoded := gzipBase64(t, w.Bytes())
	_, err := DecodeSingle("!" + encoded)
	if !errors.Is(err, ErrBase64) || !strings.Contains(err.Error(), "base64") {
		t.Fatalf("error = %v, want %v", err, ErrBase64)
	}
}

func TestNonTextItemDataHasAClearError(t *testing.T) {
	for _, value := range []any{nil, map[string]any{}, 1} {
		if _, err := DecodeSingleAny(value); !errors.Is(err, ErrNotText) {
			t.Errorf("DecodeSingleAny(%#v) error = %v, want %v", value, err, ErrNotText)
		}
		if _, err := DecodeAny(value); !errors.Is(err, ErrNotText) {
			t.Errorf("DecodeAny(%#v) error = %v, want %v", value, err, ErrNotText)
		}
	}
}

func TestReadsModifiedUTF8Strings(t *testing.T) {
	got, err := decodeMUTF8([]byte("a\xc0\x80\xed\xa0\xbd\xed\xb8\x80"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "a\x00\U0001f600" {
		t.Fatalf("got %q", got)
	}
}

// The Python test of the writer has no Go counterpart, because the port only
// reads NBT. The read half of the long string test is kept.
func TestStringsOf32768BytesOrMoreDecode(t *testing.T) {
	value := strings.Repeat("a", 40000)
	payload := stringItem(t, "s", value)
	item, err := DecodeSingle(payload)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := item.String("s"); got != value {
		t.Fatalf("got %d bytes, want %d", len(got), len(value))
	}
}

func TestRoundTripItemAndPetInfo(t *testing.T) {
	item, err := DecodeSingle(stringItem(t, "petInfo", `{"type": "SHEEP"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := Compound{{Key: "petInfo", Value: Compound{{Key: "type", Value: "SHEEP"}}}}
	if !reflect.DeepEqual(item, want) {
		t.Fatalf("got %#v, want %#v", item, want)
	}
}

func TestDeeplyNestedPetInfoIsADecodeError(t *testing.T) {
	petInfo := strings.Repeat("[", 5000) + strings.Repeat("]", 5000)
	_, err := DecodeSingle(stringItem(t, "petInfo", petInfo))
	if !errors.Is(err, ErrTooDeep) {
		t.Fatalf("error = %v, want %v", err, ErrTooDeep)
	}
}

func TestPetInfoWithAHugeNumberStaysText(t *testing.T) {
	petInfo := `{"a":` + strings.Repeat("1", 5000) + "}"
	got, err := EnsureAllDecoded(Compound{{Key: "petInfo", Value: petInfo}})
	if err != nil {
		t.Fatal(err)
	}
	want := Compound{{Key: "petInfo", Value: petInfo}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}

func TestNestedListsDecode(t *testing.T) {
	input := Compound{{Key: "nested", Value: List{List{Compound{{Key: "petInfo", Value: `{"type":"SHEEP"}`}}}}}}
	got, err := EnsureAllDecoded(input)
	if err != nil {
		t.Fatal(err)
	}
	want := Compound{{Key: "nested", Value: List{List{Compound{{Key: "petInfo", Value: Compound{{Key: "type", Value: "SHEEP"}}}}}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestBadItemDataHasAClearError(t *testing.T) {
	if _, err := DecodeSingle("invalid"); !errors.As(err, new(*ItemDecodeError)) {
		t.Fatalf("error = %v, want an ItemDecodeError", err)
	}
}

func TestEmptyItemListHasAClearError(t *testing.T) {
	var w tagWriter
	w.header(tagCompound, "")
	w.header(tagList, "i")
	w.WriteByte(tagCompound)
	w.int32(0)
	w.WriteByte(tagEnd)
	items, err := Decode(gzipBase64(t, w.Bytes()))
	if err != nil || len(items) != 0 {
		t.Fatalf("Decode = %v, %v; want no items", items, err)
	}
	if _, err := DecodeSingle(gzipBase64(t, w.Bytes())); !errors.Is(err, ErrNoItems) {
		t.Fatalf("error = %v, want %v", err, ErrNoItems)
	}
}

func TestCorruptCompressedDataHasAClearError(t *testing.T) {
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	_, _ = zw.Write(bytes.Repeat([]byte("\x0a\x00\x00\x00"), 64))
	_ = zw.Close()
	data := out.Bytes()
	corrupt := append(bytes.Clone(data[:10]), make([]byte, len(data)-10)...)
	_, err := DecodeSingle(base64.StdEncoding.EncodeToString(corrupt))
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("error = %v, want %v", err, ErrMalformed)
	}
}

func TestByteArraysAreStoredAsBase64Text(t *testing.T) {
	got, err := EnsureAllDecoded(Compound{{Key: "data", Value: []byte("\x1f\x8b\x00")}})
	if err != nil {
		t.Fatal(err)
	}
	want := Compound{{Key: "data", Value: "H4sA"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

// TestBSONMatchesPyMongo checks that a decoded item is stored with the key
// order and integer widths PyMongo uses: int32 when the value fits,
// otherwise int64, and empty containers as empty documents and arrays.
func TestBSONMatchesPyMongo(t *testing.T) {
	item := Compound{
		{Key: "small", Value: 5},
		{Key: "big", Value: 1 << 40},
		{Key: "float", Value: 1.5},
		{Key: "ints", Value: []int{1, 1 << 33}},
		{Key: "empty", Value: Compound{}},
		{Key: "list", Value: List{}},
		{Key: "nested", Value: Compound{{Key: "z", Value: nil}, {Key: "a", Value: true}}},
	}
	data, err := bson.Marshal(bson.D{{Key: "item_data", Value: item}})
	if err != nil {
		t.Fatal(err)
	}
	doc := bson.Raw(data).Lookup("item_data").Document()
	checks := []struct {
		key  string
		kind bson.Type
	}{
		{"small", bson.TypeInt32},
		{"big", bson.TypeInt64},
		{"float", bson.TypeDouble},
		{"ints", bson.TypeArray},
		{"empty", bson.TypeEmbeddedDocument},
		{"list", bson.TypeArray},
		{"nested", bson.TypeEmbeddedDocument},
	}
	elements, err := doc.Elements()
	if err != nil {
		t.Fatal(err)
	}
	for i, check := range checks {
		if elements[i].Key() != check.key || elements[i].Value().Type != check.kind {
			t.Errorf("element %d = %s %v, want %s %v", i, elements[i].Key(), elements[i].Value().Type, check.key, check.kind)
		}
	}
	ints := doc.Lookup("ints").Array()
	values, _ := ints.Values()
	if values[0].Type != bson.TypeInt32 || values[1].Type != bson.TypeInt64 {
		t.Errorf("int array types = %v, %v", values[0].Type, values[1].Type)
	}
	nested, _ := doc.Lookup("nested").Document().Elements()
	if nested[0].Key() != "z" || nested[1].Key() != "a" {
		t.Errorf("nested key order = %s, %s", nested[0].Key(), nested[1].Key())
	}
}

func TestCompoundJSONKeepsKeyOrder(t *testing.T) {
	item := Compound{{Key: "b", Value: 1}, {Key: "a", Value: List{}}, {Key: "c", Value: Compound{}}}
	data, err := item.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"b":1,"a":[],"c":{}}` {
		t.Fatalf("got %s", data)
	}
}

func TestCompoundAccessors(t *testing.T) {
	item := Compound{
		{Key: "tag", Value: Compound{{Key: "display", Value: Compound{{Key: "color", Value: 1}}}}},
		{Key: "id", Value: "X"},
	}
	tag, ok := item.Child("tag")
	if !ok {
		t.Fatal("no tag")
	}
	display, _ := tag.Child("display")
	if color, ok := display.Int("color"); !ok || color != 1 {
		t.Fatalf("color = %v, %v", color, ok)
	}
	if _, ok := item.Child("id"); ok {
		t.Fatal("a string is not a compound")
	}
	if id, ok := item.String("id"); !ok || id != "X" {
		t.Fatalf("id = %v, %v", id, ok)
	}
	if _, ok := item.Int("missing"); ok {
		t.Fatal("missing key found")
	}
}
