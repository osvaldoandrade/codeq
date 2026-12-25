package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
)

// latestTag is the tag of the image of the highest final version.
const latestTag = "latest"

// publishRelease makes a release public: the image under its version, then the
// draft with its files, and "latest" at the end. Each step finds out whether an
// earlier run has done it already, so a run that broke off is completed by the
// next one.
func publishRelease(ctx context.Context, env *environment, opts options) error {
	found, err := env.github.releaseOf(ctx, opts.version.tag)
	if err != nil {
		return err
	}
	newest, err := env.github.isNewest(ctx, opts.version)
	if err != nil {
		return err
	}
	if err := env.github.requireTag(ctx, opts.version.tag, opts.commit); err != nil {
		return err
	}
	image, err := env.publishImage(ctx, opts)
	if err != nil {
		return err
	}
	if found.Draft {
		if err := env.github.publishDraft(ctx, found, opts.version, newest); err != nil {
			return err
		}
	}
	fmt.Fprintf(env.log, "%s is published\n", found.Tag)
	if !newest {
		fmt.Fprintf(env.log, "%s is not the highest final version, so %q stays where it is\n", found.Tag, latestTag)
		return nil
	}
	if err := env.registry.tag(ctx, image, latestTag); err != nil {
		return err
	}
	fmt.Fprintf(env.log, "%s:%s is %s\n", opts.image, latestTag, found.Tag)
	return nil
}

// publishImage gives the image of a release the tags of its version, with and
// without the leading "v".
func (env *environment) publishImage(ctx context.Context, opts options) (*manifest, error) {
	image, err := env.registry.manifest(ctx, opts.digest)
	if err != nil {
		return nil, err
	}
	if image.commit != opts.commit {
		return nil, fmt.Errorf("the image %s is of commit %q, not of %s", opts.digest, image.commit, opts.commit)
	}
	for _, tag := range []string{opts.version.String(), opts.version.tag} {
		if err := env.tagVersion(ctx, image, tag, opts); err != nil {
			return nil, err
		}
	}
	return image, nil
}

// tagVersion gives an image the tag of its version. A tag that exists already
// has to name the same image: it never moves.
func (env *environment) tagVersion(ctx context.Context, image *manifest, tag string, opts options) error {
	existing, err := env.registry.manifest(ctx, tag)
	switch {
	case isMissing(err):
		if err := env.registry.tag(ctx, image, tag); err != nil {
			return err
		}
	case err != nil:
		return err
	case existing.digest != image.digest:
		return fmt.Errorf("%s:%s is another image already: %s", opts.image, tag, existing.digest)
	}
	fmt.Fprintf(env.log, "%s:%s is %s\n", opts.image, tag, image.digest)
	return nil
}

// publication is the change that publishes a draft.
type publication struct {
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Latest     string `json:"make_latest"` // "true" or "false"
}

// publishDraft publishes a draft, as the latest release of the repository or
// not. install.sh installs the latest one.
func (g *github) publishDraft(ctx context.Context, draft *release, v version, latest bool) error {
	content := publication{Draft: false, Prerelease: !v.final, Latest: strconv.FormatBool(latest)}
	return g.change(ctx, http.MethodPatch, fmt.Sprintf("/releases/%d", draft.ID), content, nil)
}

// isNewest reports whether a version is final and no published release has a
// higher one. A fix for an older line is final and not the newest.
func (g *github) isNewest(ctx context.Context, v version) (bool, error) {
	if !v.final {
		return false, nil
	}
	all, err := g.releases(ctx)
	if err != nil {
		return false, err
	}
	for i := range all {
		other, ok := parseTag(all[i].Tag)
		if ok && other.final && !all[i].Draft && !all[i].Prerelease && other.above(v) {
			return false, nil
		}
	}
	return true, nil
}

// printLatest says for the workflow whether a version is the one that "latest"
// stands for.
func printLatest(ctx context.Context, env *environment, opts options) error {
	newest, err := env.github.isNewest(ctx, opts.version)
	if err != nil {
		return err
	}
	fmt.Fprintf(env.stdout, "latest=%t\n", newest)
	return nil
}
