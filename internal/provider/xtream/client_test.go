package xtream_test

// Unit tests for every malformed JSON case in spec section 4.1.
// The fake provider generates the variations; the client must decode
// them without errors and without losing data.

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/provider/xtream"
)

func newPanel(t *testing.T, mode fakeprovider.Mode) (*fakeprovider.Server, *xtream.Client) {
	t.Helper()
	fp := fakeprovider.New()
	fp.Mode = mode
	ts := httptest.NewServer(fp.Handler())
	t.Cleanup(ts.Close)
	c, err := xtream.NewClient(ts.URL, fp.Username, fp.Password, "")
	if err != nil {
		t.Fatal(err)
	}
	return fp, c
}

func TestNormalizeBase(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://panel.example:8080", "http://panel.example:8080"},
		{"http://panel.example:8080/", "http://panel.example:8080"},
		{"http://panel.example:8080/get.php", "http://panel.example:8080"},
		{"https://panel.example:443/some/path/", "https://panel.example:443"},
		{"panel.example:8080", "http://panel.example:8080"},
		{"panel.example", "http://panel.example"},
	}
	for _, tc := range cases {
		got, err := xtream.NormalizeBase(tc.in)
		if err != nil {
			t.Errorf("NormalizeBase(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeBase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"", "ftp://host", "http://"} {
		if _, err := xtream.NormalizeBase(bad); err == nil {
			t.Errorf("NormalizeBase(%q): expected error", bad)
		}
	}
}

func TestAuthenticate(t *testing.T) {
	_, c := newPanel(t, fakeprovider.ModeNormal)
	acct, err := c.Authenticate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if acct.Auth != 1 {
		t.Errorf("Auth = %d, want 1", acct.Auth)
	}
	if acct.Status != "Active" {
		t.Errorf("Status = %q", acct.Status)
	}
	if acct.MaxConnections != 3 || !acct.ProviderMaxKnown {
		t.Errorf("MaxConnections = %d (known %v), want 3", acct.MaxConnections, acct.ProviderMaxKnown)
	}
	if acct.ActiveCons != 1 {
		t.Errorf("ActiveCons = %d", acct.ActiveCons)
	}
	want := time.Unix(1893456000, 0).UTC()
	if !acct.ExpDate.Equal(want) {
		t.Errorf("ExpDate = %v, want %v", acct.ExpDate, want)
	}
}

func TestAuthenticateRejectsBadCredentials(t *testing.T) {
	fp := fakeprovider.New()
	ts := httptest.NewServer(fp.Handler())
	t.Cleanup(ts.Close)

	c, err := xtream.NewClient(ts.URL, fp.Username, "wrong-password", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Authenticate(context.Background())
	if !errors.Is(err, xtream.ErrNotAuthenticated) {
		t.Fatalf("wrong password: err = %v, want ErrNotAuthenticated", err)
	}

	// user_info.auth as 0 and as "0" must both be rejected.
	for _, body := range []string{
		`{"user_info":{"auth":0,"status":"Banned"}}`,
		`{"user_info":{"auth":"0"}}`,
		`{"user_info":{}}`,
	} {
		fp.Override("", []byte(body))
		_, err = c.Authenticate(context.Background())
		if !errors.Is(err, xtream.ErrNotAuthenticated) {
			t.Errorf("auth body %s: err = %v, want ErrNotAuthenticated", body, err)
		}
	}
}

// Section 4.1: numbers sent as strings.
func TestNumbersSentAsStrings(t *testing.T) {
	_, normal := newPanel(t, fakeprovider.ModeNormal)
	_, strPanel := newPanel(t, fakeprovider.ModeNumbersAsStrings)

	wantMovies, _, err := normal.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gotMovies, skipped, err := strPanel.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	compare(t, wantMovies, gotMovies)

	wantSeries, _, err := normal.SeriesList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gotSeries, _, err := strPanel.SeriesList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	compareSeries(t, wantSeries, gotSeries)

	// Account fields arrive as strings too.
	acct, err := strPanel.Authenticate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if acct.Auth != 1 || acct.MaxConnections != 3 {
		t.Errorf("account from stringified panel: auth=%d max=%d", acct.Auth, acct.MaxConnections)
	}
	if !acct.ExpDate.Equal(time.Unix(1893456000, 0).UTC()) {
		t.Errorf("ExpDate = %v", acct.ExpDate)
	}
}

// Section 4.1: strings sent as numbers.
func TestStringsSentAsNumbers(t *testing.T) {
	fp, c := newPanel(t, fakeprovider.ModeNormal)
	fp.Override("get_vod_streams", []byte(`[
		{"stream_id":"101","name":"String ID","category_id":7,"rating":"6.5","added":"1600000000","container_extension":"mkv"},
		{"stream_id":102,"name":"Number ID","category_id":"8","rating":7.5,"added":1600086400,"container_extension":"mp4"}
	]`))
	movies, skipped, err := c.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 || len(movies) != 2 {
		t.Fatalf("got %d movies, skipped %d", len(movies), skipped)
	}
	if movies[0].ID != "101" || movies[0].Rating != 6.5 || movies[0].Added.Unix() != 1600000000 {
		t.Errorf("movie 0 = %+v", movies[0])
	}
	if movies[1].ID != "102" || movies[1].Rating != 7.5 || movies[1].Added.Unix() != 1600086400 {
		t.Errorf("movie 1 = %+v", movies[1])
	}
}

// Section 4.1: null, "" or a missing key for any optional field.
func TestNullEmptyMissingFields(t *testing.T) {
	fp, c := newPanel(t, fakeprovider.ModeNormal)
	fp.Override("get_vod_streams", []byte(`[
		{"stream_id":"101","name":"Nulls","rating":null,"added":null,"stream_icon":null,"category_id":null,"container_extension":null},
		{"stream_id":"102","name":"Empties","rating":"","added":"","stream_icon":"","category_id":"","container_extension":""},
		{"stream_id":"103","name":"Missing"}
	]`))
	movies, skipped, err := c.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 || len(movies) != 3 {
		t.Fatalf("got %d movies, skipped %d, want 3/0", len(movies), skipped)
	}
	for _, m := range movies {
		if m.HasRating || m.Rating != 0 || !m.Added.IsZero() || m.Extension != "" || m.PosterURL != "" {
			t.Errorf("movie %s should have empty optionals: %+v", m.ID, m)
		}
	}
	if movies[0].Year != 0 || movies[1].CategoryID != "" {
		t.Errorf("unexpected values: %+v %+v", movies[0], movies[1])
	}

	// The generated catalog with fields cycled through null/""/missing
	// must still decode completely.
	_, c2 := newPanel(t, fakeprovider.ModeNullsAndEmpty)
	movies, skipped, err = c2.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 || len(movies) != 3 {
		t.Fatalf("nullified panel: got %d movies, skipped %d", len(movies), skipped)
	}
}

// Section 4.1: [] where an object is expected.
func TestEmptyArrayForObject(t *testing.T) {
	_, c := newPanel(t, fakeprovider.ModeEmptyArrayForObject)
	// server_info is [] now; authentication must still work.
	if _, err := c.Authenticate(context.Background()); err != nil {
		t.Fatal(err)
	}
	info, err := c.SeriesInfo(context.Background(), "201")
	if err != nil {
		t.Fatal(err)
	}
	// info was []: the plot stays empty but episodes still parse.
	if info.Plot != "" {
		t.Errorf("Plot = %q, want empty", info.Plot)
	}
	if len(info.Episodes) != 3 || info.Skipped != 0 {
		t.Errorf("episodes = %d, skipped = %d, want 3/0", len(info.Episodes), info.Skipped)
	}
}

// Section 4.1: episodes as an object keyed by season number.
func TestEpisodesObjectKeyedBySeason(t *testing.T) {
	_, c := newPanel(t, fakeprovider.ModeNormal)
	info, err := c.SeriesInfo(context.Background(), "201")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Episodes) != 3 {
		t.Fatalf("got %d episodes, want 3", len(info.Episodes))
	}
	want := []struct {
		id, title   string
		num, season int
	}{
		{"20101", "Pilot", 1, 1},
		{"20102", "Second", 2, 1},
		{"20103", "Third", 3, 2},
	}
	for i, w := range want {
		ep := info.Episodes[i]
		if ep.ID != w.id || ep.Title != w.title || ep.EpisodeNum != w.num || ep.Season != w.season {
			t.Errorf("episode %d = %+v, want %s/%d/s%d", i, ep, w.id, w.num, w.season)
		}
	}
	if info.Skipped != 0 {
		t.Errorf("skipped = %d", info.Skipped)
	}
	if info.Plot == "" {
		t.Error("plot missing")
	}
}

// Section 4.1: episodes as an array of arrays.
func TestEpisodesAsArrayOfArrays(t *testing.T) {
	_, c := newPanel(t, fakeprovider.ModeEpisodesAsArray)
	info, err := c.SeriesInfo(context.Background(), "201")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Episodes) != 3 {
		t.Fatalf("got %d episodes, want 3", len(info.Episodes))
	}
	// The array form carries no season key; the season comes from the
	// episode's own field or stays 0 (see PROGRESS.md).
	for i, ep := range info.Episodes {
		if ep.Season != 0 {
			t.Errorf("episode %d season = %d, want 0", i, ep.Season)
		}
	}
	if info.Episodes[0].Title != "Pilot" {
		t.Errorf("first episode = %+v", info.Episodes[0])
	}

	// A mixed array of episode objects and arrays must also decode.
	fp := fakeprovider.New()
	ts := httptest.NewServer(fp.Handler())
	t.Cleanup(ts.Close)
	fp.Override("get_series_info", []byte(`{
		"episodes": [
			{"id":"1","title":"Loose","episode_num":9},
			[{"id":"2","title":"Nested","season":3,"episode_num":1}]
		]
	}`))
	c2, _ := xtream.NewClient(ts.URL, fp.Username, fp.Password, "")
	info, err = c2.SeriesInfo(context.Background(), "201")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Episodes) != 2 || info.Episodes[1].Season != 3 || info.Skipped != 0 {
		t.Errorf("mixed episodes = %+v skipped=%d", info.Episodes, info.Skipped)
	}
}

