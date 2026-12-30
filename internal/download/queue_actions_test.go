package download

import (
	"context"
	"testing"

	"vodka/internal/fakeprovider"
)

// QueueItem order is insertion order; Move reorders unfinished jobs.
func TestMoveAndRemove(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("move"))
	// Queue a second item for the same movie fixture by inserting a row.
	if _, err := fixture.db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url)
		VALUES (2,1,'movie','2','Second','second','second','mkv','http://fake.example/2.mkv')`); err != nil {
		t.Fatal(err)
	}
	second, err := fixture.engine.QueueItem(context.Background(), 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.Move(second, "top"); err != nil {
		t.Fatal(err)
	}
	var firstPos, secondPos int64
	if err := fixture.db.QueryRow(`SELECT position FROM jobs WHERE id=?`, fixture.jobID).Scan(&firstPos); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.QueryRow(`SELECT position FROM jobs WHERE id=?`, second).Scan(&secondPos); err != nil {
		t.Fatal(err)
	}
	if secondPos != 1 || firstPos != 2 {
		t.Fatalf("positions after move_top: first=%d second=%d, want 2 and 1", firstPos, secondPos)
	}
	if err := fixture.engine.Remove(second); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := fixture.db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("jobs after remove = %d, want 1", count)
	}
	if err := fixture.engine.Move(9999, "top"); err != ErrJobNotFound {
		t.Fatalf("move unknown job = %v, want ErrJobNotFound", err)
	}
}
