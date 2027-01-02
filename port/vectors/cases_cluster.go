//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// voters returns a group of the voters with these IDs, which the first of them leads. An ID
// with a question mark does not answer, with a minus it lags, and with a tilde it is
// no voter.
func voters(ids ...string) membership.Group {
	group := membership.Group{Number: 1, Leader: "a", Address: "a:7000", Term: 5, LastIndex: 100, AppliedIndex: 100, Fence: 90}
	for _, id := range ids {
		name := strings.TrimRight(id, "?-~")
		server := membership.Server{ID: name, RaftAddr: name + ":7000", Voter: !strings.Contains(id, "~"), Answers: !strings.Contains(id, "?"), LastLog: 100}
		if strings.Contains(id, "-") {
			server.LastLog = 50
		}
		group.Servers = append(group.Servers, server)
	}
	return group
}

func someGroups() []membership.Group {
	unfenced := voters("a", "b", "c")
	unfenced.Fence = 0
	return []membership.Group{{}, voters("a"), voters("a", "b"), voters("a", "b", "c"), voters("a", "b?", "c"), voters("a", "b-", "c"), voters("a", "b", "c~"), voters("a", "b", "c", "d~-"), voters("a", "b?", "c?"), voters("a", "b", "c", "d", "e"), voters("b", "c", "d"), unfenced}
}

func memberCases() []question {
	questions := each("cluster.state", "", "{}", "null", "[]", `{"clusterId":"c1"}`, `{"clusterId":""}`, `{"clusterId":"<c>","more":1}`, `{"clusterId":5}`, `{"ClusterID":"c1"}`, `{"clusterId":"c1"}x`, "\xff")
	addresses := []string{"", "a", "a:7000", ":7000", "a:", "a:0", "a:65535", "a:65536", "a:x", "0.0.0.0:7000", "[::]:7000", "[::1]:7000", "::1:7000", "127.0.0.1:7000", "localhost:7000", "a b:7000", "a:7000:7001", "a.example:07000", "http://a:7000", "A.Example:7000", "a:+7000", "é:7000", "a:http"}
	questions = append(questions, each("cluster.dialable", addresses...)...)
	questions = append(questions, each("raft.advertise", addresses...)...)
	for _, address := range addresses {
		questions = append(questions, ask("cluster.valid_member", membership.Member{ID: "a", RaftAddr: address, HTTPAddr: "http://a:8080"}))
	}
	for _, url := range append(webhooks()[:24], "http://a:8080", "http://a:8080/", "http://a:8080/p/", "http://a:8080?x", "http://a:8080#x") {
		questions = append(questions, ask("cluster.valid_member", membership.Member{ID: "a", RaftAddr: "a:7000", HTTPAddr: url}))
	}
	for _, id := range []string{"", " ", "a b", "A", "é", "a/b", "a,b", "a=b", "node-1", repeated(128), repeated(129), repeated(256), repeated(257)} {
		questions = append(questions, ask("cluster.valid_member", membership.Member{ID: id, RaftAddr: "a:7000", HTTPAddr: "http://a:8080"}))
	}
	questions = append(questions, each("cluster.member", "", "{}", "null", `{"id":"a","raftAddr":"a:7000","httpAddr":"http://a:8080"}`, `{"id":"a"}`, `{"id":"","raftAddr":"a:7000"}`, `{"id":"<a>","raftAddr":"a:7000","httpAddr":"http://a?b&c","x":1}`, `{"id":5}`, "x")...)
	questions = append(questions, each("cluster.quorum", 0, 1, 2, 3, 4, 5, 6, 7)...)
	for _, size := range []int{0, 1, 3} {
		for i := range 4 {
			questions = append(questions, ask("cluster.standing", size, i&1 != 0, i&2 != 0))
		}
	}
	for _, standings := range []string{`[]`, `["voter"]`, `["voter","voter"]`, `["voter","non-voter"]`, `["voter","removed"]`, `["not-added"]`, `["not-added","voter"]`, `["removed","non-voter"]`, `["not-contacted"]`, `["not-contacted","voter"]`, `["non-voter"]`} {
		questions = append(questions, ask("cluster.serves", standings, false), ask("cluster.serves", standings, true))
	}
	member := membership.Member{ID: "a", RaftAddr: "a:7000", HTTPAddr: "http://a:8080"}
	for _, set := range []string{"", "http://a:8080", "http://a:8080/", "http://A:8080", "http://a:8081", "https://a:8080", " http://a:8080"} {
		questions = append(questions, ask("cluster.setting", member, "n1", set))
	}
	return concat(questions, groupCases(), nodeCases(), recoveryCases(), memberRequests())
}

