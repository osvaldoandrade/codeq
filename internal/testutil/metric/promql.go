package metric

import (
	"regexp"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// Expression is what a PromQL expression names.
type Expression struct {
	Reads []Selector
	// Groups are the labels that it groups or matches by.
	Groups []string
}

// Selector is one metric in an expression, with the labels it is narrowed down by.
type Selector struct {
	Metric string
	Labels []string
}

var (
	promQLText  = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'`)
	promQLRange = regexp.MustCompile(`\[[^\]]*\]`)
	promQLGroup = regexp.MustCompile(`\b(?:by|without|on|ignoring|group_left|group_right)\s*\(([^)]*)\)`)
	// promQLName finds a name with what follows it: the bracket of a function, or
	// the matchers of a metric.
	promQLName    = regexp.MustCompile(`\b([a-zA-Z_][\w:]*)\s*(\(|\{[^}]*\})?`)
	promQLKeyword = regexp.MustCompile(`^(?:and|or|unless|atan2|bool|offset|Inf|NaN)$`)
	promQLMatcher = regexp.MustCompile(`(\w+)\s*(?:=|!)`)
	promQLLabel   = regexp.MustCompile(`\w+`)
)

// ParseExpression reads the names in a PromQL expression, which may have variables
// of Grafana in its texts and its ranges. It does not check the grammar.
func ParseExpression(expr string) Expression {
	var e Expression
	expr = promQLRange.ReplaceAllString(promQLText.ReplaceAllString(expr, `""`), "")
	for _, group := range promQLGroup.FindAllStringSubmatch(expr, -1) {
		e.Groups = append(e.Groups, promQLLabel.FindAllString(group[1], -1)...)
	}
	for _, name := range promQLName.FindAllStringSubmatch(promQLGroup.ReplaceAllString(expr, " "), -1) {
		if name[2] == "(" || promQLKeyword.MatchString(name[1]) {
			continue
		}
		read := Selector{Metric: name[1]}
		for _, matcher := range promQLMatcher.FindAllStringSubmatch(name[2], -1) {
			read.Labels = append(read.Labels, matcher[1])
		}
		e.Reads = append(e.Reads, read)
	}
	return e
}

var describedAs = regexp.MustCompile(`^Desc\{fqName: "([^"]+)", .*, variableLabels: \{(.*)\}\}$`)

// Described returns every metric that the registries can have, also one without a
// value yet, and its labels.
func Described(registries ...*prometheus.Registry) map[string][]string {
	known := make(map[string][]string)
	for _, registry := range registries {
		descs := make(chan *prometheus.Desc)
		go func() { registry.Describe(descs); close(descs) }()
		for desc := range descs {
			if found := describedAs.FindStringSubmatch(desc.String()); found != nil {
				known[found[1]] = slices.DeleteFunc(strings.Split(found[2], ","), func(label string) bool { return label == "" })
			}
		}
	}
	return known
}
