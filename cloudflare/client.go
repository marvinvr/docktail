package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxPages bounds every paginated listing, so a misbehaving API cannot keep
// one reconcile looping.
const maxPages = 100

// client is a minimal Cloudflare API v4 client: bearer token, the JSON
// envelope, pagination and typed errors. Nothing else.
type client struct {
	baseURL string
	token   string
	http    *http.Client
	// onRequest, when set, is called before every request (tests count calls).
	onRequest func(method, path string)
}

// envelope is the response wrapper every v4 endpoint uses.
type envelope struct {
	Success    bool            `json:"success"`
	Errors     []apiMessage    `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo *resultInfo     `json:"result_info"`
}

type apiMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type resultInfo struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	Count      int `json:"count"`
	TotalCount int `json:"total_count"`
	TotalPages int `json:"total_pages"`
}

// apiError is an answer from the API that is not a success: an HTTP status
// outside 2xx, or "success": false.
type apiError struct {
	Method   string
	Path     string
	Status   int
	Messages []apiMessage
}

func (e *apiError) Error() string {
	var parts []string
	for _, m := range e.Messages {
		parts = append(parts, fmt.Sprintf("%d: %s", m.Code, m.Message))
	}
	detail := strings.Join(parts, "; ")
	if detail == "" {
		detail = http.StatusText(e.Status)
	}
	return fmt.Sprintf("cloudflare API %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, detail)
}

// statusOf returns the HTTP status of an API error, or 0 for anything else
// (transport errors, timeouts, decoding failures).
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

func isNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }

// dnsRejections are the Cloudflare error codes that are a final verdict on one
// DNS record.
var dnsRejections = map[int]bool{
	1004:  true, // DNS validation error
	9000:  true, // invalid DNS name
	81045: true, // the zone's record quota is used up
	81053: true, // an A, AAAA or CNAME record with that host exists
	81054: true, // a CNAME record with that host exists
	81056: true, // an NS record with that host exists
	81057: true, // the record exists
	81058: true, // an identical record exists
	81062: true, // the host's record is managed by a Worker
}

// isRejection reports whether the API refused one DNS write for a reason that
// concerns that record alone: a 400 with only known codes. Everything else
// (403, 404, 408, an unknown code, 5xx, transport errors) says nothing about
// the hostname and is a provider-wide failure, which removes no route.
func isRejection(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest || len(ae.Messages) == 0 {
		return false
	}
	for _, m := range ae.Messages {
		if !dnsRejections[m.Code] {
			return false
		}
	}
	return true
}

// do sends one request and decodes the envelope's result into out (when out
// is non-nil). It returns the envelope's result_info, if any.
func (c *client) do(ctx context.Context, method, path string, query url.Values, body, out any) (*resultInfo, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("cloudflare API %s %s: encode body: %w", method, path, err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, fmt.Errorf("cloudflare API %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.onRequest != nil {
		c.onRequest(method, path)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloudflare API %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("cloudflare API %s %s: read response: %w", method, path, err)
	}
	var env envelope
	decodeErr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode > 299 || (decodeErr == nil && !env.Success) {
		status := resp.StatusCode
		if status >= 200 && status <= 299 {
			// "success": false on a 2xx: treat as a refusal of the request.
			status = http.StatusBadRequest
		}
		return nil, &apiError{Method: method, Path: path, Status: status, Messages: env.Errors}
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("cloudflare API %s %s: decode response: %w", method, path, decodeErr)
	}
	if out != nil {
		// An absent result must not read as an empty list or configuration.
		if len(env.Result) == 0 || string(env.Result) == "null" {
			return nil, fmt.Errorf("cloudflare API %s %s: the answer has no result", method, path)
		}
		if err := json.Unmarshal(env.Result, out); err != nil {
			return nil, fmt.Errorf("cloudflare API %s %s: decode result: %w", method, path, err)
		}
	}
	return env.ResultInfo, nil
}

// list fetches every page of a listing and returns the items of all pages.
func list[T any](ctx context.Context, c *client, path string, query url.Values, perPage int) ([]T, error) {
	var all []T
	for page := 1; page <= maxPages; page++ {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		q.Set("page", fmt.Sprint(page))
		q.Set("per_page", fmt.Sprint(perPage))
		var items []T
		info, err := c.do(ctx, http.MethodGet, path, q, nil, &items)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if info != nil && info.TotalPages > 0 {
			if page >= info.TotalPages {
				return all, nil
			}
			continue
		}
		// No usable result_info: a short page is the last one.
		if len(items) < perPage {
			return all, nil
		}
	}
	return nil, fmt.Errorf("cloudflare API GET %s: more than %d pages", path, maxPages)
}
