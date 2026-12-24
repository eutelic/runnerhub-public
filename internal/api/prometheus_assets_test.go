package api

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

const (
	grafanaDashboardPath = "../../deploy/grafana/runnerhub.json"
	prometheusRulesPath  = "../../deploy/prometheus/alerts.yaml"
)

var (
	promqlString    = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	promqlBraces    = regexp.MustCompile(`\{[^{}]*\}`)
	promqlRange     = regexp.MustCompile(`\[[^\]]*\]`)
	promqlGrouping  = regexp.MustCompile(`\b(?:by|without|on|ignoring|group_left|group_right)\s*\(([^)]*)\)`)
	promqlAggregate = regexp.MustCompile(`\b(?:sum|min|max|avg|count|group|stddev|stdvar|quantile)\s*(?:\b(by|without)\s*\(([^)]*)\)\s*)?\(`)
	promqlTrailing  = regexp.MustCompile(`^\s*(by|without)\s*\(([^)]*)\)`)
	promqlRate      = regexp.MustCompile(`\b(?:rate|irate|increase)\s*\(`)
	promqlIdent     = regexp.MustCompile(`\b[a-zA-Z_][a-zA-Z0-9_:]*(?:\s*\()?`)
	promqlSelector  = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)?\s*\{((?:[^"{}]|"(?:[^"\\]|\\.)*")*)\}`)
	promqlMatcher   = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"((?:[^"\\]|\\.)*)"`)
	promqlDuration  = regexp.MustCompile(`^(?:[0-9]+(?:ms|[smhdwy]))+$`)
	grafanaValues   = regexp.MustCompile(`^label_values\(([a-zA-Z_:][a-zA-Z0-9_:]*), ([a-zA-Z_][a-zA-Z0-9_]*)\)$`)
	legendLabel     = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)
	templateLabel   = regexp.MustCompile(`\$labels(?:\.|\s+")([a-zA-Z0-9_]+)`)
	promqlKeywords  = []string{"and", "or", "unless", "bool", "offset", "by", "without", "on", "ignoring", "group_left", "group_right", "inf", "nan"}
)

// exportedMetric is one metric name of a scrape: its type and label values.
type exportedMetric struct {
	kind   string
	labels map[string][]string
}

type exportedMetrics map[string]exportedMetric

