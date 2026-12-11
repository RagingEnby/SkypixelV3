// Package job announces Hypixel job openings. It ports
// skypixel/trackers/jobtracker.py: the RagingEnby API lists the openings
// from the Hypixel forums, and added or removed openings are broadcast to
// the job subscribers.
package job

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Name is the Python cog class name.
	Name string = "JobTrackerCog"
	// Interval is the wait between polls.
	Interval time.Duration = 1800 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.jobtracker"
	// StateName is the tracker's row in the state table.
	StateName string = "jobs"
	// Path is the job list on the RagingEnby API.
	Path string = "/forums/jobs"
	// ConfirmPolls is how many empty answers in a row it takes to remove
	// every saved job.
	ConfirmPolls int = 3
)

// ResponseError is an API answer or saved job with the wrong shape. Its
// message is the Python ValueError text.
type ResponseError struct{ Message string }

func (e *ResponseError) Error() string { return e.Message }

// KeyError is a job without a required key, where Python raised KeyError.
type KeyError struct{ Key string }

func (e *KeyError) Error() string { return "'" + e.Key + "'" }

var errNoJobs = &ResponseError{Message: "The job API did not return a jobs list."}

// Job is one opening.
type Job struct {
	Title          string
	ListingID      int64
	Qualifications []string
	// Responsibilities is nil when the listing has none, which is saved as
	// null. An empty list is saved as [].
	Responsibilities []string
	WeCanOffer       []string
}

// jobData is a Job as the API returns it and as the state stores it, with
// the keys in Python's to_dict order.
type jobData struct {
	Title            string   `json:"title"`
	ListingID        int64    `json:"listingId"`
	Qualifications   []string `json:"qualifications"`
	Responsibilities []string `json:"responsibilities"`
	WeCanOffer       []string `json:"weCanOffer"`
}

// CleanTitle is the title without " - Minecraft Project".
func (j Job) CleanTitle() string {
	return strings.ReplaceAll(j.Title, " - Minecraft Project", "")
}

// URL is the listing on the Hypixel jobs page.
func (j Job) URL() string {
	return fmt.Sprintf("https://hypixel.net/jobs/#listing-%d", j.ListingID)
}

// ApplicationURL is the listing's application form.
func (j Job) ApplicationURL() string {
	return fmt.Sprintf("https://hypixel.bamboohr.com/careers/%d", j.ListingID)
}

// Markdown returns the listing as the alert description.
func (j Job) Markdown() string {
	lines := []string{"# " + j.CleanTitle(), "## Qualifications"}
	for _, qualification := range j.Qualifications {
		lines = append(lines, "- "+qualification)
	}
	if len(j.Responsibilities) > 0 {
		lines = append(lines, "## Responsibilities")
		for _, responsibility := range j.Responsibilities {
			lines = append(lines, "- "+responsibility)
		}
	}
	lines = append(lines, "## We Can Offer")
	for _, offer := range j.WeCanOffer {
		lines = append(lines, "- "+offer)
	}
	lines = append(lines, fmt.Sprintf("-# [Info](%s) | [Apply](%s)", j.URL(), j.ApplicationURL()))
	return strings.Join(lines, "\n")
}

// MarshalJSON writes the job as Python's to_dict does.
func (j Job) MarshalJSON() ([]byte, error) {
	data := jobData(j)
	// Python saves the lists it read, so an empty list stays [].
	if data.Qualifications == nil {
		data.Qualifications = []string{}
	}
	if data.WeCanOffer == nil {
		data.WeCanOffer = []string{}
	}
	return json.Marshal(data)
}

// UnmarshalJSON reads a job as Python's from_dict does, with its checks.
func (j *Job) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	parsed, err := FromFields(fields)
	if err != nil {
		return err
	}
	*j = parsed
	return nil
}

// FromFields builds a job from its JSON keys, as Python's Job.from_dict.
func FromFields(fields map[string]json.RawMessage) (Job, error) {
	var job Job
	var err error
	if job.Title, err = text(fields, "title"); err != nil {
		return Job{}, err
	}
	if job.ListingID, err = number(fields, "listingId"); err != nil {
		return Job{}, err
	}
	raw, ok := fields["qualifications"]
	if !ok {
		return Job{}, &KeyError{Key: "qualifications"}
	}
	if job.Qualifications, err = lines(raw, "qualifications"); err != nil {
		return Job{}, err
	}
	if raw, ok := fields["responsibilities"]; ok && string(raw) != "null" {
		if job.Responsibilities, err = lines(raw, "responsibilities"); err != nil {
			return Job{}, err
		}
	}
	raw, ok = fields["weCanOffer"]
	if !ok {
		return Job{}, &KeyError{Key: "weCanOffer"}
	}
	if job.WeCanOffer, err = lines(raw, "weCanOffer"); err != nil {
		return Job{}, err
	}
	return job, nil
}

func text(fields map[string]json.RawMessage, key string) (string, error) {
	raw, ok := fields[key]
	if !ok {
		return "", &KeyError{Key: key}
	}
	var value string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
		return "", &ResponseError{Message: fmt.Sprintf("The job %s is not text.", key)}
	}
	return value, nil
}

func number(fields map[string]json.RawMessage, key string) (int64, error) {
	raw, ok := fields[key]
	if !ok {
		return 0, &KeyError{Key: key}
	}
	// Python accepts only an int here, so 42.0 and "42" fail.
	value, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, &ResponseError{Message: fmt.Sprintf("The job %s is not a number.", key)}
	}
	return value, nil
}

