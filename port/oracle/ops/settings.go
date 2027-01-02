//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/memlimit"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// settingsFile is the name that a message has for the file with the settings.
const settingsFile = "codeq.yaml"

var configOps = []Op{
	{
		Name: "config.defaults", In: "", Out: "yaml", From: "pkg/config.Check without a file, pkg/config.Config.MaskedYAML",
		Do: func(Args) Answer {
			defer environment(nil)()
			settings, err := config.Check("")
			if settings == nil {
				return refused(err)
			}
			return result(settings.MaskedYAML())
		},
	},
	{
		Name: "config.check", In: "yaml environment", Out: "changed errors",
		From: "pkg/config.Check, pkg/config.Config.MaskedYAML; changed has the settings that are not those of an empty file, by their keys, and null stands for settings that cannot be used or shown; the file of a message is " + settingsFile,
		Do:   checkSettings,
	},
}

// checkSettings puts the settings where the server looks for them: into a file, and
// into the environment of the process, which has nothing else meanwhile. The file is
// a pipe, because a disk would take most of the time.
func checkSettings(in Args) Answer {
	from, to, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	defer func() { _ = from.Close() }()
	go func() {
		_, _ = to.Write(in.Bytes(0))
		_ = to.Close()
	}()
	path := fmt.Sprintf("/dev/fd/%d", from.Fd())
	defer environment(decoded[map[string]string](in, 1))()
	settings, err := config.Check(path)
	problems := problemsIn(err)
	said := make([]string, 0, len(problems))
	for _, problem := range problems {
		said = append(said, strings.ReplaceAll(problem.Error(), path, settingsFile))
	}
	return ok(encoded(changedIn(settings)), encoded(said))
}

// environment replaces the variables of the process and returns what puts them back.
func environment(variables map[string]string) (restore func()) {
	before := os.Environ()
	set := func(name, value string) {
		if err := os.Setenv(name, value); err != nil {
			panic(badQuestion(err.Error()))
		}
	}
	os.Clearenv()
	for name, value := range variables {
		set(name, value)
	}
	return func() {
		os.Clearenv()
		for _, variable := range before {
			name, value, _ := strings.Cut(variable, "=")
			set(name, value)
		}
	}
}

func problemsIn(err error) []error {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		return joined.Unwrap()
	}
	if err != nil {
		return []error{err}
	}
	return nil
}

// changedIn returns the settings that have another value than without a file.
func changedIn(settings *config.Config) map[string]any {
	if settings == nil {
		return nil
	}
	restore := environment(nil)
	defer restore()
	empty, _ := config.Check("")
	before, after := map[string]any{}, map[string]any{}
	shown, err := masked(settings)
	if err != nil {
		return nil // the errors of the check say why
	}
	flatten("", shown, after)
	shown, err = masked(empty)
	if err != nil {
		panic(err)
	}
	flatten("", shown, before)
	changed := map[string]any{}
	for key, value := range after {
		if old, had := before[key]; !had || !reflect.DeepEqual(old, value) {
			changed[key] = value
		}
	}
	for key := range before {
		if _, has := after[key]; !has {
			changed[key] = nil
		}
	}
	return changed
}

func masked(settings *config.Config) (tree map[string]any, err error) {
	text, err := settings.MaskedYAML()
	if err != nil {
		return nil, err
	}
	return tree, yaml.Unmarshal(text, &tree)
}

func flatten(prefix string, tree, into map[string]any) {
	for key, value := range tree {
		if inner, nested := value.(map[string]any); nested && len(inner) > 0 {
			flatten(prefix+key+".", inner, into)
			continue
		}
		into[prefix+key] = value
	}
}

var memoryOps = []Op{
	{
		Name: "memory.limit", In: "content", Out: "bytes limited", From: "internal/memlimit.ParseLimit",
		Do: func(in Args) Answer {
			bytes, limited, err := memlimit.ParseLimit(in.Text(0))
			if err != nil {
				return refused(err)
			}
			return ok(bytes, limited)
		},
	},
	{
		Name: "memory.resolve", In: "explicit self_cgroup files", Out: "bytes source", From: "internal/memlimit.Resolve over internal/cgroup.Source; files are the contents below the root of the hierarchy, by their paths",
		Do: resolveMemory,
	},
	{
		Name: "memory.plan", In: "limit shards cache_bytes memtable_bytes", Out: "plan pebble_bytes", From: "internal/memlimit.Derive, Plan.PebbleBytes",
		Do: func(in Args) Answer {
			plan := memlimit.Derive(in.Int64(0), in.Int(1), memlimit.Overrides{CacheBytes: in.Int64(2), MemTableBytes: in.Int64(3)})
			return ok(encoded(plan), plan.PebbleBytes())
		},
	},
	{
		Name: "memory.go_limit", In: "limit fraction", Out: "bytes", From: "internal/memlimit.GoMemLimit",
		Do: func(in Args) Answer { return ok(memlimit.GoMemLimit(in.Int64(0), in.Float(1))) },
	},
}

func resolveMemory(in Args) Answer {
	root, err := os.MkdirTemp("", "codeq-oracle-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(root) }()
	self := filepath.Join(root, "self")
	files := map[string]string{"self": in.Text(1)}
	for name, content := range decoded[map[string]string](in, 2) {
		if !filepath.IsLocal(name) {
			panic(badQuestion("the path " + name + " leaves the root"))
		}
		files[filepath.Join("cgroup", name)] = content
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(content), 0o600)); err != nil {
			panic(fmt.Errorf("the files of a hierarchy: %w", err))
		}
	}
	limit, source, err := memlimit.Resolve(in.Int64(0), memlimit.Source{Root: filepath.Join(root, "cgroup"), SelfCgroup: self})
	if err != nil {
		return refused(err)
	}
	return ok(limit, source)
}
