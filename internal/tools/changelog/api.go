package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

// apiChange is one entry of a report of oasdiff: something that the OpenAPI
// document says in another way than the one of an older release.
type apiChange struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Level     int    `json:"level"`
	Operation string `json:"operation"` // the method; empty when the change belongs to no operation
	Path      string `json:"path"`      // of a webhook: webhookPrefix and its name
}

// webhookPrefix is what oasdiff writes before the name of a webhook.
const webhookPrefix = "webhook:"

// The levels of oasdiff.
const (
	levelInfo = iota + 1
	levelWarning
	levelError
)

// contract has the changes that oasdiff judges in another way than the contract of
// codeQ does, and says whether they break it.
//
// Much of what goes away is a note to oasdiff, because a client may have managed
// without it. The contract promises that a minor release only adds (ADR 0017).
var contract = map[string]bool{
	"api-path-removed-with-deprecation":                   true,
	"api-removed-with-deprecation":                        true,
	"optional-response-header-removed":                    true,
	"request-parameter-removed-with-deprecation":          true,
	"request-property-removed-with-deprecation":           true,
	"response-non-success-status-removed":                 true,
	"response-optional-property-removed":                  true,
	"response-property-enum-value-removed":                true, // an error code, for example
	"response-required-property-removed-with-deprecation": true,
	"webhook-removed-with-deprecation":                    true,

	// The same request gets something else.
	"request-parameter-default-value-changed": true,
	"request-property-default-value-changed":  true,

	// The document tells clients to accept a value that they do not know.
	"response-property-enum-value-added": false,
}

// webhookContract is the same for what the server sends to a webhook, which is a
// request too in the words of oasdiff.
var webhookContract = map[string]bool{
	"request-parameter-removed":           true, // a header
	"request-property-removed":            true,
	"request-property-enum-value-removed": true,
	"request-property-enum-value-added":   false,
}

// higherLimit has the names of the changes that raise a limit or take it away: of a
// length, a number of items or fields, or a number. In a request that is an addition,
// and in an answer or an event the document tells clients to expect it.
var higherLimit = regexp.MustCompile(`-max(-[a-z]+)?-(increased|unset)$`)

// breaks reports whether the change takes something from a client. What the contract
// does not judge breaks when oasdiff warns of it: the server refuses a request that it
// took before, or gives an answer that a client did not have to expect.
func (c apiChange) breaks() bool {
	if higherLimit.MatchString(c.ID) {
		return false
	}
	if strings.HasPrefix(c.Path, webhookPrefix) {
		if breaks, judged := webhookContract[c.ID]; judged {
			return breaks
		}
	}
	if breaks, judged := contract[c.ID]; judged {
		return breaks
	}
	return c.Level >= levelWarning
}

// wholeAPI is the subject of a change that belongs to no operation, such as another
// kind of token.
const wholeAPI = "/v1/codeq"

// subject is what the changelog has to name to announce the change: the operation, as
// in "GET /v1/codeq/tasks/{id}", or the event of a webhook.
func (c apiChange) subject() string {
	event, webhook := strings.CutPrefix(c.Path, webhookPrefix)
	switch {
	case webhook:
		return event
	case c.Path == "":
		return wholeAPI
	default:
		return c.Operation + " " + c.Path
	}
}

// announcement is a text that says what breaks or goes, and the file it is in.
type announcement struct {
	file string
	text string // in one line
}

// names reports whether the text has the subject in it, and not only as a part of a
// longer path or name.
func (a announcement) names(subject string) bool {
	return regexp.MustCompile(`(^|[^\w/.-])` + regexp.QuoteMeta(subject) + `([^\w/{-]|$)`).MatchString(a.text)
}

// announcing are the categories whose fragments announce a change that breaks
// clients. An upcoming fragment does not: its change comes a release later.
var announcing = []string{categoryBreaking, categoryRemoved}

