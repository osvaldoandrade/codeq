package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The release that the tests make.
const (
	testTag    = "v1.2.3"
	testRepo   = "osvaldoandrade/codeq"
	testImage  = "ghcr.io/osvaldoandrade/codeq-service"
	testToken  = "the token of the job"
	testNotes  = "### Added\n\n- Something.\n"
	oldCommit  = "0123456789abcdef0123456789abcdef01234567"
	testCommit = "89abcdef0123456789abcdef0123456789abcdef"
)

// indexOf returns the manifest of an image of a commit.
func indexOf(commit string) string {
	return `{"schemaVersion":2,"mediaType":"` + indexType + `","manifests":[],` +
		`"annotations":{"org.opencontainers.image.revision":"` + commit + `"}}`
}

const indexType = "application/vnd.oci.image.index.v1+json"

func sumOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func digestOf(content string) string { return "sha256:" + sumOf(content) }

// requireContains fails the test when a text lacks one of the parts.
func requireContains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q is missing in:\n%s", part, text)
		}
	}
}

type fakeAsset struct {
	id       int64
	state    string
	content  string
	noDigest bool // GitHub has not looked at it yet
}

type fakeRelease struct {
	id         int64
	tag        string
	text       string
	draft      bool
	prerelease bool
	assets     map[string]*fakeAsset
}

type fakeJob struct{ name, conclusion string }

type fakeRun struct {
	workflow   string // the name of its file
	number     int
	attempt    int
	title      string
	event      string
	commit     string
	status     string
	conclusion string
	jobs       []fakeJob
}

// id is the number that the API and the page of a run have. The one of the run
// counts the runs of one workflow.
func (r *fakeRun) id() int { return 52_000_000_000 + r.number }

func (r *fakeRun) page() string {
	return fmt.Sprintf("https://github.com/%s/actions/runs/%d", testRepo, r.id())
}

// fakeGitHub is GitHub as far as a release needs it: the API, the host that
// takes the files and the container registry. It keeps its state, so a test can
// run a command again and see what it makes of what the first run left.
type fakeGitHub struct {
	t       *testing.T
	handler http.Handler
	conn    web

	mu        sync.Mutex
	tags      map[string]string // the commit of each git tag
	messages  map[string]string // of the annotated ones
	releases  []*fakeRelease
	latest    string            // the tag of the release that is marked as the latest
	manifests map[string]string // by digest
	images    map[string]string // the digest of each tag of the image
	runs      []*fakeRun
	starts    []string // "ci.yml on v1.2.3"
	lastID    int64
	requests  int

	// afterRequest looks at the state after each request, if it is set.
	afterRequest func()
	// Request number breakAt is answered with an error, before anything is done
	// or, with breakLate, after it was done.
	breakAt   int
	breakLate bool
}

// newFakeGitHub returns GitHub before the release of v1.2.3: v1.2.2 is
// published, the new tag is there, and its image was pushed without a tag.
func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		t:         t,
		tags:      map[string]string{"v1.2.2": oldCommit, testTag: testCommit},
		messages:  map[string]string{testTag: testTag + "\n"},
		latest:    "v1.2.2",
		manifests: map[string]string{digestOf(indexOf(oldCommit)): indexOf(oldCommit), digestOf(indexOf(testCommit)): indexOf(testCommit)},
		images:    map[string]string{"1.2.2": digestOf(indexOf(oldCommit)), "latest": digestOf(indexOf(oldCommit))},
	}
	f.publishedBefore("v1.2.2")

	api, repo := "api.github.com/repos/", testRepo
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+api+repo+"/git/ref/tags/{tag}", f.getRef)
	mux.HandleFunc("GET "+api+repo+"/git/tags/{sha}", f.getTag)
	mux.HandleFunc("GET "+api+repo+"/releases", f.listReleases)
	mux.HandleFunc("POST "+api+repo+"/releases", f.createRelease)
	mux.HandleFunc("GET "+api+repo+"/releases/{id}", f.getRelease)
	mux.HandleFunc("PATCH "+api+repo+"/releases/{id}", f.updateRelease)
	mux.HandleFunc("DELETE "+api+repo+"/releases/assets/{id}", f.deleteAsset)
	mux.HandleFunc("POST uploads.github.com/repos/"+repo+"/releases/{id}/assets", f.uploadAsset)
	mux.HandleFunc("GET "+api+repo+"/actions/workflows/{workflow}/runs", f.listRuns)
	mux.HandleFunc("POST "+api+repo+"/actions/workflows/{workflow}/dispatches", f.startRun)
	mux.HandleFunc("GET "+api+repo+"/actions/runs/{id}/jobs", f.listJobs)
	mux.HandleFunc("GET ghcr.io/token", f.grantToken)
	mux.HandleFunc("GET ghcr.io/v2/osvaldoandrade/codeq-service/manifests/{reference}", f.getManifest)
	mux.HandleFunc("PUT ghcr.io/v2/osvaldoandrade/codeq-service/manifests/{reference}", f.putManifest)
	f.handler = mux

	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.conn = web{client: &http.Client{Transport: toServer{address: address, next: server.Client().Transport}}, pause: time.Millisecond}
	return f
}

