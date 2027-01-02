package suite

// PublishPath is where a producer publishes to a topic.
func PublishPath(topic string) string { return "/v1/codeq/topics/" + topic + "/publish" }
