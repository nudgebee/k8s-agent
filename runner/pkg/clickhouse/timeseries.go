package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Matcher is one label matcher of a Prometheus series selector.
type Matcher struct {
	Name  string
	Op    string // "=", "!=", "=~" or "!~"
	Value string
}

// LabelValuesQuery asks for the values of one label in a ClickHouse
// TimeSeries table, as Prometheus's /api/v1/label/<name>/values does.
//
// ClickHouse's own handler for that endpoint reads the label map of every
// series the table has ever held. Its tags table has no TTL, so on a cluster
// with pod churn that is tens of millions of rows, and the lookup runs out of
// memory even for an hour's window. This query reads metric_name, the tags
// table's primary key, wherever the request allows, and the label map only
// for the series the selectors leave.
type LabelValuesQuery struct {
	Table     string // TimeSeries table, e.g. "default.node_agent_ts"
	Label     string
	Cluster   string      // the data's cluster label; "" for none
	Selectors [][]Matcher // match[]: a series must match one of them; none means all
	Start     time.Time   // zero: unbounded
	End       time.Time   // zero: unbounded
	Limit     int         // 0: no limit
	// MaxExecution and MaxMemory bound the query in ClickHouse; 0 leaves
	// ClickHouse's own limit.
	MaxExecution time.Duration
	MaxMemory    int64
}

var (
	labelNameRe  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	labelNameAt  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*`)
	metricNameRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*`)
	tableNameRe  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)
)

// TimeSeriesLabelValues runs q and returns the label's distinct non-empty
// values, sorted.
func (c *Client) TimeSeriesLabelValues(ctx context.Context, q LabelValuesQuery) ([]string, error) {
	if c == nil {
		return nil, errors.New("clickhouse: not configured")
	}
	sql, err := q.SQL()
	if err != nil {
		return nil, err
	}
	return c.firstColumn(ctx, sql)
}

// TimeSeriesLabelNames returns the distinct label names of the series q
// selects, sorted, as Prometheus's /api/v1/labels does. q.Label is ignored.
//
// ClickHouse's own handler for that endpoint loads the whole label map of
// every series into memory. This query reads only the maps' keys and keeps
// one copy of each.
func (c *Client) TimeSeriesLabelNames(ctx context.Context, q LabelValuesQuery) ([]string, error) {
	if c == nil {
		return nil, errors.New("clickhouse: not configured")
	}
	sql, err := q.NamesSQL()
	if err != nil {
		return nil, err
	}
	return c.firstColumn(ctx, sql)
}