func groupCases() []question {
	var questions []question
	for _, group := range someGroups() {
		for _, id := range []string{"a", "b", "d"} {
			questions = append(questions, ask("cluster.check", "removal", group, id, "", true), ask("cluster.next", "demote", group, id, "", false, "c"), ask("cluster.next", "remove", group, id, "", false, ""))
			questions = append(questions, ask("cluster.check", "join", group, id, id+":7000", false), ask("cluster.check", "promotion", group, id, "", false), ask("cluster.check", "target", group, id, "", false),
				ask("cluster.next", "learn", group, id, id+":7000", false, ""), ask("cluster.next", "promote", group, id, "", false, ""), ask("cluster.next", "transfer", group, id, "", false, ""))
		}
		questions = append(questions, ask("cluster.next", "learn", group, "b", "elsewhere:7000", false, ""), ask("cluster.check", "join", group, "x", "b:7000", false))
		for _, fence := range []membership.Step{{Action: membership.Fence}, {Action: membership.Fence, ID: "b", For: membership.Promote}, {Action: membership.Fence, ID: "b", For: membership.Remove}, {Action: membership.Fence, ID: "a", For: membership.Demote}} {
			questions = append(questions, ask("cluster.settled", group, fence))
		}
	}
	for _, step := range []string{`{}`, `{"action":"fence","clusterId":"c1"}`, `{"action":"learn","id":"b","raftAddr":"b:7000"}`, `{"action":"learn","id":"b","raftAddr":"b"}`, `{"action":"learn","raftAddr":"b:7000"}`, `{"action":"promote","id":"b"}`, `{"action":"promote"}`, `{"action":"demote","id":"b"}`, `{"action":"remove","id":"b","after":7}`, `{"action":"transfer","id":""}`, `{"action":"x","id":"b"}`, `{"action":"fence","for":"x"}`, `{"action":"Fence"}`} {
		questions = append(questions, ask("cluster.step", step))
	}
	return questions
}

func nodeCases() []question {
	second := voters("b", "a", "c-")
	second.Number, second.Leader = 2, "b"
	third := voters("a", "b?", "c")
	third.Number = 3
	lists := [][]membership.Group{{}, {voters("a")}, {voters("a", "b", "c")}, {voters("a", "b", "c"), second}, {voters("a", "b", "c"), second, third}, {voters("a", "b?", "c?")}, {voters("a", "b~", "c")}}
	behind := voters("a", "b", "c")
	behind.Leader, behind.Address, behind.AppliedIndex, behind.LastIndex = "a", "b:7000", 80, 95
	other := behind
	other.Term, other.Address = 4, "x:7000"
	joined := membership.Node{ID: "b", Joining: true, Groups: []membership.Group{{Number: 1, Address: "b:7000", Servers: []membership.Server{}}}}
	member := membership.Member{ID: "b", RaftAddr: "b:7000", HTTPAddr: "http://b:8080"}
	var questions []question
	for _, groups := range lists {
		own := membership.Node{ID: "a", Cluster: "c1", Began: 3, Groups: groups}
		questions = append(questions, ask("cluster.successor", groups, "a"), ask("cluster.successor", groups, "b"), ask("cluster.heirs", own))
		records := map[string]membership.Member{"b": member, "gone": {ID: "gone", RaftAddr: "gone:7000"}}
		reports := map[string]membership.Report{"b": {Node: membership.Node{ID: "b", Groups: []membership.Group{behind}}}, "c": {Problem: "no <answer>"}}
		questions = append(questions, ask("cluster.overview", own, reports, records), ask("cluster.welcome", own, joined))
		for _, node := range []membership.Node{joined, own, {ID: "b"}, {ID: "b", Cluster: "c2", Groups: joined.Groups}, {ID: "b", Groups: []membership.Group{behind}}, {ID: "x", Joining: true, Groups: joined.Groups}} {
			questions = append(questions, ask("cluster.newcomer", member, own, node, 3, clusterid.Report{DataFormat: 3, NodeID: node.ID}))
		}
	}
	ours := membership.Node{ID: "a", Cluster: "c1", Groups: lists[2]}
	for _, report := range []string{`{}`, `{"dataFormatVersion":2}`, `{"dataFormatVersion":3}`, `{"dataFormatVersion":3,"formed":true,"clusterId":"c2","nodeId":"b"}`, `{"dataFormatVersion":3,"clusterId":"c1","nodeId":"x"}`, `{"dataFormatVersion":4,"nodeId":"b","empty":false}`} {
		questions = append(questions, ask("cluster.newcomer", member, ours, joined, 3, report))
	}
	for _, entry := range []int{0, 80, 95, 100} {
		for _, node := range []membership.Group{behind, other, voters("a", "b", "c")} {
			questions = append(questions, ask("cluster.caught_up", voters("a", "b", "c"), node, entry))
		}
	}
	return questions
}

