package archive

import "fmt"

// NotAnArchiveError reports a file that is no backup of codeQ.
type NotAnArchiveError struct {
	Reason string
}

func (e *NotAnArchiveError) Error() string {
	return "this is not a backup of codeQ: " + e.Reason
}

// FormatError reports a backup in a format that this build does not know.
type FormatError struct {
	// Found is the version the archive names.
	Found string
}

func (e *FormatError) Error() string {
	return fmt.Sprintf("the backup has format version %q and this build knows version %d: "+
		"use the release that wrote the backup, or a later one", e.Found, FormatVersion)
}

// IncompleteError reports a backup that was cut off: the client, the network or
// the node ended before the archive did.
type IncompleteError struct {
	// Missing is the first thing that is not there.
	Missing string
}

func (e *IncompleteError) Error() string {
	return "the backup is incomplete, it ends before " + e.Missing + ": take it again"
}

// DamagedError reports a backup whose content is not what its manifest says.
type DamagedError struct {
	Reason string
	// Err is what reading the content ran into, or nil.
	Err error
}

func (e *DamagedError) Error() string {
	if e.Err != nil {
		return "the backup is damaged: " + e.Reason + ": " + e.Err.Error()
	}
	return "the backup is damaged: " + e.Reason
}

// Unwrap returns what reading the content ran into.
func (e *DamagedError) Unwrap() error { return e.Err }
