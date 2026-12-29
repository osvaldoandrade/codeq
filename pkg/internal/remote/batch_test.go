package remote

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type testBatch = Batch[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.CreateAck]

// batchOf returns a batch of creates with these numbers.
func batchOf(seqs ...uint64) *testBatch {
	b := &testBatch{}
	for _, seq := range seqs {
		b.Messages = append(b.Messages, &testMessage{Body: create(seq), Key: seq})
	}
	return b
}

// all waits until every message of a batch has its reply.
func (c *line) all(ctx context.Context, b *testBatch) {
	for c.Wait(ctx, b) != nil {
	}
}

// waited is all in a goroutine of its own, as far as it gets at once.
func (c *line) waited(ctx context.Context, b *testBatch) (returned chan struct{}) {
	returned = make(chan struct{})
	go func() {
		defer close(returned)
		c.all(ctx, b)
	}()
	synctest.Wait()
	return returned
}

// tasks returns the IDs in the answers of a batch, and the errors of its messages.
func tasks(b *testBatch) (ids []string, errs []error) {
	for _, m := range b.Messages {
		ack, err := m.Answer()
		ids, errs = append(ids, ack.GetTaskId()), append(errs, err)
	}
	return ids, errs
}

// The messages of a batch are in the queue of the writer together, so they go out in their
// order. Their caller hears of each answer when it is there, and does not wait for the
// others with it. A batch serves again after the last one.
func TestABatchOfMessages(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		b := batchOf(1, 2, 3)
		b.Messages[1].Sound = true // its caller has made sure that it can be encoded
		c.Send(b)
		s := welcome(c.Node(1).Next())
		if seqs := got(s, 3); !slices.Equal(seqs, []uint64{1, 2, 3}) {
			t.Errorf("the server got %v, want 1, 2 and 3", seqs)
		}
		acknowledge(s, 3)
		acknowledge(s, 1)
		synctest.Wait()
		if replied := c.Wait(c.t.Context(), b); !slices.Equal(replied, []uint64{2, 0}) {
			t.Errorf("the messages %v have their answers, want the third and the first", replied)
		}
		if ack, err := b.Messages[2].Answer(); ack.GetTaskId() != "t-3" || err != nil {
			t.Errorf("the answer to the third message is %v, %v", ack, err)
		}
		returned := c.waited(c.t.Context(), b)
		select {
		case <-returned:
			t.Fatal("the caller does not wait for the answer to the second message")
		default:
		}
		acknowledge(s, 2)
		<-returned
		if ids, errs := tasks(b); !slices.Equal(ids, []string{"t-1", "t-2", "t-3"}) || errors.Join(errs...) != nil {
			t.Errorf("the answers are %v, with the errors %v", ids, errs)
		}
		if again := c.Wait(c.t.Context(), b); again != nil {
			t.Errorf("after the last answer the messages %v have one", again)
		}

		b.Messages = batchOf(4, 5).Messages
		c.Send(b)
		got(s, 2)
		acknowledge(s, 4)
		acknowledge(s, 5)
		c.all(c.t.Context(), b)
		if ids, errs := tasks(b); !slices.Equal(ids, []string{"t-4", "t-5"}) || errors.Join(errs...) != nil {
			t.Errorf("the answers of the batch after that are %v, with the errors %v", ids, errs)
		}

		b.Messages = nil // and nothing at all has all its answers
		c.Send(b)
		if replied := c.Wait(c.t.Context(), b); replied != nil {
			t.Errorf("of no messages, %v have their answers", replied)
		}
		s.Quiet(time.Hour)
	})
}

// A caller that gives up has an error for each message without an answer, which says
// whether the server can have got it. Answers that come later are nobody's.
func TestABatchThatItsCallerGivesUp(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		ctx, cancel := context.WithTimeout(c.t.Context(), time.Second)
		defer cancel()
		b := batchOf(1, 2)
		c.Send(b)
		s := welcome(c.Node(1).Next())
		got(s, 2)
		acknowledge(s, 1)
		synctest.Wait()
		c.all(ctx, b)
		ids, errs := tasks(b)
		if ids[0] != "t-1" || errs[0] != nil || !errors.Is(errs[1], context.DeadlineExceeded) || !errors.Is(errs[1], domain.ErrOutcomeUnknown) {
			t.Errorf("the answers are %v, with the errors %v", ids, errs)
		}
		acknowledge(s, 2)
		synctest.Wait()
		if _, err := b.Messages[1].Answer(); err == nil {
			t.Error("an answer has come to a message that was given up")
		}

		// Nothing of the batch before is left in the next one.
		b.Messages = batchOf(3).Messages
		c.Send(b)
		got(s, 1)
		returned := c.waited(c.t.Context(), b)
		acknowledge(s, 3)
		<-returned
		if ids, errs := tasks(b); ids[0] != "t-3" || errs[0] != nil {
			t.Errorf("the answer of the batch after that is %v, with the error %v", ids, errs)
		}
	})
}