func prometheusFixtureBody(t *testing.T) string {
	t.Helper()
	body, err := prometheusFixture(t).prometheusBody(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func parseExportedMetrics(t *testing.T, body string) exportedMetrics {
	t.Helper()
	kinds := map[string]string{}
	for line := range strings.Lines(body) {
		if rest, ok := strings.CutPrefix(line, "# TYPE "); ok {
			name, kind, _ := strings.Cut(strings.TrimSpace(rest), " ")
			kinds[name] = kind
			if kind == "histogram" {
				for _, suffix := range []string{"_bucket", "_sum", "_count"} {
					kinds[name+suffix] = kind
				}
			}
		}
	}
	exported := exportedMetrics{}
	for series := range parsePrometheus(t, body) {
		name, rest, _ := strings.Cut(strings.TrimSuffix(series, "}"), "{")
		if _, ok := exported[name]; !ok {
			exported[name] = exportedMetric{kinds[name], map[string][]string{}}
		}
		for rest != "" {
			l := promLabel.FindStringSubmatch(rest)
			exported[name].labels[l[1]] = append(exported[name].labels[l[1]], l[2])
			rest = rest[len(l[0]):]
		}
	}
	// Prometheus itself adds this one to every scrape target.
	exported["up"] = exportedMetric{"gauge", map[string][]string{"job": {"runnerhub"}}}
	return exported
}

// promqlClose returns the index of the parenthesis that closes the one at open.
// The expression must be balanced.
func promqlClose(expr string, open int) int {
	depth := 0
	for i := open; i < len(expr); i++ {
		switch expr[i] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(expr) - 1
}

func promqlBalanced(expr string) bool {
	var open []rune
	for _, c := range expr {
		switch c {
		case '(':
			open = append(open, ')')
		case '[':
			open = append(open, ']')
		case '{':
			open = append(open, '}')
		case ')', ']', '}':
			if len(open) == 0 || open[len(open)-1] != c {
				return false
			}
			open = open[:len(open)-1]
		}
	}
	return len(open) == 0
}

func promqlLabelList(list string) []string {
	return strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' })
}

// promqlMetrics returns every metric a bare expression names: the identifiers
// that are not functions, keywords or grouping labels.
func promqlMetrics(bare string) []string {
	var names []string
	for _, name := range promqlIdent.FindAllString(promqlGrouping.ReplaceAllString(bare, " "), -1) {
		if !strings.HasSuffix(name, "(") && !slices.Contains(promqlKeywords, strings.ToLower(name)) {
			names = append(names, name)
		}
	}
	return names
}

// resultLabels returns the labels a bare expression can have in its result, and
// the grouping labels that do not exist where they are used.
func (exported exportedMetrics) resultLabels(bare string) (labels map[string]bool, unknown []string) {
	labels = map[string]bool{}
	for {
		m := promqlAggregate.FindStringSubmatchIndex(bare)
		if m == nil {
			break
		}
		end := promqlClose(bare, m[1]-1)
		inner, missing := exported.resultLabels(bare[m[1]:end])
		unknown = append(unknown, missing...)
		rest, keyword, list := bare[end+1:], "", ""
		if m[2] >= 0 {
			keyword, list = bare[m[2]:m[3]], bare[m[4]:m[5]]
		} else if t := promqlTrailing.FindStringSubmatch(rest); t != nil {
			keyword, list, rest = t[1], t[2], rest[len(t[0]):]
		}
		kept := map[string]bool{}
		for _, label := range promqlLabelList(list) {
			if !inner[label] {
				unknown = append(unknown, label)
			}
			kept[label] = true
		}
		if keyword == "without" {
			for label := range kept {
				delete(inner, label)
			}
			kept = inner
		}
		maps.Copy(labels, kept)
		bare = bare[:m[0]] + " " + rest
	}
	for _, name := range promqlMetrics(bare) {
		for label := range exported[name].labels {
			labels[label] = true
		}
	}
	for _, m := range promqlGrouping.FindAllStringSubmatch(bare, -1) {
		for _, label := range promqlLabelList(m[1]) {
			if !labels[label] {
				unknown = append(unknown, label)
			}
		}
	}
	return labels, unknown
}

// problems lists what an expression uses that the control plane does not
// export. shown are the labels its legend or annotations display. This is not a
// PromQL parser: it knows the forms these files use, to need no dependency.
func (exported exportedMetrics) problems(expr string, shown ...string) []string {
	bare := promqlString.ReplaceAllString(expr, " ")
	if strings.ContainsAny(bare, "\"'`") {
		return []string{"strings must be closed and use double quotes"}
	}
	if !promqlBalanced(bare) {
		return []string{"unbalanced brackets"}
	}
	bare = promqlRange.ReplaceAllString(promqlBraces.ReplaceAllString(bare, " "), " ")
	names := promqlMetrics(bare)
	if len(names) == 0 {
		return []string{"names no metric"}
	}
	var found []string
	for _, name := range names {
		if _, ok := exported[name]; !ok {
			found = append(found, "metric "+name+" is not exported")
		}
	}
	for _, selector := range promqlSelector.FindAllStringSubmatch(expr, -1) {
		found = append(found, exported.selectorProblems(selector[1], selector[2])...)
	}
	for _, m := range promqlRate.FindAllStringIndex(bare, -1) {
		for _, name := range promqlMetrics(bare[m[1]:promqlClose(bare, m[1]-1)]) {
			if exported[name].kind == "gauge" {
				found = append(found, "rate of gauge "+name)
			}
		}
	}
	labels, unknown := exported.resultLabels(bare)
	for _, label := range unknown {
		found = append(found, "grouping label "+label+" does not exist")
	}
	for _, label := range shown {
		if !labels[label] {
			found = append(found, "shown label "+label+" is not in the result")
		}
	}
	return found
}

func (exported exportedMetrics) selectorProblems(name, matchers string) []string {
	if name == "" || slices.Contains(promqlKeywords, name) {
		return []string{"selector without a metric name"}
	}
	if strings.Trim(promqlMatcher.ReplaceAllString(matchers, ""), ", \n\t") != "" {
		return []string{"invalid matchers for " + name}
	}
	metric, ok := exported[name]
	if !ok {
		return nil // Already reported as not exported.
	}
	var found []string
	for _, m := range promqlMatcher.FindAllStringSubmatch(matchers, -1) {
		values, ok := metric.labels[m[1]]
		if !ok {
			found = append(found, "metric "+name+" has no label "+m[1])
			continue
		}
		if strings.Contains(m[3], "$") {
			continue // A dashboard variable.
		}
		wanted := []string{m[3]}
		if strings.HasSuffix(m[2], "~") {
			wanted = strings.Split(m[3], "|")
		}
		for _, value := range wanted {
			if !slices.Contains(values, value) {
				found = append(found, "metric "+name+" never has "+m[1]+"="+value)
			}
		}
	}
	return found
}

// submatches returns the first group of every match in the texts.
func submatches(re *regexp.Regexp, texts ...string) []string {
	var found []string
	for _, text := range texts {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			found = append(found, m[1])
		}
	}
	return found
}

func TestPromQLDriftCheckRejectsMistakes(t *testing.T) {
	exported := parseExportedMetrics(t, prometheusFixtureBody(t))
	const slow = `histogram_quantile(0.95, sum by (le, pool_id, pool) (rate(runnerhub_queue_delay_seconds_bucket[30m]))) > 300`
	for _, test := range []struct{ expr, legend, annotation, want string }{
		{expr: slow, legend: "{{pool}}", annotation: "{{ $labels.pool }}"},
		{expr: `runnerhub_pool_waiting_seconds > 900 unless on () runnerhub_maintenance_paused == 1`, annotation: "{{ $labels.pool }} {{ $value }}"},
		{expr: `sum(runnerhub_workers {state="busy"}) by (pool) / on (pool) max without (pool_id) (runnerhub_pool_max_workers offset 5m)`, legend: "{{ pool }}"},
		{expr: `runnerhub_workers * on (pool_id) group_left (pool) runnerhub_pool_max_workers`},
		{expr: `up{job="runnerhub"} == 0 or absent(up{job="runnerhub"})`},

		{expr: `runnerhub_gone{pool="x"}`, want: "metric runnerhub_gone is not exported"},
		{expr: `sum(runner_hub_workers) / 2`, want: "metric runner_hub_workers is not exported"},
		{expr: `runnerhub_queue_delay_seconds`, want: "metric runnerhub_queue_delay_seconds is not exported"},
		{expr: `vector(1)`, want: "names no metric"},
		{expr: `runnerhub_workers{host="nas"}`, want: "metric runnerhub_workers has no label host"},
		{expr: `runnerhub_workers{state=~"busy|idle", pool=~"$pool"}`, want: "metric runnerhub_workers never has state=idle"},
		{expr: `runnerhub_listener_state {state="reddy"} == 0`, want: "metric runnerhub_listener_state never has state=reddy"},
		{expr: `runnerhub_workers{state=busy}`, want: "invalid matchers for runnerhub_workers"},
		{expr: `{__name__="runnerhub_gone"}`, want: "names no metric"},
		{expr: `up or {__name__="runnerhub_gone"}`, want: "selector without a metric name"},
		{expr: `sum({__name__="runnerhub_gone"}) + up`, want: "selector without a metric name"},
		{expr: `up{__name__="runnerhub_gone"}`, want: "metric up has no label __name__"},

		{expr: strings.Replace(slow, "pool)", "pool_name)", 1), want: "grouping label pool_name does not exist"},
		{expr: `sum(runnerhub_workers) by (host)`, want: "grouping label host does not exist"},
		{expr: `sum without (host) (runnerhub_workers)`, want: "grouping label host does not exist"},
		{expr: `runnerhub_workers / on (host) runnerhub_pool_max_workers`, want: "grouping label host does not exist"},
		{expr: `runnerhub_workers / ignoring (host) runnerhub_pool_max_workers`, want: "grouping label host does not exist"},
		{expr: `runnerhub_workers * on (pool) group_left (host) runnerhub_pool_max_workers`, want: "grouping label host does not exist"},
		{expr: `runnerhub_pool_max_workers * on (pool) group_right (host) runnerhub_workers`, want: "grouping label host does not exist"},

		{expr: `runnerhub_host_state`, annotation: "{{ $labels.hostname }}", want: "shown label hostname is not in the result"},
		{expr: `runnerhub_host_state`, annotation: `{{ index $labels "hostname" }}`, want: "shown label hostname is not in the result"},
		{expr: `runnerhub_workers`, legend: "{{pool_name}}", want: "shown label pool_name is not in the result"},
		{expr: `sum by (pool_id) (runnerhub_workers)`, legend: "{{pool}}", want: "shown label pool is not in the result"},
		{expr: `sum(runnerhub_workers)`, legend: "{{pool}}", want: "shown label pool is not in the result"},

		{expr: `rate(runnerhub_recent_worker_failures[5m])`, want: "rate of gauge runnerhub_recent_worker_failures"},
		{expr: `irate(runnerhub_workers{state="busy"}[5m])`, want: "rate of gauge runnerhub_workers"},
		{expr: `sum(increase (runnerhub_workers[5m]))`, want: "rate of gauge runnerhub_workers"},

		{expr: `(up{job="runnerhub"} == 0`, want: "unbalanced brackets"},
		{expr: `up{job="runnerhub"} == 0)`, want: "unbalanced brackets"},
		{expr: `up{job="runnerhub" == 0`, want: "unbalanced brackets"},
		{expr: `rate(runnerhub_runner_requests_total[5m)]`, want: "unbalanced brackets"},
		{expr: `up{job="runnerhub} == 0`, want: "strings must be closed and use double quotes"},
	} {
		shown := append(submatches(legendLabel, test.legend), submatches(templateLabel, test.annotation)...)
		if got := strings.Join(exported.problems(test.expr, shown...), "; "); got != test.want {
			t.Errorf("%s (legend %q, annotation %q): got %q, want %q", test.expr, test.legend, test.annotation, got, test.want)
		}
	}
}

// Renaming a label in the exporter must fail every rule that shows it.
func TestPrometheusRulesNoticeRenamedLabel(t *testing.T) {
	body := prometheusFixtureBody(t)
	exported := parseExportedMetrics(t, strings.ReplaceAll(body, `,pool="`, `,pool_name="`))
	checked := 0
	for _, group := range loadPrometheusRules(t) {
		for _, rule := range group.Rules {
			if !strings.Contains(rule.Annotations["summary"], "$labels.pool ") {
				continue
			}
			checked++
			if len(exported.problems(rule.Expr, rule.shownLabels()...)) == 0 {
				t.Errorf("%s does not notice that the pool label is gone", rule.Alert)
			}
		}
	}
	if checked == 0 {
		t.Error("no rule shows the pool label")
	}
}

func TestGrafanaDashboardUsesExportedMetrics(t *testing.T) {
	raw, err := os.ReadFile(grafanaDashboardPath)
	if err != nil {
		t.Fatal(err)
	}
	type datasource struct{ Type, UID string }
	var dashboard struct {
		Title      string
		Templating struct {
			List []struct {
				Name, Type, Definition string
				Query                  json.RawMessage
			}
		}
		Panels []struct {
			ID         int
			Type       string
			Title      string
			Datasource datasource
			Panels     []json.RawMessage
			Targets    []struct {
				Expr         string
				LegendFormat string
				Datasource   datasource
			}
		}
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatal(err)
	}
	exported := parseExportedMetrics(t, prometheusFixtureBody(t))
	variables := map[string]string{}
	for _, v := range dashboard.Templating.List {
		variables[v.Name] = v.Type
		if v.Type != "query" {
			continue
		}
		var query struct{ Query string }
		if err := json.Unmarshal(v.Query, &query); err != nil {
			t.Fatalf("variable %s: %v", v.Name, err)
		}
		m := grafanaValues.FindStringSubmatch(query.Query)
		if m == nil || v.Definition != query.Query {
			t.Errorf("variable %s: unexpected query %q (definition %q)", v.Name, query.Query, v.Definition)
		} else if _, ok := exported[m[1]].labels[m[2]]; !ok {
			t.Errorf("variable %s: metric %s with label %s is not exported", v.Name, m[1], m[2])
		}
	}
	if variables["datasource"] != "datasource" {
		t.Error("the dashboard has no datasource variable")
	}
	want := datasource{Type: "prometheus", UID: "${datasource}"}
	ids := map[int]bool{}
	for _, panel := range dashboard.Panels {
		if ids[panel.ID] {
			t.Errorf("panel %q repeats ID %d", panel.Title, panel.ID)
		}
		ids[panel.ID] = true
		if panel.Type == "row" {
			// Panels saved inside a collapsed row would escape the checks below.
			if len(panel.Panels) > 0 {
				t.Errorf("row %q must be saved expanded", panel.Title)
			}
			continue
		}
		if len(panel.Targets) == 0 || panel.Datasource != want {
			t.Errorf("panel %q needs a query and the datasource variable", panel.Title)
		}
		for _, target := range panel.Targets {
			if target.Datasource != want {
				t.Errorf("panel %q has a query without the datasource variable", panel.Title)
			}
			for _, problem := range exported.problems(target.Expr, submatches(legendLabel, target.LegendFormat)...) {
				t.Errorf("panel %q: %s: %s", panel.Title, problem, target.Expr)
			}
		}
	}
	if len(ids) == 0 {
		t.Error("the dashboard has no panels")
	}
}

type prometheusRule struct {
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

// shownLabels lists the labels its templates use.
func (r prometheusRule) shownLabels() []string {
	texts := slices.AppendSeq(slices.Collect(maps.Values(r.Annotations)), maps.Values(r.Labels))
	return submatches(templateLabel, texts...)
}

type prometheusRuleGroup struct {
	Name  string           `yaml:"name"`
	Rules []prometheusRule `yaml:"rules"`
}

func loadPrometheusRules(t *testing.T) []prometheusRuleGroup {
	t.Helper()
	raw, err := os.ReadFile(prometheusRulesPath)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Groups []prometheusRuleGroup `yaml:"groups"`
	}
	// Prometheus rejects unknown fields, so a misspelled key must fail here too.
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		t.Fatal(err)
	}
	return file.Groups
}

func TestPrometheusRulesUseExportedMetrics(t *testing.T) {
	exported := parseExportedMetrics(t, prometheusFixtureBody(t))
	seen := map[string]bool{}
	for _, group := range loadPrometheusRules(t) {
		if group.Name == "" {
			t.Error("a rule group has no name")
		}
		for _, rule := range group.Rules {
			if rule.Alert == "" || seen[rule.Alert] {
				t.Errorf("missing or repeated alert name %q", rule.Alert)
			}
			seen[rule.Alert] = true
			if !promqlDuration.MatchString(rule.For) {
				t.Errorf("%s: invalid for: %q", rule.Alert, rule.For)
			}
			if rule.Labels["severity"] == "" || rule.Annotations["summary"] == "" {
				t.Errorf("%s: needs a severity and a summary", rule.Alert)
			}
			for _, problem := range exported.problems(rule.Expr, rule.shownLabels()...) {
				t.Errorf("%s: %s: %s", rule.Alert, problem, rule.Expr)
			}
		}
	}
	if len(seen) == 0 {
		t.Error("the rules file has no alerts")
	}
}