func recoveryCases() []question {
	yes, no := true, false
	formed := clusterid.Report{DataFormat: 3, Formed: true, ClusterID: "c1", NodeID: "b", Empty: &no}
	empty := clusterid.Report{DataFormat: 3, NodeID: "b", Empty: &yes}
	holding := clusterid.Report{DataFormat: 3, NodeID: "c", Empty: &no}
	var questions []question
	for _, answers := range []map[string]clusterid.Report{nil, {"b": empty}, {"b": formed}, {"b": holding}, {"b": empty, "c": empty}, {"b": formed, "c": holding}, {"b": {DataFormat: 2}, "c": empty}, {"b": {}}} {
		for _, others := range [][]string{nil, {"b"}, {"c", "b"}} {
			questions = append(questions, ask("cluster.first_start", true, others, answers), ask("cluster.first_start", false, others, answers))
		}
	}
	for _, captured := range []uint64{0, 5, 1 << 51, 1 << 60} {
		questions = append(questions, ask("cluster.begin", noon, captured), ask("cluster.begin", time.Unix(-5, 0).UTC(), captured))
	}
	stalled := func(silent time.Duration, group membership.Group) membership.Stalled {
		return membership.Stalled{Silent: silent, Last: membership.Entry{Index: group.LastIndex, Term: group.Term}, Servers: group.Servers}
	}
	lists := [][]membership.Stalled{{}, {stalled(0, voters("a", "b", "c"))}, {stalled(time.Hour, voters("a", "b?", "c?"))}, {stalled(time.Hour, voters("a", "b?", "c?")), stalled(0, voters("a", "b?", "c?"))}, {stalled(time.Hour, voters("b", "c"))}, {stalled(time.Hour, voters("a"))}}
	recoveries := []membership.Recovery{{}, {Lost: []string{"b"}, At: noon}, {Lost: []string{"b", "c"}, Ends: []membership.Entry{{Index: 100, Term: 5}}, At: noon.Add(-time.Minute)}, {Lost: []string{"b"}, At: noon.Add(-24 * time.Hour)}}
	for _, groups := range lists {
		questions = append(questions, ask("cluster.lost_quorum", groups))
		if len(groups) == 0 {
			continue // a node has one shard at least
		}
		for _, recovery := range recoveries[:3] {
			for _, lost := range []string{"a", "c", "x"} {
				questions = append(questions, ask("cluster.without", recovery, lost, "a", groups, noon))
			}
		}
	}
	for _, recovery := range recoveries {
		for _, ends := range [][]membership.Entry{nil, {{Index: 100, Term: 5}}, {{Index: 101, Term: 5}}, {{Index: 100, Term: 5}, {Index: 1, Term: 1}}} {
			questions = append(questions, ask("cluster.void", recovery, ends, noon))
		}
	}
	return append(questions, historyCases(lists, recoveries)...)
}

