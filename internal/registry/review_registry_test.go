package registry

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReviewPublicPageViewCounter(t *testing.T) {
	r := New()
	_, err := r.Register("https://github.com/example/project.git", "demo", "main", "github", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := r.ListPublicPage(0, 12, "")
	if len(page) != 1 {
		t.Fatalf("expected 1 site, got %d", len(page))
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); <-start; r.IncrementViews("demo") }()
	close(start)
	v := page[0].Views
	wg.Wait()
	if v != 0 {
		t.Errorf("page did not retain the original view count: %d", v)
	}
}

type reviewStore struct {
	Store
	n                atomic.Int32
	entered, release chan struct{}
}

func (s *reviewStore) Save(snapshot []stateRecord) error {
	if s.n.Add(1) == 1 {
		close(s.entered)
		select {
		case <-s.release:
		case <-time.After(time.Second): // A serialized writer may be waiting for this save.
		}
	}
	return s.Store.Save(snapshot)
}

type failedReviewStore struct{ Store }

func (failedReviewStore) Save([]stateRecord) error { return errors.New("test write failure") }
func TestReviewFailedWrite(t *testing.T) {
	r := New()
	if _, err := r.Register("https://github.com/example/project.git", "demo", "main", "github", nil, false); err != nil {
		t.Fatal(err)
	}
	r.store = failedReviewStore{}
	if err := r.SetHidden("demo", true); err == nil {
		t.Error("SetHidden reported success on failed Save")
	}
}

func TestReviewPersistence(t *testing.T) {
	r := New()
	r.SetMaxSites(2)
	_, e := r.Register("https://github.com/example/project.git", "a", "main", "github", nil, false)
	if e != nil {
		t.Fatal(e)
	}
	s := &reviewStore{Store: newFileStore(t.TempDir() + "/state.json"), entered: make(chan struct{}), release: make(chan struct{})}
	r.store = s
	r.IncrementViews("a")
	done := make(chan struct{})
	go func() { r.Flush(); close(done) }()
	select {
	case <-s.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("flush not started")
	}
	if err := r.SetHidden("a", true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Register("https://github.com/example/demo.git", "b", "main", "github", nil, false); err != nil {
		t.Fatal(err)
	}
	close(s.release)
	<-done
	rows, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("disk records: %+v", rows)
	if len(rows) != 2 {
		t.Errorf("expected two persisted sites, got %d", len(rows))
	}
	for _, rec := range rows {
		if rec.PathID == "a" && !rec.Hidden {
			t.Error("expected hidden=true")
		}
	}
}
