package differential

import (
	"errors"
	"maps"
	"sync"
	"testing"
	"time"
)

// A server walks over its store every thirty seconds, and forgets idempotency keys whose task
// is gone and tasks that nobody keeps any longer. No two servers do so at the same moment. So
// a pair is used for generationTime, and a run that is not over after walkTime does not count.
const (
	generationTime = 20 * time.Second
	walkTime       = 29 * time.Second
)

// Pair is the two servers, and what they have in common.
type Pair struct {
	tb       testing.TB
	profile  *Profile
	servers  [2]*server
	issuer   *issuer
	receiver *receiver
	born     time.Time

	// ran has a line for each run.
	ran []string

	// spoiled says that something of a run may still go on, such as a schedule that a
	// shortened sequence does not end. It would change the stores during the next run.
	spoiled bool

	// before is what the stores had after the last run, and nil when nobody knows.
	before [2]dump
}

// newPair starts both servers with the settings of a profile, and the server under test with
// more of them. Both get the same requests in the same order from then on, except for a run
// that was cut short, which both forget.
func newPair(tb testing.TB, profile *Profile, wrong map[string]string) *Pair {
	tb.Helper()
	paths := binaries(tb)
	if wrong != nil {
		paths[candidate] = paths[judge] // the settings are all that is different
	}
	p := &Pair{tb: tb, profile: profile, issuer: newIssuer(tb), receiver: newReceiver(tb), born: time.Now()}
	for _, s := range sides {
		env := maps.Clone(profile.env)
		maps.Copy(env, map[string]string{
			"PRODUCER_AUTH_PROVIDER": "jwks", "PRODUCER_AUTH_CONFIG": p.issuer.provider(producerAudience),
			"WORKER_AUTH_PROVIDER": "jwks", "WORKER_AUTH_CONFIG": p.issuer.provider(workerAudience),
			"WEBHOOK_HMAC_SECRET": secrets[s],
		})
		if s == candidate {
			maps.Copy(env, wrong)
		}
		p.servers[s] = newServer(tb, s, paths[s], profile.durable, env)
	}
	tb.Cleanup(p.Close)
	failures := p.start()
	if err := errors.Join(failures[:]...); err != nil {
		tb.Fatal(err)
	}
	return p
}

// Worn reports whether it is time for a new pair: this one is old or spoiled, or a server of
// it has ended.
func (p *Pair) Worn() bool {
	return p.spoiled || time.Since(p.born) > generationTime || p.servers[judge].down() || p.servers[candidate].down()
}

// walks reports whether the servers may have walked over their stores during a run in which
// nothing should happen by itself.
func (p *Pair) walks() bool { return p.profile.slack == 0 && time.Since(p.born) > walkTime }

// Close ends both servers and removes their data. A second Close does nothing.
func (p *Pair) Close() {
	failures := p.stop()
	for _, s := range sides {
		failures[s] = errors.Join(failures[s], p.servers[s].remove())
	}
	if err := errors.Join(failures[:]...); err != nil {
		p.tb.Error(err)
	}
}

func (p *Pair) stop() (failures [2]error) {
	p.both(func(s side) { failures[s] = p.servers[s].stop() })
	return failures
}

// restart ends both servers and starts them again with their data.
func (p *Pair) restart() (failures [2]error) {
	if failures = p.stop(); failures != [2]error{} {
		return failures
	}
	return p.start()
}

func (p *Pair) start() (failures [2]error) {
	p.both(func(s side) {
		if failures[s] = p.servers[s].launch(); failures[s] == nil {
			failures[s] = p.servers[s].ready()
		}
	})
	return failures
}

// both does something to both servers at the same time.
func (p *Pair) both(do func(s side)) {
	var others sync.WaitGroup
	others.Go(func() { do(candidate) })
	do(judge)
	others.Wait()
}

// dumps takes a backup of both servers.
func (p *Pair) dumps() (now [2]dump, err error) {
	token, err := p.issuer.token(operator, "", time.Now())
	if err != nil {
		return now, err
	}
	var failures [2]error
	p.both(func(s side) { now[s], failures[s] = p.servers[s].dump(token) })
	return now, errors.Join(failures[:]...)
}
