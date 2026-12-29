package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

const (
	// largestStep is how many tasks the server changes at most for one request.
	largestStep = 1000

	thereAreMore = "there are more"
)

// bulk is a change of many tasks, which the server makes in steps.
type bulk struct {
	// limit is how many tasks it is for at most, and 0 for all.
	limit int
	// verb is what happens to the tasks: deleted, for example. more is what the command says
	// about the rest when the limit has ended it.
	verb, more string
	// step changes most tasks at most. It returns how many, and whether there are more.
	step func(ctx context.Context, most int) (n int, more bool, err error)
	// sum is the answer of the server, if it had done everything in one step.
	sum func(total int, more bool) any
}

func (b *bulk) flags(cmd *cobra.Command, infinitive string) {
	cmd.Flags().IntVar(&b.limit, "limit", 0, infinitive+" that many tasks at most (default all)")
}

// change makes a change of many tasks, step by step, and says how many they were.
func (c *conn) change(b bulk) error {
	if b.limit < 0 {
		return errors.New("--limit is a number of tasks, 1 or more")
	}
	for total, steps := 0, 1; ; steps++ {
		n, more, err := b.step(c.within(bulkIn), b.most(total))
		if err != nil {
			if total > 0 {
				return c.about(nil, err, fmt.Sprintf("Tasks %s before that: %d.", b.verb, total))
			}
			return err
		}
		total += n
		c.doing = func() string { return fmt.Sprintf("Tasks %s so far: %d", b.verb, total) }
		if !more || n == 0 || b.most(total) <= 0 {
			return c.changed(b, total, steps, more)
		}
	}
}

// most returns how many tasks the next step is for, once so many are done.
func (b *bulk) most(done int) int {
	if b.limit == 0 {
		return largestStep
	}
	return min(b.limit-done, largestStep)
}

func (c *conn) changed(b bulk, total, steps int, more bool) error {
	c.settled()
	if !c.format.forPrograms() {
		rest := ""
		if more {
			rest = ", and " + b.more
		}
		return c.say("Tasks %s: %d%s", b.verb, total, rest)
	}
	answer := c.answer()
	if steps > 1 {
		var err error
		if answer, err = json.Marshal(b.sum(total, more)); err != nil {
			return err
		}
	}
	return c.format.write(c.stdout, answer)
}
