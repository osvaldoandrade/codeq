package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

// largestPage is how many entries the server returns at most for one request.
const largestPage = 500

// column is a column of a list.
type column[T any] struct {
	head string
	cell func(entry T) string
}

// list is a list of the server, which comes in pages.
type list[T any] struct {
	// field is the name of the entries in an answer.
	field   string
	columns []column[T]
	// page asks for the entries behind a cursor.
	page func(ctx context.Context, limit int, cursor string) (entries []T, next string, err error)
	// within is how long a page may take, if that is longer than usual.
	within time.Duration
}

// span is which entries of a list the user wants.
type span struct {
	limit  int
	cursor string
}

// flags adds the flags of a list to cmd. entries is what the list has.
func (s *span) flags(cmd *cobra.Command, entries string) {
	cmd.Flags().IntVar(&s.limit, "limit", 0, "Print that many "+entries+" at most (default all)")
	cmd.Flags().StringVar(&s.cursor, "cursor", "", "Go on where a list with a limit has ended")
}

// printList prints a list to its end, or as much of it as the user wants.
func printList[T any](c *conn, l list[T], s span) error {
	if s.limit < 0 {
		return errors.New("--limit is the number of entries to print, 1 or more")
	}
	out := newRows(c, l.columns).page
	if c.format.forPrograms() {
		all := &joined{conn: c, field: l.field}
		out = func(_ []T, next string, last bool) error { return all.page(next, last) }
	}
	for left, cursor := s.limit, s.cursor; ; {
		size := largestPage
		if s.limit > 0 {
			size = min(left, size)
		}
		entries, next, err := l.page(c.within(max(l.within, answerIn)), size, cursor)
		c.settled()
		if err != nil {
			return err
		}
		left -= len(entries)
		last := next == "" || s.limit > 0 && left <= 0
		if err := out(entries, next, last); err != nil || last {
			return err
		}
		cursor = next
	}
}

// rows prints a list for a person: page by page, in a table.
type rows[T any] struct {
	conn    *conn
	columns []column[T]
	table   *table
}

func newRows[T any](c *conn, columns []column[T]) *rows[T] {
	head := make([]string, len(columns))
	for i, column := range columns {
		head[i] = column.head
	}
	return &rows[T]{conn: c, columns: columns, table: newTable(c.stdout, head...)}
}

// page takes a page of the list. next is the cursor of what comes after it.
func (r *rows[T]) page(entries []T, next string, last bool) error {
	for _, entry := range entries {
		cells := make([]string, len(r.columns))
		for i, column := range r.columns {
			cells[i] = column.cell(entry)
		}
		r.table.add(cells...)
	}
	if err := r.table.flush(); err != nil || !last || next == "" {
		return err
	}
	// The server gives a cursor whenever a page is full, also when nothing is left.
	_, err := fmt.Fprintf(r.conn.stderr, "There can be more. Go on with --cursor %s\n", shellQuote(printable(next)))
	return err
}

// joined prints a list for a program: as one answer, once it has all pages. A part of a
// list would be no JSON.
type joined struct {
	conn    *conn
	field   string
	entries []json.RawMessage
	pages   int
}

// page takes the last answer of the server.
func (j *joined) page(next string, last bool) error {
	c := j.conn
	if j.pages++; j.pages == 1 && last {
		return c.format.write(c.stdout, c.answer())
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(c.answer(), &answer); err != nil {
		return err
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(answer[j.field], &entries); err != nil {
		return err
	}
	if j.entries = append(j.entries, entries...); !last {
		return nil
	}
	return c.format.write(c.stdout, j.answer(next))
}

// answer returns the entries as the server would answer with them.
func (j *joined) answer(next string) []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, "{%q:[", j.field)
	for i, entry := range j.entries {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(entry)
	}
	out.WriteByte(']')
	if next != "" {
		cursor, _ := json.Marshal(next)
		fmt.Fprintf(&out, `,"nextCursor":%s`, cursor)
	}
	out.WriteByte('}')
	return out.Bytes()
}
