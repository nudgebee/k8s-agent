// Package clickhouse is a thin HTTP client for the ClickHouse query interface.
// We use the HTTP API (port 8123 default) rather than the native binary
// protocol so we can stay on net/http and avoid pulling in clickhouse-go.
//
// We translate JSONCompact responses into the
// {data, columns, column_types, error} shape that backend callers expect.
package clickhouse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nudgebee/nudgebee-agent/pkg/redact"
)

// Client is a ClickHouse HTTP client. Concurrency-safe via the underlying http.Client.
type Client struct {
	BaseURL  string
	User     string
	Password string
	Database string
	HTTP     *http.Client

	// slots holds one entry per query in flight when Config.MaxConcurrent is
	// set; nil means no limit.
	slots chan struct{}
	// queueWait is Config.MaxQueueWait.
	queueWait time.Duration
}

// Config carries the env-derived settings.
type Config struct {
	Host       string // CLICKHOUSE_HOST (default "localhost"); may include "host:port" or a URL
	Port       int    // CLICKHOUSE_PORT (default 8123)
	User       string // CLICKHOUSE_USER
	Password   string // CLICKHOUSE_PASSWORD
	Database   string // CLICKHOUSE_DB (default "default")
	SSLEnabled bool   // CLICKHOUSE_SSL_ENABLED
	// MaxConcurrent is how many queries this client runs at once; the next one
	// waits for a free slot until its context ends. Set it to the user's
	// max_concurrent_queries_for_user, which ClickHouse enforces by refusing
	// the query instead. 0 means no limit.
	MaxConcurrent int
	// MaxQueueWait is the longest a query waits for a free slot before it
	// fails, so a caller isn't held for its whole timeout behind a queue that
	// isn't moving. 0 means until its context ends.
	MaxQueueWait time.Duration
}

// New builds a Client from Config. Returns nil if Host is empty so callers
// can treat unconfigured CH as "feature off".
//
// Scheme picking: if Host already includes a scheme ("https://…"), we honour
// it. Otherwise SSLEnabled flips http→https. Matches the legacy behaviour
// when CLICKHOUSE_HOST is set to a URL vs a bare host.
func New(cfg Config) *Client {
	scheme, host, port := normalizeHost(cfg.Host, cfg.Port)
	if host == "" {
		return nil
	}
	if scheme == "" {
		scheme = "http"
		if cfg.SSLEnabled {
			scheme = "https"
		}
	}
	db := cfg.Database
	if db == "" {
		db = "default"
	}
	c := &Client{
		BaseURL:  fmt.Sprintf("%s://%s:%d", scheme, host, port),
		User:     cfg.User,
		Password: cfg.Password,
		Database: db,
		HTTP:     &http.Client{Timeout: 60 * time.Second},
	}
	if cfg.MaxConcurrent > 0 {
		c.slots = make(chan struct{}, cfg.MaxConcurrent)
		c.queueWait = cfg.MaxQueueWait
	}
	return c
}

// Acquire takes one of the query slots Config.MaxConcurrent sets, waiting for
// one until ctx ends or MaxQueueWait has passed, and returns the func that
// gives it back. Query does this itself: it is for a query that reaches
// ClickHouse as this client's user some other way, such as its Prometheus API.
// Without MaxConcurrent it returns at once.
func (c *Client) Acquire(ctx context.Context) (release func(), err error) {
	if c.slots == nil {
		return func() {}, nil
	}
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() { <-c.slots }), nil
}

// acquire is Acquire's wait. The slot is released by receiving from c.slots.
func (c *Client) acquire(ctx context.Context) error {
	// With a free slot and an ended context a select picks either, so look at
	// the context first: a request that is already dead takes no slot.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clickhouse: query not started: %w", err)
	}
	select {
	case c.slots <- struct{}{}:
		return nil
	default:
	}
	var waited <-chan time.Time
	if c.queueWait > 0 {
		t := time.NewTimer(c.queueWait)
		defer t.Stop()
		waited = t.C
	}
	select {
	case c.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("clickhouse: no free query slot (all %d in use): %w", cap(c.slots), ctx.Err())
	case <-waited:
		return fmt.Errorf("clickhouse: no free query slot (all %d in use) after waiting %s", cap(c.slots), c.queueWait)
	}
}

// QueryResult mirrors the QueryResult wire shape. All four fields are
// emitted unconditionally so callers can distinguish empty rows from a
// missing field.
type QueryResult struct {
	Data        [][]any  `json:"data"`
	Columns     []string `json:"columns"`
	ColumnTypes []string `json:"column_types"`
	Error       *string  `json:"error"`
}

// settingPair is one "name = value" of a SETTINGS clause. The value is a
// number, identifier or bool, or a single-quoted string whose quotes are
// escaped by a backslash or by doubling, so a quoted comma or "=" stays inside
// its value.
const settingPair = `\w+\s*=\s*(?:'(?:[^'\\]|\\.|'')*'|[\w.+-]+)`

// trailingFormat is a statement's closing FORMAT clause, which ClickHouse also
// accepts before a SETTINGS clause.
var trailingFormat = regexp.MustCompile(`(?i)\bFORMAT\s+\w+(?:\s+SETTINGS\s+` +
	settingPair + `(?:\s*,\s*` + settingPair + `)*)?\s*;?$`)

