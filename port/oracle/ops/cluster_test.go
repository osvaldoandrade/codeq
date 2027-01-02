package ops

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/testutil/onenode"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// realCluster has the nodes of a world as real ones, each with a store and a Raft group.
type realCluster struct {
	t     *testing.T
	nodes map[string]*clusterMember
	// tokens is what every node finds in every token, and provider the name of it.
	tokens   scripted
	provider string
	// real has the text of the nodes for each one of the world, and told the other way round.
	real, told *strings.Replacer
	// fence is the last change of the members of the group.
	fence int
}

// clusterMember is a node behind an address that is there before it.
type clusterMember struct {
	*onenode.Server

	front   *httptest.Server
	handler atomic.Pointer[http.Handler]
}

// clusters counts the clusters of this process. Each one has an auth provider of its own.
var clusters atomic.Int64

// retryAtOnce makes a node that could not write its record of the cluster try again soon.
var retryAtOnce = sync.OnceFunc(func() { recordRetry = 20 * time.Millisecond })

// startCluster starts the nodes of the world of a node, and waits until they know each other.
func startCluster(t *testing.T, node string, change ...func(*config.Config)) *realCluster {
	t.Helper()
	retryAtOnce()
	c := &realCluster{t: t, nodes: map[string]*clusterMember{}, provider: fmt.Sprint("port-cluster-", clusters.Add(1))}
	auth.RegisterProvider(c.provider, func(json.RawMessage) (auth.Validator, error) { return &c.tokens, nil })
	there := []string{nodeVotes, nodeWaits, nodeLeads} // the one that forms the cluster comes last
	if node == nodeAlone {
		there = there[2:]
	}
	// A port for the group of everybody that a question names, and one for the HTTP API of those
	// that do not answer.
	const named = 9
	free, err := ports.Free(2 * named)
	if err != nil {
		t.Fatal(err)
	}
	raftAt, httpAt := map[string]string{}, map[string]string{}
	for i := range named {
		id := fmt.Sprintf("n%d", i+1)
		raftAt[id], httpAt[id] = fmt.Sprintf("127.0.0.1:%d", free[i]), fmt.Sprintf("http://127.0.0.1:%d", free[named+i])
	}
	for _, id := range there {
		n := &clusterMember{}
		n.front = httptest.NewServer(http.HandlerFunc(n.serve))
		t.Cleanup(n.front.Close)
		c.nodes[id], httpAt[id] = n, n.front.URL
	}
	var texts []string
	for id := range raftAt {
		texts = append(texts, httpAddr(id), httpAt[id], raftAddr(id), raftAt[id])
	}
	for _, id := range there {
		c.start(id, raftAt, httpAt, change)
	}
	leader := c.nodes[nodeLeads]
	wait.Until(t, time.Minute, "the cluster to have its ID", func() bool {
		for id, n := range c.nodes {
			if id != nodeWaits && !n.App.ClusterReport().Formed {
				return false
			}
		}
		return true
	})
	if !leader.App.RaftGroups[0].IsLeader() {
		c.operates(nodeVotes, "/transfer", `{"to":"n1"}`)
	}
	wait.Until(t, time.Minute, "the leader to have asked every member", func() bool {
		_, answer := c.send(nodeLeads, http.MethodGet, "/v1/codeq/admin/cluster/node", operatorClaims, "")
		return strings.Count(answer, `"lastLog"`) == strings.Count(answer, `"voter"`)
	})
	id := leader.App.ClusterReport().ClusterID
	c.real = strings.NewReplacer(append(texts, strconv.Quote(theCluster), strconv.Quote(id))...)
	texts = append(texts, theCluster, id)
	for i := 0; i < len(texts); i += 2 {
		texts[i], texts[i+1] = texts[i+1], texts[i]
	}
	c.told = strings.NewReplacer(texts...)
	return c
}

