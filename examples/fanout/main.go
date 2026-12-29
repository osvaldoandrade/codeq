// Command fanout publishes an order to a topic with two subscriptions, and runs a worker
// for each of them. Billing and search both get the order.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// subscriptions are the consumers of the topic "orders". Each has a queue of its own.
var subscriptions = []string{"billing", "search"}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := subscribe(ctx); err != nil {
		return err
	}

	// The workers are here to have everything in one place. In an installation they are
	// programs of their own, and the publisher does not know them.
	working, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, len(subscriptions))
	for _, name := range subscriptions {
		go func() {
			defer stop() // when one of them cannot work, there is nothing to wait for
			ended <- work(working, name)
		}()
	}
	err := publish(working)
	stop()
	for range subscriptions {
		err = errors.Join(err, <-ended)
	}
	return err
}

// subscribe creates the topic and its subscriptions, or corrects them.
func subscribe(ctx context.Context) error {
	client, err := adminclient.New(adminclient.Config{
		HTTPBaseURL: os.Getenv("CODEQ_URL"), // https://codeq.example.com
		Token:       os.Getenv("CODEQ_ADMIN_TOKEN"),
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	policy := adminclient.TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 5}
	if _, err := client.PutTopic(ctx, "orders", policy); err != nil {
		return err
	}
	// Billing gets the orders from the EU, and search gets all of them.
	eu := &adminclient.SubscriptionFilter{Metadata: map[string]string{"region": "eu"}}
	if _, err := client.PutSubscription(ctx, "orders", "billing", adminclient.SubscriptionSpec{TopicPolicy: policy, Filter: eu}); err != nil {
		return err
	}
	_, err = client.PutSubscription(ctx, "orders", "search", adminclient.SubscriptionSpec{TopicPolicy: policy})
	return err
}

// publish sends an order to the topic and waits until both subscriptions are done with it.
func publish(ctx context.Context) error {
	client, err := producerclient.New(producerclient.Config{
		HTTPBaseURL: os.Getenv("CODEQ_URL"),
		Token:       os.Getenv("CODEQ_PRODUCER_TOKEN"),
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	// The number of the order is the ID of the message, so a second run of this
	// program creates no task twice.
	message, err := client.Publish(ctx, producerclient.PublishRequest{
		Topic:     "orders",
		MessageID: "order-1042",
		Payload:   []byte(`{"order":1042,"total":12}`),
		Metadata:  map[string]string{"region": "eu"},
	})
	if err != nil {
		return err
	}
	fmt.Printf("%s became %d tasks\n", message.MessageID, message.Tasks)

	// A publisher does not have to wait. The ID of a task is made of the ID of the
	// message and the name of the subscription.
	for _, name := range subscriptions {
		result, err := client.WaitResult(ctx, message.MessageID+":"+name)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Println(result.Result["done"])
	}
	return nil
}

// work does the tasks of a subscription until ctx ends.
func work(ctx context.Context, subscription string) error {
	client, err := workerclient.New(workerclient.Config{
		HTTPBaseURL: os.Getenv("CODEQ_URL"),
		Token:       os.Getenv("CODEQ_WORKER_TOKEN"),
		Commands:    []string{"orders:" + subscription},
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return client.Run(ctx, handle)
}

// order is the payload of the message, and so of each of its tasks.
type order struct {
	Number int `json:"order"`
	Total  int `json:"total"`
}

// handle stands for what a consumer does with an order.
func handle(_ context.Context, t workerclient.Task) workerclient.Result {
	var in order
	if err := json.Unmarshal(t.Payload, &in); err != nil {
		return workerclient.Failed("the payload is no order: " + err.Error())
	}
	return workerclient.Completed(map[string]string{
		"done": fmt.Sprintf("%s has seen order %d over %d", t.Subscription, in.Number, in.Total),
	})
}