// What cannot go out of a batch has its error, and holds up nothing else of it.
func TestABatchWithMessagesThatCannotBeSent(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		b := batchOf(1, 2, 3)
		b.Messages[0].Body.GetCreate().Command = "\xff"
		b.Messages[2].Body.GetCreate().Payload = make([]byte, 1<<20)
		c.Send(b)
		s := welcome(c.Node(1).Next())
		if seqs := got(s, 1); seqs[0] != 2 {
			t.Errorf("the server got message %d, want the second", seqs[0])
		}
		acknowledge(s, 2)
		c.all(c.t.Context(), b)
		ids, errs := tasks(b)
		if !errors.Is(errs[0], domain.ErrInvalidRequest) || ids[1] != "t-2" || errs[1] != nil || !errors.Is(errs[2], domain.ErrPayloadTooLarge) {
			t.Errorf("the answers are %v, with the errors %v", ids, errs)
		}

		all := batchOf(4, 5)
		for _, m := range all.Messages {
			m.Body.GetCreate().Command = "\xff"
		}
		c.Send(all)
		c.all(c.t.Context(), all)
		if _, errs := tasks(all); !errors.Is(errs[0], domain.ErrInvalidRequest) || !errors.Is(errs[1], domain.ErrInvalidRequest) {
			t.Errorf("a batch of which nothing can be sent has the errors %v", errs)
		}
		s.Quiet(time.Hour)
	})
}

// The messages of a batch are those of calls: when a link ends without their answers,
// those that the server may bear twice go out again, and the others have failed.
func TestABatchOnALinkThatEnds(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		b := batchOf(1, 2)
		b.Messages[1].Again = true
		c.Send(b)
		s := welcome(c.Node(1).Next())
		got(s, 2)
		s.End(codes.Unavailable)
		s = welcome(c.Node(1).Next())
		if seqs := got(s, 1); seqs[0] != 2 {
			t.Errorf("the server got message %d again, want the second", seqs[0])
		}
		acknowledge(s, 2)
		c.all(c.t.Context(), b)
		ids, errs := tasks(b)
		if !errors.Is(errs[0], domain.ErrOutcomeUnknown) || !strings.Contains(errs[0].Error(), "10.0.0.1:9091") || ids[1] != "t-2" || errs[1] != nil || !b.Messages[1].Unclear {
			t.Errorf("the answers are %v, with the errors %v", ids, errs)
		}

		// The end of the stream is that of the batch.
		last := batchOf(3)
		c.Send(last)
		got(s, 1)
		returned := c.waited(c.t.Context(), last)
		c.Close()
		<-returned
		if _, errs := tasks(last); !errors.Is(errs[0], ErrClosed) || !errors.Is(errs[0], domain.ErrOutcomeUnknown) {
			t.Errorf("a batch on a stream that was closed has the error %v", errs[0])
		}
	})
}

// A message without an answer of its own can be the same every time.
func TestMessagesThatArePosted(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		first := c.call(c.t.Context(), 1, true)
		s := welcome(c.Node(1).Next())
		got(s, 1)
		acknowledge(s, 1)
		if err := first.wait(t); err != nil {
			t.Fatal(err)
		}
		same := create(7)
		for range 3 {
			c.Lock()
			l := c.Current()
			l.Post(same)
			l.Post(same)
			c.Unlock()
			if seqs := got(s, 2); !slices.Equal(seqs, []uint64{7, 7}) {
				t.Errorf("the server got %v, want what was posted twice", seqs)
			}
			synctest.Wait()
		}
		select {
		case <-c.Current().Over():
			t.Error("the link is over")
		default:
		}
		if c.Life().Err() != nil {
			t.Error("the stream is over")
		}
		ran := make(chan struct{})
		c.Go(func() { close(ran) })
		<-ran
	})
}

// A call that has entered a life makes its context when it needs one.
func TestTheContextOfACallThatHasEntered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLife()
		if err := l.Enter(); err != nil {
			t.Fatal(err)
		}
		ctx, release := l.Bound(t.Context())
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			l.End()
		}()
		<-ctx.Done()
		if err := Ended(ctx); !errors.Is(err, ErrClosed) {
			t.Errorf("the context of the call has ended with %v", err)
		}
		// One that the call makes after that has ended already.
		late, releaseLate := l.Bound(t.Context())
		if err := Ended(late); !errors.Is(err, ErrClosed) {
			t.Errorf("a context that was made after the end has ended with %v", late.Err())
		}
		releaseLate()
		release()
		synctest.Wait()
		select {
		case <-closed:
			t.Error("the life has ended before its call was over")
		default:
		}
		l.Leave()
		<-closed
		if err := l.Enter(); !errors.Is(err, ErrClosed) {
			t.Errorf("a life that is over takes a call: %v", err)
		}
	})
}
