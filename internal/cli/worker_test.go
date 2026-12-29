package cli

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	aClaim = `POST /v1/codeq/tasks/claim {"commands":["render_video"],"leaseSeconds":60,"waitSeconds":30}`
	order7 = `200 {"id":"order-7","command":"render_video","payload":"{}","status":"IN_PROGRESS","attempts":1}`
	// noTask is the answer to a claim that has waited for a task in vain.
	noTask = "30s 204"
)

// endOfATask is the request with which codeq worker start ends a task, by --ack.
var endOfATask = map[string]string{
	ackAbandon:  `POST /v1/codeq/tasks/order-7/defer {"delaySeconds":5,"reason":"codeq"}`,
	ackComplete: `POST /v1/codeq/tasks/order-7/result {"status":"COMPLETED","result":{"handledBy":"codeq","ts":"2000-01-01T00:00:00Z"}}`,
	ackNack:     `POST /v1/codeq/tasks/order-7/nack {"delaySeconds":5,"reason":"codeq"}`,
	ackNone:     "",
}

// startWorker runs codeq worker start with more arguments against a server that answers
// claims with the first texts, one after the other, and everything about a task with other.
// It returns what the command has printed, and its requests about a task.
func startWorker(t *testing.T, more, until, other string, claims ...string) (done ended, claimed, settled []string) {
	t.Helper()
	withoutSettings(t)
	claim, tasks := &node{replies: replies(t, claims...)}, &node{replies: replies(t, other)}
	server := routes{"claim": claim, "defer": tasks, "nack": tasks, "result": tasks, "heartbeat": tasks}
	synctest.Test(t, func(t *testing.T) {
		done = shell{node: server, until: until}.codeq(t, "worker start --events render_video "+more)
	})
	return done, claim.requests(), tasks.requests()
}

func TestWhatBecomesOfATaskOfTheWorker(t *testing.T) {
	for ack, request := range endOfATask {
		said, adds := "Task claimed: order-7 (render_video)", ""
		if ack == ackAbandon {
			adds = ", back in the queue in 5 s"
		}
		done, claimed, settled := startWorker(t, "--ack "+ack, said, "200 {}", order7, noTask)
		if want := "[INFO] Worker connected. Listening... (token: producer)\n[OK] " + said + adds + "\n[WARN] Stopping...\n"; done.status != 0 || done.stdout != want || done.stderr != "" {
			t.Errorf("--ack %s ended with %d and printed\n%s%swant\n%s", ack, done.status, done.stdout, done.stderr, want)
		}
		if slices.ContainsFunc(claimed, func(claim string) bool { return claim != aClaim }) {
			t.Errorf("--ack %s: the claims are %q", ack, claimed)
		}
		if got := strings.Join(settled, "\n"); got != request {
			t.Errorf("--ack %s sent %q, want %q", ack, got, request)
		}
	}
}

// A worker that the server will never give a task ends, so that whoever has started it
// sees that. It does so also when that changes while it runs.
func TestAWorkerThatIsRefusedEnds(t *testing.T) {
	const (
		expired  = `401 {"error":"unauthorized","message":"the token has expired"}`
		foreign  = `403 {"error":"event_type_not_allowed","message":"the token does not allow render_video"}`
		noScope  = `403 {"error":"forbidden","message":"the token lacks the scope codeq:claim"}`
		noEvents = `403 {"error":"forbidden","message":"the token has no eventTypes"}`

		another = "Ask whoever issues the token for one that allows this. codeq auth whoami --worker shows what the token has.\n"
	)
	for name, tc := range map[string]struct {
		claims []string
		says   string
	}{
		"the token is refused": {[]string{expired}, "[ERROR] the server refused the claim: unauthorized: the token has expired (HTTP 401, request r-1)\n" +
			"Run codeq auth login for a new token, or name another one with --worker-token or CODEQ_WORKER_TOKEN.\n"},
		"the token ends":             {[]string{order7, noTask, expired}, "claim: unauthorized: the token has expired (HTTP 401, request r-1)\n"},
		"the events are not allowed": {[]string{foreign}, "claim: event_type_not_allowed: the token does not allow render_video (HTTP 403, request r-1)\n"},
		"the scope is missing":       {[]string{noScope}, "the scope codeq:claim (HTTP 403, request r-1)\n" + another},
		"no event is allowed":        {[]string{noEvents}, "forbidden: the token has no eventTypes (HTTP 403, request r-1)\n" + another},
	} {
		done, _, _ := startWorker(t, "", "", "200 {}", tc.claims...)
		if done.status != 1 || !strings.Contains(done.stderr, tc.says) {
			t.Errorf("%s: the command ended with %d and said\n%s%swant\n%s", name, done.status, done.stdout, done.stderr, tc.says)
		}
	}
}

