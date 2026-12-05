package library

import (
	"github.com/cplieger/plexapi/v3"
)

// Library types recognised by the exporter. Values match the Plex
// server's "type" field on a library directory; they are part of the
// frozen wire/log/metric contract and must not change.
const (
	TypeMovie     = "movie"
	TypeShow      = "show"
	TypeArtist    = "artist"
	typePhoto     = "photo"
	TypeHomevideo = "homevideo"
)

// Session media types observed in Plex playback notifications.
const (
	TypeEpisode = "episode"
	TypeTrack   = "track"
)

// Plex API identifiers and feature types.
const (
	pluginIdentifier = "com.plexapp.plugins.library"
	featureContent   = "content"
	countLabelItems  = "items"
)

// MaxLibraries bounds the number of library sections the exporter tracks and
// emits metrics for. Like the tracked-session bound, it caps Prometheus label
// cardinality (one series set per library) against a compromised or buggy Plex
// server returning an unbounded list of distinct numeric section IDs in
// /media/providers.
const MaxLibraries = 256

// Library is a Plex library (section) entry. Fields are exported
// because consumers elsewhere in the exporter read them directly.
//
// ItemsCount is only meaningful when ItemsKnown is set: a library emptied to
// exactly zero items and a library whose count was never read both hold 0, and
// only the first may be published. The zero value is therefore "never read",
// which is the correct state for a freshly built entry.
type Library struct {
	ID, Name, Type string
	DurationTotal  int64
	StorageTotal   int64
	ItemsCount     int64
	ItemsKnown     bool
}

// IsType reports whether t is a library type the exporter emits
// metrics for.
func IsType(t string) bool {
	switch t {
	case TypeMovie, TypeShow, TypeArtist, typePhoto, TypeHomevideo:
		return true
	}
	return false
}

// ContentTypeLabel returns the plural noun used as the
// "content_type" Prometheus label for libraries of libType.
func ContentTypeLabel(libType string) string {
	switch libType {
	case TypeMovie:
		return "movies"
	case TypeShow:
		return "episodes"
	case TypeArtist:
		return "tracks"
	case typePhoto:
		return "photos"
	default:
		return countLabelItems
	}
}

// Build extracts library entries from the media providers response,
// preserving existing item counts from prevItems. A section absent from
// prevItems has never had its count read, so it comes back with ItemsKnown
// false rather than a count of zero. refused counts the library directories
// dropped because plexapi reads their id as no rating key; the caller owns
// the diagnostic, since a dropped directory publishes no plex_library_*
// series of any kind.
func Build(providers *plexapi.MediaProviders, prevItems map[string]int64) (libs []Library, refused int) {
	for _, p := range providers.MediaProviders {
		if p.Identifier != pluginIdentifier {
			continue
		}
		for _, f := range p.Features {
			if f.Type != featureContent {
				continue
			}
			for _, d := range f.Directories {
				count, known := prevItems[d.ID]
				var dropped int
				libs, dropped = appendLibrary(libs, &Library{
					ID: d.ID, Name: d.Title, Type: d.Type,
					DurationTotal: d.DurationTotal, StorageTotal: d.StorageTotal,
					ItemsCount: count, ItemsKnown: known,
				})
				refused += dropped
			}
		}
	}
	return libs, refused
}

// appendLibrary appends lib to libs when lib is a library section the
// exporter emits metrics for and the MaxLibraries cap has not yet been
// reached, returning the (possibly unchanged) slice and 1 when a refused id
// is the reason it was dropped. The id reaches CountSectionItems and
// WalkSectionItems as a plexapi.RatingKey, so its Validate is the one check.
// The cap's own drops are counted by plex_library_walk_skipped_libraries and
// are not a refusal.
func appendLibrary(libs []Library, lib *Library) (kept []Library, refused int) {
	if !IsType(lib.Type) {
		return libs, 0
	}
	if plexapi.RatingKey(lib.ID).Validate() != nil {
		return libs, 1
	}
	if len(libs) >= MaxLibraries {
		return libs, 0
	}
	return append(libs, *lib), 0
}

// ItemCountTypes returns the Plex metadata-type IDs to try in order for
// the given library type's item count. 0 means no type filter (the
// default path), matching plexapi.CountSectionItems's contract.
func ItemCountTypes(libType string) []int {
	switch libType {
	case TypeShow:
		return []int{4} // episodes
	case TypeArtist:
		return []int{10, 7, 0} // tracks, fallback, default
	default:
		return []int{0}
	}
}
