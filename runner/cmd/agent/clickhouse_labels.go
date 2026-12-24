package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
	"github.com/nudgebee/nudgebee-agent/pkg/dispatch"
	"github.com/nudgebee/nudgebee-agent/pkg/enrichers"
	"github.com/nudgebee/nudgebee-agent/pkg/grafana"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/prometheus"
	"github.com/nudgebee/nudgebee-agent/pkg/redact"
)

// timeSeriesTable is the table the chart's ClickHouse serves its Prometheus
// API from (prometheus_api_v1 handler in 20_timeseries.xml).
const timeSeriesTable = "default.node_agent_ts"

// clickhouseLabelTimeout bounds one label lookup in ClickHouse when the caller
// sets no deadline.
const clickhouseLabelTimeout = 30 * time.Second

// clickhouseLabels answers Prometheus label-names and label-values lookups
// from the TimeSeries table with SQL while PromQL goes to ClickHouse.
// ClickHouse's own /api/v1/labels and /api/v1/label/<name>/values hold every
// series' label map in memory, which on a cluster with pod churn runs out for a
// range of days (see chclient.LabelValuesQuery).
type clickhouseLabels struct {
	ch      *chclient.Client
	cluster string
	// active reports whether PromQL currently goes to ClickHouse.
	active func() bool
	// maxMemory is each lookup's max_memory_usage, the same as PromQL's;
	// 0 or less gives the default.
	maxMemory int64
}

// values returns the values of one label. params are the Prometheus API's:
// start, end, match[] and limit.
func (l *clickhouseLabels) values(ctx context.Context, label string, params url.Values) ([]string, error) {
	return l.lookup(ctx, label, params, chclient.LabelValuesQuery.SQL, l.ch.TimeSeriesLabelValues)
}

// names returns the label names. params are as for values.
func (l *clickhouseLabels) names(ctx context.Context, params url.Values) ([]string, error) {
	return l.lookup(ctx, "", params, chclient.LabelValuesQuery.NamesSQL, l.ch.TimeSeriesLabelNames)
}

// lookup builds the query from params, checks it with render, so that a
// request the query refuses is reported as bad data, and runs it.
func (l *clickhouseLabels) lookup(
	ctx context.Context, label string, params url.Values,
	render func(chclient.LabelValuesQuery) (string, error),
	run func(context.Context, chclient.LabelValuesQuery) ([]string, error),
) ([]string, error) {
	q := chclient.LabelValuesQuery{
		Table:     timeSeriesTable,
		Label:     label,
		Cluster:   l.cluster,
		MaxMemory: clickhouseMaxMemory(l.maxMemory),
	}
	var err error
	if q.Start, err = parsePromTime(params.Get("start")); err != nil {
		return nil, badData{fmt.Errorf("invalid start: %w", err)}
	}
	if q.End, err = parsePromTime(params.Get("end")); err != nil {
		return nil, badData{fmt.Errorf("invalid end: %w", err)}
	}
	for _, s := range params["match[]"] {
		sel, err := chclient.ParseSelector(s)
		if err != nil {
			return nil, badData{err}
		}
		q.Selectors = append(q.Selectors, sel)
	}
	if v := params.Get("limit"); v != "" {
		if q.Limit, err = strconv.Atoi(v); err != nil || q.Limit < 0 {
			return nil, badData{fmt.Errorf("invalid limit %q", v)}
		}
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, clickhouseLabelTimeout)
		defer cancel()
	}
	dl, _ := ctx.Deadline()
	q.MaxExecution = max(time.Second, time.Until(dl))
	if _, err := render(q); err != nil {
		return nil, badData{err}
	}
	return run(ctx, q)
}

// badData is a request the lookup refuses (Prometheus' bad_data).
type badData struct{ error }

// parsePromTime parses a Prometheus API time: RFC 3339 or Unix seconds.
// "" is the zero time (unbounded).
func parsePromTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		// ±9e15 s (~285 million years) keeps UnixMilli inside int64.
		if math.IsNaN(f) || math.IsInf(f, 0) || f < -9e15 || f > 9e15 {
			return time.Time{}, fmt.Errorf("%q is not a time", s)
		}
		sec, frac := math.Modf(f)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

