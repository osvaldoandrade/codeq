package producerclient_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

func ExampleClient_Publish() {
	client, err := producerclient.New(producerclient.Config{
		HTTPBaseURL: "https://codeq.example.com",
		Token:       os.Getenv("CODEQ_PRODUCER_TOKEN"),
	})
	if err != nil {
		log.Print(err)
		return
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The number of the order is the ID of the message, so a second run of this
	// program creates no task twice.
	message, err := client.Publish(ctx, producerclient.PublishRequest{
		Topic:     "orders",
		MessageID: "order-1042",
		Payload:   []byte(`{"order":1042,"total":12}`),
		Metadata:  map[string]string{"region": "eu"},
	})
	if err != nil {
		log.Print(err)
		return
	}
	fmt.Println(message.Tasks, "subscriptions have a task for", message.MessageID)
}
