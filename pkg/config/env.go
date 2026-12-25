package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// environment overlays environment variables on a configuration. Each method
// takes a setting and the variable that overrides it, so a new variable is
// one line in the apply function of its group. With several variables the
// first one that is set wins. An empty variable is not set.
//
// A value that cannot be read leaves its setting alone and adds an EnvError
// to errs. Nothing is ignored: a setting that kept its default because of a
// typo in a manifest is found in production.
type environment struct {
	// get returns the value of a variable, empty when it is not set. It is
	// os.Getenv except in tests.
	get  func(name string) string
	errs []error
}

// text reads a string as it is, surrounding blanks included: some of them
// are secrets.
func (e *environment) text(setting *string, names ...string) {
	for _, name := range names {
		if v := e.get(name); v != "" {
			*setting = v
			return
		}
	}
}

// integer reads a whole number.
func (e *environment) integer(setting *int, names ...string) {
	readEnv(e, setting, names, parseInt)
}

// optionalInteger is integer for a setting that tells zero from unset.
func (e *environment) optionalInteger(setting **int, names ...string) {
	readEnv(e, setting, names, func(v string) (*int, error) {
		n, err := parseInt(v)
		return &n, err
	})
}

// positive reads a whole number above zero. Zero sets nothing: for the
// settings read this way it stands for the default, in the file too.
func (e *environment) positive(setting *int, names ...string) {
	n := 0
	readEnv(e, &n, names, func(v string) (int, error) {
		n, err := parseInt(v)
		if err == nil && n < 0 {
			err = fmt.Errorf("%q is not a positive whole number", v)
		}
		return n, err
	})
	if n > 0 {
		*setting = n
	}
}

// integer64 reads a whole number of 64 bits, such as a size in bytes.
func (e *environment) integer64(setting *int64, names ...string) {
	readEnv(e, setting, names, parseInt64)
}

// optionalInteger64 is integer64 for a setting that tells zero from unset.
func (e *environment) optionalInteger64(setting **int64, names ...string) {
	readEnv(e, setting, names, func(v string) (*int64, error) {
		n, err := parseInt64(v)
		return &n, err
	})
}

// number reads a number that may have a fraction.
func (e *environment) number(setting *float64, names ...string) {
	readEnv(e, setting, names, func(v string) (float64, error) {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("%q is not a number", v)
		}
		return f, nil
	})
}

// boolean reads true, 1, yes, false, 0 or no, in any case.
func (e *environment) boolean(setting *bool, names ...string) {
	readEnv(e, setting, names, parseBool)
}

// optionalBoolean is boolean for a setting that tells false from unset.
func (e *environment) optionalBoolean(setting **bool, names ...string) {
	readEnv(e, setting, names, func(v string) (*bool, error) {
		b, err := parseBool(v)
		return &b, err
	})
}

// list reads "value,value,...". Empty entries are skipped, and a variable
// with no other entry sets nothing: an empty list can mean "anything".
func (e *environment) list(setting *[]string, names ...string) {
	var list []string
	readEnv(e, &list, names, func(v string) ([]string, error) {
		var entries []string
		for entry := range strings.SplitSeq(v, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				entries = append(entries, entry)
			}
		}
		return entries, nil
	})
	if len(list) > 0 {
		*setting = list
	}
}

// pairs reads "name=value,name=value,...", which is easier to write in a
// variable than nested YAML. Empty entries are skipped, so a trailing comma
// is harmless; a variable with no other entry sets nothing.
func (e *environment) pairs(setting *map[string]string, names ...string) {
	var pairs map[string]string
	readEnv(e, &pairs, names, parsePairs)
	if len(pairs) > 0 {
		*setting = pairs
	}
}

// block reads a JSON document. The value never appears in the error, because
// the configuration of an auth provider holds its tokens.
func (e *environment) block(setting *json.RawMessage, names ...string) {
	readEnv(e, setting, names, func(v string) (json.RawMessage, error) {
		return json.RawMessage(v), checkJSON([]byte(v))
	})
}

// readEnv parses the first of names that is set into setting.
func readEnv[T any](e *environment, setting *T, names []string, parse func(string) (T, error)) {
	for _, name := range names {
		v := strings.TrimSpace(e.get(name))
		if v == "" {
			continue
		}
		parsed, err := parse(v)
		if err != nil {
			e.errs = append(e.errs, &EnvError{Name: name, Problem: err.Error()})
			return
		}
		*setting = parsed
		return
	}
}

// The words of a boolean variable, besides 1 and 0.
const (
	wordTrue  = "true"
	wordYes   = "yes"
	wordFalse = "false"
	wordNo    = "no"
)

func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case wordTrue, "1", wordYes:
		return true, nil
	case wordFalse, "0", wordNo:
		return false, nil
	}
	return false, fmt.Errorf("%q is not a boolean (true, 1, yes, false, 0 or no)", v)
}

func parseInt(v string) (int, error) {
	n, err := strconv.Atoi(v)
	return n, wholeNumberError(v, err)
}

func parseInt64(v string) (int64, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	return n, wholeNumberError(v, err)
}

func wholeNumberError(v string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, strconv.ErrRange):
		return fmt.Errorf("%q is out of range", v)
	default:
		return fmt.Errorf("%q is not a whole number", v)
	}
}

func parsePairs(v string) (map[string]string, error) {
	pairs := make(map[string]string)
	for i, entry := range strings.Split(v, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, value, _ := strings.Cut(entry, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if name == "" || value == "" {
			// Its place and not its text: a URL can carry a password.
			return nil, fmt.Errorf("entry %d is not of the form name=value", i+1)
		}
		pairs[name] = value
	}
	return pairs, nil
}

// checkJSON reports whether data is one JSON document. It names the place of
// the mistake and not what stands there: data may hold a secret.
func checkJSON(data []byte) error {
	var value any
	err := json.Unmarshal(data, &value)
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return fmt.Errorf("not valid JSON (at byte %d of %d)", syntax.Offset, len(data))
	}
	return err
}
