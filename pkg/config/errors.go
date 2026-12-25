package config

import "fmt"

// The errors a load or a validation reports. Each is one problem; the
// functions of this package join every problem they find, one per line, and
// errors.As finds each of these types in the result. None of them repeats
// the value of a setting that may be a secret.

// UnknownKeyError reports a key that is not a setting. It is an error, not a
// key to ignore: a misspelled key would leave its setting at the default and
// nothing would say so.
type UnknownKeyError struct {
	// Key is the key with the ones above it, such as "raft.selfID".
	Key string
	// File and Line are where the key is written. They are empty for a key
	// inside a JSON value, such as the PERSISTENCE_CONFIG variable.
	File string
	Line int
}

func (e *UnknownKeyError) Error() string {
	if e.File == "" {
		return fmt.Sprintf("unknown key %q", e.Key)
	}
	return fmt.Sprintf("%s: line %d: unknown key %q", e.File, e.Line, e.Key)
}

// FileError reports something in the configuration file that cannot be read:
// broken syntax, a key given twice, a value of another type than its setting
// takes.
type FileError struct {
	File string
	// Problem says what is wrong and, when the parser knows it, on which line.
	Problem string
}

func (e *FileError) Error() string { return e.File + ": " + e.Problem }

// EnvError reports an environment variable whose value is not of the kind its
// setting takes.
type EnvError struct {
	Name    string
	Problem string
}

func (e *EnvError) Error() string {
	return "environment variable " + e.Name + ": " + e.Problem
}

// ValueError reports a setting that is missing or whose value the server
// cannot run with.
type ValueError struct {
	Key     string
	Problem string
}

func (e *ValueError) Error() string { return e.Key + " " + e.Problem }
