// Package shipped reads the deployment files of the repository the way the
// tools they are written for do, so that a test can give the server the
// environment it would find in such a container.
package shipped

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Path returns the path of a file of the repository.
func Path(elem ...string) string {
	_, self, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(self), "..", "..", "..")
	return filepath.Join(append([]string{root}, elem...)...)
}

// read returns the content of a file whose path is one that Path returns, and of
// none outside the repository.
func read(file string) ([]byte, error) {
	name, err := filepath.Rel(Path(), file)
	if err != nil {
		return nil, err
	}
	repo, err := os.OpenRoot(Path())
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	return repo.ReadFile(name)
}

// blockOrHeading matches a code block, with its indentation, its language and its
// text, or the beginning of a heading.
var blockOrHeading = regexp.MustCompile("(?ms)^( *)```(\\w*)\n(.*?)^ *```$|^#+ ")

// Blocks returns the code blocks that a section of a markdown file of the
// repository has in one language, without the indentation of a list they are in.
// A section is the text from its heading to the next one, of whatever level. It
// fails the test when there is no such block: a test that runs what a document
// says has nothing to run then.
func Blocks(tb testing.TB, file, heading, language string) []string {
	tb.Helper()
	document, err := read(file)
	if err != nil {
		tb.Fatal(err)
	}
	return BlocksOf(tb, file, string(document), heading, language)
}

// BlocksOf is Blocks for the text of a document with a name, such as one of an earlier
// release.
func BlocksOf(tb testing.TB, name, document, heading, language string) []string {
	tb.Helper()
	found := blocks(document, heading, language)
	if len(found) == 0 {
		tb.Fatalf("%s has no block of %s under %q", name, language, heading)
	}
	return found
}

func blocks(document, heading, language string) []string {
	_, section, _ := strings.Cut(document, "\n"+heading+"\n")
	var found []string
	for _, match := range blockOrHeading.FindAllStringSubmatch(section, -1) {
		if strings.HasPrefix(match[0], "#") {
			break
		}
		if match[2] == language {
			found = append(found, strings.ReplaceAll("\n"+match[3], "\n"+match[1], "\n")[1:])
		}
	}
	return found
}

// DotEnv returns the variables of a .env file.
func DotEnv(data string) map[string]string {
	vars := make(map[string]string)
	for line := range strings.Lines(data) {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && !strings.HasPrefix(name, "#") {
			vars[name] = value
		}
	}
	return vars
}

