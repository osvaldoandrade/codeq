// Oracle answers questions about the Go server, so that a random test of the Rust
// one can ask about inputs that nobody has written down.
//
// It reads questions from its standard input and writes one answer for each to its
// standard output, in their order. It reads on while it answers, so whoever asks
// can send any number of questions ahead, as long as it reads the answers at the
// same time. It ends with its input.
//
// Every number is a uint32, big-endian, and a field is its length and its bytes:
//
//	question  length of the rest | number of fields | field ...
//	answer    length of the rest | kind (1 byte) | number of fields | field ...
//
// The first field of a question is the name of an operation (oracle -list), and the
// others are its input. The kind of an answer says what the fields are:
//
//	0  the results of the operation
//	1  the code, the message and the field of a refusal
//	2  the text of a panic of the server
//	3  why the question makes no sense
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

// The kinds of an answer.
const (
	kindResults = iota
	kindRefusal
	kindPanic
	kindNonsense
)

const (
	// maxQuestion bounds a question. What claims to be longer is none.
	maxQuestion = 64 << 20
	// bufferSize is what the process reads and writes at once.
	bufferSize = 256 << 10
)

func main() {
	ops.Quiet()
	list := flag.Bool("list", false, "print the operations and end")
	flag.Parse()
	if *list {
		printOperations(os.Stdout)
		return
	}
	if err := serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "oracle:", err)
		os.Exit(1)
	}
}

func printOperations(to io.Writer) {
	for _, op := range ops.List() {
		_, _ = fmt.Fprintf(to, "%s(%s) -> %s\n\t%s\n", op.Name, op.In, op.Out, op.From)
	}
}

// serve answers the questions in from until it ends. It sends what it has written
// before it waits for another question.
func serve(from io.Reader, to io.Writer) error {
	in, out := bufio.NewReaderSize(from, bufferSize), bufio.NewWriterSize(to, bufferSize)
	for {
		if in.Buffered() == 0 {
			if err := out.Flush(); err != nil {
				return err
			}
		}
		question, err := read(in)
		if errors.Is(err, io.EOF) {
			return out.Flush()
		}
		if err != nil {
			return errors.Join(err, out.Flush())
		}
		if _, err := out.Write(reply(question)); err != nil {
			return err
		}
	}
}

// read returns the fields of the next question, and io.EOF behind the last one.
func read(in *bufio.Reader) ([][]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(in, head[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(head[:])
	if length > maxQuestion {
		return nil, fmt.Errorf("a question of %d bytes", length)
	}
	rest := make([]byte, length)
	if _, err := io.ReadFull(in, rest); err != nil {
		return nil, fmt.Errorf("a question that is cut off: %w", io.ErrUnexpectedEOF)
	}
	count, rest, whole := number(rest)
	var fields [][]byte
	for ; whole && count > 0; count-- {
		var field []byte
		if field, rest, whole = cut(rest); whole {
			fields = append(fields, field)
		}
	}
	if !whole || len(rest) > 0 || len(fields) == 0 {
		return nil, errors.New("a question whose fields do not fill it")
	}
	return fields, nil
}

func number(from []byte) (n uint32, rest []byte, whole bool) {
	if len(from) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(from), from[4:], true
}

func cut(from []byte) (field, rest []byte, whole bool) {
	length, rest, whole := number(from)
	if !whole || uint64(length) > uint64(len(rest)) {
		return nil, nil, false
	}
	return rest[:length:length], rest[length:], true
}

// reply answers a question.
func reply(question [][]byte) []byte {
	answer, err := ops.Ask(string(question[0]), question[1:])
	switch {
	case err != nil:
		return frame(kindNonsense, []byte(err.Error()))
	case answer.Refusal != nil:
		return frame(kindRefusal, []byte(answer.Refusal.Code), []byte(answer.Refusal.Message), []byte(answer.Refusal.Field))
	case answer.Panic != "":
		return frame(kindPanic, []byte(answer.Panic))
	default:
		return frame(kindResults, answer.Fields...)
	}
}

func frame(kind byte, fields ...[]byte) []byte {
	length := 1 + 4
	for _, field := range fields {
		length += 4 + len(field)
	}
	out := make([]byte, 0, 4+length)
	out = append(appendNumber(out, length), kind)
	out = appendNumber(out, len(fields))
	for _, field := range fields {
		out = append(appendNumber(out, len(field)), field...)
	}
	return out
}

// appendNumber writes a length. None is near 4 GiB: the questions are bounded.
func appendNumber(to []byte, n int) []byte {
	// #nosec G115 -- see above.
	return binary.BigEndian.AppendUint32(to, uint32(n))
}
