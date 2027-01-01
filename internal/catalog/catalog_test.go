package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

func TestLeatherSlotCorrection(t *testing.T) {
	items, err := ValidateItems([]byte(`{"items":[
		{"id":"FALLEN_STAR_CHESTPLATE","name":"Fallen Star Chestplate","material":"LEATHER_CHESTPLATE","category":"CHESTPLATE","color":"88,97,88"},
		{"id":"FALLEN_STAR_BOOTS","name":"Fallen Star Boots","material":"LEATHER_CHESTPLATE","category":"CHESTPLATE","color":"88,97,88"},
		{"id":"FALLEN_STAR_LEGGINGS","name":"Fallen Star Leggings","material":"LEATHER_CHESTPLATE","category":"CHESTPLATE","color":"88,97,88"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := newCatalog(t, newServer(t))
	if err := c.Initialize(items); err != nil {
		t.Fatal(err)
	}
	for i, slot := range []types.ArmorType{types.Chestplate, types.Boots, types.Leggings} {
		item := items[i]
		if got := c.ItemImage(item.ID, "586158", nil); !strings.Contains(got, "/"+string(slot)+"/") {
			t.Errorf("%s image = %s, want %s", item.ID, got, slot)
		}
		if got, _ := c.Colors().Category(item.ID); got != strings.ToUpper(string(slot)) {
			t.Errorf("%s category = %s, want %s", item.ID, got, slot)
		}
		matches, err := c.Colors().ClosestPieces(slot, colors.IntToLab(0x4F6963))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, match := range matches {
			if strings.HasPrefix(match.Name, "Fallen Star ") {
				names = append(names, match.Name)
			}
		}
		if len(names) != 1 || names[0] != item.Name.Text {
			t.Errorf("%s Fallen Star matches = %v, want %s", slot, names, item.Name.Text)
		}
		if item.Material.Text != "LEATHER_CHESTPLATE" {
			t.Errorf("input material was changed for %s", item.ID)
		}
	}
}

// supportItems is tests/support.py ITEMS.
const supportItems string = `[
	{"id": "TEST_MEMENTO", "name": "Test Memento", "category": "MEMENTO", "material": "PAPER"},
	{"id": "TEST_HELMET", "name": "Test Helmet", "material": "LEATHER_HELMET", "category": "HELMET", "color": "1,2,3"}
]`

// pythonItemsJSON is json.dumps({"items": support.ITEMS}, indent=2), the
// items.json the Python bot writes for that catalog.
const pythonItemsJSON string = "{\n  \"items\": [\n    {\n      \"id\": \"TEST_MEMENTO\",\n      \"name\": \"Test Memento\",\n      \"category\": \"MEMENTO\",\n      \"material\": \"PAPER\"\n    },\n    {\n      \"id\": \"TEST_HELMET\",\n      \"name\": \"Test Helmet\",\n      \"material\": \"LEATHER_HELMET\",\n      \"category\": \"HELMET\",\n      \"color\": \"1,2,3\"\n    }\n  ]\n}"

// server serves the RagingEnby item route and a stand-in for the Hypixel
// route. A nil body answers 404.
type server struct {
	*httptest.Server
	api, fallback atomic.Pointer[[]byte]
	hits          atomic.Int32
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		var body *[]byte
		switch r.URL.Path {
		case itemsPath:
			body = s.api.Load()
		case "/fallback":
			body = s.fallback.Load()
		}
		if body == nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(*body)
	}))
	t.Cleanup(s.Close)
	return s
}

func serve(target *atomic.Pointer[[]byte], body string) {
	data := []byte(body)
	target.Store(&data)
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newCatalog(t *testing.T, s *server) (*Catalog, *logCapture) {
	t.Helper()
	logs := &logCapture{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client := httpx.New(s.URL, logger)
	t.Cleanup(client.Close)
	c := New(client, logger)
	c.fallbackURL = s.URL + "/fallback"
	return c, logs
}

func itemIDs(items []types.SkyblockItem) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

func TestFailedCacheWriteKeepsTheLoadedItems(t *testing.T) {
	s := newServer(t)
	serve(&s.api, `{"items": `+supportItems+`}`)
	c, logs := newCatalog(t, s)
	// A file where the storage folder should be makes the cache write fail.
	storageDir := filepath.Join(t.TempDir(), "not-a-folder")
	if err := os.WriteFile(storageDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Load(context.Background(), storageDir); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(itemIDs(c.Items()), ","); got != "TEST_MEMENTO,TEST_HELMET" {
		t.Fatalf("items = %s", got)
	}
	want := "level=ERROR msg=\"Cannot cache item data in " + filepath.Join(storageDir, "items.json") + ".\""
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("logs = %s, want %s", logs, want)
	}
}

func TestLoadWritesTheCacheLikePython(t *testing.T) {
	s := newServer(t)
	serve(&s.api, `{"success": true, "items": `+supportItems+`}`)
	c, _ := newCatalog(t, s)
	dir := t.TempDir()
	if err := c.Load(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "items.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != pythonItemsJSON {
		t.Fatalf("items.json =\n%s\nwant\n%s", data, pythonItemsJSON)
	}
	if got := c.Mementos(); len(got) != 1 || got[0] != "TEST_MEMENTO" {
		t.Fatalf("mementos = %v", got)
	}
}

func TestLoadFallsBackToTheHypixelAPI(t *testing.T) {
	s := newServer(t)
	serve(&s.api, `{"items": []}`)
	serve(&s.fallback, `{"items": `+supportItems+`}`)
	c, logs := newCatalog(t, s)
	if err := c.Load(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if len(c.Items()) != 2 {
		t.Fatalf("items = %v", itemIDs(c.Items()))
	}
	want := "level=WARN msg=\"Cannot load item data from " + s.URL + itemsPath + ".\""
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("logs = %s, want %s", logs, want)
	}
}

func TestLoadUsesTheCacheWhenBothAPIsFail(t *testing.T) {
	s := newServer(t)
	c, logs := newCatalog(t, s)
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "items.json")
	if err := os.WriteFile(cachePath, []byte(pythonItemsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Load(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(itemIDs(c.Items()), ","); got != "TEST_MEMENTO,TEST_HELMET" {
		t.Fatalf("items = %s", got)
	}
	for _, want := range []string{
		"Cannot load item data from " + s.URL + itemsPath + ".",
		"Cannot load item data from " + s.URL + "/fallback.",
		"Both item APIs are unavailable. Using " + cachePath + ".",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs are missing %q", want)
		}
	}
}

func TestLoadFailsWithoutAnySource(t *testing.T) {
	s := newServer(t)
	c, _ := newCatalog(t, s)
	err := c.Load(context.Background(), t.TempDir())
	var loadErr *LoadError
	if !errors.As(err, &loadErr) {
		t.Fatalf("error = %v, want *LoadError", err)
	}
	if err.Error() != "Cannot load item data from either API or the local cache." {
		t.Fatalf("message = %q", err)
	}
	if !errors.Is(err, ErrNoItems) {
		t.Fatalf("cause = %v, want %v", errors.Unwrap(err), ErrNoItems)
	}
}

func TestLoadFailsForACorruptCache(t *testing.T) {
	s := newServer(t)
	c, _ := newCatalog(t, s)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "items.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := c.Load(context.Background(), dir)
	var storeErr *store.Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("error = %v, want a store error inside", err)
	}
}

func TestLoadStopsWhenTheContextEnds(t *testing.T) {
	s := newServer(t)
	serve(&s.api, `{"items": `+supportItems+`}`)
	c, _ := newCatalog(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Load(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestValidateItems(t *testing.T) {
	cases := []struct {
		name, body string
		want       error
	}{
		{"not an object", `[1]`, ErrNoItems},
		{"null", `null`, ErrNoItems},
		{"invalid json", `{`, ErrNoItems},
		{"no items", `{}`, ErrNoItems},
		{"items not a list", `{"items": {"id": "A"}}`, ErrNoItems},
		{"empty items", `{"items": []}`, ErrNoItems},
		{"item not an object", `{"items": [1]}`, ErrItemID},
		{"id not text", `{"items": [{"id": 5}]}`, ErrItemID},
		{"missing id", `{"items": [{"name": "A"}]}`, ErrItemID},
		{"valid", `{"items": [{"id": "A"}, {"id": ""}]}`, nil},
		{"last items key wins", `{"items": [], "items": [{"id": "A"}]}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateItems([]byte(tc.body))
			if !errors.Is(err, tc.want) && err != tc.want {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	if ErrNoItems.Error() != "The item API did not return a nonempty items list." ||
		ErrItemID.Error() != "Each item needs a string id." {
		t.Fatal("validation messages changed")
	}
}

func loaded(t *testing.T, extra string) *Catalog {
	t.Helper()
	var items []types.SkyblockItem
	if err := json.Unmarshal([]byte(supportItems), &items); err != nil {
		t.Fatal(err)
	}
	if extra != "" {
		var more []types.SkyblockItem
		if err := json.Unmarshal([]byte(extra), &more); err != nil {
			t.Fatal(err)
		}
		items = append(items, more...)
	}
	c, _ := newCatalog(t, newServer(t))
	if err := c.Initialize(items); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInitializeRejectsAnEmptyCatalog(t *testing.T) {
	c, _ := newCatalog(t, newServer(t))
	if err := c.Initialize(nil); !errors.Is(err, ErrNoItems) {
		t.Fatalf("error = %v", err)
	}
}

func TestMaterialAndName(t *testing.T) {
	c := loaded(t, `[{"id": "NO_MATERIAL", "name": "No Material"}, {"id": "EMPTY", "material": "", "name": 5}]`)
	if got, err := c.Material("TEST_HELMET"); err != nil || got != "LEATHER_HELMET" {
		t.Errorf("Material = %q, %v", got, err)
	}
	if got, err := c.Name("TEST_MEMENTO"); err != nil || got != "Test Memento" {
		t.Errorf("Name = %q, %v", got, err)
	}
	var unknown *UnknownItemError
	if _, err := c.Material("UNKNOWN"); !errors.As(err, &unknown) || unknown.ID != "UNKNOWN" {
		t.Errorf("unknown item error = %v", err)
	}
	for _, tc := range []struct {
		id, field string
		get       func(string) (string, error)
	}{
		{"NO_MATERIAL", "material", c.Material},
		{"EMPTY", "material", c.Material},
		{"EMPTY", "name", c.Name},
	} {
		_, err := tc.get(tc.id)
		if err == nil || err.Error() != "Item "+tc.id+" has no "+tc.field+"." {
			t.Errorf("%s %s error = %v", tc.id, tc.field, err)
		}
	}
}

func TestRepeatedIDsUseTheLastEntry(t *testing.T) {
	c := loaded(t, `[{"id": "TEST_HELMET", "name": "Replacement"}]`)
	if got, _ := c.Name("TEST_HELMET"); got != "Replacement" {
		t.Fatalf("Name = %q", got)
	}
}

func intPtr(v int) *int { return &v }

// TestItemImage uses the results of Python's embed_utils.get_item_image for
// the same catalog and arguments.
func TestItemImage(t *testing.T) {
	c := loaded(t, `[{"id": "NO_MATERIAL", "name": "No Material"}, {"id": "EMPTY_MATERIAL", "material": ""}, {"id": "LEATHER_ODD", "material": "LEATHER_Chestplate"}]`)
	cases := []struct {
		id, color  string
		durability *int
		want       string
	}{
		{"CAKE_SOUL", "", intPtr(1), "https://github.com/RagingEnby/SkypixelRepo/blob/main/cakesouls/images/red.png?raw=true"},
		{"CAKE_SOUL", "FF0000", intPtr(15), "https://github.com/RagingEnby/SkypixelRepo/blob/main/cakesouls/images/white.png?raw=true"},
		{"CAKE_SOUL", "", intPtr(16), "https://api.ragingenby.dev/render/skyblock/CAKE_SOUL.webp"},
		{"CAKE_SOUL", "", nil, "https://api.ragingenby.dev/render/skyblock/CAKE_SOUL.webp"},
		{"TEST_HELMET", "FF0000", nil, "https://api.ragingenby.dev/render/leather/helmet/FF0000.png"},
		{"TEST_HELMET", "", nil, "https://api.ragingenby.dev/render/skyblock/TEST_HELMET.webp"},
		{"TEST_MEMENTO", "FF0000", nil, "https://api.ragingenby.dev/render/skyblock/TEST_MEMENTO.webp"},
		{"UNKNOWN", "FF0000", nil, "https://api.ragingenby.dev/render/skyblock/UNKNOWN.webp"},
		{"NO_MATERIAL", "FF0000", nil, "https://api.ragingenby.dev/render/skyblock/NO_MATERIAL.webp"},
		{"EMPTY_MATERIAL", "FF0000", nil, "https://api.ragingenby.dev/render/skyblock/EMPTY_MATERIAL.webp"},
		{"LEATHER_ODD", "abc", nil, "https://api.ragingenby.dev/render/leather/chestplate/abc.png"},
	}
	for _, tc := range cases {
		if got := c.ItemImage(tc.id, tc.color, tc.durability); got != tc.want {
			t.Errorf("ItemImage(%s, %q, %v) = %s, want %s", tc.id, tc.color, tc.durability, got, tc.want)
		}
	}
}

// TestToMCText uses the results of Python's embed_utils.to_mc_text.
func TestToMCText(t *testing.T) {
	const base = "https://api.ragingenby.dev/render/text.png?scale=4&text="
	cases := map[string]string{
		"Hello World": "Hello%20World",
		"a/b?c=d&e":   "a/b%3Fc%3Dd%26e",
		"§6✪ é":       "%C2%A76%E2%9C%AA%20%C3%A9",
		"~_.-":        "~_.-",
		"100%":        "100%25",
		"\U0001f600":  "%F0%9F%98%80",
	}
	for text, want := range cases {
		if got := ToMCText(text); got != base+want {
			t.Errorf("ToMCText(%q) = %s, want %s", text, got, base+want)
		}
	}
}

func TestColorsFollowTheCatalog(t *testing.T) {
	c, _ := newCatalog(t, newServer(t))
	if _, ok := c.Colors().DefaultHex("TEST_HELMET"); ok {
		t.Fatal("an empty catalog has a default color")
	}
	c = loaded(t, "")
	if got, ok := c.Colors().DefaultHex("TEST_HELMET"); !ok || got != "010203" {
		t.Fatalf("DefaultHex = %q, %v", got, ok)
	}
}

func TestReadsDuringALoadSeeAWholeCatalog(t *testing.T) {
	s := newServer(t)
	serve(&s.api, `{"items": `+supportItems+`}`)
	c, _ := newCatalog(t, s)
	ctx := context.Background()
	if err := c.Load(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				items := c.Items()
				if len(items) != 2 || len(c.Mementos()) != 1 {
					t.Error("saw a partial catalog")
					return
				}
				_, _ = c.Material("TEST_HELMET")
			}
		})
	}
	for range 5 {
		if err := c.Load(ctx, t.TempDir()); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	readers.Wait()
}
