package cloudflare

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// publicError is an error whose text may leave the host (DockTail Cloud): it
// names no container, no hostname and quotes no API answer.
type publicError struct{ msg string }

func (e *publicError) Error() string { return e.msg }

func publicErrorf(format string, args ...any) error {
	return &publicError{msg: fmt.Sprintf(format, args...)}
}

// publicError describes the outcome for Status.PublicError: what failed, with
// the details left to the host's log.
func (out *outcome) publicError() string {
	var parts []string
	if out.fatal != nil {
		parts = append(parts, publicText(out.fatal))
	}
	blocked, kept := 0, 0
	codes := map[string]bool{}
	for _, b := range out.blocked {
		if b.kept {
			kept += len(b.routes)
			continue
		}
		blocked += len(b.routes)
		codes[b.code] = true
	}
	if blocked > 0 {
		list := make([]string, 0, len(codes))
		for c := range codes {
			list = append(list, c)
		}
		sort.Strings(list)
		parts = append(parts, fmt.Sprintf("routes not served: %d (%s)", blocked, strings.Join(list, ", ")))
	}
	if kept > 0 {
		parts = append(parts, fmt.Sprintf("routes kept although the API token no longer sees their zone: %d", kept))
	}
	return strings.Join(parts, "; ")
}

func publicText(err error) string {
	var pub *publicError
	var api *apiError
	var transport *url.Error
	switch {
	case errors.As(err, &pub):
		return pub.msg
	case errors.As(err, &api):
		text := fmt.Sprintf("the Cloudflare API refused a request: HTTP %d", api.Status)
		for _, m := range api.Messages {
			text += fmt.Sprintf(", code %d", m.Code)
		}
		return text + " (details in DockTail's log)"
	case errors.As(err, &transport):
		return "the Cloudflare API could not be reached (details in DockTail's log)"
	}
	return "the last Cloudflare reconcile failed (details in DockTail's log)"
}