// Query runs the SQL via a POST to /?database=..., with the credentials as HTTP
// Basic auth rather than URL parameters: a connection error repeats the URL, and
// errors are reported to the backend and shown in the UI. With no user set it
// sends ClickHouse's "default". The
// legacy equivalent is db.run_query(query, values). `values` (positional
// bind params) are spliced into the query the same way clickhouse-connect
// does — we accept them but rely on ClickHouse's parameterized-query
// support via param_<name>.
//
// For simplicity here we don't expand values (api-server's caller never sends
// any, the query is already final SQL by the time it reaches us). Empty
// `values` slice is the common case; we error if non-empty.
func (c *Client) Query(ctx context.Context, query string, values []any) (*QueryResult, error) {
	if c == nil {
		return errResult("clickhouse: not configured"), nil
	}
	if len(values) > 0 {
		return errResult("clickhouse: parameterized values not supported by HTTP client"), nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return errResult("clickhouse: empty query"), nil
	}
	// Append FORMAT JSONCompact unless the statement ends with a FORMAT clause of
	// its own. JSONCompact gives us {meta:[{name,type}], data:[[...]], rows:N}
	// which we map directly. "FORMAT " elsewhere, such as in a filter on span
	// text, is not a clause.
	if !trailingFormat.MatchString(q) {
		q += " FORMAT JSONCompact"
	}

	release, err := c.Acquire(ctx)
	if err != nil {
		return errResult(err.Error()), nil
	}
	defer release()

	v := url.Values{}
	v.Set("database", c.Database)
	endpoint := c.BaseURL + "/?" + v.Encode()

	// Errors below quote the request URL. The password isn't in it (it goes as
	// Basic auth), but CLICKHOUSE_HOST may carry userinfo. They reach logs,
	// action results and the telemetry report, so scrub them here, once.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(q))
	if err != nil {
		return nil, errors.New(redact.Text(err.Error()))
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	user := c.User
	if user == "" {
		user = "default"
	}
	req.SetBasicAuth(user, c.Password)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		// Connection-level errors surface as a result.error so callers see a
		// uniform shape even when the host is unreachable.
		return errResult("clickhouse: " + redact.Text(err.Error())), nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return errResult(fmt.Sprintf("clickhouse: HTTP %d: %s", resp.StatusCode, truncate(string(body), 1024))), nil
	}
	// A body cut short reads as empty or truncated; without this check the
	// empty case below would report it as a successful statement.
	if readErr != nil {
		return errResult(fmt.Sprintf("clickhouse: read body: %v", readErr)), nil
	}
	// Statements that return no rows (ALTER, CREATE, DROP) answer 200 with an
	// empty body even with FORMAT JSONCompact appended. That is success, not a
	// malformed response; a SELECT always carries at least a meta block.
	if len(bytes.TrimSpace(body)) == 0 {
		return &QueryResult{Data: [][]any{}, Columns: []string{}, ColumnTypes: []string{}}, nil
	}

	var raw struct {
		Meta []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"meta"`
		Data [][]any `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return errResult(fmt.Sprintf("clickhouse: parse JSONCompact: %v", err)), nil
	}
	out := &QueryResult{
		Data:        raw.Data,
		Columns:     make([]string, len(raw.Meta)),
		ColumnTypes: make([]string, len(raw.Meta)),
	}
	for i, m := range raw.Meta {
		out.Columns[i] = m.Name
		// `column_types` maps to ClickHouse's base_type which strips
		// nullable wrapping (e.g. "Int32" not "Nullable(Int32)").
		out.ColumnTypes[i] = baseType(m.Type)
	}
	return out, nil
}

// errResult wraps a string error in a QueryResult so the wire shape is uniform.
func errResult(msg string) *QueryResult {
	s := msg
	return &QueryResult{
		Data:        [][]any{},
		Columns:     []string{},
		ColumnTypes: []string{},
		Error:       &s,
	}
}

// baseType strips the "Nullable(...)" wrapper. Mirrors clickhouse-connect's
// ColumnType.base_type.
func baseType(t string) string {
	if strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")") {
		return t[len("Nullable(") : len(t)-1]
	}
	return t
}

// normalizeHost handles the URL-or-host-port shapes accepted. host can be:
//   - "host"
//   - "host:port"
//   - "http://host:port" / "https://..."
//
// Returns the scheme (empty if not in input), bare hostname, and resolved port.
func normalizeHost(host string, defaultPort int) (string, string, int) {
	if host == "" {
		return "", "", 0
	}
	if defaultPort == 0 {
		defaultPort = 8123
	}
	if strings.Contains(host, "://") {
		u, err := url.Parse(host)
		if err == nil {
			h := u.Hostname()
			if u.Port() != "" {
				p, _ := strconv.Atoi(u.Port())
				return u.Scheme, h, p
			}
			return u.Scheme, h, defaultPort
		}
	}
	if i := strings.LastIndex(host, ":"); i > 0 {
		h := host[:i]
		p, err := strconv.Atoi(host[i+1:])
		if err == nil {
			return "", h, p
		}
	}
	return "", host, defaultPort
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