func historyCases(groups [][]membership.Stalled, told []membership.Recovery) []question {
	own := clusterid.Report{DataFormat: 3, Formed: true, ClusterID: "c1", NodeID: "a"}
	after := own
	after.Losses, after.Stayed = []string{"l1"}, []string{"a"}
	answers := []map[string]clusterid.Report{nil, {"b": {DataFormat: 3, Formed: true, ClusterID: "c1", NodeID: "b"}}, {"b": {DataFormat: 3, Formed: true, ClusterID: "c1", NodeID: "b", Losses: []string{"l1"}, Stayed: []string{"b"}}}, {"b": {DataFormat: 3, Formed: true, ClusterID: "c1", NodeID: "b", Losses: []string{"l1", "l2"}, Stayed: []string{"a", "b"}}}, {"b": {DataFormat: 3, Formed: true, ClusterID: "c2", NodeID: "b", Losses: []string{"l9"}}}}
	histories := []membership.History{{}, {Began: 7}, {Began: 7, Losses: []string{"l1"}, Stayed: []string{"a"}, Phase: membership.Recovering}, {Began: 7, Losses: []string{"l1"}, Phase: membership.Awaiting}}
	var questions []question
	for _, report := range []clusterid.Report{own, after} {
		for _, heard := range answers {
			questions = append(questions, ask("cluster.missed", report, heard), ask("cluster.history", histories[1], report, heard, told[0], groups[2], noon))
			for _, history := range histories {
				questions = append(questions, ask("cluster.history", history, report, heard, told[2], groups[2], noon))
			}
		}
	}
	return questions
}

// The nodes that a request to a cluster is for.
const (
	alone  = "alone" // n1, which is the only member
	leads  = "n1"
	votes  = "n2"
	joiner = "n3"
)

// memberRequests are about the routes that only a node with other nodes has.
func memberRequests() []question {
	var questions []question
	for _, node := range []string{alone, leads} {
		questions = append(questions, operatorRequests(node)...)
	}
	for _, node := range []string{alone, leads, votes, joiner} {
		questions = append(questions, nodeRequests(node)...)
	}
	for _, claims := range []string{adminToken, tenantToken} {
		questions = append(questions, ask("http.cluster", leads, "GET", "/v1/codeq/admin/cluster/members", claims, ""), ask("http.cluster", leads, "POST", "/v1/codeq/admin/cluster/node/groups/0", claims, `{"action":"fence","clusterId":"c1"}`))
	}
	return questions
}

func inCluster(node, method, path, body string) question {
	return ask("http.cluster", node, method, "/v1/codeq/admin/cluster"+path, operatorToken, body)
}

// operatorRequests are what an operator asks of the node that leads.
func operatorRequests(node string) []question {
	to := func(method, path, body string) question { return inCluster(node, method, path, body) }
	const member = `{"id":"n3","raftAddr":"n3:7000","httpAddr":"http://n3:8080"}`
	questions := []question{to("GET", "/members", "")}
	for _, id := range []string{"n1", "n2", "n3", "n9", "a%20b", "N2"} {
		questions = append(questions, to("DELETE", "/members/"+id, ""), to("DELETE", "/members/"+id+"?force=true", ""))
	}
	for _, query := range []string{"?force=false", "?force=", "?force=1", "?force=True", "?Force=true"} {
		questions = append(questions, to("DELETE", "/members/n2"+query, ""))
	}
	for _, query := range []string{"", "?timeoutSeconds=3600", "?timeoutSeconds=0", "?timeoutSeconds=3601", "?timeoutSeconds=", "?timeoutSeconds=x", "?timeoutSeconds=+5", "?timeoutSeconds=1.0"} {
		questions = append(questions, to("POST", "/members"+query, member))
	}
	members := []string{
		``, `null`, `{}`, `[]`, `{"id":"n3"}`, member + ` x`, member + member, `{"id":"n3","raftAddr":"n3:7000","httpAddr":"http://n3:8080/","more":1}`, `{"ID":" n3 ","raftAddr":" n3:7000 ","httpAddr":" http://n3:8080/ "}`, `{"id":"n 3","raftAddr":"n3:7000","httpAddr":"http://n3:8080"}`, `{"id":5}`,
		`{"ID":"n3","raftaddr":"n3:7000","httpAddr":"http://n3:8080//"}`, `{"id":"n4","raftAddr":"n3:7000","httpAddr":"http://n3:8080"}`, `{"id":"n3","raftAddr":"n4:7000","httpAddr":"http://n3:8080"}`, `{"id":"n3","raftAddr":"n1:7000","httpAddr":"http://n3:8080"}`,
		`{"id":"n1","raftAddr":"n1:7000","httpAddr":"http://n1:8080"}`, `{"id":"n2","raftAddr":"n2:7000","httpAddr":"http://n2:8080"}`, `{"id":"n2","raftAddr":"n2:7000","httpAddr":"http://n3:8080"}`, `{"id":"n9","raftAddr":"n9:7000","httpAddr":"http://n2:8080"}`, `{"id":"n9","raftAddr":"[::]:7000","httpAddr":"http://n9:8080"}`,
	}
	for _, body := range members {
		questions = append(questions, to("POST", "/members", body))
	}
	for _, body := range []string{``, `{}`, `{"to":"n1"}`, `{"to":"n2"}`, `{"to":"n3"}`, `{"to":"n9"}`, `{"to":" n2 "}`, `{"to":5}`, `{"to":"n2","more":1}`, `{"to":"n2"} x`, `null`, `[]`} {
		questions = append(questions, to("POST", "/transfer", body))
	}
	return questions
}

