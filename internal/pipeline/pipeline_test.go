package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"

	"github.com/mauza/seekout/internal/hooks"
	"github.com/mauza/seekout/internal/listing"
	"github.com/mauza/seekout/internal/match"
	"github.com/mauza/seekout/internal/plugin"
	"github.com/mauza/seekout/internal/sources"
	_ "github.com/mauza/seekout/migrations"
)

// enrichingSource returns fixed listings and fails Enrich for ids in failing.
// onPoll, when set, runs inside Poll (to act mid-poll).
type enrichingSource struct {
	listings []listing.Listing
	failing  map[string]bool
	enriched []string
	onPoll   func()
}

func (s *enrichingSource) Poll(context.Context, *core.Record) ([]listing.Listing, error) {
	if s.onPoll != nil {
		s.onPoll()
	}
	return s.listings, nil
}

// newApp is a test app wired like production (validate hooks, select
// sync) with fake registered as source type "fake": a new type needs no
// migration, so this also proves registration alone is enough.
func newApp(t *testing.T, fake sources.Source) *tests.TestApp {
	t.Helper()
	sources.Register(plugin.Info{Type: "fake", Label: "Fake"}, fake)
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	hooks.Bind(app)
	if err := hooks.SyncSelects(app); err != nil {
		t.Fatal(err)
	}
	return app
}

func (s *enrichingSource) Enrich(_ context.Context, _ *core.Record, l *listing.Listing) error {
	s.enriched = append(s.enriched, l.ExternalID)
	if s.failing[l.ExternalID] {
		return errors.New("detail page timed out")
	}
	l.Attrs["garage_capacity"] = 3
	return nil
}

func save(t *testing.T, app core.App, collection string, fields map[string]any) *core.Record {
	t.Helper()
	col, err := app.FindCollectionByNameOrId(collection)
	if err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(col)
	for k, v := range fields {
		rec.Set(k, v)
	}
	if err := app.Save(rec); err != nil {
		t.Fatalf("save %s: %v", collection, err)
	}
	return rec
}

// A listing whose enrichment fails is not stored, so the next poll retries
// it; the failure shows on the source; enrichment runs only for listings
// not stored yet; and enriched attrs are what seekers match on.
func TestPollEnrichment(t *testing.T) {
	fake := &enrichingSource{
		listings: []listing.Listing{
			{ExternalID: "a", Title: "a", Attrs: map[string]any{}},
			{ExternalID: "b", Title: "b", Attrs: map[string]any{}},
		},
		failing: map[string]bool{"b": true},
	}
	app := newApp(t, fake)

	user := save(t, app, "users", map[string]any{"email": "u@example.test", "password": "password123"})
	src := save(t, app, "sources", map[string]any{
		"name": "fake", "type": "fake", "kind": "home", "interval_minutes": 30, "enabled": true, "seeded": true,
	})
	seeker := save(t, app, "seekers", map[string]any{
		"user": user.Id, "name": "3-car", "kind": "any", "enabled": true,
		"conditions": []map[string]any{{"field": "garage_capacity", "op": ">=", "value": 3}},
	})
	ctx := context.Background()

	stats, err := PollSource(ctx, app, src)
	if err == nil || !strings.Contains(err.Error(), "1 new listing(s) skipped") {
		t.Fatalf("poll 1 err = %v, want the skipped-listing error", err)
	}
	if stats.New != 1 || stats.Matched != 1 {
		t.Fatalf("poll 1 stats = %+v, want 1 new / 1 matched", stats)
	}
	if src.GetString("last_error") == "" {
		t.Fatal("poll 1: last_error not recorded on the source")
	}
	if _, err := app.FindFirstRecordByData("listings", "external_id", "b"); err == nil {
		t.Fatal("listing b stored despite failed enrichment")
	}

	fake.failing = nil
	fake.enriched = nil
	stats, err = PollSource(ctx, app, src)
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if stats.New != 1 || stats.Matched != 1 || src.GetString("last_error") != "" {
		t.Fatalf("poll 2 stats = %+v last_error = %q, want b stored and matched, error cleared", stats, src.GetString("last_error"))
	}
	if len(fake.enriched) != 1 || fake.enriched[0] != "b" {
		t.Fatalf("poll 2 enriched %v, want only the unstored listing b", fake.enriched)
	}
	alerts, err := app.FindRecordsByFilter("alerts", "seeker = {:s}", "", 0, 0, map[string]any{"s": seeker.Id})
	if err != nil || len(alerts) != 2 {
		t.Fatalf("alerts = %d (%v), want 2 (a and b)", len(alerts), err)
	}
	if body := alerts[0].GetString("body"); strings.Contains(body, "score") {
		t.Errorf("hard-only seeker alert body has a score line: %q", body)
	}
}

