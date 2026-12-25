package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// github speaks to the REST API of GitHub about one repository.
type github struct {
	web
	api   string // https://api.github.com
	repo  string // owner/name
	token string
}

func (g *github) header() http.Header {
	header := http.Header{}
	header.Set("Accept", "application/vnd.github+json")
	header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.token != "" {
		header.Set("Authorization", "Bearer "+g.token)
	}
	return header
}

// get reads a resource of the repository.
func (g *github) get(ctx context.Context, path string, into any) error {
	got, err := g.read(ctx, g.api+"/repos/"+g.repo+path, g.header())
	if err != nil {
		return err
	}
	return decode(got, into)
}

// change creates or updates a resource of the repository. The answer is read
// into the last argument unless that is nil.
func (g *github) change(ctx context.Context, method, path string, content, into any) error {
	body, err := json.Marshal(content)
	if err != nil {
		return err
	}
	header := g.header()
	header.Set("Content-Type", "application/json")
	got, err := g.send(ctx, request{
		method: method, url: g.api + "/repos/" + g.repo + path,
		header: header, body: bytes.NewReader(body), size: int64(len(body)),
	})
	if err != nil || into == nil {
		return err
	}
	return decode(got, into)
}

// remove deletes a resource of the repository.
func (g *github) remove(ctx context.Context, path string) error {
	_, err := g.send(ctx, request{method: http.MethodDelete, url: g.api + "/repos/" + g.repo + path, header: g.header()})
	return err
}

// requireTag fails when a tag is not there or names another commit. GitHub
// creates the tag of a release that is published without one, on the newest
// commit of the default branch.
func (g *github) requireTag(ctx context.Context, tag, commit string) error {
	var named struct {
		SHA string `json:"sha"`
	}
	if err := g.get(ctx, "/commits/tags/"+tag, &named); err != nil {
		return fmt.Errorf("the commit of the tag %s: %w", tag, err)
	}
	if named.SHA != commit {
		return fmt.Errorf("the tag %s names commit %s, and this release was built from %s", tag, named.SHA, commit)
	}
	return nil
}
