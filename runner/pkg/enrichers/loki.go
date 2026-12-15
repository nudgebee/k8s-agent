package enrichers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/nudgebee/nudgebee-agent/pkg/dispatch"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/loki"
)

// LokiCompat implements `query_loki` / `query_loki_labels` /
// `query_grafana_loki_label_values` / `query_grafana_loki_series` actions.
//
// These differ from the agent's existing thin loki_* primitives in two ways:
//
//  1. The action_params shape is flat:
//     query_loki           → params.query is a raw URL query string
//     appended verbatim after `?`
//     query_loki_labels    → same pattern
//     query_grafana_loki_label_values → params.{label, query}
//     query_grafana_loki_series       → params is a dict of GET params
//
//  2. The wire response is `{success, data: <raw JSON or string>}`, NOT a
//     Finding. A failure keeps that shape with success false and is sent with
//     a failure status (see wrapData).
type LokiCompat struct {
	c *loki.Client
}

func NewLokiCompat(c *loki.Client) *LokiCompat { return &LokiCompat{c: c} }

// Handlers returns the handler map.
func (l *LokiCompat) Handlers() map[string]dispatch.Handler {
	return map[string]dispatch.Handler{
		"query_loki":                      l.queryLoki,
		"query_loki_labels":               l.queryLokiLabels,
		"query_grafana_loki_label_values": l.queryLokiLabelValues,
		"query_grafana_loki_series":       l.queryLokiSeries,
	}
}

// queryLoki mirrors the backend — `params.query` is the
// already-formed URL query string (e.g. "query={...}&start=...&end=..."), and
// we GET /loki/api/v1/query_range?<that string>.
func (l *LokiCompat) queryLoki(ctx context.Context, params map[string]any) (any, error) {
	q, _ := params["query"].(string)
	body, err := l.rawGet(ctx, "/loki/api/v1/query_range?"+strings.TrimPrefix(q, "?"))
	return wrapData(body, err)
}

func (l *LokiCompat) queryLokiLabels(ctx context.Context, params map[string]any) (any, error) {
	q, _ := params["query"].(string)
	path := "/loki/api/v1/labels"
	if q != "" {
		path += "?" + strings.TrimPrefix(q, "?")
	}
	body, err := l.rawGet(ctx, path)
	return wrapData(body, err)
}

func (l *LokiCompat) queryLokiLabelValues(ctx context.Context, params map[string]any) (any, error) {
	label, _ := params["label"].(string)
	q, _ := params["query"].(string)
	if label == "" {
		return nil, dispatch.Fail(http.StatusBadRequest, "label is required", map[string]any{
			"success": false,
			"data":    map[string]any{"error": "label is required"},
		})
	}
	path := "/loki/api/v1/label/" + url.PathEscape(label) + "/values"
	if q != "" {
		path += "?" + strings.TrimPrefix(q, "?")
	}
	body, err := l.rawGet(ctx, path)
	return wrapData(body, err)
}

func (l *LokiCompat) queryLokiSeries(ctx context.Context, params map[string]any) (any, error) {
	v := url.Values{}
	for k, val := range params {
		switch x := val.(type) {
		case string:
			v.Set(k, x)
		case []any:
			for _, item := range x {
				if s, ok := item.(string); ok {
					v.Add(k, s)
				}
			}
		case []string:
			for _, s := range x {
				v.Add(k, s)
			}
		}
	}
	path := "/loki/api/v1/series"
	if enc := v.Encode(); enc != "" {
		path += "?" + enc
	}
	body, err := l.rawGet(ctx, path)
	return wrapData(body, err)
}

// errLokiNotConfigured: the agent has no Loki URL.
var errLokiNotConfigured = errors.New("loki: not configured")

// lokiRefused is Loki answering with an error status; rawGet returns Loki's
// body (its reason) beside it.
type lokiRefused struct{ status int }

func (e *lokiRefused) Error() string { return fmt.Sprintf("loki answered %d", e.status) }

// maxLokiReasonInLog caps Loki's reason in the agent's log line; the reply
// carries the whole body.
const maxLokiReasonInLog = 512

// lokiReason is Loki's body as a log-safe reason: trimmed, cut at
// maxLokiReasonInLog bytes without splitting a character.
func lokiReason(body []byte) string {
	reason := strings.TrimSpace(string(body))
	if len(reason) > maxLokiReasonInLog {
		reason = strings.ToValidUTF8(reason[:maxLokiReasonInLog], "") + "…"
	}
	return reason
}

// rawGet talks to Loki via the existing client's BaseURL + ExtraHeaders, but
// without the `loki.Client` wrappers' typed-param handling. We need raw bytes
// because Loki returns either JSON (200) or text (non-200), and the
// api-server caller passes either through as-is.
func (l *LokiCompat) rawGet(ctx context.Context, path string) ([]byte, error) {
	if l.c == nil || l.c.BaseURL == "" {
		return nil, errLokiNotConfigured
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	// Same auth as loki.Client.get: without it every compat action (the ones
	// api-server's log queries call) is rejected by a Loki behind Basic-Auth.
	if l.c.Username != "" && l.c.Password != "" {
		req.SetBasicAuth(l.c.Username, l.c.Password)
	}
	for k, vv := range l.c.ExtraHeaders {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	resp, err := l.c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		// Loki returns its reason as the body, usually text.
		return body, &lokiRefused{status: resp.StatusCode}
	}
	return body, nil
}

// wrapData mirrors the backend's response shape — `data` is the parsed JSON
// when the body is valid JSON, or a string when Loki returned plain text.
//
// A failure keeps the shape, with success false, and is sent with a failure
// status: 502 with Loki's own body when Loki refused the query, 504 when the
// call ran out of time, 503 when Loki is not configured, 502 for any other
// transport error, with the error in data.error.
func wrapData(body []byte, err error) (any, error) {
	var refused *lokiRefused
	switch {
	case errors.As(err, &refused):
		return nil, dispatch.Fail(http.StatusBadGateway, refused.Error()+": "+lokiReason(body), map[string]any{
			"success": false,
			"data":    lokiData(body),
		})
	case err != nil:
		status := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		} else if errors.Is(err, errLokiNotConfigured) {
			status = http.StatusServiceUnavailable
		}
		return nil, dispatch.Fail(status, err.Error(), map[string]any{
			"success": false,
			"data":    map[string]any{"error": err.Error()},
		})
	}
	return map[string]any{"success": true, "data": lokiData(body)}, nil
}

// lokiData is Loki's body as reply data: parsed JSON, the text when it is not
// JSON, nil when empty.
func lokiData(body []byte) any {
	if len(body) == 0 {
		return nil
	}
	var parsed any
	if json.Unmarshal(body, &parsed) == nil {
		return parsed
	}
	return string(body)
}