// toServer sends every request to one server and leaves the name of the host
// that it was meant for in place.
type toServer struct {
	address *url.URL
	next    http.RoundTripper
}

func (to toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("a request without TLS: %s", req.URL)
	}
	req = req.Clone(req.Context())
	req.Host = req.URL.Host
	req.URL.Scheme, req.URL.Host = to.address.Scheme, to.address.Host
	return to.next.RoundTrip(req)
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	breaks := f.requests == f.breakAt
	if breaks && !f.breakLate {
		http.Error(w, "broken before", http.StatusBadGateway)
		return
	}
	if r.Host != "ghcr.io" && r.Header.Get("Authorization") != "Bearer "+testToken {
		f.t.Errorf("%s %s%s comes with the credentials %q", r.Method, r.Host, r.URL, r.Header.Get("Authorization"))
	}
	got := httptest.NewRecorder()
	f.handler.ServeHTTP(got, r)
	if f.afterRequest != nil {
		f.afterRequest()
	}
	if breaks {
		http.Error(w, "broken after", http.StatusBadGateway)
		return
	}
	maps.Copy(w.Header(), got.Header())
	w.WriteHeader(got.Code)
	_, _ = w.Write(got.Body.Bytes())
}

func (f *fakeGitHub) id() int64 {
	f.lastID++
	return f.lastID
}

func (f *fakeGitHub) publishedBefore(tag string) {
	f.releases = append(f.releases, &fakeRelease{
		id: f.id(), tag: tag, prerelease: strings.Contains(tag, "-"),
		assets: map[string]*fakeAsset{"codeq-linux-amd64": {id: f.id(), state: stateUploaded, content: tag}},
	})
}

// releaseWith returns the releases of a tag.
func (f *fakeGitHub) releaseWith(tag string) []*fakeRelease {
	var found []*fakeRelease
	for _, r := range f.releases {
		if r.tag == tag {
			found = append(found, r)
		}
	}
	return found
}

// attached returns the content of the files of a release by their names.
func (r *fakeRelease) attached() map[string]string {
	files := make(map[string]string, len(r.assets))
	for name, a := range r.assets {
		files[name] = a.content
	}
	return files
}