// nodeRequests are what the node that leads asks of every one. The last change of the members is
// entry 5 of the log.
func nodeRequests(node string) []question {
	to := func(method, path, body string) question { return inCluster(node, method, path, body) }
	questions := []question{to("GET", "/node", "")}
	for _, body := range []string{``, `{}`, `{"clusterId":"c1","began":0,"losses":[],"terms":[3],"entries":[7]}`, `{"clusterId":"c1","began":0,"losses":[],"terms":[3],"entries":[0]}`, `{"clusterId":"c2","began":0,"losses":[],"terms":[3],"entries":[7]}`, `{"clusterId":"c1","losses":[],"terms":[3],"entries":[7]}`, `{"clusterId":"c1","began":0,"losses":[],"terms":[3,3],"entries":[7,7]}`, `{"clusterId":"c1","began":0,"terms":[3],"entries":[7]}`, `{"clusterId":"c1","began":0,"losses":[],"terms":[3],"entries":[]}`, `{"clusterId":"c1","began":-1,"losses":[],"terms":[3],"entries":[7]}`} {
		questions = append(questions, to("POST", "/node/welcome", body))
	}
	const step = `{"action":"demote","clusterId":"c1","id":"n2","after":5}`
	for _, group := range []string{"0", "1", "-1", "x", "", "0x1", "%30", "+0"} {
		questions = append(questions, to("POST", "/node/groups/"+group, step))
	}
	for _, body := range []string{
		``, `{}`, `{"action":"none","clusterId":"c1","id":"n2"}`, `{"action":"demote","clusterId":"c1"}`, `{"action":"demote","clusterId":"c1","id":"n2"}`, `{"action":"learn","clusterId":"c1","id":"n3"}`, `{"action":"demote","clusterId":"c1","id":"n2","after":1.5}`,
		`{"action":"fence","clusterId":"c1"}`, `{"action":"fence","clusterId":"c2"}`, `{"action":"fence","clusterId":"c1","for":"transfer","id":"n2"}`, `{"action":"demote","clusterId":"c1","id":"n2","after":4}`, `{"action":"demote","clusterId":"c1","id":"n1","after":5}`, `{"action":"demote","clusterId":"c1","id":"n9","after":5}`, `{"action":"remove","clusterId":"c1","id":"n2","after":5}`, `{"action":"remove","clusterId":"c1","id":"n1","after":5}`,
		`{"action":"remove","clusterId":"c1","id":"n9","after":5}`, `{"action":"learn","clusterId":"c1","id":"n2","raftAddr":"n2:7000","after":5}`, `{"action":"transfer","clusterId":"c1","id":"n1"}`, `{"action":"transfer","clusterId":"c1","id":"n2"}`, `{"action":"transfer","clusterId":"c1","id":"n3"}`, `{"action":"transfer","clusterId":"c1","id":""}`,
	} {
		questions = append(questions, to("POST", "/node/groups/0", body))
	}
	if node != alone { // where n2 does not answer, its vote would end the leadership
		questions = append(questions, to("POST", "/node/groups/0", `{"action":"promote","clusterId":"c1","id":"n2","raftAddr":"n2:7000","after":5}`), to("POST", "/node/groups/0", `{"action":"promote","clusterId":"c1","id":"n1","raftAddr":"n1:7000","after":4}`))
	}
	for _, body := range []string{``, `{}`, `{"clusterId":"c1","groups":1}`, `{"clusterId":"c2","groups":1}`, `{"clusterId":"c1","groups":2}`, `{"clusterId":"c1","groups":0}`, `{"clusterId":"c1","groups":-1}`} {
		questions = append(questions, to("POST", "/node/transferred", body))
	}
	return questions
}
