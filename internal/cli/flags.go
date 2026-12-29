package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// takesOnly has the shell complete the value of a flag that takes only these.
func takesOnly[T ~string](cmd *cobra.Command, flag string, values ...T) {
	completions := make([]cobra.Completion, len(values))
	for i, value := range values {
		completions[i] = string(value)
	}
	_ = cmd.RegisterFlagCompletionFunc(flag, cobra.FixedCompletions(completions, cobra.ShellCompDirectiveNoFileComp))
}

// aTime is a time as the flags take it.
const aTime = "2030-01-31T08:00:00Z"

// timeFlag is a flag with a time. An empty one is none, which a script can pass on.
type timeFlag struct{ time *time.Time }

// String returns the time.
func (f timeFlag) String() string {
	if f.time == nil || f.time.IsZero() {
		return ""
	}
	return f.time.Format(time.RFC3339Nano)
}

// Type names the value in the help.
func (timeFlag) Type() string { return "time" }

// Set takes the value of the flag.
func (f timeFlag) Set(value string) error {
	at := time.Time{}
	if value = strings.TrimSpace(value); value != "" {
		var err error
		if at, err = time.Parse(time.RFC3339, value); err != nil {
			return errors.New("use a time of RFC 3339, such as " + aTime)
		}
	}
	*f.time = at
	return nil
}

// pairs returns what a flag says that takes key=value.
func pairs(flag string, said []string) (map[string]string, error) {
	if len(said) == 0 {
		return nil, nil
	}
	all := map[string]string{}
	for _, pair := range said {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("%s takes key=value, and not %q", flag, pair)
		}
		if _, twice := all[key]; twice {
			return nil, fmt.Errorf("%s has %q twice", flag, key)
		}
		all[key] = value
	}
	return all, nil
}
