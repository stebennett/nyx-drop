package metrics

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type countSource struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
}

func (s *countSource) Counts(context.Context) (int, int, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 1 {
		close(s.entered)
		<-s.release
	}
	return call, 0, nil
}

func TestRefreshCountsCannotPublishStaleSnapshotLast(t *testing.T) {
	m := New(prometheus.NewRegistry())
	s := &countSource{entered: make(chan struct{}), release: make(chan struct{})}
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- m.RefreshSiteCounts(context.Background(), s) }()
	<-s.entered
	go func() { second <- m.RefreshSiteCounts(context.Background(), s) }()
	// A concurrent refresh must not query or publish past the first snapshot.
	select {
	case <-second:
		t.Fatal("second refresh overtook the first")
	case <-time.After(10 * time.Millisecond):
	}
	close(s.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.SitesActive); got != 2 {
		t.Fatalf("sites_active=%v, want newest snapshot", got)
	}
}

func TestNew_RegistersCollectors(t *testing.T) {
	reg := prometheus.NewRegistry()
	New(reg)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error: %v", err)
	}

	var haveGoGoroutines, haveProcess bool
	for _, f := range families {
		switch {
		case f.GetName() == "go_goroutines":
			haveGoGoroutines = true
		case strings.HasPrefix(f.GetName(), "process_"):
			haveProcess = true
		}
	}
	if !haveGoGoroutines {
		t.Error("expected go_goroutines metric to be registered")
	}
	if !haveProcess {
		t.Error("expected a process_* metric to be registered")
	}
}

func TestHTTPDuration_Observes(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)

	m.HTTPDuration.WithLabelValues("app").Observe(0.042)

	if got := testutil.CollectAndCount(m.HTTPDuration); got != 1 {
		t.Errorf("CollectAndCount(HTTPDuration) = %d, want 1", got)
	}
}
