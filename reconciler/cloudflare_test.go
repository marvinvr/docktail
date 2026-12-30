package reconciler

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/rs/zerolog"

	"github.com/marvinvr/docktail/cloudflare"
	"github.com/marvinvr/docktail/health"
	apptypes "github.com/marvinvr/docktail/types"
)

// fakeProvider records every Reconcile call and returns err.
type fakeProvider struct {
	mu    sync.Mutex
	calls [][]cloudflare.Route
	err   error
}

func (p *fakeProvider) Reconcile(_ context.Context, routes []cloudflare.Route) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, routes)
	return p.err
}

func (p *fakeProvider) Status() cloudflare.Status {
	return cloudflare.Status{State: cloudflare.StateOK}
}

func (p *fakeProvider) Outcomes() []cloudflare.RouteOutcome { return nil }

func (p *fakeProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

type countingObserver struct{ reconciles int }

func (o *countingObserver) OnReconcile(context.Context, []*apptypes.ContainerService) { o.reconciles++ }
func (o *countingObserver) OnEvent(context.Context, events.Message)                   {}

// testReconciler wires a reconciler to stubs: Docker lists one service,
// Tailscale fails with tsErr, Cloudflare routes come from routesErr/route.
func testReconciler(tsErr, routesErr error, p *fakeProvider) (*Reconciler, *int, *countingObserver) {
	tsCalls := 0
	obs := &countingObserver{}
	r := NewReconciler(nil, nil, time.Hour)
	r.listContainers = func(context.Context) ([]*apptypes.ContainerService, error) {
		return []*apptypes.ContainerService{{ContainerName: "web", ServiceEnabled: true, ServiceName: "web"}}, nil
	}
	r.reconcileTailscale = func(context.Context, []*apptypes.ContainerService) error {
		tsCalls++
		return tsErr
	}
	r.SetObserver(obs)
	if p != nil {
		r.SetCloudflare(p, func(context.Context) ([]cloudflare.Route, error) {
			if routesErr != nil {
				return nil, routesErr
			}
			return []cloudflare.Route{{Hostname: "app.example.com", Service: "http://10.0.0.2:80"}}, nil
		})
	}
	return r, &tsCalls, obs
}

func TestProvidersIndependent(t *testing.T) {
	ctx := context.Background()
	tsErr := errors.New("tailscale broke")
	cfErr := errors.New("cloudflare broke")

	t.Run("tailscale fails, cloudflare still runs", func(t *testing.T) {
		p := &fakeProvider{}
		r, tsCalls, obs := testReconciler(tsErr, nil, p)
		err := r.Reconcile(ctx)
		if !errors.Is(err, tsErr) || *tsCalls != 1 || p.callCount() != 1 {
			t.Fatalf("err %v, tailscale calls %d, cloudflare calls %d", err, *tsCalls, p.callCount())
		}
		if errors.Is(err, ErrListContainers) {
			t.Fatal("a Tailscale failure became ErrListContainers")
		}
		if obs.reconciles != 0 {
			t.Fatal("observer told about a failed Tailscale step")
		}
	})

	t.Run("cloudflare fails, tailscale still runs", func(t *testing.T) {
		p := &fakeProvider{err: cfErr}
		r, tsCalls, obs := testReconciler(nil, nil, p)
		err := r.Reconcile(ctx)
		if !errors.Is(err, cfErr) || *tsCalls != 1 || p.callCount() != 1 {
			t.Fatalf("err %v, tailscale calls %d, cloudflare calls %d", err, *tsCalls, p.callCount())
		}
		if obs.reconciles != 1 {
			t.Fatalf("observer reconciles = %d, want 1 (the Tailscale step succeeded)", obs.reconciles)
		}
	})

	t.Run("both fail: errors joined", func(t *testing.T) {
		p := &fakeProvider{err: cfErr}
		r, _, _ := testReconciler(tsErr, nil, p)
		err := r.Reconcile(ctx)
		if !errors.Is(err, tsErr) || !errors.Is(err, cfErr) {
			t.Fatalf("err %v does not carry both errors", err)
		}
		if strings.Contains(err.Error(), "\n") {
			t.Fatalf("joined error spans lines: %q", err.Error())
		}
	})

	t.Run("route listing fails: provider not called", func(t *testing.T) {
		p := &fakeProvider{}
		r, tsCalls, _ := testReconciler(nil, errors.New("docker gone"), p)
		err := r.Reconcile(ctx)
		if p.callCount() != 0 {
			t.Fatal("provider called after a failed route listing (would remove every route)")
		}
		if !errors.Is(err, ErrListContainers) || *tsCalls != 1 {
			t.Fatalf("err %v (want ErrListContainers), tailscale calls %d", err, *tsCalls)
		}
	})

	t.Run("tailscale disabled", func(t *testing.T) {
		p := &fakeProvider{}
		r, tsCalls, obs := testReconciler(tsErr, nil, p)
		r.SetTailscaleEnabled(false)
		if err := r.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if *tsCalls != 0 || p.callCount() != 1 || obs.reconciles != 1 {
			t.Fatalf("tailscale calls %d, cloudflare calls %d, observer %d", *tsCalls, p.callCount(), obs.reconciles)
		}
		if got := p.calls[0]; len(got) != 1 || got[0].Hostname != "app.example.com" {
			t.Fatalf("provider got routes %+v", got)
		}
	})

	t.Run("no cloudflare: unchanged behaviour", func(t *testing.T) {
		r, tsCalls, obs := testReconciler(nil, nil, nil)
		if err := r.Reconcile(ctx); err != nil || *tsCalls != 1 || obs.reconciles != 1 {
			t.Fatalf("err %v, tailscale calls %d, observer %d", err, *tsCalls, obs.reconciles)
		}
	})

	t.Run("docker list fails: neither provider runs", func(t *testing.T) {
		p := &fakeProvider{}
		r, tsCalls, _ := testReconciler(nil, nil, p)
		r.listContainers = func(context.Context) ([]*apptypes.ContainerService, error) {
			return nil, errors.New("docker gone")
		}
		if err := r.Reconcile(ctx); !errors.Is(err, ErrListContainers) {
			t.Fatalf("err = %v, want ErrListContainers", err)
		}
		if *tsCalls != 0 || p.callCount() != 0 {
			t.Fatalf("tailscale calls %d, cloudflare calls %d", *tsCalls, p.callCount())
		}
	})
}

func TestCloudflareErrorStaysHealthy(t *testing.T) {
	p := &fakeProvider{err: errors.New("api.cloudflare.com unreachable")}
	r, _, _ := testReconciler(nil, nil, p)
	path := filepath.Join(t.TempDir(), "health.json")
	tracker := health.NewTracker(path, "test", time.Minute, zerolog.Nop())
	r.SetResultHook(func(err error) {
		tracker.ReconcileDone(err, errors.Is(err, ErrListContainers))
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); tracker.Run(ctx) }()
	defer func() { cancel(); <-done }()

	// Many failing cycles in a row: a Docker failure would turn unhealthy
	// after two, a Cloudflare failure never does.
	for range 5 {
		err := r.Reconcile(context.Background())
		if err == nil || errors.Is(err, ErrListContainers) {
			t.Fatalf("err = %v, want a Cloudflare error that is not ErrListContainers", err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ok, summary := health.Check(path, time.Now())
		if ok && strings.HasPrefix(summary, "healthy, with errors") && strings.Contains(summary, "cloudflare") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("health = %v %q, want healthy, with errors", ok, summary)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
