//go:build unix

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

const testChart = "codeq-1.2.3.tgz"

// newChart returns a checkout that has the chart of this repository, and the
// Helm of the machine.
func newChart(t *testing.T) *sandbox {
	t.Helper()
	box, _ := newCheckout(t)
	box.machine("helm", "mktemp", "rm", "tar")
	if err := os.CopyFS(box.path("repo", "helm", "codeq"), os.DirFS(shipped.Path("helm", "codeq"))); err != nil {
		t.Fatal(err)
	}
	box.commit("repo", "the chart")
	return box
}

// unpack returns the files of a .tgz by their names.
func unpack(t *testing.T, archive string) map[string]string {
	t.Helper()
	unzipped, err := gzip.NewReader(strings.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string)
	for r := tar.NewReader(unzipped); ; {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		var content bytes.Buffer
		if _, err := content.ReadFrom(r); err != nil {
			t.Fatal(err)
		}
		files[header.Name] = content.String()
	}
}

// The chart of a release has its version, installs its image, and holds what is
// in the commit and nothing else.
func TestChartIsThatOfTheCommit(t *testing.T) {
	t.Parallel()
	box := newChart(t)
	values := box.read("repo/helm/codeq/values.yaml")
	box.write("repo/helm/codeq/values.yaml", "a change that is not committed")
	box.write("repo/helm/codeq/my-values.yaml", "a secret")
	box.inCheckout("chart.sh", testTag, "../charts").requireStatus(t, 0)

	if got := box.files("charts"); !slices.Equal(got, []string{testChart}) {
		t.Fatalf("it wrote %q, want %s", got, testChart)
	}
	files := unpack(t, box.read("charts/"+testChart))
	var chart struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal([]byte(files["codeq/Chart.yaml"]), &chart); err != nil {
		t.Fatal(err)
	}
	if chart.Version != "1.2.3" || chart.AppVersion != "1.2.3" {
		t.Errorf("the chart is %+v, want version 1.2.3 of 1.2.3", chart)
	}
	if files["codeq/values.yaml"] != values {
		t.Error("the values are not those of the commit")
	}
	if _, ok := files["codeq/my-values.yaml"]; ok {
		t.Error("a file that is not committed is in the chart")
	}
	if left := box.files("tmp"); len(left) != 0 {
		t.Errorf("%q is left behind", left)
	}
}

func TestChartOfAnotherImageIsRefused(t *testing.T) {
	t.Parallel()
	box := newChart(t)
	values := box.read("repo/helm/codeq/values.yaml")
	box.write("repo/helm/codeq/values.yaml", strings.Replace(values, `tag: ""`, "tag: 0.1.0", 1))
	box.commit("repo", "an image that stays")
	got := box.inCheckout("chart.sh", testTag, "../charts")
	got.requireStatus(t, 1)
	requireContains(t, got.stderr, "chart.sh: the chart does not install the image of 1.2.3")
}

// newChartRegistry returns a sandbox with a chart to publish and a registry that
// has the charts of published.
func newChartRegistry(t *testing.T, published map[string]string) *sandbox {
	t.Helper()
	box := newSandbox(t)
	box.machine("bash", "cmp", "mktemp", "rm")
	box.standIn("helm", "helm")
	box.write("dist/"+testChart, "the chart")
	if err := os.Mkdir(box.path("charts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range published {
		box.write("charts/"+name, content)
	}
	return box
}

func (s *sandbox) publishChart() outcome {
	s.t.Helper()
	got := s.script(needProgram(s.t, "bash"), "scripts/release/publish-chart.sh", "dist/"+testChart, "oci://registry.example.com/charts")
	if left := s.files("tmp"); len(left) != 0 {
		s.t.Errorf("%q is left behind", left)
	}
	return got
}

func TestChartIsPublishedOnce(t *testing.T) {
	t.Parallel()
	box := newChartRegistry(t, map[string]string{"codeq-1.2.2.tgz": "the chart before"})
	for _, pushes := range []int{1, 0} {
		box.write("log", "")
		box.publishChart().requireStatus(t, 0)
		var pushed []string
		for _, call := range box.calls() {
			if strings.HasPrefix(call, "helm push ") {
				pushed = append(pushed, call)
			}
		}
		if len(pushed) != pushes || pushes == 1 && pushed[0] != "helm push dist/"+testChart+" oci://registry.example.com/charts" {
			t.Errorf("the chart was pushed by %q, want %d times", pushed, pushes)
		}
		if got := box.read("charts/" + testChart); got != "the chart" {
			t.Errorf("the registry has %q", got)
		}
	}
}

func TestChartThatIsNotPublishedFails(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		published map[string]string
		fails     string
		reason    string
	}{
		"the version is another chart already": {map[string]string{testChart: "another chart"}, "", "the registry has another chart as " + testChart},
		"the registry refuses it":              {nil, "push", ""},
		"nobody can get it":                    {nil, "pull", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			box := newChartRegistry(t, c.published)
			box.env["FAILS"] = c.fails
			got := box.publishChart()
			if got.status == 0 {
				t.Errorf("the script has success:\n%s\n%s", got.stdout, got.stderr)
			}
			requireContains(t, got.stderr, c.reason)
			if want := c.published[testChart]; want != "" && box.read("charts/"+testChart) != want {
				t.Error("the chart in the registry was replaced")
			}
		})
	}
}