// firstColumn runs sql and returns its first column's strings.
func (c *Client) firstColumn(ctx context.Context, sql string) ([]string, error) {
	res, err := c.Query(ctx, sql, nil)
	if err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, errors.New(*res.Error)
	}
	out := make([]string, 0, len(res.Data))
	for _, row := range res.Data {
		if len(row) == 0 {
			continue
		}
		if s, ok := row[0].(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// SQL renders the label-values query. Every value from the request goes into
// a quoted string literal; the table and label names are checked against
// their grammar first.
func (q LabelValuesQuery) SQL() (string, error) {
	if q.Label != "__name__" && !labelNameRe.MatchString(q.Label) {
		return "", fmt.Errorf("invalid label name %q", q.Label)
	}
	col := labelColumn(q.Label)
	return q.render("DISTINCT "+col, col+" != ''")
}

// NamesSQL renders the label-names query (see TimeSeriesLabelNames), with the
// same filters and checks as SQL.
func (q LabelValuesQuery) NamesSQL() (string, error) {
	return q.render("arrayJoin(groupUniqArrayArray(tags.keys))")
}

// render selects expr as the sorted column v from the series that pass the
// where conditions and q's filters, with q's limits.
func (q LabelValuesQuery) render(expr string, where ...string) (string, error) {
	if !tableNameRe.MatchString(q.Table) {
		return "", fmt.Errorf("invalid table name %q", q.Table)
	}
	if q.Cluster != "" {
		where = append(where, "tags['cluster'] = "+quote(q.Cluster))
	}
	if len(q.Selectors) > 0 {
		var anyOf []string
		for _, sel := range q.Selectors {
			cond, err := selectorSQL(sel)
			if err != nil {
				return "", err
			}
			anyOf = append(anyOf, "("+cond+")")
		}
		where = append(where, "("+strings.Join(anyOf, " OR ")+")")
	}
	if !q.Start.IsZero() || !q.End.IsZero() {
		where = append(where, q.windowSQL())
	}

	sql := "SELECT " + expr + " AS v FROM timeSeriesTags(" + q.Table + ")"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY v"
	if q.Limit > 0 {
		sql += " LIMIT " + strconv.Itoa(q.Limit)
	}
	var settings []string
	if q.MaxExecution > 0 {
		settings = append(settings, "max_execution_time = "+strconv.FormatInt(max(1, int64(q.MaxExecution.Round(time.Second)/time.Second)), 10))
	}
	if q.MaxMemory > 0 {
		settings = append(settings, "max_memory_usage = "+strconv.FormatInt(q.MaxMemory, 10))
	}
	if len(settings) > 0 {
		sql += " SETTINGS " + strings.Join(settings, ", ")
	}
	return sql, nil
}

// windowSQL keeps series with samples in [Start, End]. The time ranges table
// is keyed by series id, whose first element is sipHash64(metric_name). When
// every selector names its metrics, only those metrics' ranges are read and
// the window applies per series. Otherwise the window applies per metric: a
// series counts when its metric has samples in the window. That is exact for
// a name lookup with no other matchers, and reading every series' range
// (tens of millions on a churning cluster) would not fit in memory.
func (q LabelValuesQuery) windowSQL() string {
	var bounds []string
	if !q.Start.IsZero() {
		bounds = append(bounds, "max_time >= fromUnixTimestamp64Milli("+strconv.FormatInt(q.Start.UnixMilli(), 10)+")")
	}
	if !q.End.IsZero() {
		bounds = append(bounds, "min_time <= fromUnixTimestamp64Milli("+strconv.FormatInt(q.End.UnixMilli(), 10)+")")
	}
	ranges := "timeSeriesTimeRanges(" + q.Table + ")"
	if names, ok := namedMetrics(q.Selectors); ok {
		hashes := make([]string, len(names))
		for i, n := range names {
			hashes[i] = "sipHash64(" + quote(n) + ")"
		}
		return "id IN (SELECT id FROM " + ranges + " WHERE id.1 IN (" + strings.Join(hashes, ", ") + ") AND " + strings.Join(bounds, " AND ") + ")"
	}
	return "sipHash64(metric_name) IN (SELECT DISTINCT id.1 FROM " + ranges + " WHERE " + strings.Join(bounds, " AND ") + ")"
}

// namedMetrics returns the metric names the selectors are limited to, when
// each selector has a __name__ equality matcher.
func namedMetrics(selectors [][]Matcher) ([]string, bool) {
	if len(selectors) == 0 {
		return nil, false
	}
	var names []string
	for _, sel := range selectors {
		found := false
		for _, m := range sel {
			if m.Name == "__name__" && m.Op == "=" {
				names = append(names, m.Value)
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return names, true
}

func selectorSQL(sel []Matcher) (string, error) {
	if len(sel) == 0 {
		return "", errors.New("empty selector")
	}
	conds := make([]string, 0, len(sel))
	for _, m := range sel {
		if m.Name != "__name__" && !labelNameRe.MatchString(m.Name) {
			return "", fmt.Errorf("invalid label name %q", m.Name)
		}
		col := labelColumn(m.Name)
		switch m.Op {
		case "=":
			conds = append(conds, col+" = "+quote(m.Value))
		case "!=":
			conds = append(conds, col+" != "+quote(m.Value))
		case "=~":
			conds = append(conds, "match("+col+", "+quote("^(?:"+m.Value+")$")+")")
		case "!~":
			conds = append(conds, "NOT match("+col+", "+quote("^(?:"+m.Value+")$")+")")
		default:
			return "", fmt.Errorf("unknown matcher operator %q", m.Op)
		}
	}
	return strings.Join(conds, " AND "), nil
}

// labelColumn is the column holding a label: metric_name for __name__, the
// tags table's key, so name lookups use its index; a missing label reads as
// "", which is how Prometheus matches it too.
func labelColumn(label string) string {
	if label == "__name__" {
		return "metric_name"
	}
	return "tags[" + quote(label) + "]"
}

// quote renders s as a ClickHouse string literal.
func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// ParseSelector parses a Prometheus series selector: `metric`,
// `metric{label="v", ...}`, or `{...}`, with =, !=, =~ and !~ matchers and
// values quoted with ", ' or `. A quoted name alone inside the braces is the
// metric name, as in Prometheus 3.
func ParseSelector(s string) ([]Matcher, error) {
	p := selectorParser{s: strings.TrimSpace(s)}
	var out []Matcher
	if name := metricNameRe.FindString(p.s); name != "" {
		out = append(out, Matcher{Name: "__name__", Op: "=", Value: name})
		p.i = len(name)
	}
	p.space()
	if p.done() {
		if len(out) == 0 {
			return nil, errors.New("empty selector")
		}
		return out, nil
	}
	if !p.eat("{") {
		return nil, fmt.Errorf("selector %q: expected {", s)
	}
	for {
		p.space()
		if p.eat("}") {
			break
		}
		m, err := p.matcher()
		if err != nil {
			return nil, fmt.Errorf("selector %q: %w", s, err)
		}
		out = append(out, m)
		p.space()
		if p.eat(",") {
			continue
		}
		if !p.eat("}") {
			return nil, fmt.Errorf("selector %q: expected , or }", s)
		}
		break
	}
	p.space()
	if !p.done() {
		return nil, fmt.Errorf("selector %q: unexpected %q", s, p.s[p.i:])
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("selector %q: no matchers", s)
	}
	return out, nil
}

type selectorParser struct {
	s string
	i int
}

func (p *selectorParser) done() bool { return p.i >= len(p.s) }

func (p *selectorParser) space() {
	for p.i < len(p.s) && unicode.IsSpace(rune(p.s[p.i])) {
		p.i++
	}
}

func (p *selectorParser) eat(tok string) bool {
	if strings.HasPrefix(p.s[p.i:], tok) {
		p.i += len(tok)
		return true
	}
	return false
}

func (p *selectorParser) matcher() (Matcher, error) {
	var name string
	if p.i < len(p.s) && strings.ContainsRune("\"'`", rune(p.s[p.i])) {
		v, err := p.str()
		if err != nil {
			return Matcher{}, err
		}
		p.space()
		// {"metric.name"}: a quoted name with no operator is the metric.
		if p.i < len(p.s) && (p.s[p.i] == ',' || p.s[p.i] == '}') {
			return Matcher{Name: "__name__", Op: "=", Value: v}, nil
		}
		name = v
	} else {
		// An unquoted label name is ASCII [a-zA-Z_][a-zA-Z0-9_]*; other
		// names must be quoted (handled above).
		name = labelNameAt.FindString(p.s[p.i:])
		if name == "" {
			return Matcher{}, fmt.Errorf("expected a label name at %q", p.s[p.i:])
		}
		p.i += len(name)
	}
	p.space()
	var op string
	for _, o := range []string{"=~", "!~", "!=", "="} {
		if p.eat(o) {
			op = o
			break
		}
	}
	if op == "" {
		return Matcher{}, fmt.Errorf("expected an operator after %q", name)
	}
	p.space()
	v, err := p.str()
	if err != nil {
		return Matcher{}, err
	}
	return Matcher{Name: name, Op: op, Value: v}, nil
}

// str reads a PromQL string literal: "..." and '...' with Go escapes, or
// `...` raw.
func (p *selectorParser) str() (string, error) {
	if p.done() {
		return "", errors.New("expected a string")
	}
	q := p.s[p.i]
	if !strings.ContainsRune("\"'`", rune(q)) {
		return "", fmt.Errorf("expected a quoted string at %q", p.s[p.i:])
	}
	j := p.i + 1
	for j < len(p.s) && p.s[j] != q {
		if p.s[j] == '\\' && q != '`' {
			j++
		}
		j++
	}
	if j >= len(p.s) {
		return "", errors.New("unterminated string")
	}
	raw := p.s[p.i+1 : j]
	p.i = j + 1
	switch q {
	case '`':
		return raw, nil
	case '\'':
		// Go has no single-quoted strings: requote the body as "...".
		var b strings.Builder
		for k := 0; k < len(raw); k++ {
			switch {
			case raw[k] == '\\' && k+1 < len(raw) && raw[k+1] == '\'':
				b.WriteByte('\'')
				k++
			case raw[k] == '\\' && k+1 < len(raw):
				b.WriteString(raw[k : k+2])
				k++
			case raw[k] == '"':
				b.WriteString(`\"`)
			default:
				b.WriteByte(raw[k])
			}
		}
		raw = b.String()
	}
	v, err := strconv.Unquote(`"` + raw + `"`)
	if err != nil {
		return "", fmt.Errorf("bad string literal: %w", err)
	}
	return v, nil
}