func lines(raw json.RawMessage, key string) ([]string, error) {
	invalid := &ResponseError{Message: fmt.Sprintf("The job %s is not a list of text.", key)}
	// Pointers tell JSON null apart from text. Python accepted only str
	// entries.
	var values []*string
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &values) != nil {
		return nil, invalid
	}
	result := make([]string, len(values))
	for i, value := range values {
		if value == nil {
			return nil, invalid
		}
		result[i] = *value
	}
	return result, nil
}

// Deps is what the tracker needs.
type Deps struct {
	DB            *store.DB
	HTTP          *httpx.Client
	Subscriptions *subscriptions.Subscriptions
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

// Tracker polls the job openings.
type Tracker struct {
	state  *store.State[json.RawMessage]
	subs   *subscriptions.Subscriptions
	logger *slog.Logger
	// fetch returns the current openings. Tests replace it, as the Python
	// tests patched get_jobs.
	fetch func(ctx context.Context) ([]Job, error)
	// notify builds the alerts for one change. Tests replace it, as the
	// Python tests patched on_job_update.
	notify func(job Job, added bool) []store.Alert

	emptyPolls int
	// initialized is false until the first save. Saved empty state means no
	// open jobs; no saved state means the first run.
	initialized bool
}

// New loads the saved openings.
func New(ctx context.Context, deps Deps) (*Tracker, error) {
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	logger := logging.Named(root, LoggerName)
	state, err := store.NewState[json.RawMessage](ctx, deps.DB, StateName)
	if err != nil {
		return nil, err
	}
	t := &Tracker{state: state, subs: deps.Subscriptions, logger: logger, initialized: state.Exists()}
	t.fetch = func(ctx context.Context) ([]Job, error) {
		return GetJobs(ctx, deps.HTTP, deps.HTTP.APIURL()+Path, logger)
	}
	t.notify = t.onJobUpdate
	return t, nil
}

// Name returns the Python cog class name.
func (t *Tracker) Name() string { return Name }

// Interval returns the wait between polls.
func (t *Tracker) Interval() time.Duration { return Interval }

// Logger returns the tracker's module logger.
func (t *Tracker) Logger() *slog.Logger { return t.logger }

// Close releases nothing; the tracker holds no resources of its own.
func (t *Tracker) Close(context.Context) error { return nil }

// GetJobs reads the job list at url.
func GetJobs(ctx context.Context, client *httpx.Client, url string, logger *slog.Logger) ([]Job, error) {
	logger.Debug("getting job openings from the RagingEnby API")
	data, err := httpx.GetJSON[json.RawMessage](ctx, client, url)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || top == nil {
		return nil, errNoJobs
	}
	var listed []json.RawMessage
	if json.Unmarshal(top["jobs"], &listed) != nil || listed == nil {
		return nil, errNoJobs
	}
	objects := make([]map[string]json.RawMessage, len(listed))
	for i, raw := range listed {
		if json.Unmarshal(raw, &objects[i]) != nil || objects[i] == nil {
			return nil, errNoJobs
		}
	}
	jobs := make([]Job, len(objects))
	for i, fields := range objects {
		if jobs[i], err = FromFields(fields); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

// Poll saves the current openings and announces added and removed ones.
// An empty answer removes the saved openings only after ConfirmPolls empty
// answers in a row.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	jobs, err := t.fetch(ctx)
	if err != nil {
		return 0, err
	}
	if len(jobs) == 0 && t.state.Len() > 0 {
		t.emptyPolls++
		if t.emptyPolls < ConfirmPolls {
			// An empty response would announce every job as removed.
			t.logger.Warn(fmt.Sprintf("The job API returned no jobs. Check %d of %d.", t.emptyPolls, ConfirmPolls))
			return 0, nil
		}
	}
	t.emptyPolls = 0
	// Match jobs by listing ID, since two openings can share a title. Older
	// saved state is keyed by title, so read the ID from each saved value.
	current := store.NewMap[json.RawMessage](len(jobs))
	for _, job := range jobs {
		encoded, err := json.Marshal(job)
		if err != nil {
			return 0, err
		}
		current.Set(listingKey(job), encoded)
	}
	saved := store.NewMap[Job](t.state.Len())
	for _, raw := range t.state.Data().All() {
		var job Job
		if err := json.Unmarshal(raw, &job); err != nil {
			return 0, err
		}
		saved.Set(listingKey(job), job)
	}
	var alerts []store.Alert
	for _, job := range jobs {
		if t.initialized && !saved.Has(listingKey(job)) {
			alerts = append(alerts, t.notify(job, true)...)
		}
	}
	for id, job := range saved.All() {
		if !current.Has(id) {
			alerts = append(alerts, t.notify(job, false)...)
		}
	}
	if err := t.state.Replace(ctx, current, alerts); err != nil {
		return 0, err
	}
	t.initialized = true
	return 0, nil
}

func listingKey(job Job) string { return strconv.FormatInt(job.ListingID, 10) }

func (t *Tracker) onJobUpdate(job Job, added bool) []store.Alert {
	var channels subscriptions.Channels
	if t.subs != nil {
		channels = t.subs.Job
	}
	return embeds.Broadcast(channels, JobEmbed(job, added), true)
}

// JobEmbed returns the "New Job Opening!" or "Job Opening Removed!" embed.
func JobEmbed(job Job, added bool) *discordgo.MessageEmbed {
	title, code := "Job Opening Removed!", "c"
	if added {
		title, code = "New Job Opening!", "a"
	}
	return embeds.AddFooter(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Title:       title,
		Description: job.Markdown(),
		Color:       constants.ColorCodes[code],
	})
}
