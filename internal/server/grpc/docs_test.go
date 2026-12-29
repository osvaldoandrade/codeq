package grpc_test

import (
	"os"
	"regexp"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// TestDocumentedMessages holds the messages in docs/streams.md, which readers type into
// grpcurl, to the protocol: a worker or a producer can send each of them.
func TestDocumentedMessages(t *testing.T) {
	t.Parallel()
	const path = "../../../docs/streams.md"
	page, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	messages := regexp.MustCompile(`(?m)^\{.+\}$`).FindAllString(string(page), -1)
	if len(messages) == 0 {
		t.Fatalf("%s shows no message", path)
	}
	for _, message := range messages {
		asWorker := protojson.Unmarshal([]byte(message), &workerv1.WorkerEvent{})
		asProducer := protojson.Unmarshal([]byte(message), &producerv1.ProducerEvent{})
		if asWorker != nil && asProducer != nil {
			t.Errorf("%s shows %s; for a worker that is %v, for a producer %v", path, message, asWorker, asProducer)
		}
	}
}
