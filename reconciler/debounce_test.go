package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/events"

	"github.com/marvinvr/docktail/docker"
	apptypes "github.com/marvinvr/docktail/types"
)

// runWithEvents runs the loop against a fake Docker that streams the given
// event actions in bursts (one slice per burst, gap between bursts) and
// returns how many reconciles ran, including the initial one.
func runWithEvents(t *testing.T, bursts [][]events.Action, gap time.Duration, debounce, maxDelay, wait time.Duration) int32 {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1.47/events" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		for i, burst := range bursts {
			if i > 0 {
				time.Sleep(gap)
			}
			for _, action := range burst {
				_ = enc.Encode(events.Message{Type: events.ContainerEventType, Action: action, Actor: events.Actor{ID: "0123456789abcdef"}})
			}
			w.(http.Flusher).Flush()
		}
		<-req.Context().Done()
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)
	t.Setenv("DOCKER_API_VERSION", "1.47")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	dc, err := docker.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dc.Close() }()

	var reconciles atomic.Int32
	r := NewReconciler(dc, nil, time.Hour)
	r.debounce, r.maxDelay = debounce, maxDelay
	r.listContainers = func(context.Context) ([]*apptypes.ContainerService, error) {
		reconciles.Add(1)
		return nil, nil
	}
	r.reconcileTailscale = func(context.Context, []*apptypes.ContainerService) error { return nil }

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	time.Sleep(wait)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
	return reconciles.Load()
}

func TestEventReconcilesCoalesced(t *testing.T) {
	stack := []events.Action{}
	for range 12 { // compose up of a 12-container stack: die, stop, start each
		stack = append(stack, events.ActionDie, events.ActionStop, events.ActionStart)
	}
	// Health and OOM events never trigger a reconcile.
	stack = append(stack, events.ActionHealthStatus, events.ActionOOM)

	t.Run("one burst is one reconcile", func(t *testing.T) {
		got := runWithEvents(t, [][]events.Action{stack}, 0, 100*time.Millisecond, time.Second, 600*time.Millisecond)
		if got != 2 { // initial + one for the burst
			t.Fatalf("reconciles = %d, want 2", got)
		}
	})

	t.Run("separate bursts reconcile separately", func(t *testing.T) {
		got := runWithEvents(t, [][]events.Action{{events.ActionStart}, {events.ActionStop}}, 400*time.Millisecond, 100*time.Millisecond, time.Second, 900*time.Millisecond)
		if got != 3 {
			t.Fatalf("reconciles = %d, want 3", got)
		}
	})

	t.Run("a steady stream still reconciles by maxDelay", func(t *testing.T) {
		var bursts [][]events.Action
		for range 12 {
			bursts = append(bursts, []events.Action{events.ActionRestart})
		}
		// Events every 50ms never leave a 200ms quiet gap; maxDelay forces
		// a reconcile anyway.
		got := runWithEvents(t, bursts, 50*time.Millisecond, 200*time.Millisecond, 300*time.Millisecond, 500*time.Millisecond)
		if got < 2 {
			t.Fatalf("reconciles = %d, want the steady stream to reconcile before it ends", got)
		}
	})
}