// Section 4.1: dates as Unix seconds or YYYY-MM-DD.
func TestDatesUnixAndDateText(t *testing.T) {
	_, textPanel := newPanel(t, fakeprovider.ModeDatesAsText)
	movies, _, err := textPanel.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(movies) != 3 {
		t.Fatalf("got %d movies", len(movies))
	}
	// The date form keeps the day but loses the time of day, so only
	// the date can be compared.
	if got := movies[0].Added.Format("2006-01-02"); got != "2020-09-13" {
		t.Errorf("added = %s, want 2020-09-13 (from unix 1600000000)", got)
	}

	fp := fakeprovider.New()
	ts := httptest.NewServer(fp.Handler())
	t.Cleanup(ts.Close)
	fp.Override("", []byte(`{"user_info":{"auth":1,"exp_date":"2030-01-01"},"server_info":{}}`))
	c, _ := xtream.NewClient(ts.URL, fp.Username, fp.Password, "")
	acct, err := c.Authenticate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC); !acct.ExpDate.Equal(want) {
		t.Errorf("ExpDate = %v, want %v", acct.ExpDate, want)
	}
}

// Section 4.1: one malformed entry in a list: skip it, count it, keep
// the rest.
func TestMalformedEntrySkippedAndCounted(t *testing.T) {
	fp, c := newPanel(t, fakeprovider.ModeNormal)
	fp.Override("get_vod_streams", []byte(`[
		{"stream_id":"101","name":"Keep me"},
		"this is not an object",
		{"stream_id":"102","name":"Keep me too"},
		42,
		["also","not","an","object"]
	]`))
	movies, skipped, err := c.Movies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 3 {
		t.Errorf("skipped = %d, want 3", skipped)
	}
	if len(movies) != 2 || movies[0].ID != "101" || movies[1].ID != "102" {
		t.Errorf("movies = %+v", movies)
	}

	// The generated mode injects one bad entry into the first list.
	_, c2 := newPanel(t, fakeprovider.ModeMalformedEntry)
	cats, skipped, err := c2.MovieCategories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 1 || len(cats) != 2 {
		t.Errorf("categories = %d, skipped = %d, want 2/1", len(cats), skipped)
	}
}

