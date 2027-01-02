// Package ops holds the questions that the port to Rust asks the Go server: one
// operation for each function whose result has to be the same in both.
//
// An operation calls the function of the server itself and never a copy of it.
// Where the function is not exported, the operation reaches it through an
// exported one, or through a linkname (links_*.go). A file with linknames has no
// function of its own: the tool that reads the coverage in CI fails at a function
// without a body, and leaves out a file that has nothing else.
//
// port/vectors writes down the answers to questions that somebody chose, and
// port/oracle answers the ones that a random test makes up. Both take the
// operations from here, so a Rust test compares with both in the same way.
package ops

import (
	"fmt"
	"slices"
	"strings"
)

// Op answers one kind of question about the server.
type Op struct {
	// Name is the subject and the question, such as "json.payload".
	Name string
	// In and Out name the fields of a question and of its answer, with a space
	// in between. A name that ends in "..." stands for any number of fields.
	In, Out string
	// From names the functions of the server behind the answer.
	From string
	// Do answers. It panics as the server does, and with a badQuestion when a
	// field is not of the kind that the operation takes.
	Do func(in Args) Answer
}

// groups are the operations, in the order in which List returns them.
var groups = [][]Op{
	jsonOps, timeOps, recordKeyOps, outboxKeyOps, queueKeyOps, stateKeyOps, cursorOps, hashOps, idempotencyOps,
	nameOps, ruleOps, taskOps, deadLetterOps, messageOps, backoffOps, scheduleOps, topicOps, callbackOps, webhookOps, claimsOps, tokenOps, rateOps, forwardOps, requestOps, metricOps, clusterRequestOps, memberOps, stepOps, recoveryOps, recordOps, auditOps, configOps, memoryOps, archiveOps, raftOps, raftMessageOps, storeOps, streamOps,
}

var byName = index(groups)

func index(groups [][]Op) map[string]Op {
	ops := map[string]Op{}
	for _, group := range groups {
		for _, op := range group {
			if _, twice := ops[op.Name]; twice {
				panic("two operations have the name " + op.Name)
			}
			ops[op.Name] = op
		}
	}
	return ops
}

// List returns every operation.
func List() []Op { return slices.Concat(groups...) }

// Find returns the operation with a name.
func Find(name string) (Op, bool) {
	op, found := byName[name]
	return op, found
}

// Ask puts a question to the server. The error says that the question makes no
// sense: nobody has the operation, or a field is missing or of another kind. A
// refusal and a panic of the server are answers.
func Ask(name string, in [][]byte) (answer Answer, err error) {
	op, found := byName[name]
	if !found {
		return Answer{}, fmt.Errorf("there is no operation %q", name)
	}
	if want := strings.Fields(op.In); !fits(want, len(in)) {
		return Answer{}, fmt.Errorf("%s takes the fields %v and got %d", name, want, len(in))
	}
	defer func() {
		switch reason := recover().(type) {
		case nil:
		case broken:
			panic(reason)
		case badQuestion:
			answer, err = Answer{}, fmt.Errorf("%s: %s", name, string(reason))
		default:
			answer = Answer{Panic: fmt.Sprint(reason)}
		}
	}()
	return op.Do(Args(in)), nil
}

// fits reports whether a question may have n fields.
func fits(names []string, n int) bool {
	if last := len(names) - 1; last >= 0 && strings.HasSuffix(names[last], "...") {
		return n >= last
	}
	return n == len(names)
}
