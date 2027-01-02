package suite

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// OkResult is the result of a task for which any result will do.
var OkResult = map[string]any{"ok": true}

// ProducerStreams returns the suite's connection to the producer stream
// listener, dialing it on first use.
func (s *Suite) ProducerStreams() *grpc.ClientConn {
	s.T.Helper()
	if s.ProducerConn == nil {
		s.ProducerConn = s.DialStreams(s.ProdAddr)
	}
	return s.ProducerConn
}

// WorkerStreams returns the suite's connection to the worker stream
// listener, dialing it on first use.
func (s *Suite) WorkerStreams() *grpc.ClientConn {
	s.T.Helper()
	if s.WorkerConn == nil {
		s.WorkerConn = s.DialStreams(s.WorkerAddr)
	}
	return s.WorkerConn
}

// DialStreams returns a connection to a listener for streams, in plaintext.
func (s *Suite) DialStreams(addr string) *grpc.ClientConn {
	s.T.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		s.T.Fatalf("dial %s: %v", addr, err)
	}
	return conn
}

// Sign returns a token with these claims, signed by the identity provider of the suite.
func (s *Suite) Sign(claims map[string]any) string {
	s.T.Helper()
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT","kid":"` + "binding-kid" + `"}`))
	input := header + "." + enc(claims)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.Key, crypto.SHA256, digest[:])
	if err != nil {
		s.T.Fatalf("sign: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// BindingToken mints an ADR-0022 C3 token. mutate may edit the claims.
func (s *Suite) BindingToken(policy, tenant, topic, pod string, mutate func(map[string]any)) string {
	aud, scope := "codeq-producer", "codeq:publish"
	if policy == "Subscribe" {
		aud, scope = "codeq-worker", "codeq:abandon codeq:claim codeq:heartbeat codeq:nack codeq:result"
	}
	now := time.Now().Unix()
	claims := map[string]any{
		claimIssuer: issuer, claimAudience: aud, claimTenant: tenant, claimScope: scope,
		claimSubject: "codefoundry:workload:acme-east:workload-" + tenant + ":app:" + pod,
		"eventTypes": []string{topic}, "cluster_ref": "acme-east",
		claimIssuedAt: now - 5, claimExpiry: now + 295, "jti": pod + "-" + policy,
		"codeq_binding": map[string]any{"uid": "binding-" + pod, "generation": 2, "policy": policy, "topicId": tenant + "." + topic},
	}
	if mutate != nil {
		mutate(claims)
	}
	return s.Sign(claims)
}

// AdminSubject is the subject of the token that adminToken mints.
func AdminSubject(tenant string) string { return "system:serviceaccount:platform:" + tenant }

// AdminToken mints a token that may do everything in one tenant.
func (s *Suite) AdminToken(tenant string) string {
	now := time.Now().Unix()
	return s.Sign(map[string]any{
		claimIssuer: issuer, claimAudience: producerAud, claimSubject: AdminSubject(tenant),
		claimTenant: tenant, claimScope: "codeq:admin", claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
}

// Answered is what the server has answered to a request.
type Answered struct {
	Status int
	Header http.Header
	Body   map[string]any
	Raw    string
}

// Call sends a request with a token, and a body as JSON unless it is nil.
func (s *Suite) Call(method, path, token string, body any) Answered {
	s.T.Helper()
	return s.CallWith(method, path, token, body)
}

// CallWith is call with extra request headers, given as name, value pairs.
func (s *Suite) CallWith(method, path, token string, body any, header ...string) Answered {
	s.T.Helper()
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, s.Base+path, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		s.T.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	// The body is read to its end so the connection goes back to the pool.
	raw, _ := io.ReadAll(resp.Body)
	out := Answered{Status: resp.StatusCode, Header: resp.Header, Raw: strings.TrimSpace(string(raw))}
	_ = json.Unmarshal(raw, &out.Body)
	ExpectDocumentedError(s.T, out.Status, out.Body, out.Raw, method+" "+path)
	return out
}

// Expect fails the test unless an answer has a status, and a code of an error unless that is
// empty.
func (s *Suite) Expect(r Answered, status int, errCode string, label string) {
	s.T.Helper()
	if r.Status != status {
		s.T.Fatalf("%s: status %d, want %d (body %s)", label, r.Status, status, r.Raw)
	}
	if errCode != "" && r.Body["error"] != errCode {
		s.T.Fatalf("%s: error %v, want %q", label, r.Body["error"], errCode)
	}
}

// CreateTask creates a task in a queue and returns its ID.
func (s *Suite) CreateTask(token, command string) string {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", token, map[string]any{fieldCommand: command, fieldPayload: map[string]any{"k": "v"}})
	s.Expect(r, http.StatusAccepted, "", "create "+command)
	id, _ := r.Body["id"].(string)
	if id == "" {
		s.T.Fatalf("create returned no id: %s", r.Raw)
	}
	return id
}

// ReadyDepth returns how many tasks of a queue are ready, for the tenant of a token.
func (s *Suite) ReadyDepth(adminToken, command string) float64 {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command, adminToken, nil)
	s.Expect(r, http.StatusOK, "", "queue stats")
	ready, _ := r.Body["ready"].(float64)
	return ready
}

// Claim asks for a task of any queue that a token may have.
func (s *Suite) Claim(token string) Answered {
	s.T.Helper()
	return s.Call(http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{fieldLease: 60})
}

// Drain claims until no task is left for a token.
func (s *Suite) Drain(token string) {
	for s.Claim(token).Status == http.StatusOK {
		continue
	}
}