func TestUnknownSeriesHasNoEpisodes(t *testing.T) {
	_, c := newPanel(t, fakeprovider.ModeNormal)
	info, err := c.SeriesInfo(context.Background(), "999")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Episodes) != 0 {
		t.Errorf("episodes = %+v, want none", info.Episodes)
	}
}

func TestConnectionLimitRefuses(t *testing.T) {
	fp := fakeprovider.New()
	fp.Limit = 1
	gate := make(chan struct{})
	fp.Stall = gate
	ts := httptest.NewServer(fp.Handler())
	t.Cleanup(ts.Close)
	c, _ := xtream.NewClient(ts.URL, fp.Username, fp.Password, "")

	// One request holds the single slot while stalled.
	type result struct{ err error }
	first := make(chan result, 1)
	go func() {
		_, err := c.Authenticate(context.Background())
		first <- result{err}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for fp.Connections() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fp.Connections() != 1 {
		t.Fatalf("held connections = %d, want 1", fp.Connections())
	}

	// The second request must be refused while the slot is taken.
	_, err := c.Authenticate(context.Background())
	if err == nil {
		t.Fatal("expected the second request to be refused")
	}

	close(gate)
	if r := <-first; r.err != nil {
		t.Fatalf("first request: %v", r.err)
	}
	if fp.Connections() != 0 {
		t.Errorf("Connections = %d, want 0 after release", fp.Connections())
	}
	if _, err := c.Authenticate(context.Background()); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

func compare(t *testing.T, want, got []xtream.Movie) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("got %d movies, want %d", len(got), len(want))
	}
	for i := range want {
		w, g := want[i], got[i]
		if w.ID != g.ID || w.Name != g.Name || w.CategoryID != g.CategoryID ||
			w.Rating != g.Rating || w.HasRating != g.HasRating ||
			w.Added.Unix() != g.Added.Unix() || w.Extension != g.Extension ||
			w.PosterURL != g.PosterURL || w.Year != g.Year {
			t.Errorf("movie %d: got %+v, want %+v", i, g, w)
		}
	}
}

func compareSeries(t *testing.T, want, got []xtream.Series) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("got %d series, want %d", len(got), len(want))
	}
	for i := range want {
		w, g := want[i], got[i]
		if w.ID != g.ID || w.Name != g.Name || w.Rating != g.Rating ||
			w.Added.Unix() != g.Added.Unix() || w.EpisodeCount != g.EpisodeCount ||
			w.Year != g.Year {
			t.Errorf("series %d: got %+v, want %+v", i, g, w)
		}
	}
}