// announcements returns what the changelog says about the time since a release: the
// fragments of the next one, and the sections above that release. The commit of a
// release has such a section, and no fragments any more.
func announcements(repo *os.Root, since string) ([]announcement, error) {
	fragments, err := loadFragments(repo)
	if err != nil {
		return nil, err
	}
	doc, err := readLines(repo, changelogFile)
	if err != nil {
		return nil, err
	}
	var found []announcement
	for _, f := range fragments {
		if slices.Contains(announcing, f.category) {
			found = append(found, announcement{file: fragmentsDir + "/" + f.file, text: oneLine(f.lines)})
		}
	}
	return append(found, announcement{file: changelogFile, text: oneLine(sectionsAbove(doc, since))}), nil
}

// sectionsAbove returns the lines about what breaks or goes in the releases of
// CHANGELOG.md that are newer than a version. Without a section of that version it
// returns none, because nothing says which releases are newer.
func sectionsAbove(doc []string, version string) []string {
	start, _, _ := findRelease(doc, version)
	var lines []string
	announces := false
	for _, line := range doc[:start] {
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			announces = slices.ContainsFunc(categories, func(c category) bool {
				return c.heading == heading && slices.Contains(announcing, c.name)
			})
		} else if announces {
			lines = append(lines, line)
		}
	}
	return lines
}

// oneLine joins lines to one with single spaces, so that a name is found wherever the
// text is wrapped.
func oneLine(lines []string) string {
	return strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
}

// invalidReport is a file that is not a report of oasdiff as this command knows it.
// Without the error, a report of another shape would have no change that breaks.
type invalidReport struct {
	file   string
	reason string
}

func (e *invalidReport) Error() string {
	return e.file + " is not a report of \"oasdiff changelog --format json\": " + e.reason
}

func readReport(repo *os.Root, file string) ([]apiChange, error) {
	data, err := repo.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var changes []apiChange
	if err := json.Unmarshal(data, &changes); err != nil {
		return nil, &invalidReport{file: file, reason: err.Error()}
	}
	for i, c := range changes {
		if c.ID == "" || c.Level < levelInfo || c.Level > levelError {
			return nil, &invalidReport{file: file, reason: fmt.Sprintf("change %d has the id %q and the level %d", i+1, c.ID, c.Level)}
		}
	}
	return changes, nil
}

// unannounced is the failure of an API that takes something from its clients and does
// not tell them.
type unannounced struct {
	since   string
	changes []apiChange
}

func (e *unannounced) Error() string {
	changes := make([]string, len(e.changes))
	var names []string
	for i, c := range e.changes {
		changes[i] = "  " + c.subject() + ": " + c.Text
		if name := "`" + c.subject() + "`"; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return fmt.Sprintf(`this breaks clients of v%s, and the changelog does not announce it:
%s
Take it back, or create %s/%s-<issue>-<slug>.md (%s-<issue>-<slug>.md when something is gone).
The file has to name %s, and it says what a client has to do.`,
		e.since, strings.Join(changes, "\n"), fragmentsDir, categoryBreaking, categoryRemoved, strings.Join(names, ", "))
}

// api requires that the changelog announces every change of the HTTP API since a
// release that breaks a client.
func api(repo *os.Root, opts options, stdout io.Writer) error {
	changes, err := readReport(repo, opts.report)
	if err != nil {
		return err
	}
	said, err := announcements(repo, opts.version)
	if err != nil {
		return err
	}
	var announced []string
	silent := &unannounced{since: opts.version}
	for _, c := range changes {
		if !c.breaks() {
			continue
		}
		at := slices.IndexFunc(said, func(a announcement) bool { return a.names(c.subject()) })
		if at < 0 {
			silent.changes = append(silent.changes, c)
			continue
		}
		announced = append(announced, fmt.Sprintf("  %s: %s (%s)\n", c.subject(), c.Text, said[at].file))
	}
	if len(silent.changes) > 0 {
		return silent
	}
	fmt.Fprintf(stdout, "changes of the HTTP API since v%s: %d; those that break clients, all announced: %d\n%s",
		opts.version, len(changes), len(announced), strings.Join(announced, ""))
	return nil
}
