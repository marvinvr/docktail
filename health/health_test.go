package health

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	expect := func(name string, now time.Time, healthy bool, fragment string) {
		t.Helper()
		ok, msg := Check(path, now)
		if ok != healthy || !strings.Contains(msg, fragment) {
			t.Fatalf("%s: got %v %q, want %v containing %q", name, ok, msg, healthy, fragment)
		}
	}

	expect("missing file", time.Now(), false, "no status file")

	tr := NewTracker(path, "1.2.3", time.Minute, zerolog.Nop())
	write := func() {
		t.Helper()
		if err := tr.write(); err != nil {
			t.Fatal(err)
		}
	}
	write()
	now := time.Now()
	expect("fresh start", now, true, "cloud not configured")
	expect("fresh start", now, true, "starting")

	// The loop never finished a cycle, long past the budget.
	tr.status.StartedAt = now.Add(-10 * time.Minute)
	write()
	expect("stalled at start", now, false, "stalled")

	// One failure to reach Docker is a blip; two in a row are not.
	tr.ReconcileDone(errors.New("docker unreachable"), true)
	write()
	expect("one docker failure", now, true, "docker unreachable")
	tr.ReconcileDone(errors.New("docker unreachable"), true)
	write()
	expect("two docker failures", now, false, "Docker unreachable")

	// A per-service failure keeps DockTail healthy.
	tr.ReconcileDone(errors.New("service configuration error"), false)
	write()
	expect("service error", now, true, "with errors")

	// The cloud link is reported, never decisive.
	tr.ReconcileDone(nil, false)
	tr.SetCloudSource(func() *Cloud { return &Cloud{State: CloudRejected, Since: now, Reason: "invalid_key"} })
	write()
	expect("cloud rejected", now, true, "cloud rejected")

	// An unreachable tailscaled socket is unhealthy.
	tr.SetTailscaleProbe(func() error { return errors.New("socket gone") })
	write()
	expect("tailscale down", now, false, "socket gone")
	tr.SetTailscaleProbe(func() error { return nil })
	write()
	expect("tailscale back", now, true, "healthy")

	// A process that stopped rewriting the file is unhealthy.
	expect("stale file", now.Add(2*time.Minute), false, "not updated")
}

func TestHealthCloudflareSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	tr := NewTracker(path, "1.2.3", time.Minute, zerolog.Nop())
	tr.ReconcileDone(nil, false)
	now := time.Now()
	check := func() (bool, string) {
		t.Helper()
		if err := tr.write(); err != nil {
			t.Fatal(err)
		}
		return Check(path, now)
	}

	// Without the provider: no section, and the summary is exactly what it
	// was before Cloudflare existed.
	ok, without := check()
	if !ok || strings.Contains(without, "cloudflare") {
		t.Fatalf("without provider: %v %q", ok, without)
	}
	if s := tr.snapshot(); s.Cloudflare != nil {
		t.Fatalf("status has a cloudflare section without the provider: %+v", s.Cloudflare)
	}
	wantPrefix := "healthy: last reconcile "
	if !strings.HasPrefix(without, wantPrefix) || !strings.HasSuffix(without, "; cloud not configured") {
		t.Fatalf("summary without provider changed: %q", without)
	}

	cf := &Cloudflare{State: "ok", Key: "3f9a1c2e", TunnelID: "t-1", TunnelName: "docktail-nas-3f9a1c2e", Connections: 2, Routes: 3}
	tr.SetCloudflareSource(func() *Cloudflare { return cf })
	ok, with := check()
	if !ok || with != without+"; cloudflare ok (docktail-nas-3f9a1c2e, 2 connections, 3 routes)" {
		t.Fatalf("with provider: %v %q", ok, with)
	}
	if s := tr.snapshot(); s.Cloudflare == nil || *s.Cloudflare != *cf {
		t.Fatalf("status cloudflare section = %+v", s.Cloudflare)
	}

	// A warning shows up next to the state without failing the check.
	cf = &Cloudflare{State: "degraded", TunnelName: "home", Connections: 8, Routes: 3, Warning: "connectors at 2 origin addresses"}
	if ok, msg := check(); !ok || !strings.HasSuffix(msg, "; cloudflare degraded (home, 8 connections, 3 routes) (warning: connectors at 2 origin addresses)") {
		t.Fatalf("with a warning: %v %q", ok, msg)
	}

	// The provider never decides the verdict.
	cf = &Cloudflare{State: "error", Key: "3f9a1c2e", LastError: "API unreachable"}
	ok, msg := check()
	if !ok || !strings.Contains(msg, "cloudflare error (no tunnel yet, 0 connections, 0 routes)") {
		t.Fatalf("provider error: %v %q", ok, msg)
	}
	tr.ReconcileDone(errors.New("cloudflare: API unreachable"), false)
	ok, msg = check()
	if !ok || !strings.HasPrefix(msg, "healthy, with errors") {
		t.Fatalf("cloudflare reconcile error: %v %q", ok, msg)
	}
	// An unhealthy verdict from another cause still carries the section.
	tr.SetTailscaleProbe(func() error { return errors.New("socket gone") })
	ok, msg = check()
	if ok || !strings.Contains(msg, "; cloudflare error") {
		t.Fatalf("tailscale down: %v %q", ok, msg)
	}
}
