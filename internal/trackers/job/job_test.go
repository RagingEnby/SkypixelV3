package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var channels = subscriptions.Channels{{ID: 1, Ping: "<@&100>"}, {ID: 2, Ping: ""}}

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "skypixel.db"), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTracker(t *testing.T, logger *slog.Logger) *Tracker {
	t.Helper()
	client := httpx.New("http://127.0.0.1:1", quiet)
	t.Cleanup(client.Close)
	tracker, err := New(context.Background(), Deps{
		DB:            openDB(t),
		HTTP:          client,
		Subscriptions: &subscriptions.Subscriptions{Job: channels},
		Logger:        logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tracker
}

func makeJob(title string, id int64) Job {
	return Job{Title: title, ListingID: id, Qualifications: []string{"q"}, WeCanOffer: []string{"o"}}
}

// setJobs sets the in-memory state, as the Python tests set cog.data.data.
func setJobs(t *testing.T, tracker *Tracker, jobs map[string]Job) {
	t.Helper()
	data := store.NewMap[json.RawMessage](len(jobs))
	keys := make([]string, 0, len(jobs))
	for key := range jobs {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		encoded, err := json.Marshal(jobs[key])
		if err != nil {
			t.Fatal(err)
		}
		data.Set(key, encoded)
	}
	tracker.state.ResetLocal(data)
}

type notification struct {
	job   Job
	added bool
}

// recordNotify replaces on_job_update, as the Python tests patched it.
func recordNotify(tracker *Tracker) *[]notification {
	calls := &[]notification{}
	tracker.notify = func(job Job, added bool) []store.Alert {
		*calls = append(*calls, notification{job, added})
		return nil
	}
	return calls
}

func pollJobs(t *testing.T, tracker *Tracker, jobs ...Job) {
	t.Helper()
	tracker.fetch = func(context.Context) ([]Job, error) { return jobs, nil }
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// test_trackers.py: test_empty_job_list_needs_confirmation
func TestEmptyJobListNeedsConfirmation(t *testing.T) {
	var logs bytes.Buffer
	tracker := newTracker(t, slog.New(slog.NewTextHandler(&logs, nil)))
	setJobs(t, tracker, map[string]Job{"Dev": makeJob("Dev", 1)})
	calls := recordNotify(tracker)
	pollJobs(t, tracker)
	pollJobs(t, tracker)
	if len(*calls) != 0 {
		t.Fatal("an unconfirmed empty list removed jobs")
	}
	if !strings.Contains(logs.String(), "The job API returned no jobs. Check 1 of 3.") ||
		!strings.Contains(logs.String(), "The job API returned no jobs. Check 2 of 3.") {
		t.Fatalf("logs = %s", logs.String())
	}
	pollJobs(t, tracker)
	if len(*calls) != 1 || (*calls)[0].added {
		t.Fatalf("calls = %+v", *calls)
	}
	if tracker.state.Len() != 0 {
		t.Fatal("the confirmed empty list was not saved")
	}
}

// test_trackers.py: test_first_run_saves_jobs_without_notifications
func TestFirstRunSavesJobsWithoutNotifications(t *testing.T) {
	tracker := newTracker(t, quiet)
	if tracker.initialized {
		t.Fatal("a tracker without saved state is initialized")
	}
	calls := recordNotify(tracker)
	pollJobs(t, tracker, makeJob("Dev", 1))
	if len(*calls) != 0 || !tracker.state.Has("1") || !tracker.initialized {
		t.Fatalf("calls = %+v, initialized = %v", *calls, tracker.initialized)
	}
}

// test_trackers.py: test_jobs_with_the_same_title_are_tracked_apart
func TestJobsWithTheSameTitleAreTrackedApart(t *testing.T) {
	tracker := newTracker(t, quiet)
	first, second := makeJob("Dev", 1), makeJob("Dev", 2)
	// Older saved state is keyed by title.
	setJobs(t, tracker, map[string]Job{"Dev": first})
	tracker.initialized = true
	calls := recordNotify(tracker)
	pollJobs(t, tracker, first, second)
	if len(*calls) != 1 || !reflect.DeepEqual((*calls)[0], notification{second, true}) {
		t.Fatalf("calls = %+v", *calls)
	}
	if keys := tracker.state.Data().Keys(); !slices.Equal(keys, []string{"1", "2"}) {
		t.Fatalf("keys = %v", keys)
	}
	calls = recordNotify(tracker)
	pollJobs(t, tracker, second)
	if len(*calls) != 1 || (*calls)[0].job.ListingID != 1 || (*calls)[0].added {
		t.Fatalf("calls = %+v", *calls)
	}
}

// test_trackers.py: test_new_job_after_an_empty_saved_list_is_announced
func TestNewJobAfterAnEmptySavedListIsAnnounced(t *testing.T) {
	tracker := newTracker(t, quiet)
	tracker.initialized = true
	calls := recordNotify(tracker)
	pollJobs(t, tracker, makeJob("Dev", 1))
	if len(*calls) != 1 {
		t.Fatalf("calls = %+v", *calls)
	}
}

func TestSavedEmptyStateIsInitialized(t *testing.T) {
	db := openDB(t)
	if err := db.Commit(context.Background(), StateName, json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	tracker, err := New(context.Background(), Deps{DB: db, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if !tracker.initialized {
		t.Fatal("saved empty state is not initialized")
	}
}

func TestPollQueuesAlertsWithTheState(t *testing.T) {
	db := openDB(t)
	tracker, err := New(context.Background(), Deps{DB: db, Subscriptions: &subscriptions.Subscriptions{Job: channels}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	tracker.initialized = true
	pollJobs(t, tracker, makeJob("Dev - Minecraft Project", 5))
	alerts, err := db.DueAlerts(context.Background(), math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != len(channels) {
		t.Fatalf("queued %d alerts", len(alerts))
	}
	raw, _, _ := db.LoadState(context.Background(), StateName)
	want := `{"5":{"title":"Dev - Minecraft Project","listingId":5,"qualifications":["q"],"responsibilities":null,"weCanOffer":["o"]}}`
	if string(raw) != want {
		t.Fatalf("saved %s", raw)
	}
}

// test_contract.py: test_job_data_and_markdown
func TestJobDataAndMarkdown(t *testing.T) {
	data := `{"title":"Developer - Minecraft Project","listingId":42,"qualifications":["Python"],"responsibilities":null,"weCanOffer":["Remote"]}`
	var job Job
	if err := json.Unmarshal([]byte(data), &job); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != data {
		t.Fatalf("to_dict = %s", encoded)
	}
	want := "# Developer\n## Qualifications\n- Python\n## We Can Offer\n- Remote\n-# [Info](https://hypixel.net/jobs/#listing-42) | [Apply](https://hypixel.bamboohr.com/careers/42)"
	if job.Markdown() != want {
		t.Fatalf("markdown = %q", job.Markdown())
	}
}

func TestJobFieldChecks(t *testing.T) {
	tests := []struct{ data, err string }{
		{`{"listingId":1,"qualifications":[],"weCanOffer":[]}`, "'title'"},
		{`{"title":5,"listingId":1,"qualifications":[],"weCanOffer":[]}`, "The job title is not text."},
		{`{"title":"a","listingId":1.0,"qualifications":[],"weCanOffer":[]}`, "The job listingId is not a number."},
		{`{"title":"a","listingId":"1","qualifications":[],"weCanOffer":[]}`, "The job listingId is not a number."},
		{`{"title":"a","listingId":1,"weCanOffer":[]}`, "'qualifications'"},
		{`{"title":"a","listingId":1,"qualifications":[1],"weCanOffer":[]}`, "The job qualifications is not a list of text."},
		{`{"title":"a","listingId":1,"qualifications":null,"weCanOffer":[]}`, "The job qualifications is not a list of text."},
		// A null entry is not text. Found in the phase 3 review.
		{`{"title":"a","listingId":1,"qualifications":["a",null],"weCanOffer":[]}`, "The job qualifications is not a list of text."},
		{`{"title":"a","listingId":1,"qualifications":[],"responsibilities":[null],"weCanOffer":[]}`, "The job responsibilities is not a list of text."},
		{`{"title":"a","listingId":1,"qualifications":[],"weCanOffer":["x",null]}`, "The job weCanOffer is not a list of text."},
		{`{"title":"a","listingId":1,"qualifications":[],"responsibilities":"x","weCanOffer":[]}`, "The job responsibilities is not a list of text."},
		{`{"title":"a","listingId":1,"qualifications":[]}`, "'weCanOffer'"},
	}
	for _, test := range tests {
		var job Job
		if err := json.Unmarshal([]byte(test.data), &job); err == nil || err.Error() != test.err {
			t.Errorf("%s: err = %v, want %s", test.data, err, test.err)
		}
	}
	// A missing responsibilities key reads as None, and an empty list stays
	// a list.
	var job Job
	if err := json.Unmarshal([]byte(`{"title":"a","listingId":1,"qualifications":[],"responsibilities":[],"weCanOffer":[]}`), &job); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(job)
	if string(encoded) != `{"title":"a","listingId":1,"qualifications":[],"responsibilities":[],"weCanOffer":[]}` {
		t.Fatalf("encoded %s", encoded)
	}
}

func TestGetJobs(t *testing.T) {
	tests := []struct {
		body  string
		count int
		err   string
	}{
		{`{"jobs": [{"title":"a","listingId":1,"qualifications":[],"weCanOffer":[]}]}`, 1, ""},
		{`{"jobs": []}`, 0, ""},
		{`{"jobs": [1]}`, 0, "The job API did not return a jobs list."},
		{`{"jobs": null}`, 0, "The job API did not return a jobs list."},
		{`[]`, 0, "The job API did not return a jobs list."},
		{`{"jobs": [{"title":"a"}]}`, 0, "'listingId'"},
	}
	for _, test := range tests {
		var path string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			_, _ = io.WriteString(w, test.body)
		}))
		client := httpx.New(server.URL, quiet)
		jobs, err := GetJobs(context.Background(), client, client.APIURL()+Path, quiet)
		server.Close()
		client.Close()
		if path != "/forums/jobs" {
			t.Errorf("requested %s", path)
		}
		if test.err == "" {
			if err != nil || len(jobs) != test.count {
				t.Errorf("%s: got %d jobs, %v", test.body, len(jobs), err)
			}
		} else if err == nil || err.Error() != test.err {
			t.Errorf("%s: err = %v", test.body, err)
		}
	}
}

func TestMalformedSavedJobFailsThePoll(t *testing.T) {
	tracker := newTracker(t, quiet)
	data := store.NewMap[json.RawMessage](1)
	data.Set("1", json.RawMessage(`{"title":"a"}`))
	tracker.state.ResetLocal(data)
	tracker.fetch = func(context.Context) ([]Job, error) { return []Job{makeJob("a", 1)}, nil }
	var keyErr *KeyError
	if _, err := tracker.Poll(context.Background()); !errors.As(err, &keyErr) {
		t.Fatalf("err = %v", err)
	}
}

type goldenCase struct {
	Name   string          `json:"name"`
	Job    json.RawMessage `json:"job"`
	Added  bool            `json:"added"`
	Alerts []goldenAlert   `json:"alerts"`
}

type goldenAlert struct {
	ChannelID int64           `json:"channel_id"`
	ThreadID  *int64          `json:"thread_id"`
	Payload   json.RawMessage `json:"payload"`
}

// TestGolden compares the alerts with the ones the Python tracker builds,
// from testdata/gen_golden.py.
func TestGolden(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	tracker := &Tracker{subs: &subscriptions.Subscriptions{Job: channels}, logger: quiet}
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			var job Job
			if err := json.Unmarshal(test.Job, &job); err != nil {
				t.Fatal(err)
			}
			checkAlerts(t, tracker.onJobUpdate(job, test.Added), test.Alerts)
		})
	}
}

func checkAlerts(t *testing.T, got []store.Alert, want []goldenAlert) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d alerts, want %d", len(got), len(want))
	}
	for i, alert := range got {
		if alert.ChannelID != want[i].ChannelID || want[i].ThreadID != nil || alert.ThreadID != 0 {
			t.Errorf("alert %d goes to %d/%d, want %d/%v", i, alert.ChannelID, alert.ThreadID, want[i].ChannelID, want[i].ThreadID)
		}
		payload, err := alert.Payload()
		if err != nil {
			t.Fatal(err)
		}
		if g, w := normalize(t, payload), normalize(t, want[i].Payload); !reflect.DeepEqual(g, w) {
			t.Errorf("alert %d:\n got %s\nwant %s", i, payload, want[i].Payload)
		}
	}
}

// normalize decodes a payload and replaces the random credit footer with a
// placeholder.
func normalize(t *testing.T, payload []byte) any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(payload, &value); err != nil {
		t.Fatal(err)
	}
	embedList, _ := value["embeds"].([]any)
	for _, item := range embedList {
		embed := item.(map[string]any)
		if footer, ok := embed["footer"].(map[string]any); ok {
			text, _ := footer["text"].(string)
			if !slices.Contains(constants.CreditFooters[:], text) {
				t.Errorf("footer %q is not a credit footer", text)
			}
			footer["text"] = "<credit>"
		}
	}
	return value
}
