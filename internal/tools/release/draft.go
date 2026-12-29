package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// release is a release of the repository, published or still a draft.
type release struct {
	ID         int64   `json:"id"`
	Tag        string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Page       string  `json:"html_url"`
	UploadURL  string  `json:"upload_url"`
	Assets     []asset `json:"assets"`
}

// asset is a file that a release attaches.
type asset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"` // stateUploaded, or "starter" when the upload broke off
	Size   int64  `json:"size"`
	Digest string `json:"digest"` // "sha256:<hex>"
}

const stateUploaded = "uploaded"

// file is a file to attach.
type file struct {
	name   string
	size   int64
	digest string // as in asset
}

// fileName is a name that GitHub keeps. It renames a file that is called
// otherwise, and then the name in SHA256SUMS.txt is not the one to download.
var fileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// draftRelease leaves a draft of the release with its text and all its files.
// Nobody but the maintainers sees a draft, so what an earlier run left of one
// is completed: its files are attached again, from the first to the last. A
// release that is published stays as it is.
func draftRelease(ctx context.Context, env *environment, opts options) error {
	dir, err := os.OpenRoot(opts.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	files, err := filesOf(dir)
	if err != nil {
		return err
	}
	if _, err := env.github.requireTag(ctx, opts.version.tag, opts.commit); err != nil {
		return err
	}
	found, err := env.github.releaseOf(ctx, opts.version.tag)
	var none *missingRelease
	if errors.As(err, &none) {
		found, err = env.github.createDraft(ctx, opts.version, env.stdin)
	}
	if err != nil {
		return err
	}
	if !found.Draft {
		fmt.Fprintf(env.log, "%s is published, so it stays as it is: %s\n", found.Tag, found.Page)
		return nil
	}
	if err := env.github.attach(ctx, found, dir, files); err != nil {
		return err
	}
	fmt.Fprintf(env.log, "the draft of %s has its %d files: %s\n", found.Tag, len(files), found.Page)
	return nil
}

// filesOf lists the files of a directory with their digests.
func filesOf(dir *os.Root) ([]file, error) {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("there is no file in %s", dir.Name())
	}
	files := make([]file, 0, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !fileName.MatchString(entry.Name()) {
			return nil, fmt.Errorf("%q is not a file with a name that GitHub keeps", entry.Name())
		}
		content, err := dir.Open(entry.Name())
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		size, err := io.Copy(hash, content)
		if err := errors.Join(err, content.Close()); err != nil {
			return nil, err
		}
		if size == 0 {
			return nil, fmt.Errorf("%s is empty", entry.Name())
		}
		files = append(files, file{name: entry.Name(), size: size, digest: "sha256:" + hex.EncodeToString(hash.Sum(nil))})
	}
	return files, nil
}

// releases lists every release of the repository, drafts included.
func (g *github) releases(ctx context.Context) ([]release, error) {
	var all []release
	for page := 1; ; page++ {
		var some []release
		if err := g.get(ctx, fmt.Sprintf("/releases?per_page=100&page=%d", page), &some); err != nil {
			return nil, err
		}
		if len(some) == 0 {
			return all, nil
		}
		all = append(all, some...)
	}
}

// missingRelease says that a tag has no release, not even a draft.
type missingRelease struct{ tag string }

func (e *missingRelease) Error() string { return "there is no release and no draft of " + e.tag }

// releaseOf finds the release of a tag. GitHub answers a question for the
// release of a tag with published ones only, so this looks through all.
func (g *github) releaseOf(ctx context.Context, tag string) (*release, error) {
	all, err := g.releases(ctx)
	if err != nil {
		return nil, err
	}
	var found *release
	for i := range all {
		if all[i].Tag != tag {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%s has more than one release; delete all but one: %s and %s", tag, found.Page, all[i].Page)
		}
		found = &all[i]
	}
	if found == nil {
		return nil, &missingRelease{tag: tag}
	}
	return found, nil
}

// newRelease is what a release is created with.
//
// It does not name a commit. The tag is there and names one, and GitHub refuses
// the commit to a workflow when the workflow files of that commit are not those
// of the default branch.
type newRelease struct {
	Tag           string `json:"tag_name"`
	Name          string `json:"name"`
	Text          string `json:"body"`
	Draft         bool   `json:"draft"`
	Prerelease    bool   `json:"prerelease"`
	GenerateNotes bool   `json:"generate_release_notes"`
}

// createDraft creates the draft of a release. Its text is the notes, followed
// by the list of the merged pull requests that GitHub generates.
func (g *github) createDraft(ctx context.Context, v version, notes io.Reader) (*release, error) {
	text, err := io.ReadAll(notes)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(text)) == "" {
		return nil, errors.New("the text of the release on the standard input is empty")
	}
	content := newRelease{Tag: v.tag, Name: v.tag, Text: string(text), Draft: true, Prerelease: !v.final, GenerateNotes: true}
	var draft release
	if err := g.change(ctx, http.MethodPost, "/releases", content, &draft); err != nil {
		return nil, err
	}
	return &draft, nil
}

// attach makes the files of a directory the files of a draft.
func (g *github) attach(ctx context.Context, draft *release, dir *os.Root, files []file) error {
	for _, old := range draft.Assets {
		if err := g.remove(ctx, fmt.Sprintf("/releases/assets/%d", old.ID)); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := g.upload(ctx, draft, dir, f); err != nil {
			return fmt.Errorf("attach %s: %w", f.name, err)
		}
	}
	var now release
	if err := g.get(ctx, fmt.Sprintf("/releases/%d", draft.ID), &now); err != nil {
		return err
	}
	return now.requireFiles(files)
}

func (g *github) upload(ctx context.Context, draft *release, dir *os.Root, f file) error {
	content, err := dir.Open(f.name)
	if err != nil {
		return err
	}
	defer content.Close()
	// The address is a template: https://…/assets{?name,label}
	address, _, _ := strings.Cut(draft.UploadURL, "{")
	header := g.header()
	header.Set("Content-Type", "application/octet-stream")
	_, err = g.send(ctx, request{
		method: http.MethodPost, url: address + "?name=" + url.QueryEscape(f.name),
		header: header, body: content, size: f.size,
	})
	return err
}

// requireFiles fails unless the release attaches exactly these files.
func (r *release) requireFiles(files []file) error {
	attached := make(map[string]asset, len(r.Assets))
	for _, a := range r.Assets {
		attached[a.Name] = a
	}
	var problems []error
	for _, f := range files {
		a, ok := attached[f.name]
		delete(attached, f.name)
		// GitHub gives no digest for a file that it has not looked at yet.
		if !ok || a.State != stateUploaded || a.Size != f.size || (a.Digest != "" && a.Digest != f.digest) {
			problems = append(problems, fmt.Errorf("the draft of %s does not have %s as it was built", r.Tag, f.name))
		}
	}
	for name := range attached {
		problems = append(problems, fmt.Errorf("the draft of %s has %s, which this run did not build", r.Tag, name))
	}
	return errors.Join(problems...)
}
