// Command fakeprovider serves a generated fake Xtream panel for
// trying the interface by hand (spec section 11): 200,000 movies and
// 5,000 series by default. The credentials are fake; nothing here is
// a real provider.
//
//	go run ./cmd/fakeprovider            # listens on :8788
//
// Add the source in VODka with the printed URL, username and
// password.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vodka/internal/fakeprovider"
)

func main() {
	listen := flag.String("listen", ":8788", "address to listen on")
	movies := flag.Int("movies", 200000, "number of generated movies")
	series := flag.Int("series", 5000, "number of generated series")
	flag.Parse()

	if *movies < 0 || *series < 0 {
		fmt.Fprintln(os.Stderr, "counts must not be negative")
		os.Exit(1)
	}

	s := fakeprovider.New()
	s.Movies = *movies
	s.Series = *series

	srv := &http.Server{
		Addr:              *listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("fake provider listening on %s (player_api.php)", *listen)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	fmt.Printf("Add this source in VODka:\n")
	fmt.Printf("  URL:      http://localhost%s\n", *listen)
	fmt.Printf("  Username: %s\n", s.Username)
	fmt.Printf("  Password: %s\n", s.Password)
	fmt.Printf("Catalog: %d movies, %d series (generated, served on demand)\n", s.Movies, s.Series)
	fmt.Printf("Note: every request builds the whole list; large counts answer slowly.\n")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err != nil {
			log.Fatal(err)
		}
	case <-sigCh:
		log.Print("shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}
}
