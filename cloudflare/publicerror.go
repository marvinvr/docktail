package cloudflare

import (
	"errors"
	"fmt"
	"net/url"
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
	blocked, lost, shared := 0, 0, 0
	codes := map[string]bool{}
	for _, b := range out.blocked {
		n := 0
		for _, r := range b.routes {
			if !r.CloudIgnored {
				n++
			}
		}
		switch {
		case n == 0:
		case !b.kept:
			blocked += n
			codes[b.code] = true
		case b.code == RouteBlockedZoneNotVisible:
			lost += n
		default:
			shared += n
		}
	}
	if blocked > 0 {
		parts = append(parts, fmt.Sprintf("routes not served: %d (%s)", blocked, strings.Join(sortedKeys(codes), ", ")))
	}
	if lost > 0 {
		parts = append(parts, fmt.Sprintf("routes kept although the API token no longer sees their zone: %d", lost))
	}
	if shared > 0 {
		parts = append(parts, fmt.Sprintf("routes whose hostname also has a rule made by hand in the adopted tunnel: %d", shared))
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