// A soft seeker's alert says what traded off.
func TestSoftSeekerAlertExplains(t *testing.T) {
	app := newApp(t, &enrichingSource{listings: []listing.Listing{
		{ExternalID: "x", Title: "12 Main St Lehi, UT", Price: 700000, Attrs: map[string]any{"lot_acres": 0.4}},
	}})
	user := save(t, app, "users", map[string]any{"email": "u@example.test", "password": "password123"})
	src := save(t, app, "sources", map[string]any{
		"name": "fake", "type": "fake", "kind": "home", "interval_minutes": 30, "enabled": true, "seeded": true,
	})
	save(t, app, "seekers", map[string]any{
		"user": user.Id, "name": "soft", "kind": "any", "enabled": true,
		"conditions": []map[string]any{
			// enrichingSource sets garage_capacity 3; 2 would be the floor.
			{"field": "garage_capacity", "op": ">=", "value": 4, "soft": true, "floor": 2, "best": 5, "weight": 2},
			{"field": "lot_acres", "op": ">=", "value": 0.15, "soft": true, "floor": 0.12, "best": 0.4},
		},
	})
	stats, err := PollSource(context.Background(), app, src)
	if err != nil || stats.Matched != 1 {
		t.Fatalf("poll: %+v %v, want 1 match (garage -0.5 x2 + lot +1 = 0)", stats, err)
	}
	alert, err := app.FindFirstRecordByData("alerts", "title", "12 Main St Lehi, UT")
	if err != nil {
		t.Fatal(err)
	}
	want := "12 Main St Lehi, UT — $700000\nscore +0.00: garage_capacity 3 (-0.50 x2), lot_acres 0.4 (+1.00)"
	if got := alert.GetString("body"); got != want {
		t.Errorf("body = %q\nwant   %q", got, want)
	}
}

