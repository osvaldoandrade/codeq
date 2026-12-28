package services

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The content of an inline artifact is stored in a file, and its name is the path of
// the file in the directory of the result. So a name can only be what a file system
// takes. These are the limits of Linux, in bytes.
const (
	// maxNameSegment is the longest name of a file or a directory.
	maxNameSegment = 255
	// maxNameLength is for the whole name. Linux opens a file by a path of less than
	// 4 KiB. The directory of the artifacts and the ID of the task need the rest of it.
	maxNameLength = 3 << 10
)

// artifactPath returns where the content of an inline artifact is stored, in the
// directory of its result. The name is cleaned, so /log.txt and ./log.txt are both
// log.txt there. A name that leaves the directory, that is empty then or that no
// file can have is refused.
func artifactPath(taskID, name string) (string, error) {
	inside := path.Join(".", name) // relative, so that a leading ".." stays visible
	if _, err := filepath.Localize(inside); err != nil || inside == "." {
		return "", wrongName(name, "use a path that stays with the result, like logs/out.txt")
	}
	if len(inside) > maxNameLength {
		return "", wrongName(name, fmt.Sprintf("use at most %d bytes", maxNameLength))
	}
	for segment := range strings.SplitSeq(inside, "/") {
		if len(segment) > maxNameSegment {
			return "", wrongName(name, fmt.Sprintf("use at most %d bytes for each part of the path", maxNameSegment))
		}
	}
	return "results/" + taskID + "/" + inside, nil
}

// fileAndDirectory refuses a result in which one artifact is a file where another one
// needs a directory, as logs is next to logs/out.txt.
func fileAndDirectory(uploads []upload) error {
	files := make(map[string]string, len(uploads)) // from the path of each to its name
	for _, u := range uploads {
		files[u.path] = u.Name
	}
	for _, u := range uploads {
		for end := strings.LastIndexByte(u.path, '/'); end > 0; end = strings.LastIndexByte(u.path[:end], '/') {
			if name, isFile := files[u.path[:end]]; isFile {
				return wrongName(name, fmt.Sprintf("it is the directory of the artifact %q", shown(u.Name)))
			}
		}
	}
	return nil
}

// oneForEachFile returns one upload for each file. Two artifacts are the same file when
// they have the same name, or names such as log.txt and ./log.txt. Both would be written
// at the same time, and the file would have parts of each. So it gets the content of the
// last one, as if they had been stored one after the other, and all have its URL.
func oneForEachFile(uploads []upload) []upload {
	files := make([]upload, 0, len(uploads))
	at := make(map[string]int, len(uploads)) // from the path of a file to its place in files
	for _, u := range uploads {
		i, again := at[u.path]
		if !again {
			at[u.path] = len(files)
			files = append(files, u)
			continue
		}
		u.places = slices.Concat(files[i].places, u.places)
		files[i] = u
	}
	return files
}

// wrongName refuses an artifact for its name. rule is what the name does not follow.
func wrongName(name, rule string) error {
	return domain.ErrInvalidRequest.Withf("artifact %q: invalid 'name' (%s)", shown(name), rule)
}

// shown returns a name for a message: as it is, or the beginning of one that is longer
// than the name of a file.
func shown(name string) string {
	if len(name) <= maxNameSegment {
		return name
	}
	end := maxNameSegment
	for end > 0 && !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end] + "…"
}
