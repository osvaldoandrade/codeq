package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// terminal returns the terminal behind the input or the output of a command, or nil when
// that is something else.
func terminal(stream any) *os.File {
	if file, ok := stream.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		return file
	}
	return nil
}

// somebodyAnswers reports whether a person sees the questions of cmd and can answer.
func somebodyAnswers(cmd *cobra.Command) bool {
	return terminal(cmd.InOrStdin()) != nil && terminal(cmd.ErrOrStderr()) != nil
}

// dialog asks the user, who answers at a terminal or with the lines of a file.
type dialog struct {
	in  *bufio.Reader
	out io.Writer
	// screen is the terminal that the answers come from, or nil.
	screen *os.File
}

func newDialog(cmd *cobra.Command) *dialog {
	return &dialog{in: bufio.NewReader(cmd.InOrStdin()), out: cmd.OutOrStdout(), screen: terminal(cmd.InOrStdin())}
}

// text returns the answer to a question, and def when there is none.
func (d *dialog) text(label, def string) string { return d.ask(label, def, def) }

// ask is text for an answer of which the user sees only a part, shown.
func (d *dialog) ask(label, shown, def string) string {
	if def != "" {
		label += " [" + shown + "]"
	}
	_, _ = fmt.Fprintf(d.out, "%s: ", label)
	return firstNonEmpty(d.line(), def)
}

// line returns what the user has typed. The end of the input is an empty answer.
func (d *dialog) line() string {
	line, _ := d.in.ReadString('\n')
	return strings.TrimSpace(line)
}

// password returns an answer that a terminal does not show.
func (d *dialog) password(label string) (string, error) {
	_, _ = fmt.Fprintf(d.out, "%s: ", label)
	defer func() { _, _ = fmt.Fprintln(d.out) }()
	if d.screen == nil {
		return d.line(), nil
	}
	typed, err := term.ReadPassword(int(d.screen.Fd()))
	return strings.TrimSpace(string(typed)), err
}

// choice asks until the answer is one of allowed.
func (d *dialog) choice(label, def string, allowed ...string) string {
	for {
		if answer := strings.ToLower(d.text(label, def)); slices.Contains(allowed, answer) {
			return answer
		}
		_, _ = fmt.Fprintf(d.out, "Choose one of: %s\n", strings.Join(allowed, ", "))
	}
}

// yes asks a question until the answer is yes or no.
func (d *dialog) yes(label string, def bool) bool {
	shown := "n"
	if def {
		shown = "y"
	}
	for {
		switch answer := strings.ToLower(d.text(label+" (y/n)", shown)); {
		case isTrue(answer), slices.Contains([]string{"y", "s", "sim"}, answer):
			return true
		case slices.Contains([]string{"n", "no", "nao", "false", "0"}, answer):
			return false
		}
		_, _ = fmt.Fprintln(d.out, "Answer y or n.")
	}
}

// asksFirst returns cmd, which deletes something, with the flag --yes.
func (a *app) asksFirst(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().BoolVarP(&a.sure, "yes", "y", false, "Do it without a question")
	return cmd
}

// confirm asks the user whether to go on, unless there is --yes. question says what will
// be gone. Nobody asks for it where nobody can answer.
func (c *conn) confirm(question func() (string, error)) error {
	switch {
	case c.sure:
		return nil
	case !c.somebodyAnswers(c.cmd):
		return advise(errors.New("this deletes something, and there is nobody to ask"), "Add --yes to do it without a question.")
	}
	text, err := question()
	if err != nil {
		return err
	}
	c.settled()
	_, _ = fmt.Fprintf(c.stderr, "%s Go on? (y/N) ", printable(text))
	switch strings.ToLower(newDialog(c.cmd).line()) {
	case "y", "yes":
		return nil
	default:
		return errors.New("nothing was changed")
	}
}
