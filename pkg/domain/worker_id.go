package domain

// MaxWorkerIDLength is the length of the longest name a worker may give itself. The
// name of a pod (253) fits, and so does the subject of an OpenID Connect token (255).
const MaxWorkerIDLength = 255

// ValidWorkerID reports whether a worker may call itself id: 1 to MaxWorkerIDLength
// printable ASCII characters, with no space at either end. Every header, log and
// terminal keeps such a name as it is.
func ValidWorkerID(id string) bool {
	if id == "" || len(id) > MaxWorkerIDLength || id[0] == ' ' || id[len(id)-1] == ' ' {
		return false
	}
	for i := range len(id) {
		if id[i] < ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}