// Compose returns the environment that docker compose gives a service of the
// compose file data, with vars as the variables it substitutes. It fails the
// test when the file demands a variable (${NAME:?message}) that vars lacks.
func Compose(tb testing.TB, data, service string, vars map[string]string) map[string]string {
	tb.Helper()
	var file struct {
		Services map[string]struct {
			Environment yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(data), &file); err != nil {
		tb.Fatalf("compose file: %v", err)
	}
	node := file.Services[service].Environment
	set := make(map[string]string)
	switch node.Kind {
	case yaml.MappingNode:
		if err := node.Decode(&set); err != nil {
			tb.Fatalf("environment of %s: %v", service, err)
		}
	case yaml.SequenceNode:
		var entries []string
		if err := node.Decode(&entries); err != nil {
			tb.Fatalf("environment of %s: %v", service, err)
		}
		for _, entry := range entries {
			name, value, _ := strings.Cut(entry, "=")
			set[name] = value
		}
	default:
		tb.Fatalf("the compose file gives service %q no environment", service)
	}
	for name, value := range set {
		set[name] = substitute(tb, value, vars)
	}
	return set
}

// StopGracePeriod returns how long docker compose waits for a service of the compose
// file data to stop before it kills it.
func StopGracePeriod(tb testing.TB, data, service string) time.Duration {
	tb.Helper()
	var file struct {
		Services map[string]struct {
			StopGracePeriod string `yaml:"stop_grace_period"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(data), &file); err != nil {
		tb.Fatalf("compose file: %v", err)
	}
	period, err := time.ParseDuration(cmp.Or(file.Services[service].StopGracePeriod, "10s"))
	if err != nil {
		tb.Fatalf("stop_grace_period of %s: %v", service, err)
	}
	return period
}

// Published returns the ports that docker compose opens on the machine for a service of
// the compose file data, by the port in the container that each one leads to, with vars
// as the variables it substitutes.
func Published(tb testing.TB, data, service string, vars map[string]string) map[string]string {
	tb.Helper()
	var file struct {
		Services map[string]struct {
			Ports []string `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(data), &file); err != nil {
		tb.Fatalf("compose file: %v", err)
	}
	published := make(map[string]string)
	for _, port := range file.Services[service].Ports {
		host, container, ok := strings.Cut(substitute(tb, port, vars), ":")
		if !ok {
			tb.Fatalf("service %q does not say which port of the machine leads to its port %s", service, port)
		}
		published[container] = host
	}
	return published
}

// substitute replaces ${NAME}, ${NAME:-default} and ${NAME:?message}.
func substitute(tb testing.TB, value string, vars map[string]string) string {
	tb.Helper()
	before, rest, found := strings.Cut(value, "${")
	if !found {
		return value
	}
	end, depth := 0, 1
	for ; end < len(rest); end++ {
		// A default can be JSON, with braces of its own.
		switch rest[end] {
		case '{':
			depth++
		case '}':
			depth--
		}
		if depth == 0 {
			break
		}
	}
	if depth != 0 {
		tb.Fatalf("unterminated substitution in %q", value)
	}
	name, fallback, _ := strings.Cut(rest[:end], ":")
	result := vars[name]
	if result == "" && strings.HasPrefix(fallback, "?") {
		tb.Fatalf("the compose file needs %s: %s", name, fallback[1:])
	}
	if result == "" {
		result = strings.TrimPrefix(fallback, "-")
	}
	return before + result + substitute(tb, rest[end+1:], vars)
}

// Pods returns the environment of the server in every pod of a release of the
// chart, by the name of the pod. The files that the chart mounts from a
// ConfigMap are written to a temporary directory, and a variable that names one
// of them names the copy instead.
func Pods(tb testing.TB, manifests string) map[string]map[string]string {
	tb.Helper()
	objects := make(map[string]manifest)
	decoder := yaml.NewDecoder(strings.NewReader(manifests))
	for {
		var m manifest
		err := decoder.Decode(&m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			tb.Fatalf("rendered chart: %v\n%s", err, manifests)
		}
		objects[m.Kind+"/"+m.Metadata.Name] = m
	}
	pods := make(map[string]map[string]string)
	for _, m := range objects {
		if m.Kind != "StatefulSet" {
			continue
		}
		for ordinal := range m.Spec.Replicas {
			name := fmt.Sprintf("%s-%d", m.Metadata.Name, ordinal)
			pods[name] = m.environment(tb, name, objects)
		}
	}
	if len(pods) == 0 {
		tb.Fatalf("the chart renders no StatefulSet with a pod:\n%s", manifests)
	}
	return pods
}

// manifest is what Pods reads of a Kubernetes object.
type manifest struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Data map[string]string `yaml:"data"`
	Spec struct {
		Replicas int `yaml:"replicas"`
		Template struct {
			Spec struct {
				Containers []container `yaml:"containers"`
				Volumes    []struct {
					Name      string `yaml:"name"`
					ConfigMap struct {
						Name string `yaml:"name"`
					} `yaml:"configMap"`
				} `yaml:"volumes"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

type container struct {
	EnvFrom []struct {
		SecretRef struct {
			Name string `yaml:"name"`
		} `yaml:"secretRef"`
	} `yaml:"envFrom"`
	Env []struct {
		Name      string `yaml:"name"`
		Value     string `yaml:"value"`
		ValueFrom struct {
			FieldRef struct {
				FieldPath string `yaml:"fieldPath"`
			} `yaml:"fieldRef"`
		} `yaml:"valueFrom"`
	} `yaml:"env"`
	VolumeMounts []struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
	} `yaml:"volumeMounts"`
}

// environment returns the variables of one pod the way Kubernetes sets them:
// those of a Secret first, then the ones of the container, which win and can
// refer to an earlier one as $(NAME).
func (m manifest) environment(tb testing.TB, pod string, objects map[string]manifest) map[string]string {
	tb.Helper()
	if len(m.Spec.Template.Spec.Containers) != 1 {
		tb.Fatalf("%s has %d containers, want the server alone", pod, len(m.Spec.Template.Spec.Containers))
	}
	server := m.Spec.Template.Spec.Containers[0]
	environment := make(map[string]string)
	for _, source := range server.EnvFrom {
		for name, encoded := range objects["Secret/"+source.SecretRef.Name].Data {
			value, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				tb.Fatalf("%s of the Secret %s: %v", name, source.SecretRef.Name, err)
			}
			environment[name] = string(value)
		}
	}
	for _, variable := range server.Env {
		value := variable.Value
		if variable.ValueFrom.FieldRef.FieldPath == "metadata.name" {
			value = pod
		}
		for name, earlier := range environment {
			value = strings.ReplaceAll(value, "$("+name+")", earlier)
		}
		environment[variable.Name] = value
	}
	files := m.mountedFiles(tb, objects)
	for name, value := range environment {
		if copied, mounted := files[value]; mounted {
			environment[name] = copied
		}
	}
	return environment
}

// mountedFiles writes the files that the pods find in a ConfigMap and returns
// where, by their path in the container.
func (m manifest) mountedFiles(tb testing.TB, objects map[string]manifest) map[string]string {
	tb.Helper()
	configMaps := make(map[string]string) // by the name of the volume
	for _, volume := range m.Spec.Template.Spec.Volumes {
		configMaps[volume.Name] = volume.ConfigMap.Name
	}
	files := make(map[string]string)
	for _, mount := range m.Spec.Template.Spec.Containers[0].VolumeMounts {
		if configMaps[mount.Name] == "" {
			continue
		}
		dir := tb.TempDir()
		for name, content := range objects["ConfigMap/"+configMaps[mount.Name]].Data {
			copied := filepath.Join(dir, name)
			if err := os.WriteFile(copied, []byte(content), 0o600); err != nil {
				tb.Fatal(err)
			}
			files[path.Join(mount.MountPath, name)] = copied
		}
	}
	return files
}
