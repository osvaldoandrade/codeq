// Package shipped reads the deployment files of the repository the way the
// tools they are written for do, so that a test can give the server the
// environment it would find in such a container.
package shipped

import (
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Path returns the path of a file of the repository.
func Path(elem ...string) string {
	_, self, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(self), "..", "..", "..")
	return filepath.Join(append([]string{root}, elem...)...)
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

// Container returns the environment of the server's container in the output of
// "helm template codeq helm/codeq", which is one release of the chart. The
// configuration file that the chart mounts is written to a temporary
// directory, and the variable that names its place in the container names
// that file instead.
func Container(tb testing.TB, rendered string) map[string]string {
	tb.Helper()
	manifests := make(map[string]manifest)
	decoder := yaml.NewDecoder(strings.NewReader(rendered))
	for {
		var m manifest
		err := decoder.Decode(&m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			tb.Fatalf("rendered chart: %v\n%s", err, rendered)
		}
		manifests[m.Kind+"/"+m.Metadata.Name] = m
	}
	deployment, ok := manifests["Deployment/codeq"]
	if !ok || len(deployment.Spec.Template.Spec.Containers) != 1 {
		tb.Fatalf("the chart renders no deployment with one container:\n%s", rendered)
	}
	return deployment.environment(tb, manifests)
}

// manifest is what Container reads of a Kubernetes object.
type manifest struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Data map[string]string `yaml:"data"`
	Spec struct {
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
	Env []struct {
		Name      string `yaml:"name"`
		Value     string `yaml:"value"`
		ValueFrom struct {
			SecretKeyRef struct {
				Name string `yaml:"name"`
				Key  string `yaml:"key"`
			} `yaml:"secretKeyRef"`
		} `yaml:"valueFrom"`
	} `yaml:"env"`
	VolumeMounts []struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
		SubPath   string `yaml:"subPath"`
	} `yaml:"volumeMounts"`
}

// environment returns the variables of the container, with the files that the
// chart mounts from a ConfigMap in place of their paths in the container.
func (m manifest) environment(tb testing.TB, manifests map[string]manifest) map[string]string {
	tb.Helper()
	files := m.mountedFiles(tb, manifests)
	environment := make(map[string]string)
	for _, variable := range m.Spec.Template.Spec.Containers[0].Env {
		value := variable.Value
		if ref := variable.ValueFrom.SecretKeyRef; ref.Name != "" {
			secret, err := base64.StdEncoding.DecodeString(manifests["Secret/"+ref.Name].Data[ref.Key])
			if err != nil {
				tb.Fatalf("secret %s of %s: %v", ref.Key, ref.Name, err)
			}
			value = string(secret)
		}
		if path, mounted := files[value]; mounted {
			value = path
		}
		environment[variable.Name] = value
	}
	return environment
}

// mountedFiles writes the files that the container finds in a ConfigMap and
// returns where, by their path in the container.
func (m manifest) mountedFiles(tb testing.TB, manifests map[string]manifest) map[string]string {
	tb.Helper()
	configMaps := make(map[string]string) // by the name of the volume
	for _, volume := range m.Spec.Template.Spec.Volumes {
		configMaps[volume.Name] = volume.ConfigMap.Name
	}
	files := make(map[string]string)
	for _, mount := range m.Spec.Template.Spec.Containers[0].VolumeMounts {
		name := configMaps[mount.Name]
		if name == "" {
			continue
		}
		content, ok := manifests["ConfigMap/"+name].Data[mount.SubPath]
		if !ok {
			tb.Fatalf("the chart mounts %s of the ConfigMap %s, which does not have it", mount.SubPath, name)
		}
		path := filepath.Join(tb.TempDir(), mount.SubPath)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			tb.Fatal(err)
		}
		files[mount.MountPath] = path
	}
	return files
}
