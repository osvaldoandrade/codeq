package main

import (
	"context"
	"fmt"
	"strings"
)

// object is an object of the repository, as another one names it.
type object struct {
	SHA  string `json:"sha"`
	Type string `json:"type"`
}

// annotatedTag is the type of the object that a tag with a message is.
const annotatedTag = "tag"

// requireTag returns the message of a tag. It fails when the tag is not there or
// names another commit: GitHub creates the tag of a release that is published
// without one, on the newest commit of the default branch.
//
// An annotated tag, which push-tag.sh makes, is an object of its own that has the
// message and names the commit. A plain one names the commit itself and has none.
func (g *github) requireTag(ctx context.Context, tag, commit string) (message string, err error) {
	var ref struct {
		Object object `json:"object"`
	}
	if err := g.get(ctx, "/git/ref/tags/"+tag, &ref); err != nil {
		return "", fmt.Errorf("the tag %s: %w", tag, err)
	}
	named := ref.Object
	if named.Type == annotatedTag {
		var annotated struct {
			Message string `json:"message"`
			Object  object `json:"object"`
		}
		if err := g.get(ctx, "/git/tags/"+named.SHA, &annotated); err != nil {
			return "", fmt.Errorf("the message of the tag %s: %w", tag, err)
		}
		message, named = annotated.Message, annotated.Object
	}
	if named.SHA != commit {
		return "", fmt.Errorf("the tag %s names %s %s, and this release was built from %s", tag, named.Type, named.SHA, commit)
	}
	return message, nil
}

// urgentLine begins the line in the message of a tag that says why its release
// does not wait for the long tests. push-tag.sh writes it.
const urgentLine = "Urgent:"

// urgentReason returns the reason in the message of a tag, or nothing.
func urgentReason(message string) string {
	for line := range strings.Lines(message) {
		if reason, found := strings.CutPrefix(line, urgentLine); found {
			return strings.TrimSpace(reason)
		}
	}
	return ""
}
