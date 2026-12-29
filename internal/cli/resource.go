package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The kinds of a resource. The documents of codeq apply name them.
const (
	kindTopic        = "Topic"
	kindSubscription = "Subscription"
	kindSchedule     = "Schedule"
)

// resource is a topic, a subscription or a schedule, as a file describes it.
type resource struct {
	kind string
	// topic is the one of a subscription.
	topic, name string
	// get asks the server for it, and put creates or changes it. The answer has the
	// version.
	get, put func(ctx context.Context) error
}

func (r *resource) String() string {
	if r.topic != "" {
		return fmt.Sprintf("%s %s of the topic %s", r.kind, r.name, r.topic)
	}
	return r.kind + " " + r.name
}

// resource returns what a spec describes. It checks what can be checked without the
// server.
func (c *conn) resource(kind, topic, name string, spec []byte) (*resource, error) {
	r := &resource{kind: kind, topic: topic, name: name}
	var err error
	switch kind {
	case kindTopic:
		var policy adminclient.TopicPolicy
		err = strictly(spec, &policy, "priorityTiers", "maxAttempts")
		r.get = func(ctx context.Context) error { return failed(c.api.GetTopic(ctx, name)) }
		r.put = func(ctx context.Context) error { return failed(c.api.PutTopic(ctx, name, policy)) }
	case kindSubscription:
		var policy adminclient.SubscriptionSpec
		err = strictly(spec, &policy, "priorityTiers", "maxAttempts")
		r.get = func(ctx context.Context) error { return failed(c.api.GetSubscription(ctx, topic, name)) }
		r.put = func(ctx context.Context) error { return failed(c.api.PutSubscription(ctx, topic, name, policy)) }
	case kindSchedule:
		var rule adminclient.ScheduleSpec
		err = strictly(spec, &rule, "cron", "command")
		r.get = func(ctx context.Context) error { return failed(c.api.GetSchedule(ctx, name)) }
		r.put = func(ctx context.Context) error { return failed(c.api.PutSchedule(ctx, name, rule)) }
	default:
		return nil, fmt.Errorf("kind is %s, %s or %s, and not %q", kindTopic, kindSubscription, kindSchedule, kind)
	}
	if err != nil {
		return nil, fmt.Errorf("spec: %w", err)
	}
	return r, nil
}

// failed returns the error of a call whose answer the wire has.
func failed[T any](_ T, err error) error { return err }

// strictly reads a JSON object into v. A field that v does not have is an error, because
// it would be lost without a word, and so is one that is required and missing.
func strictly(object []byte, v any, required ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(object, &fields); err != nil || fields == nil {
		return errors.New("it has to be an object")
	}
	for _, name := range required {
		if _, there := fields[name]; !there {
			return fmt.Errorf("%s is missing", name)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(object))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(v)
	var wrong *json.UnmarshalTypeError
	switch {
	case errors.As(err, &wrong):
		return fmt.Errorf("%s has the wrong type: %s", wrong.Field, wrong.Value)
	case err != nil:
		return errors.New(strings.TrimPrefix(err.Error(), "json: "))
	default:
		return nil
	}
}

// change is what became of a resource.
type change struct {
	Kind    string `json:"kind"`
	Topic   string `json:"topic,omitempty"`
	Name    string `json:"name"`
	Result  string `json:"result"`
	Version int64  `json:"version"`
}

// before returns the version that the server has of a resource, and 0 when there is none.
func (c *conn) before(r *resource) (int64, error) {
	err := r.get(c.within(answerIn))
	if errors.Is(err, domain.ErrNotFound) && !noSuchRoute(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return c.version()
}

// apply creates or changes a resource. before is the version that the server had of it.
func (c *conn) apply(r *resource, before int64) (*change, error) {
	if err := r.put(c.within(answerIn)); err != nil {
		return nil, err
	}
	version, err := c.version()
	return &change{Kind: r.kind, Topic: r.topic, Name: r.name, Result: c.result(before, version), Version: version}, err
}

// result says what a PUT has done with a resource that has this version now.
func (c *conn) result(before, version int64) string {
	const first = 1
	switch {
	case c.wire.last.status == http.StatusCreated:
		return "created"
	case before == 0 && version == first && c.wire.sent > 1:
		return "created" // by a request whose answer got lost
	case version == before, version == first:
		return "unchanged"
	default:
		return "changed"
	}
}

// version returns the version in the last answer.
func (c *conn) version() (int64, error) {
	c.settled()
	var stored struct {
		Version int64 `json:"version"`
	}
	err := json.Unmarshal(c.answer(), &stored)
	return stored.Version, err
}

// appliesOne returns a command that applies a file with one spec. names returns the topic
// of a subscription and the name of the resource in the arguments.
func (a *app) appliesOne(cmd *cobra.Command, kind string, names func(args []string) (topic, name string)) *cobra.Command {
	var path string
	cmd.RunE = a.online(func(c *conn, args []string) error {
		specs, err := c.readDocuments(path)
		if err != nil {
			return err
		}
		if len(specs) != 1 {
			return fmt.Errorf("%s has %d documents, and this takes one", fileName(path), len(specs))
		}
		topic, name := names(args)
		r, err := c.resource(kind, topic, name, specs[0])
		if err != nil {
			return fmt.Errorf("%s: %w", fileName(path), err)
		}
		c.catchUp()
		before, err := c.before(r)
		if err != nil {
			return err
		}
		done, err := c.apply(r, before)
		if err != nil {
			return err
		}
		return c.done("%s %s, version %d", r, done.Result, done.Version)
	})
	fileFlag(cmd, &path, "File with the spec, in YAML or JSON, or - for the standard input (required)")
	return prints(cmd, "")
}

func fileFlag(cmd *cobra.Command, path *string, usage string) {
	cmd.Flags().StringVarP(path, "file", "f", "", usage)
	_ = cmd.MarkFlagRequired("file")
}

// readDocuments returns the JSON of the documents in a file.
func (c *conn) readDocuments(path string) ([][]byte, error) {
	file := c.cmd.InOrStdin()
	if path != "-" {
		opened, err := os.Open(filepath.Clean(path))
		if err != nil {
			return nil, err
		}
		defer func() { _ = opened.Close() }()
		file = opened
	}
	content, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	found, err := documents(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", fileName(path), err)
	}
	return found, nil
}

// fileName returns what an error calls the file.
func fileName(path string) string {
	if path == "-" {
		return "the standard input"
	}
	return path
}