// promLabelsBody renders a lookup's result as Prometheus does, with its HTTP
// status.
func promLabelsBody(values []string, err error) (int, []byte) {
	if err == nil {
		if values == nil {
			values = []string{}
		}
		b, _ := json.Marshal(map[string]any{"status": "success", "data": values})
		return http.StatusOK, b
	}
	status, kind := http.StatusUnprocessableEntity, "execution"
	var bd badData
	if errors.As(err, &bd) {
		status, kind = http.StatusBadRequest, "bad_data"
	}
	b, _ := json.Marshal(map[string]any{"status": "error", "errorType": kind, "error": redact.Text(err.Error())})
	return status, b
}

// clickhouseLabelsQuerier serves the prometheus_labels action: label values
// from ClickHouse while PromQL goes there, and from the Prometheus client
// otherwise.
type clickhouseLabelsQuerier struct {
	enrichers.PromQuerier
	labels *clickhouseLabels
}

func (q clickhouseLabelsQuerier) LabelValues(ctx context.Context, label, start, end string, match []string) ([]byte, error) {
	if !q.labels.active() {
		return q.PromQuerier.LabelValues(ctx, label, start, end, match)
	}
	params := url.Values{"match[]": match}
	params.Set("start", start)
	params.Set("end", end)
	values, err := q.labels.values(ctx, label, params)
	if err != nil {
		return nil, err
	}
	_, body := promLabelsBody(values, nil)
	return body, nil
}

// labelValuesPathRe matches the Prometheus label-values endpoint.
var labelValuesPathRe = regexp.MustCompile(`^/api/v1/label/([^/]+)/values$`)

// labelNamesPath is the Prometheus label-names endpoint.
const labelNamesPath = "/api/v1/labels"

// readAPIPathRe is the Prometheus read API the proxy serves while PromQL goes
// to ClickHouse.
var readAPIPathRe = regexp.MustCompile(`^/api/v1/(query|query_range|series|labels|label/[^/]+/values|metadata)$`)

// clickhouseProxy serves the /prometheus-v2 proxy while PromQL goes to
// ClickHouse: label names and values from SQL, everything else forwarded to
// ClickHouse's Prometheus API as the PromQL user, with the query limits. The
// URL may carry ClickHouse settings: the caps the chart puts on that user are
// what they can't get past.
// The Grafana proxy can't go there: it sends Grafana's credentials and
// PROMETHEUS_HEADERS.
type clickhouseProxy struct {
	labels *clickhouseLabels
	url    string // ClickHouse's Prometheus API base
	auth   prometheus.Authorizer
	http   *http.Client
}

func (p *clickhouseProxy) handle(ctx context.Context, r *dispatch.GrafanaRequest) *grafana.Response {
	u, err := url.Parse(r.URL)
	if err != nil || !strings.HasPrefix(u.Path, "/") || u.Host != "" || u.Scheme != "" || u.User != nil {
		return textResponse(http.StatusBadRequest, "invalid request URL")
	}
	// Read API only. ClickHouse's /prometheus handler also takes remote
	// write, and without the chart's PromQL user this one can insert.
	method := strings.ToUpper(r.Method)
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost {
		return textResponse(http.StatusMethodNotAllowed, "method not allowed")
	}
	if !readAPIPathRe.MatchString(u.Path) {
		return textResponse(http.StatusNotFound, "not found")
	}
	if m := labelValuesPathRe.FindStringSubmatch(u.Path); m != nil {
		label, err := url.PathUnescape(m[1])
		if err != nil {
			return textResponse(http.StatusBadRequest, "invalid label name")
		}
		params, err := proxyParams(r, u)
		if err != nil {
			return textResponse(http.StatusBadRequest, err.Error())
		}
		status, body := promLabelsBody(p.labels.values(ctx, label, params))
		return jsonResponse(status, body)
	}
	if u.Path == labelNamesPath {
		params, err := proxyParams(r, u)
		if err != nil {
			return textResponse(http.StatusBadRequest, err.Error())
		}
		status, body := promLabelsBody(p.labels.names(ctx, params))
		return jsonResponse(status, body)
	}
	return p.forward(ctx, r, u)
}

