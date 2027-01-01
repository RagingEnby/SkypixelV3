package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// esc returns the JSON escape for a UTF-16 code unit given in hex. The tests
// build escapes with it so the source holds no literal backslash-u text.
func esc(hex string) string { return `\` + "u" + hex }

func quote(text string) string { return `"` + text + `"` }

// Each want is Python's json.dumps of the same value.
func TestEncodePythonJSONMatchesPythonStrings(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{"ampersand", "SB MINING & WOLF SLAYER", `"SB MINING & WOLF SLAYER"`},
		{"html", "<b>&</b>", `"<b>&</b>"`},
		{"latin", "\xc3\xa9 \xc3\xbc", quote(esc("00e9") + " " + esc("00fc"))},
		{"astral", "\xf0\x9f\x98\x80", quote(esc("d83d") + esc("de00"))},
		{"delete", "\x7f", quote(esc("007f"))},
		{"slash", "a/b", `"a/b"`},
		{"line separators", "\xe2\x80\xa8\xe2\x80\xa9", quote(esc("2028") + esc("2029"))},
		{"control", "\x00\x01\x1f", quote(esc("0000") + esc("0001") + esc("001f"))},
		{"short escapes", "tab\there\nline\r\b\f", `"tab\there\nline\r\b\f"`},
		{"quote and backslash", "quote\" back\\", `"quote\" back\\"`},
		// Values saved as raw JSON keep the escapes of whoever wrote them.
		// Python decoded and re-encoded them, so the output is the same.
		{"raw html escapes", json.RawMessage(quote("SB MINING " + esc("0026") + " WOLF SLAYER " + esc("003c") + "b" + esc("003e"))), `"SB MINING & WOLF SLAYER <b>"`},
		{"raw upper hex", json.RawMessage(quote(esc("00E9"))), quote(esc("00e9"))},
		{"raw escaped slash", json.RawMessage(`"a\/b"`), `"a/b"`},
		{"raw printable escape", json.RawMessage(quote(esc("0041"))), `"A"`},
		{"raw escaped backslash before u", json.RawMessage(quote(`\\` + "u0026")), quote(`\\` + "u0026")},
		{"raw utf-8", json.RawMessage("\"\xc3\xa9\""), quote(esc("00e9"))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := EncodePythonJSON(test.value, 0)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.want {
				t.Errorf("EncodePythonJSON() = %s, want %s", got, test.want)
			}
		})
	}
}

// A tracker encodes its value with json.Marshal, which escapes &, < and >,
// and saves it as a raw value. Python wrote the characters as they are.
// Found by the storage compatibility check: the live MOTD holds
// "SB MINING & WOLF SLAYER".
func TestSavedStateWritesHTMLCharactersLikePython(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	state := newState[json.RawMessage](t, db, "motd")
	encoded, err := json.Marshal([]string{"SB MINING & WOLF SLAYER", "<new>"})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Replace(ctx, mapOf[json.RawMessage]("motd", json.RawMessage(encoded)), nil); err != nil {
		t.Fatal(err)
	}
	document, _, err := db.LoadState(ctx, "motd")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"motd":["SB MINING & WOLF SLAYER","<new>"]}`; string(document) != want {
		t.Fatalf("saved %s, want %s", document, want)
	}
}

// Python's json.loads reads NaN, Infinity and -Infinity, and json.dumps
// writes them back. A saved state with one must not stop a tracker.
func TestStateKeepsPythonNonFiniteNumbers(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	python := `{"a": NaN, "b": [Infinity, -Infinity, "NaN", "Infinity"], "c": {"d": -Infinity}, "e": 1}`
	if _, err := db.sql.ExecContext(ctx, "INSERT INTO state (tracker, json) VALUES (?, ?)", "alpha", python); err != nil {
		t.Fatal(err)
	}
	state := newState[json.RawMessage](t, db, "alpha")
	want := map[string]string{
		"a": "NaN",
		"b": `[Infinity, -Infinity, "NaN", "Infinity"]`,
		"c": `{"d": -Infinity}`,
		"e": "1",
	}
	for key, value := range want {
		if got, _ := state.Get(key); string(got) != value {
			t.Errorf("state[%s] = %s, want %s", key, got, value)
		}
	}
	if err := state.Replace(ctx, state.Data().Clone(), nil); err != nil {
		t.Fatal(err)
	}
	document, _, err := db.LoadState(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":NaN,"b":[Infinity,-Infinity,"NaN","Infinity"],"c":{"d":-Infinity},"e":1}`; string(document) != want {
		t.Fatalf("saved %s, want %s", document, want)
	}
	newState[json.RawMessage](t, db, "alpha")
}

func TestNonFiniteNumbersInATypedValueFail(t *testing.T) {
	var data Map[float64]
	if err := data.UnmarshalJSON([]byte(`{"a": NaN}`)); err == nil {
		t.Fatal("a NaN decoded into a float64")
	}
}

func TestReadJSONAcceptsNonFiniteNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"a": Infinity, "b": "NaN"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := ReadJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := data.Get("a"); string(got) != "Infinity" {
		t.Errorf("a = %s, want Infinity", got)
	}
	if got, _ := data.Get("b"); string(got) != `"NaN"` {
		t.Errorf("b = %s, want \"NaN\"", got)
	}
	if err := os.WriteFile(path, []byte(`{"a": Nan}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJSON(path); err == nil {
		t.Error("ReadJSON accepted Nan, which json.loads rejects")
	}
}

// Text without the tokens or escapes must come back without a copy.
func TestPythonTextLeavesPlainTextAlone(t *testing.T) {
	plain := []byte(`{"a":[1,2,"x\n"],"b":null}`)
	if got := pythonText(plain); &got[0] != &plain[0] {
		t.Error("pythonText copied text it did not change")
	}
	if got, found := markNonFinite(plain); found || &got[0] != &plain[0] {
		t.Error("markNonFinite changed text without NaN or Infinity")
	}
	inString := []byte(`{"NaN":"Infinity -Infinity"}`)
	if _, found := markNonFinite(inString); found {
		t.Error("markNonFinite changed tokens inside strings")
	}
}
