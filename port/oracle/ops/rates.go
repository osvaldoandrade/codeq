//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"net/url"
	"time"

	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
)

var rateOps = []Op{
	{
		Name: "rate.bucket", In: "rate burst calls", Out: "answers...",
		From: "internal/ratelimit.TokenBucket; calls are [what, nanoseconds after the start, rate, burst] with what one of take, wait, return, full and configure; a wait that no time.Duration holds, as with a rate of 0, is another one on each architecture",
		Do:   bucketCalls,
	},
}

// bucketCall is something that happens to a token bucket.
type bucketCall struct {
	What  string  `json:"what"`
	After int64   `json:"after"`
	Rate  float64 `json:"rate,omitempty"`
	Burst float64 `json:"burst,omitempty"`
}

func bucketCalls(in Args) Answer {
	start := time.Unix(1_700_000_000, 0).UTC()
	bucket := ratelimit.NewTokenBucket(in.Float(0), in.Float(1), start)
	var answers []any
	for _, call := range decoded[[]bucketCall](in, 2) {
		now := start.Add(time.Duration(call.After))
		switch call.What {
		case "take":
			answers = append(answers, bucket.Take(now))
		case "wait":
			answers = append(answers, bucket.Wait(now))
		case "full":
			answers = append(answers, bucket.Full(now))
		case "return":
			bucket.Return(now)
		case "configure":
			bucket.Configure(call.Rate, call.Burst, now)
		default:
			panic(badQuestion("no call " + call.What))
		}
	}
	return ok(answers...)
}

var forwardOps = []Op{
	{
		Name: "forward.target", In: "self peer hint uri", Out: "allowed url", From: "internal/leaderforward.Forwarder.allowedTarget, internal/leaderforward.targetURL",
		Do: forwardTarget,
	},
	{
		Name: "forward.peer", In: "url", Out: "valid", From: "internal/leaderforward.validPeerURL",
		Do: func(in Args) Answer { return ok(validPeerURL(in.Text(0))) },
	},
	{
		Name: "forward.claim_wait", In: "body", Out: "seconds", From: "internal/leaderforward.claimWaitSeconds",
		Do: func(in Args) Answer { return ok(claimWaitSeconds(in.Bytes(0))) },
	},
	{
		Name: "forward.with_field", In: "body name value", Out: "body", From: "internal/leaderforward.withField",
		Do: func(in Args) Answer { return ok(withField(in.Bytes(0), in.Text(1), in.Text(2))) },
	},
}

func forwardTarget(in Args) Answer {
	peers := func() map[string]string { return map[string]string{"self": in.Text(0), "peer": in.Text(1)} }
	forwarder := leaderforward.New(leaderforward.Config{Peers: peers, SelfID: "self"})
	if !allowedTarget(forwarder, in.Text(2)) {
		return ok(false, "")
	}
	original := number(in, 3, url.ParseRequestURI)
	return ok(true, targetURL(in.Text(2), original))
}
