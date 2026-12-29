package server

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// shippedQuery is a PromQL expression in one of the files of deploy/observability.
type shippedQuery struct {
	where, expr string
	// shown are the labels that the texts next to it take from the answer.
	shown []string
}

func shippedFile(t *testing.T, elem ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(shipped.Path(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// shownLabels returns the labels that a template of Prometheus or Grafana names.
func shownLabels(template *regexp.Regexp, texts ...string) []string {
	var labels []string
	for _, found := range template.FindAllStringSubmatch(strings.Join(texts, "\n"), -1) {
		labels = append(labels, found[1])
	}
	return labels
}

type shippedAlert struct {
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

func shippedAlerts(t *testing.T) []shippedAlert {
	t.Helper()
	var file struct {
		Groups []struct {
			Rules []shippedAlert `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(shippedFile(t, "deploy", "observability", "alerting-rules.yml"), &file); err != nil {
		t.Fatal(err)
	}
	var alerts []shippedAlert
	for _, group := range file.Groups {
		alerts = append(alerts, group.Rules...)
	}
	return alerts
}

// dashboardQueries returns the queries of the panels and of the variables.
func dashboardQueries(t *testing.T) []shippedQuery {
	t.Helper()
	var dashboard struct {
		Templating struct {
			List []struct{ Name, Definition string }
		}
		Panels []struct {
			ID      int
			Type    string
			Title   string
			Targets []struct{ Expr, LegendFormat string }
		}
	}
	if err := json.Unmarshal(shippedFile(t, "deploy", "observability", "dashboard.json"), &dashboard); err != nil {
		t.Fatal(err)
	}
	var queries []shippedQuery
	labelValues, legend := regexp.MustCompile(`^label_values\((.+), (\w+)\)$`), regexp.MustCompile(`\{\{\s*(\w+)\s*\}\}`)
	for _, v := range dashboard.Templating.List {
		if found := labelValues.FindStringSubmatch(v.Definition); found != nil {
			queries = append(queries, shippedQuery{where: "the variable " + v.Name, expr: found[1], shown: found[2:]})
		}
	}
	ids := make(map[int]bool)
	for _, panel := range dashboard.Panels {
		if ids[panel.ID] {
			t.Errorf("two panels have the ID %d", panel.ID)
		}
		ids[panel.ID] = true
		if panel.Type != "row" && len(panel.Targets) == 0 {
			t.Errorf("the panel %q shows nothing", panel.Title)
		}
		for _, target := range panel.Targets {
			queries = append(queries, shippedQuery{where: fmt.Sprintf("the panel %q", panel.Title), expr: target.Expr, shown: shownLabels(legend, target.LegendFormat)})
		}
	}
	return queries
}

// Prometheus does not mind a metric that does not exist: the alert never fires and
// the panel stays empty.
func TestTheShippedRulesAndDashboardUseMetricsOfTheServer(t *testing.T) {
	node := openSingleNodeRaftApp(t)
	defer node.cleanup()
	known := metric.Described(prometheus.DefaultRegisterer.(*prometheus.Registry), node.app.Metrics)
	// The labels that a scrape gives to every series, and the metric that it adds.
	scraped := []string{"job", "instance"}
	known["up"] = nil

	queries := dashboardQueries(t)
	labels := regexp.MustCompile(`\$labels\.(\w+)`)
	for _, alert := range shippedAlerts(t) {
		queries = append(queries, shippedQuery{where: alert.Alert, expr: alert.Expr, shown: shownLabels(labels, alert.Annotations["summary"], alert.Annotations["description"])})
	}
	for _, q := range queries {
		e := metric.ParseExpression(q.expr)
		if len(e.Reads) == 0 {
			t.Errorf("%s reads no metric: %s", q.where, q.expr)
		}
		has := slices.Clone(scraped)
		for _, read := range e.Reads {
			own, exists := known[read.Metric]
			if histogram, bucket := strings.CutSuffix(read.Metric, "_bucket"); bucket {
				own, exists = known[histogram]
				own = append(slices.Clone(own), "le")
			}
			if !exists {
				t.Errorf("%s: the server has no metric %s", q.where, read.Metric)
				continue
			}
			for _, label := range read.Labels {
				if !slices.Contains(own, label) && !slices.Contains(scraped, label) {
					t.Errorf("%s: %s has no label %s", q.where, read.Metric, label)
				}
			}
			has = append(has, own...)
		}
		for _, label := range slices.Concat(e.Groups, q.shown) {
			if !slices.Contains(has, label) {
				t.Errorf("%s: nothing in the expression has the label %s: %s", q.where, label, q.expr)
			}
		}
	}
}

// Whoever is woken by an alert finds out what it means and what to do.
func TestEveryShippedAlertIsDocumented(t *testing.T) {
	page := string(shippedFile(t, "docs", "observability.md"))
	alerts := shippedAlerts(t)
	if len(alerts) == 0 {
		t.Fatal("the file has no alerts")
	}
	for _, alert := range alerts {
		if !strings.Contains(page, "\n### "+alert.Alert+"\n") {
			t.Errorf("docs/observability.md has no section %s", alert.Alert)
		}
		if want := "https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#" + strings.ToLower(alert.Alert); alert.Annotations["runbook_url"] != want {
			t.Errorf("%s: the runbook is %q, want %q", alert.Alert, alert.Annotations["runbook_url"], want)
		}
		if severity := alert.Labels["severity"]; severity != "critical" && severity != "warning" {
			t.Errorf("%s: the severity is %q", alert.Alert, severity)
		}
	}
}

// An operator who meets a metric in Prometheus looks for it on this page, and whoever
// writes a query takes its labels from there.
func TestEveryMetricIsDocumented(t *testing.T) {
	node := openSingleNodeRaftApp(t)
	defer node.cleanup()
	known := metric.Described(prometheus.DefaultRegisterer.(*prometheus.Registry), node.app.Metrics)
	page := string(shippedFile(t, "docs", "observability.md"))

	// The page can have the labels in any order, and with a value: `codeq_x{kind="y",command}`.
	written := func(name string, labels []string) string {
		return name + "{" + strings.Join(slices.Sorted(slices.Values(labels)), ",") + "}"
	}
	value := regexp.MustCompile(`="[^"]*"`)
	documented := make(map[string]bool)
	for _, found := range regexp.MustCompile("`(codeq_\\w+)(?:\\{(.+?)\\})?`").FindAllStringSubmatch(page, -1) {
		documented[written(found[1], strings.Split(value.ReplaceAllString(found[2], ""), ","))] = true
	}
	for name, labels := range known {
		// The library of Prometheus documents the ones that it adds.
		if strings.HasPrefix(name, "codeq_") && !documented[written(name, labels)] {
			t.Errorf("docs/observability.md does not explain %s", written(name, labels))
		}
	}

	row := regexp.MustCompile("(?m)^\\| `(\\w+)")
	for _, table := range regexp.MustCompile(`(?m)^\| Metric \|.*\n(?:\|.*\n)+`).FindAllString(page, -1) {
		for _, found := range row.FindAllStringSubmatch(table, -1) {
			if _, exists := known[found[1]]; !exists {
				t.Errorf("docs/observability.md explains %s, which the server does not have", found[1])
			}
		}
	}
}

// "make test-alerts" runs the tests of the alerts. It does not say that an alert has
// none.
func TestEveryShippedAlertIsTested(t *testing.T) {
	var file struct {
		Tests []struct {
			Alerts []struct {
				Name  string `yaml:"alertname"`
				Fires []any  `yaml:"exp_alerts"`
			} `yaml:"alert_rule_test"`
			Queries []struct {
				Expr string `yaml:"expr"`
				Is   []any  `yaml:"exp_samples"`
			} `yaml:"promql_expr_test"`
		} `yaml:"tests"`
	}
	if err := yaml.Unmarshal(shippedFile(t, "deploy", "observability", "alerting-rules.test.yml"), &file); err != nil {
		t.Fatal(err)
	}
	fires := make(map[string]bool)
	asked := regexp.MustCompile(`ALERTS\{alertname="(\w+)"`)
	for _, test := range file.Tests {
		for _, alert := range test.Alerts {
			fires[alert.Name] = fires[alert.Name] || len(alert.Fires) > 0
		}
		for _, query := range test.Queries {
			if found := asked.FindStringSubmatch(query.Expr); found != nil {
				fires[found[1]] = fires[found[1]] || len(query.Is) > 0
			}
		}
	}
	for _, alert := range shippedAlerts(t) {
		if !fires[alert.Alert] {
			t.Errorf("no test of deploy/observability/alerting-rules.test.yml sees %s fire", alert.Alert)
		}
	}
}
