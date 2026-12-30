package fakeprovider

// M3U host for the fake provider (spec section 11). The playlist is
// generated on the fly and streamed to the response, so tests can ask
// for any size without buffering it in memory. Stream URLs point at a
// placeholder host: the library only stores them, nothing downloads
// them during a refresh.

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// M3UOptions configures a generated playlist.
type M3UOptions struct {
	Movies       int // entries under /movie/
	Episodes     int // entries under /series/ with S01Exx markers
	Live         int // entries under /live/ (.ts), skipped by the library
	Unrecognized int // entries with an unsupported extension, skipped
	TitlePad     int // pads every title to at least this many bytes
	IDOffset     int // added to every generated ID, so batches do not collide
}

const streamHost = "http://stream.example"

// WriteM3U writes a generated playlist to w and returns the number of
// entries written. Titles are padded when TitlePad is set so a test
// can reach a large playlist size with fewer rows.
func WriteM3U(w io.Writer, opts M3UOptions) (int, error) {
	n := 0
	pad := func(s string) string {
		if len(s) >= opts.TitlePad {
			return s
		}
		return strings.Repeat("f", opts.TitlePad-len(s)) + s
	}
	write := func(format string, args ...any) error {
		_, err := fmt.Fprintf(w, format, args...)
		return err
	}
	if err := write("#EXTM3U\n"); err != nil {
		return 0, err
	}
	for i := 0; i < opts.Movies; i++ {
		id := opts.IDOffset + 1000 + i
		title := pad(fmt.Sprintf("Movie %06d (2019)", i))
		if err := write("#EXTINF:-1 tvg-id=\"\" tvg-name=%q tvg-logo=\"http://fake.example/%d.jpg\" group-title=\"Movies\",%s\n%s/movie/tester/s3cret/%d.mkv\n",
			title, id, title, streamHost, id); err != nil {
			return n, err
		}
		n++
	}
	for i := 0; i < opts.Episodes; i++ {
		// Episode numbers stay at three digits or fewer: the parser
		// recognizes SxxExx markers with up to three episode digits.
		// Larger playlists wrap the numbers around; the external keys
		// (the URL segments) stay unique.
		id := opts.IDOffset + 5000 + i
		num := i%999 + 1
		// The title keeps a constant width (%03d on both numbers) so
		// the padding filler does not vary with the episode number;
		// otherwise every filler width would look like a different
		// show name and split the series apart.
		title := pad(fmt.Sprintf("Fake Show S01E%03d Episode %03d", num, num))
		if err := write("#EXTINF:-1 tvg-id=\"\" tvg-name=%q group-title=\"Shows\",%s\n%s/series/tester/s3cret/%d.mp4\n",
			title, title, streamHost, id); err != nil {
			return n, err
		}
		n++
	}
	for i := 0; i < opts.Live; i++ {
		title := pad(fmt.Sprintf("Live Channel %d", i))
		if err := write("#EXTINF:-1 tvg-name=%q group-title=\"Live\",%s\n%s/live/tester/s3cret/%d.ts\n",
			title, title, streamHost, opts.IDOffset+9000+i); err != nil {
			return n, err
		}
		n++
	}
	for i := 0; i < opts.Unrecognized; i++ {
		title := pad(fmt.Sprintf("Odd File %d", i))
		if err := write("#EXTINF:-1 tvg-name=%q group-title=\"Misc\",%s\n%s/download/tester/s3cret/%d.xyz\n",
			title, title, streamHost, opts.IDOffset+7000+i); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// PlaylistHandler returns a handler that serves a generated playlist
// at every path, imitating an M3U host.
func (s *Server) PlaylistHandler(opts M3UOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-mpegurl")
		if _, err := WriteM3U(w, opts); err != nil {
			// The response is already started; the client sees a
			// truncated playlist, which is a legitimate failure.
			return
		}
	})
}