// An outage ends, and the worker is there then. Until then it says from time to time why it
// has nothing to do.
func TestAWorkerSurvivesAnOutage(t *testing.T) {
	for reply, says := range map[string]string{
		"503 " + noLeader: `[WARN] claim denied (503): {"error":"leader_unavailable","message":"group 1 has no leader now"}`,
		"nobody":          `[WARN] claim error: Post "http://localhost:8080/v1/codeq/tasks/claim": dial tcp: connection refused`,
		"307 https://codeq.example.com/v1/codeq/tasks/claim": `[WARN] claim denied (307): Set --base-url or CODEQ_BASE_URL to https://codeq.example.com.`,
	} {
		done, _, _ := startWorker(t, "--ack complete", "Task claimed", "200 {}", append(slices.Repeat([]string{reply}, 12), order7, noTask)...)
		if n := strings.Count(done.stdout, says+"\n"); done.status != 0 || n < 2 || n > 11 {
			t.Errorf("after %s the command ended with %d, and said %d times why\n%s%s", reply, done.status, n, done.stdout, done.stderr)
		}
	}
}

func TestAWorkerSaysWhatItCouldNotDoWithATask(t *testing.T) {
	for answer, says := range map[string]string{
		`403 {"error":"forbidden","message":"the token lacks the scope codeq:nack"}`: "forbidden: the token lacks the scope codeq:nack. Another --ack does without that scope",
		"403 <html>Forbidden</html>": "--base-url: http://localhost:8080 answered 403 Forbidden without an error of codeQ; is that another server?",
	} {
		done, _, _ := startWorker(t, "", "has failed", answer, order7, noTask)
		if done.status != 0 || !strings.Contains(done.stdout, "[WARN] Task order-7: --ack abandon has failed: "+says+"\n") {
			t.Errorf("after %s the command ended with %d and printed\n%s%s", answer, done.status, done.stdout, done.stderr)
		}
	}
}

// The first two claims wait in vain here, and the third one gets the task. Three workers
// send them at once, so the task is there at once. One worker after the other would wait a
// minute for it.
func TestTheFlagsOfTheWorker(t *testing.T) {
	const claim = `POST /v1/codeq/tasks/claim {"commands":["a","b"],"leaseSeconds":120,"waitSeconds":30}`
	withoutSettings(t)
	claims, tasks := &node{replies: replies(t, noTask, noTask, order7, noTask)}, &node{replies: replies(t, "200 {}")}
	var (
		done ended
		took time.Duration
	)
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		done = shell{node: routes{"claim": claims, "nack": tasks}, until: "Task claimed"}.codeq(t,
			"worker start --events ' a,,b ' --concurrency 3 --lease-seconds 120 --ack nack --nack-delay 60 --wait-seconds 5 --worker-token of-a-worker")
		took = time.Since(began)
	})
	claimed, settled := claims.requests(), tasks.requests()
	if done.status != 0 || !strings.Contains(done.stdout, "(token: worker)") || len(claimed) < 3 || claimed[0] != claim || took >= 30*time.Second {
		t.Errorf("the command ended with %d after %s, sent %q and printed\n%s", done.status, took, claimed, done.stdout)
	}
	if want := `POST /v1/codeq/tasks/order-7/nack {"delaySeconds":60,"reason":"codeq"}`; !slices.Equal(settled, []string{want}) {
		t.Errorf("the command sent %q, want %q", settled, want)
	}
	if want := "[WARN] --wait-seconds is ignored: the worker waits up to 30 seconds for a task\n"; done.stderr != want {
		t.Errorf("the command said %q, want %q", done.stderr, want)
	}
}

// A worker that is told to stop does not wait for the claim that is under way.
func TestAWorkerStopsAtOnce(t *testing.T) {
	withoutSettings(t)
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		server := &node{replies: replies(t, noTask)}
		done := shell{node: server, until: "Listening"}.codeq(t, "worker start --events render_video")
		if took := time.Since(began); done.status != 0 || took > time.Second {
			t.Errorf("the command ended with %d after %v:\n%s", done.status, took, done.stdout)
		}
	})
}
