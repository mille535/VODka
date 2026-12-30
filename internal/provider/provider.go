// Package provider holds the shared types used by every source
// implementation (Xtream, M3U) and by the library refresh.
package provider

// Item kinds, matching the items.kind CHECK constraint.
const (
	KindMovie   = "movie"
	KindSeries  = "series"
	KindEpisode = "episode"
)

// Category is a provider category of movies or series. ExternalID is
// stable across refreshes.
type Category struct {
	Kind       string // "movie" or "series"
	ExternalID string
	Name       string
}

// Item is one library entry as produced by a source refresh.
type Item struct {
	Kind               string // movie, series or episode
	ExternalKey        string
	ParentExternalKey  string // episodes: the series key
	CategoryExternalID string
	Title              string
	Year               int // 0 = unknown
	Rating             float64
	HasRating          bool
	AddedAt            int64 // unix seconds, 0 = unknown
	Season             int
	Episode            int
	Extension          string
	PosterURL          string
	StreamURL          string // M3U items only; never stored for Xtream
}
