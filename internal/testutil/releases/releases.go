// Package releases finds the release that the tests of an upgrade begin with.
package releases

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Before returns the tag of the newest release before the commit that is checked out
// in the repository at dir. A release candidate, such as v1.2.3-rc.1, is not a release.
//
// A tag on the commit itself does not count: CI also runs on the commit of a release
// that has its tag already, and an upgrade of a release from itself would test nothing.
func Before(dir string) (string, error) {
	command := exec.Command("git", "tag", "--list", "v*", "--merged", "HEAD", "--no-contains", "HEAD", "--sort=-version:refname")
	command.Dir = dir
	tags, err := command.Output()
	var failed *exec.ExitError
	if errors.As(err, &failed) {
		return "", fmt.Errorf("git tag: %w: %s", err, failed.Stderr)
	}
	if err != nil {
		return "", err
	}
	for _, tag := range strings.Fields(string(tags)) {
		if !strings.Contains(tag, "-") {
			return tag, nil
		}
	}
	return "", errors.New("there is no release tag before HEAD; fetch the tags with git fetch --tags")
}
