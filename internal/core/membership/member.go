// Package membership holds the rules for changing which nodes belong to a
// Raft cluster while it serves tasks (ADR 0023): what a member is, who may
// join, when a member may leave, and who can take over a leadership. It only
// decides. Raft, the store and the other nodes are asked elsewhere.
package membership

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Member is a node of the cluster as its replicated record names it. Raft
// keeps who votes in which group; the record adds what Raft does not know.
type Member struct {
	// ID is the raft.selfId of the node.
	ID string `json:"id"`
	// RaftAddr is where the other nodes reach its Raft listener. Without
	// raft.muxEnabled it is the address of the first shard group, and the
	// others follow on the next ports.
	RaftAddr string `json:"raftAddr"`
	// HTTPAddr is the base URL of its HTTP API.
	HTTPAddr string `json:"httpAddr"`
}

// The fields of a member, as a request names them.
const (
	fieldID       = "id"
	fieldRaftAddr = "raftAddr"
	fieldHTTPAddr = "httpAddr"
)

const (
	maxPort = 65535
	idRule  = "must be 1-200 characters from [A-Za-z0-9._:@+-], starting with a letter or digit"
)

// Validate reports the first field that cannot be stored.
func (m Member) Validate() error {
	// The rule of task IDs, for the same reason: an ID is a segment of a
	// storage key and of a URL.
	if !domain.ValidTaskID(m.ID) {
		return &InvalidMemberError{Field: fieldID, Problem: idRule}
	}
	if problem := raftAddrProblem(m.RaftAddr); problem != "" {
		return &InvalidMemberError{Field: fieldRaftAddr, Problem: problem}
	}
	if problem := httpAddrProblem(m.HTTPAddr); problem != "" {
		return &InvalidMemberError{Field: fieldHTTPAddr, Problem: problem}
	}
	return nil
}

// Encode returns the stored form of the record.
func (m Member) Encode() []byte {
	// A struct of strings always marshals.
	encoded, _ := json.Marshal(m)
	return encoded
}

// DecodeMember reads the stored form of a record.
func DecodeMember(encoded []byte) (Member, error) {
	var m Member
	if err := json.Unmarshal(encoded, &m); err != nil {
		return Member{}, &MalformedMemberError{Reason: err.Error()}
	}
	if m.ID == "" {
		return Member{}, &MalformedMemberError{Reason: "it names no node"}
	}
	return m, nil
}

// MalformedMemberError reports a member record that cannot be read.
type MalformedMemberError struct {
	Reason string
}

func (e *MalformedMemberError) Error() string { return "malformed member record: " + e.Reason }

// Dialable reports whether another node could reach addr. An address without a
// host, or with a wildcard one, only means something to the node that listens
// on it.
func Dialable(addr string) bool { return raftAddrProblem(addr) == "" }

// reachable reports whether a node that others reach at from could dial addr. A
// loopback address leads every node to itself.
func reachable(addr, from string) bool {
	return Dialable(addr) && (!loopback(addr) || loopback(from))
}

func loopback(addr string) bool {
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

func raftAddrProblem(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "must be host:port"
	}
	if host == "" {
		return "has no host"
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return "is a wildcard address, which no other node can reach"
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > maxPort {
		return "has no valid port"
	}
	return ""
}

func httpAddrProblem(addr string) string {
	u, err := url.Parse(addr)
	switch {
	case err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https":
		return "must be the base URL of the node, such as http://node-4:8080"
	case u.User != nil:
		return "must not carry a user or a password"
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "must have no query and no fragment"
	}
	return ""
}

// Normalized returns the member with its URL as it is stored: without a slash
// at the end.
func (m Member) Normalized() Member {
	m.HTTPAddr = strings.TrimRight(m.HTTPAddr, "/")
	return m
}

// String describes the member for a log.
func (m Member) String() string {
	return fmt.Sprintf("%s (raft %s, http %s)", m.ID, m.RaftAddr, m.HTTPAddr)
}
