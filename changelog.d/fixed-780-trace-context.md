- A trace no longer ends at the queue. A task keeps the W3C trace context of the
  request that created it, in `traceParent` and `traceState`, which existed and
  were never filled. It comes from the headers `traceparent` and `tracestate`, or
  from the new fields `traceParent` and `traceState` of a create, which win. The
  producer stream ignored its `trace_parent` and `trace_state` and now uses them.
  A value that is not valid is ignored. Workers get the context with the claimed
  task, over HTTP and in the new fields `trace_parent` and `trace_state` of the
  worker stream's `Task`. This works with `tracingEnabled` off too
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- The Go worker client runs each call of a handler in a span,
  `codeq.task.handle`, that continues the trace of the task. A program that has
  set a tracer provider with `otel.SetTracerProvider` sees one more span per task
  after the upgrade, and the spans its handlers start join the trace of the
  producer and follow its sampling decision. In any other program nothing is
  recorded
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- The result callback carries the trace its task was created in, whether a
  result, a batch of results, a nack or an expired lease ended the task. Until
  now it carried at most the trace of the request that ended it
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- A Raft follower passes the trace context of a request on to the leader. It
  dropped the headers
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