// A poll writes its bookkeeping onto the source as it is now, not as it was
// loaded: pausing a source mid-poll must stick.
func TestPollKeepsEditsMadeDuringPoll(t *testing.T) {
	fake := &enrichingSource{}
	app := newApp(t, fake)
	src := save(t, app, "sources", map[string]any{
		"name": "fake", "type": "fake", "kind": "home", "interval_minutes": 30, "enabled": true,
	})
	fake.onPoll = func() {
		live, err := app.FindRecordById("sources", src.Id)
		if err != nil {
			t.Fatal(err)
		}
		live.Set("enabled", false)
		live.Set("name", "renamed")
		if err := app.Save(live); err != nil {
			t.Fatal(err)
		}
		app.OnRecordValidate("sources").BindFunc(func(e *core.RecordEvent) error {
			return errors.New("source validation is unavailable during poll bookkeeping")
		})
	}
	if _, err := PollSource(context.Background(), app, src); err != nil {
		t.Fatalf("save poll bookkeeping on the fresh source with SaveNoValidate so a config validation error cannot hide the poll result: %v", err)
	}
	got, err := app.FindRecordById("sources", src.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetBool("enabled") || got.GetString("name") != "renamed" {
		t.Errorf("edit made during the poll was reverted: enabled=%v name=%q", got.GetBool("enabled"), got.GetString("name"))
	}
	if got.GetDateTime("last_polled").IsZero() || !got.GetBool("seeded") {
		t.Errorf("poll bookkeeping not saved: last_polled=%v seeded=%v", got.GetDateTime("last_polled"), got.GetBool("seeded"))
	}
}

// The cron doesn't wait for the previous tick, so a slow poll must not be
// started again on top of itself.
func TestPollSourceBusy(t *testing.T) {
	release, inPoll := make(chan struct{}), make(chan struct{})
	fake := &enrichingSource{onPoll: func() { close(inPoll); <-release }}
	app := newApp(t, fake)
	src := save(t, app, "sources", map[string]any{
		"name": "fake", "type": "fake", "kind": "home", "interval_minutes": 30, "enabled": true,
	})
	done := make(chan error)
	go func() {
		_, err := PollSource(context.Background(), app, src)
		done <- err
	}()
	<-inPoll
	if _, err := PollSource(context.Background(), app, src); !errors.Is(err, ErrBusy) {
		t.Errorf("second concurrent poll: err = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first poll: %v", err)
	}
	fake.onPoll = nil
	if _, err := PollSource(context.Background(), app, src); err != nil {
		t.Errorf("poll after the first finished: %v", err)
	}
}

// A seeker saved before the ownership hook existed can still reference
// another user's alerter; delivery must refuse it.
func TestAlertSkipsAnotherUsersAlerter(t *testing.T) {
	app := newApp(t, &enrichingSource{listings: []listing.Listing{{ExternalID: "x", Title: "x", Attrs: map[string]any{}}}})
	alice := save(t, app, "users", map[string]any{"email": "a@example.test", "password": "password123"})
	bob := save(t, app, "users", map[string]any{"email": "b@example.test", "password": "password123"})
	bobs := save(t, app, "alerters", map[string]any{
		"user": bob.Id, "name": "bob", "type": "webhook", "config": map[string]any{"url": "https://example.test/hook"}, "enabled": true,
	})
	src := save(t, app, "sources", map[string]any{
		"name": "fake", "type": "fake", "kind": "home", "interval_minutes": 30, "enabled": true, "seeded": true,
	})
	col, _ := app.FindCollectionByNameOrId("seekers")
	seeker := core.NewRecord(col)
	seeker.Load(map[string]any{"user": alice.Id, "name": "legacy", "kind": "any", "enabled": true, "alerters": []string{bobs.Id}})
	if err := app.Save(seeker); err == nil {
		t.Fatal("validate hook accepted another user's alerter")
	}
	if err := app.SaveNoValidate(seeker); err != nil {
		t.Fatal(err)
	}
	if _, err := PollSource(context.Background(), app, src); err != nil {
		t.Fatal(err)
	}
	alert, err := app.FindFirstRecordByData("alerts", "seeker", seeker.Id)
	if err != nil {
		t.Fatal(err)
	}
	var delivered []map[string]any
	_ = alert.UnmarshalJSONField("delivered", &delivered)
	if len(delivered) != 1 || delivered[0]["ok"] != false || delivered[0]["error"] != "alerter belongs to another user" {
		t.Errorf("delivered = %v, want a refusal", delivered)
	}
}

// Search gates like a seeker (kind, source allow-list, since), counts every
// match while returning only the newest `limit`, and reports soft scores.
func TestSearch(t *testing.T) {
	app := newApp(t, &enrichingSource{})
	a := save(t, app, "sources", map[string]any{"name": "a", "type": "fake", "kind": "home", "config": map[string]any{}, "interval_minutes": 30})
	b := save(t, app, "sources", map[string]any{"name": "b", "type": "fake", "kind": "car", "config": map[string]any{}, "interval_minutes": 30})
	for i, price := range []int{100, 200, 300, 400} {
		save(t, app, "listings", map[string]any{"source": a.Id, "kind": "home", "external_id": fmt.Sprint("a", i), "title": fmt.Sprint("home ", price), "price": price, "attrs": map[string]any{"beds": i + 2}})
	}
	save(t, app, "listings", map[string]any{"source": b.Id, "kind": "car", "external_id": "b0", "title": "car", "price": 150})

	cheap := []match.Condition{{Field: "price", Op: "<", Value: 350}}
	res, err := Search(app, Query{Conditions: cheap}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != 5 || res.Matched != 4 || len(res.Hits) != 2 {
		t.Fatalf("all kinds: scanned %d matched %d hits %d, want 5/4/2", res.Scanned, res.Matched, len(res.Hits))
	}

	res, _ = Search(app, Query{Kind: "home", Conditions: cheap}, 10)
	if res.Matched != 3 {
		t.Fatalf("kind home: matched %d, want 3", res.Matched)
	}
	res, _ = Search(app, Query{Kind: "any", Sources: []string{b.Id}, Conditions: cheap}, 10)
	if res.Matched != 1 || res.Hits[0].Record.GetString("title") != "car" {
		t.Fatalf("source b: got %+v", res)
	}
	res, _ = Search(app, Query{Since: time.Now().Add(time.Hour)}, 10)
	if res.Scanned != 0 {
		t.Fatalf("since the future: scanned %d, want 0", res.Scanned)
	}

	floor, best := 2.0, 5.0
	res, _ = Search(app, Query{Conditions: []match.Condition{{Field: "beds", Op: ">=", Value: 3, Soft: true, Floor: &floor, Best: &best}}}, 10)
	if res.Matched != 3 || len(res.Hits[0].Result.Parts) != 1 {
		t.Fatalf("soft: got matched %d, hits %+v", res.Matched, res.Hits)
	}
}