func (n *clusterMember) serve(w http.ResponseWriter, r *http.Request) {
	if handler := n.handler.Load(); handler != nil {
		(*handler).ServeHTTP(w, r)
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

// start starts one node. The first two are the members that the cluster begins with.
func (c *realCluster) start(id string, raftAt, httpAt map[string]string, change []func(*config.Config)) {
	c.t.Helper()
	n := c.nodes[id]
	n.Server = onenode.New(c.t, append([]func(*config.Config){func(cfg *config.Config) {
		configure(cfg)
		cfg.ProducerAuthProvider, cfg.WorkerAuthProvider = c.provider, c.provider
		cfg.Raft = config.RaftConfig{
			Enabled: true, SelfID: id, BindAddr: raftAt[id], Peers: map[string]string{id: raftAt[id]}, MuxEnabled: true,
			CommitMS: 10, ApplyTimeoutSeconds: 3, HeartbeatMS: 1000, ElectionMS: 1000, LeaderLeaseMS: 1000,
		}
		if id == nodeWaits {
			cfg.Raft.Join = []string{httpAt[nodeLeads]}
			return
		}
		cfg.Raft.Bootstrap, cfg.Raft.PeerHTTPAddrs = id == nodeLeads, map[string]string{}
		for other := range c.nodes {
			if other != nodeWaits {
				cfg.Raft.Peers[other], cfg.Raft.PeerHTTPAddrs[other] = raftAt[other], httpAt[other]
			}
		}
	}}, change...)...)
	api := http.Handler(n.App.Engine)
	n.handler.Store(&api)
}

// operatorClaims are those of the token that every other request of this test has.
const operatorClaims = `{"sub":"ops","tid":"acme","scope":"codeq:operator"}`

func (c *realCluster) send(node, method, path, claims, body string) (status int, answer string) {
	c.t.Helper()
	if node == nodeAlone {
		node = nodeLeads
	}
	c.tokens.now = says{Args{[]byte(claims)}.claims(0), nil, new(string)}
	recorder := httptest.NewRecorder()
	c.nodes[node].App.Engine.ServeHTTP(recorder, newRequest(method, path, http.Header{"Authorization": {"Bearer t"}}, []byte(body)))
	return recorder.Code, recorder.Body.String()
}

// operates sends a request of an operator that has to succeed.
func (c *realCluster) operates(node, path, body string) (answer string) {
	c.t.Helper()
	status, answer := c.send(node, http.MethodPost, "/v1/codeq/admin/cluster"+path, operatorClaims, body)
	if status != http.StatusOK {
		c.t.Fatalf("POST %s on %s: %d %s", path, node, status, answer)
	}
	return answer
}

// last is the last record of the trail, as the node that leads has it.
func (c *realCluster) last() audit.Record {
	c.t.Helper()
	for _, n := range c.nodes {
		if !n.App.RaftGroups[0].IsLeader() {
			continue
		}
		page, err := n.App.Audit.List(c.t.Context(), audit.Query{AllTenants: true, Limit: 1})
		if err != nil {
			c.t.Fatal(err)
		}
		if len(page.Records) > 0 {
			record := page.Records[0]
			if at, named := record.Detail[audit.DetailRaftAddr].(string); named {
				record.Detail[audit.DetailRaftAddr] = c.told.Replace(at)
			}
			return record
		}
	}
	return audit.Record{}
}

var (
	// progress are the numbers of a group, which depend on what it has done before.
	progress = regexp.MustCompile(`"(term|lastIndex|appliedIndex|fence|lastLog|lastContactMs)":\d+`)
	// fences are the two numbers of a change that comes too late.
	fences = regexp.MustCompile(`since (\d+) \(latest is (\d+)\)`)
	// network is what the machine says about an address at which nobody listens.
	network = regexp.MustCompile(`ask for its version: (?:[^"\\]|\\.)*`)
)

// answer sends the request of a vector to its node. What the world calls by another name, the
// node gets and says in its own words.
func (c *realCluster) answer(v vector) (status int, answer string) {
	c.t.Helper()
	body := string(v.In[4])
	if strings.Contains(body, `"after"`) {
		var group struct {
			Fence int `json:"fence"`
		}
		if err := json.Unmarshal([]byte(c.operates(nodeLeads, "/node/groups/0", c.real.Replace(`{"action":"fence","clusterId":"c1"}`))), &group); err != nil {
			c.t.Fatal(err)
		}
		c.fence = group.Fence
		body = strings.NewReplacer(`"after":5`, `"after":`+strconv.Itoa(c.fence), `"after":4`, `"after":`+strconv.Itoa(c.fence-1)).Replace(body)
	}
	status, answer = c.send(string(v.In[0]), string(v.In[1]), string(v.In[2]), string(v.In[3]), c.real.Replace(body))
	answer = fences.ReplaceAllStringFunc(c.told.Replace(answer), func(said string) string {
		var since, latest int
		_, _ = fmt.Sscanf(said, "since %d (latest is %d)", &since, &latest)
		return fmt.Sprintf("since %d (latest is %d)", since-c.fence+theFence, latest-c.fence+theFence)
	})
	return status, answer
}

// state is the part of every node in the group, which a request can change.
func (c *realCluster) state() string {
	c.t.Helper()
	var all strings.Builder
	for _, id := range slices.Sorted(maps.Keys(c.nodes)) {
		_, answer := c.send(id, http.MethodGet, "/v1/codeq/admin/cluster/node", operatorClaims, "")
		all.WriteString(plain(answer))
	}
	return all.String()
}

func plain(answer string) string {
	return network.ReplaceAllString(progress.ReplaceAllString(answer, `"$1":"*"`), "ask for its version: *")
}

// TestARealClusterAnswersTheSame sends the requests of the vectors to nodes with Raft. A
// request that changes the cluster is the last one that it gets.
func TestARealClusterAnswersTheSame(t *testing.T) {
	compareClusters(t, slices.DeleteFunc(stored(t)["cluster"], func(v vector) bool { return v.Op != "http.cluster" }))
}

// compareClusters sends the requests to clusters, several at a time. Each one is in the same order
// as before, so its clusters have had the same requests.
func compareClusters(t *testing.T, all []vector) {
	t.Helper()
	const atOnce = 4
	worlds := map[string][]vector{}
	for i, v := range all {
		world := nodeLeads
		if string(v.In[0]) == nodeAlone {
			world = nodeAlone
		}
		name := fmt.Sprintf("%s-%d", world, i%atOnce)
		worlds[name] = append(worlds[name], v)
	}
	t.Run("clusters", func(t *testing.T) {
		for name, questions := range worlds {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				world, _, _ := strings.Cut(name, "-")
				for len(questions) > 0 && !t.Failed() {
					t.Run("cluster", func(t *testing.T) {
						c := startCluster(t, world)
						for changed := false; len(questions) > 0 && !changed; questions = questions[1:] {
							changed = c.sameAnswer(questions[0])
						}
					})
				}
			})
		}
	})
}

// sameAnswer compares one answer, and returns whether the cluster is another one now.
func (c *realCluster) sameAnswer(v vector) (changed bool) {
	c.t.Helper()
	before, was := c.last(), c.state()
	status, answer := c.answer(v)
	if got, want := fmt.Sprint(status, " ", plain(answer)), v.status()+" "+plain(string(v.Out[1])); got != want {
		c.t.Errorf("%.400q\n  node   %s\n  vector %s", v.In, got, want)
	}
	var left []audit.Record
	if last := c.last(); last.ID != before.ID {
		left = append(left, last)
	}
	sameRecords(c.t, v, v.Out[len(v.Out)-1], left)
	// The records of the members show nowhere, so a change that is none of the group counts too.
	return c.state() != was || strings.Contains(answer, `"changed":true`) && !strings.HasSuffix(string(v.In[2]), "/node/transferred")
}
