// Command fakecloudflare serves the fake Cloudflare API (cloudflare/cftest)
// for the Docker e2e test: the API under /client/v4 and the test hooks under
// /_fake. It needs no credentials and talks to nothing.
//
// Environment:
//
//	FAKE_CF_ADDR    listen address (default ":8080")
//	FAKE_CF_TOKEN   accepted API token (default "fake-cloudflare-token")
//	FAKE_CF_ZONES   zones to start with, "name:account,..." (default
//	                "example.com:e2eaccount,example.net:e2eaccount")
//
// POST /_fake/reset returns to these zones.
package main

import (
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func main() {
	addr := env("FAKE_CF_ADDR", ":8080")
	token := env("FAKE_CF_TOKEN", "fake-cloudflare-token")
	zones := env("FAKE_CF_ZONES", "example.com:e2eaccount,example.net:e2eaccount")

	fake := cftest.New(token)
	for _, z := range strings.Split(zones, ",") {
		name, account, ok := strings.Cut(strings.TrimSpace(z), ":")
		if !ok || name == "" || account == "" {
			log.Fatalf("FAKE_CF_ZONES: %q is not name:account", z)
		}
		fake.SeedZone(name, account)
	}
	fake.MarkInitial()
	fake.OnRequest = func(r cftest.Request) {
		log.Printf("%s %s?%s -> %d", r.Method, r.Path, r.Query, r.Status)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           fake,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("fake Cloudflare API on %s (zones %s)", addr, zones)
	log.Fatal(srv.ListenAndServe())
}