func answerJSON(w http.ResponseWriter, status int, content any) {
	body, err := json.Marshal(content)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func refuse(w http.ResponseWriter, status int, message string) {
	answerJSON(w, status, map[string]any{"message": message, "status": strconv.Itoa(status)})
}

func (r *fakeRelease) json() map[string]any {
	assets := make([]map[string]any, 0, len(r.assets))
	for _, name := range slices.Sorted(maps.Keys(r.assets)) {
		a := r.assets[name]
		entry := map[string]any{"id": a.id, "name": name, "state": a.state, "size": len(a.content), "digest": nil}
		if a.state == stateUploaded && !a.noDigest {
			entry["digest"] = digestOf(a.content)
		}
		assets = append(assets, entry)
	}
	return map[string]any{
		"id": r.id, "tag_name": r.tag, "draft": r.draft, "prerelease": r.prerelease,
		"html_url":   "https://github.com/" + testRepo + "/releases/tag/" + r.tag,
		"upload_url": fmt.Sprintf("https://uploads.github.com/repos/%s/releases/%d/assets{?name,label}", testRepo, r.id),
		"assets":     assets,
	}
}

// idOfTag is the name of the object that an annotated tag is.
func (f *fakeGitHub) idOfTag(tag string) string {
	return sumOf(tag + f.tags[tag] + f.messages[tag])[:40]
}

func (f *fakeGitHub) getRef(w http.ResponseWriter, r *http.Request) {
	tag := r.PathValue("tag")
	commit, ok := f.tags[tag]
	if !ok {
		refuse(w, http.StatusNotFound, "Not Found")
		return
	}
	object := map[string]string{"type": "commit", "sha": commit}
	if _, annotated := f.messages[tag]; annotated {
		object = map[string]string{"type": "tag", "sha": f.idOfTag(tag)}
	}
	answerJSON(w, http.StatusOK, map[string]any{"ref": "refs/tags/" + tag, "object": object})
}

func (f *fakeGitHub) getTag(w http.ResponseWriter, r *http.Request) {
	for tag, message := range f.messages {
		if f.idOfTag(tag) == r.PathValue("sha") {
			answerJSON(w, http.StatusOK, map[string]any{
				"tag": tag, "message": message, "object": map[string]string{"type": "commit", "sha": f.tags[tag]},
			})
			return
		}
	}
	refuse(w, http.StatusNotFound, "Not Found")
}

func (f *fakeGitHub) listReleases(w http.ResponseWriter, r *http.Request) {
	size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	some := []map[string]any{}
	for i := (page - 1) * size; i < min(page*size, len(f.releases)); i++ {
		some = append(some, f.releases[i].json())
	}
	answerJSON(w, http.StatusOK, some)
}

func (f *fakeGitHub) createRelease(w http.ResponseWriter, r *http.Request) {
	var content map[string]any
	if err := json.NewDecoder(r.Body).Decode(&content); err != nil {
		refuse(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	if content["draft"] != true || content["generate_release_notes"] != true || content["name"] != content["tag_name"] {
		f.t.Errorf("a release is created with %v", content)
	}
	if _, names := content["target_commitish"]; names {
		refuse(w, http.StatusNotFound, "Not Found") // what GitHub says to a workflow
		return
	}
	created := &fakeRelease{
		id: f.id(), tag: content["tag_name"].(string), text: content["body"].(string),
		draft: true, prerelease: content["prerelease"].(bool), assets: map[string]*fakeAsset{},
	}
	f.releases = append([]*fakeRelease{created}, f.releases...)
	answerJSON(w, http.StatusCreated, created.json())
}

func (f *fakeGitHub) releaseByID(w http.ResponseWriter, r *http.Request) *fakeRelease {
	for _, found := range f.releases {
		if strconv.FormatInt(found.id, 10) == r.PathValue("id") {
			return found
		}
	}
	refuse(w, http.StatusNotFound, "Not Found")
	return nil
}

func (f *fakeGitHub) getRelease(w http.ResponseWriter, r *http.Request) {
	if found := f.releaseByID(w, r); found != nil {
		answerJSON(w, http.StatusOK, found.json())
	}
}

func (f *fakeGitHub) updateRelease(w http.ResponseWriter, r *http.Request) {
	found := f.releaseByID(w, r)
	if found == nil {
		return
	}
	var content struct {
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		MakeLatest string `json:"make_latest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&content); err != nil {
		refuse(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	found.draft, found.prerelease = content.Draft, content.Prerelease
	switch {
	case content.MakeLatest == "true" && content.Prerelease:
		refuse(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	case content.MakeLatest == "true":
		f.latest = found.tag
	case content.MakeLatest != "false":
		f.t.Errorf("make_latest is %q", content.MakeLatest)
	}
	answerJSON(w, http.StatusOK, found.json())
}

func (f *fakeGitHub) deleteAsset(w http.ResponseWriter, r *http.Request) {
	for _, release := range f.releases {
		for name, a := range release.assets {
			if strconv.FormatInt(a.id, 10) != r.PathValue("id") {
				continue
			}
			if !release.draft {
				f.t.Errorf("%s of the published release %s is deleted", name, release.tag)
			}
			delete(release.assets, name)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	refuse(w, http.StatusNotFound, "Not Found")
}

func (f *fakeGitHub) uploadAsset(w http.ResponseWriter, r *http.Request) {
	release := f.releaseByID(w, r)
	if release == nil {
		return
	}
	name := r.URL.Query().Get("name")
	content, err := io.ReadAll(r.Body)
	if err != nil || int64(len(content)) != r.ContentLength {
		f.t.Errorf("the upload of %s has %d of %d bytes: %v", name, len(content), r.ContentLength, err)
	}
	if !release.draft {
		f.t.Errorf("%s is attached to the published release %s", name, release.tag)
	}
	if _, taken := release.assets[name]; taken {
		refuse(w, http.StatusUnprocessableEntity, "already_exists")
		return
	}
	release.assets[name] = &fakeAsset{id: f.id(), state: stateUploaded, content: string(content)}
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeGitHub) listRuns(w http.ResponseWriter, r *http.Request) {
	runs := []map[string]any{}
	for _, run := range f.runs {
		if run.workflow == r.PathValue("workflow") && run.commit == r.URL.Query().Get("head_sha") {
			runs = append(runs, map[string]any{
				"id": run.id(), "run_number": run.number, "run_attempt": run.attempt, "display_title": run.title,
				"event": run.event, "head_sha": run.commit, "status": run.status, "conclusion": run.conclusion,
				"html_url": run.page(),
			})
		}
	}
	answerJSON(w, http.StatusOK, map[string]any{"total_count": len(runs), "workflow_runs": runs})
}

func (f *fakeGitHub) startRun(w http.ResponseWriter, r *http.Request) {
	var content struct {
		Ref string `json:"ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&content); err != nil {
		refuse(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	f.starts = append(f.starts, r.PathValue("workflow")+" on "+content.Ref)
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeGitHub) listJobs(w http.ResponseWriter, r *http.Request) {
	jobs := []map[string]any{}
	for _, run := range f.runs {
		if strconv.Itoa(run.id()) != r.PathValue("id") {
			continue
		}
		for _, job := range run.jobs {
			jobs = append(jobs, map[string]any{"name": job.name, "status": statusCompleted, "conclusion": job.conclusion})
		}
	}
	answerJSON(w, http.StatusOK, map[string]any{"total_count": len(jobs), "jobs": jobs})
}

func (f *fakeGitHub) grantToken(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	access, found := strings.CutPrefix(query.Get("scope"), "repository:osvaldoandrade/codeq-service:")
	if user, password, _ := r.BasicAuth(); !found || query.Get("service") != "ghcr.io" || user != "somebody" || password != testToken {
		refuse(w, http.StatusForbidden, "denied")
		return
	}
	answerJSON(w, http.StatusOK, map[string]string{"token": "may " + access})
}

func (f *fakeGitHub) getManifest(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer may pull") || !strings.Contains(r.Header.Get("Accept"), indexType) {
		refuse(w, http.StatusUnauthorized, "authentication required")
		return
	}
	digest := r.PathValue("reference")
	if !strings.Contains(digest, ":") {
		digest = f.images[digest]
	}
	content, ok := f.manifests[digest]
	if !ok {
		refuse(w, http.StatusNotFound, "MANIFEST_UNKNOWN")
		return
	}
	w.Header().Set("Content-Type", indexType)
	_, _ = io.WriteString(w, content)
}

func (f *fakeGitHub) putManifest(w http.ResponseWriter, r *http.Request) {
	content, err := io.ReadAll(r.Body)
	if err != nil || r.Header.Get("Authorization") != "Bearer may pull,push" || r.Header.Get("Content-Type") != indexType {
		refuse(w, http.StatusUnauthorized, "authentication required")
		return
	}
	digest := digestOf(string(content))
	if _, known := f.manifests[digest]; !known {
		f.t.Errorf("a manifest is pushed that was not there: %s", content)
	}
	f.images[r.PathValue("reference")] = digest
	w.WriteHeader(http.StatusCreated)
}

// result is what a call of the command gave.
type result struct {
	status int
	stdout string
	log    string
}

// call runs the command in the environment of a workflow.
func (f *fakeGitHub) call(stdin string, args ...string) result {
	f.t.Helper()
	env := map[string]string{"GITHUB_REPOSITORY": testRepo, "GITHUB_TOKEN": testToken, "GITHUB_ACTOR": "somebody"}
	var stdout, log bytes.Buffer
	status := run(f.t.Context(), args, func(name string) string { return env[name] }, f.conn, strings.NewReader(stdin), &stdout, &log)
	return result{status: status, stdout: stdout.String(), log: log.String()}
}

// require fails the test when a call ended with another status, or did not say
// what it had to.
func (r result) require(t *testing.T, status int, log ...string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d\nstdout:\n%s\nlog:\n%s", r.status, status, r.stdout, r.log)
	}
	requireContains(t, r.log, log...)
}
