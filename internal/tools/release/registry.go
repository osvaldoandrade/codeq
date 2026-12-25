package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// registry speaks to a container registry, by the OCI distribution API, about
// one image.
type registry struct {
	web
	url      string // https://ghcr.io
	name     string // owner/codeq-service
	user     string
	password string
}

// manifest is what a tag or a digest of an image stands for. The image of a
// release is an index: a manifest that lists one image per platform.
type manifest struct {
	digest    string
	mediaType string
	body      []byte
	commit    string // the annotation org.opencontainers.image.revision
}

// manifestTypes are the kinds of manifest that a tag of the image may name.
// The registry answers "not there" when it has one that is not in the list.
const manifestTypes = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json"

// The access to an image that a token gives.
const (
	accessRead  = "pull"
	accessWrite = "pull,push"
)

// login gets a token for one kind of access to the image.
func (r *registry) login(ctx context.Context, access string) (http.Header, error) {
	header := http.Header{}
	if r.password != "" {
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(r.user+":"+r.password)))
	}
	query := url.Values{
		"service": {strings.TrimPrefix(r.url, "https://")},
		"scope":   {"repository:" + r.name + ":" + access},
	}
	got, err := r.read(ctx, r.url+"/token?"+query.Encode(), header)
	if err != nil {
		return nil, err
	}
	var grant struct {
		Token string `json:"token"`
	}
	if err := decode(got, &grant); err != nil {
		return nil, err
	}
	return http.Header{"Authorization": {"Bearer " + grant.Token}}, nil
}

func (r *registry) address(reference string) string {
	return r.url + "/v2/" + r.name + "/manifests/" + reference
}

// manifest reads what a tag or a digest stands for. The error of one that is
// not there satisfies isMissing.
func (r *registry) manifest(ctx context.Context, reference string) (*manifest, error) {
	header, err := r.login(ctx, accessRead)
	if err != nil {
		return nil, err
	}
	header.Set("Accept", manifestTypes)
	got, err := r.read(ctx, r.address(reference), header)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(got.body)
	m := &manifest{
		digest:    "sha256:" + hex.EncodeToString(sum[:]),
		mediaType: got.header.Get("Content-Type"),
		body:      got.body,
	}
	if strings.Contains(reference, ":") && reference != m.digest {
		return nil, fmt.Errorf("the registry answers for %s with %s", reference, m.digest)
	}
	var index struct {
		Annotations map[string]string `json:"annotations"`
	}
	if err := decode(got, &index); err != nil {
		return nil, err
	}
	m.commit = index.Annotations["org.opencontainers.image.revision"]
	return m, nil
}

// tag makes a tag stand for a manifest that the registry has.
func (r *registry) tag(ctx context.Context, m *manifest, tag string) error {
	header, err := r.login(ctx, accessWrite)
	if err != nil {
		return err
	}
	header.Set("Content-Type", m.mediaType)
	_, err = r.send(ctx, request{
		method: http.MethodPut, url: r.address(tag),
		header: header, body: bytes.NewReader(m.body), size: int64(len(m.body)),
	})
	return err
}

// findImage prints the digest of the image of a release when an earlier run
// has published it, and nothing when there is none. It refuses an image of
// another commit: the tag of a version never moves.
func findImage(ctx context.Context, env *environment, opts options) error {
	name := opts.image + ":" + opts.version.String()
	m, err := env.registry.manifest(ctx, opts.version.String())
	if isMissing(err) {
		fmt.Fprintln(env.log, name, "does not exist yet")
		return nil
	}
	if err != nil {
		return err
	}
	if m.commit != opts.commit {
		return fmt.Errorf("%s exists and is an image of commit %q, not of %s", name, m.commit, opts.commit)
	}
	fmt.Fprintln(env.log, name, "exists; it is", m.digest)
	fmt.Fprintf(env.stdout, "digest=%s\n", m.digest)
	return nil
}