// proxyParams reads a request's parameters from its URL and, for a POST, its
// form body.
func proxyParams(r *dispatch.GrafanaRequest, u *url.URL) (url.Values, error) {
	params := u.Query()
	if !strings.EqualFold(r.Method, http.MethodPost) {
		return params, nil
	}
	body, err := base64.StdEncoding.DecodeString(r.Body)
	if err != nil {
		return nil, errors.New("invalid base64 body")
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, errors.New("invalid form body")
	}
	for k, vs := range form {
		params[k] = append(params[k], vs...)
	}
	return params, nil
}

// forward sends the request to ClickHouse's Prometheus API. Only the
// Content-Type of the caller's headers goes: the ClickHouse user is the
// agent's, not the caller's.
func (p *clickhouseProxy) forward(ctx context.Context, r *dispatch.GrafanaRequest, u *url.URL) *grafana.Response {
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if r.Body != "" {
		b, err := base64.StdEncoding.DecodeString(r.Body)
		if err != nil {
			return textResponse(http.StatusBadRequest, "invalid base64 body")
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, p.url+u.RequestURI(), body)
	if err != nil {
		return textResponse(http.StatusBadRequest, "build request: "+err.Error())
	}
	if ct := http.Header(r.Header).Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if err := p.auth.Apply(ctx, req); err != nil {
		return textResponse(http.StatusInternalServerError, "clickhouse auth: "+err.Error())
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return textResponse(http.StatusBadGateway, "upstream error: "+redact.Text(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return textResponse(http.StatusBadGateway, "read upstream body: "+err.Error())
	}
	return &grafana.Response{
		StatusCode:    resp.StatusCode,
		ContentLength: len(raw),
		Body:          base64.StdEncoding.EncodeToString(raw),
		Header:        map[string][]string{"Content-Type": {resp.Header.Get("Content-Type")}},
	}
}

func jsonResponse(status int, body []byte) *grafana.Response {
	return &grafana.Response{
		StatusCode:    status,
		ContentLength: len(body),
		Body:          base64.StdEncoding.EncodeToString(body),
		Header:        map[string][]string{"Content-Type": {"application/json"}},
	}
}

func textResponse(status int, msg string) *grafana.Response {
	return &grafana.Response{
		StatusCode:    status,
		ContentLength: len(msg),
		Body:          base64.StdEncoding.EncodeToString([]byte(msg)),
		Header:        map[string][]string{"Content-Type": {"text/plain"}},
	}
}

// rawLabelValuesHandler wraps the prometheus_label_values action (the raw
// /api/v1/label/<name>/values passthrough): from ClickHouse while PromQL goes
// there, otherwise next.
func (l *clickhouseLabels) rawLabelValuesHandler(next dispatch.Handler) dispatch.Handler {
	return func(ctx context.Context, p map[string]any) (any, error) {
		if !l.active() {
			return next(ctx, p)
		}
		label, _ := p["label"].(string)
		values, err := l.values(ctx, label, actionParams(p))
		if err != nil {
			return nil, err
		}
		_, body := promLabelsBody(values, nil)
		return json.RawMessage(body), nil
	}
}

// rawLabelNamesHandler wraps the prometheus_label_names action (the raw
// /api/v1/labels passthrough) as rawLabelValuesHandler does its action.
func (l *clickhouseLabels) rawLabelNamesHandler(next dispatch.Handler) dispatch.Handler {
	return func(ctx context.Context, p map[string]any) (any, error) {
		if !l.active() {
			return next(ctx, p)
		}
		names, err := l.names(ctx, actionParams(p))
		if err != nil {
			return nil, err
		}
		_, body := promLabelsBody(names, nil)
		return json.RawMessage(body), nil
	}
}

// actionParams turns a label action's params into the Prometheus API's.
// Times and the limit may come as strings or JSON numbers.
func actionParams(p map[string]any) url.Values {
	params := url.Values{"match[]": paramStrings(p, "match[]")}
	for _, k := range []string{"start", "end", "limit"} {
		switch v := p[k].(type) {
		case string:
			if v != "" {
				params.Set(k, v)
			}
		case float64:
			params.Set(k, strconv.FormatFloat(v, 'f', -1, 64))
		}
	}
	return params
}

// paramStrings reads a []string action param sent as []string, []any of
// strings, or one string.
func paramStrings(p map[string]any, key string) []string {
	switch v := p[key].(type) {
	case string:
		return []string{v}
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
