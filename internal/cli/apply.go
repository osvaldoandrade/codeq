package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func (a *app) applyCmd() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Create or change the topics, subscriptions and schedules in a file",
		Long: "Creates the topics, the subscriptions and the schedules in a file, or changes them to what it says. Each document\n" +
			"of the file, in YAML or JSON, has one of them:\n\n" +
			"  kind: Topic\n" +
			"  name: orders\n" +
			"  spec: {priorityTiers: [0, 5], maxAttempts: 3}\n" +
			"  ---\n" +
			"  kind: Subscription\n" +
			"  topic: orders\n" +
			"  name: billing\n" +
			"  spec: {priorityTiers: [0], maxAttempts: 3, filter: {metadata: {region: eu}}}\n" +
			"  ---\n" +
			"  kind: Schedule\n" +
			"  name: nightly\n" +
			"  spec: {cron: 0 3 * * *, timezone: America/Sao_Paulo, command: SYNC, payload: {full: true}}\n\n" +
			"A spec has the fields of the API, and it is the whole of it: what it leaves out goes back to its default. The\n" +
			"command reads all documents and asks the server for what is there before it changes anything. Then it goes through\n" +
			"them in their order, and stops at the first that the server refuses. It deletes nothing, and running it again\n" +
			"does no harm.",
		Example: "codeq apply -f queues.yaml",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			all, err := c.resources(path)
			if err != nil {
				return err
			}
			return c.applyAll(all)
		}),
	}
	fileFlag(cmd, &path, "File with the documents, or - for the standard input (required)")
	return printsOwn(cmd, "a line for each")
}

// resources returns what the documents in a file describe. It fails when anything is wrong
// with any of them.
func (c *conn) resources(path string) ([]*resource, error) {
	texts, err := c.readDocuments(path)
	if err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		return nil, fmt.Errorf("%s has no document", fileName(path))
	}
	var (
		all   []*resource
		wrong []error
	)
	seen := map[string]bool{}
	for i, text := range texts {
		r, err := c.described(text)
		if err == nil && seen[r.String()] {
			err = fmt.Errorf("%s is there twice", r)
		}
		if err != nil {
			wrong = append(wrong, fmt.Errorf("%s, document %d: %w", fileName(path), i+1, err))
			continue
		}
		seen[r.String()] = true
		all = append(all, r)
	}
	return all, errors.Join(wrong...)
}

// described returns the resource that a document describes.
func (c *conn) described(text []byte) (*resource, error) {
	var d struct {
		Kind  string          `json:"kind"`
		Topic string          `json:"topic"`
		Name  string          `json:"name"`
		Spec  json.RawMessage `json:"spec"`
	}
	if err := strictly(text, &d, "kind", "name", "spec"); err != nil {
		return nil, err
	}
	if d.Kind == kindSubscription && d.Topic == "" {
		return nil, fmt.Errorf("%s %s: topic is missing", d.Kind, d.Name)
	}
	if d.Kind != kindSubscription && d.Topic != "" {
		return nil, fmt.Errorf("%s %s: only a %s has a topic", d.Kind, d.Name, kindSubscription)
	}
	r, err := c.resource(d.Kind, d.Topic, d.Name, d.Spec)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
	}
	return r, nil
}

// applyAll creates or changes resources, one after the other, up to the first that fails.
func (c *conn) applyAll(all []*resource) error {
	c.catchUp()
	before := make([]int64, len(all))
	for i, r := range all {
		var err error
		if before[i], err = c.before(r); err != nil {
			return c.about(r, err, "Nothing was changed.")
		}
	}
	done := make([]*change, 0, len(all))
	for i, r := range all {
		made, err := c.apply(r, before[i])
		if err != nil {
			return errors.Join(c.printChanges(done), c.about(r, err, "Done before it: "+names(all[:i])+". Not begun: "+names(all[i+1:])+"."))
		}
		done = append(done, made)
		if c.format != "" {
			continue
		}
		if err := c.say("%s %s, version %d", r, made.Result, made.Version); err != nil {
			return err
		}
	}
	return c.printChanges(done)
}

// names returns the names of resources with commas between them.
func names(all []*resource) string {
	if len(all) == 0 {
		return "nothing"
	}
	texts := make([]string, len(all))
	for i, r := range all {
		texts[i] = r.String()
	}
	return strings.Join(texts, ", ")
}

// printChanges prints what was done, unless each has its line already.
func (c *conn) printChanges(done []*change) error {
	c.settled()
	if c.format == "" {
		return nil
	}
	if c.format.forPrograms() {
		return c.format.printOwn(c.stdout, struct {
			Changes []*change `json:"changes"`
		}{done})
	}
	t := newTable(c.stdout, "KIND", "NAME", "RESULT", "VERSION")
	for _, made := range done {
		name := made.Name
		if made.Topic != "" {
			name = made.Topic + ":" + name // as its queue
		}
		t.add(made.Kind, name, made.Result, count(made.Version))
	}
	return t.flush()
}
