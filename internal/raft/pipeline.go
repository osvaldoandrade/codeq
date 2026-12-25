package raft

import (
	"sync"

	hraft "github.com/hashicorp/raft"
)

// pipelineTransport is a transport with pipelines that cannot hold up a
// leader. The one inside is the transport of hashicorp/raft or a wrapper around
// it. It has to be a whole networkTransport, and closing one of its pipelines
// has to end a request that waits in it, as it does in hashicorp/raft. This one
// is such a transport too, so another wrapper can go around it as well.
type pipelineTransport struct{ networkTransport }

var _ networkTransport = pipelineTransport{}

// AppendEntriesPipeline opens a pipeline to a follower.
func (t pipelineTransport) AppendEntriesPipeline(id hraft.ServerID, target hraft.ServerAddress) (hraft.AppendPipeline, error) {
	p, err := t.networkTransport.AppendEntriesPipeline(id, target)
	if err != nil {
		return nil, err
	}
	return newPipeline(p), nil
}

// pipeline closes itself after the last answer Raft reads from it.
//
// Raft sends entries to a follower in one goroutine and reads the answers in
// another, which returns when the follower refuses entries, knows a newer term
// or does not answer in time. The sender notices that only between two
// requests. A request waits until there is room in the pipeline, which nobody
// makes any more, or until the pipeline is closed, which is up to the sender
// itself: it waits for ever. The follower then gets heartbeats but no entries
// for the rest of the term, and the leader cannot shut down.
//
// When the pipeline is closed the request fails, and Raft goes on as after any
// other failure: it sends without a pipeline until the follower has caught up,
// and then opens a new one. This type and pipelineTransport can go once the
// library does the same (issue 612 of hashicorp/raft).
type pipeline struct {
	hraft.AppendPipeline
	answers chan hraft.AppendFuture
	closed  chan struct{}
	close   func() error
}

func newPipeline(inner hraft.AppendPipeline) *pipeline {
	p := &pipeline{AppendPipeline: inner, answers: make(chan hraft.AppendFuture), closed: make(chan struct{})}
	p.close = sync.OnceValue(func() error {
		close(p.closed)
		return inner.Close()
	})
	// goroutine: ends when the pipeline is closed, by Raft or by itself.
	go p.passOn()
	return p
}

// Consumer returns the channel Raft reads the answers from.
func (p *pipeline) Consumer() <-chan hraft.AppendFuture { return p.answers }

// Close ends the pipeline, and with it a request that waits for room. Later
// calls do nothing.
func (p *pipeline) Close() error { return p.close() }

// passOn hands the answers to Raft. It closes the pipeline after the last one,
// not before: Raft could otherwise miss that the follower knows a newer term.
func (p *pipeline) passOn() {
	for {
		select {
		case answer := <-p.AppendPipeline.Consumer():
			last := isLast(answer)
			select {
			case p.answers <- answer:
			case <-p.closed:
				return
			}
			if last {
				_ = p.Close() // the transport reports no error here
				return
			}
		case <-p.closed:
			return
		}
	}
}

// isLast reports whether Raft stops reading at this answer. The response to a
// request that timed out is empty, and so it is no success either.
func isLast(answer hraft.AppendFuture) bool {
	resp := answer.Response()
	return !resp.Success || resp.Term > answer.Request().Term
}
