# ADR 0031: A topic may have the name of any queue

- **Status**: Accepted
- **Date**: 2026-12-31
- **Tracks**: issue #1033

## Context

A topic is the policy of the queue with its name (ADR 0020), and a queue has the
name of its command in lower case. The two names followed different rules. A
command is 1 to 200 characters from `[A-Za-z0-9._:@+-]`. The name of a topic was
a DNS label: up to 63 lower-case letters, digits and dashes.

So the queue of a command such as `cs.invoke` or `send_mail` ran with the
defaults of the server and could not be given `maxAttempts`, a retry, a dispatch
limit, a retention or a dead-letter topic of its own. The command was accepted,
and `PUT /v1/codeq/admin/topics/cs.invoke` was refused.

The label rule has a reason, but only for the topics that messages are
published to. The queue of a subscription has the command `<topic>:<name>`
(ADR 0025), and the ids of the subscriptions of a topic begin with
`<tenant>.<topic>:`. Both have one reading because neither name can contain a
colon or a dot.

## Decision

The name of a topic is the name of a command in lower case: 1 to 136 characters
from `[a-z0-9._:@+-]`, starting with a letter or a digit. A topic of such a name
governs the tasks of its tenant whose command is the name, in upper or lower
case, as before.

1. **136 characters, so that the topic has a command with the tenant in
   front.** The tasks of a topic can be created under `<tenant>.<topic>`. A
   tenant has up to 63 characters, and with the dot the longest name gives a
   command of 200. The queue of a longer command has no topic.
2. **The queue of a subscription is no topic's.** A name that reads as
   `<topic>:<name>` with two labels is refused: that queue has its policy from
   the subscription, whether the subscription exists or not, and a topic of the
   name would govern nothing.
3. **A name that starts with the tenant and a dot is refused.** A command that
   starts so has the topic that the rest names, so in the tenant `acme` the
   topic of `acme.orders` is `orders`. A topic `acme.orders` there would not
   govern the command of its name.
4. **Only a label takes messages.** A topic whose name is a DNS label of up to
   63 characters is what it was: it can be published to, have subscriptions, and
   be the `deadLetterTopicRef` of another topic or of a subscription. A topic
   with any other name is the policy of its queue and nothing else. The
   subscription routes refuse it with `422 validation_failed`, a
   `deadLetterTopicRef` that names it is refused as before, and a publish to it
   answers `404 not_found` with a message that says why, where a publish to a
   name without a topic says that there is none. The answers that a publisher
   can get are the same as before.
5. **Nothing is stored differently.** The key of a topic is
   `codeq/admin/topics/<tenant>.<topic>`, and no tenant has a dot, so the names
   of one tenant still begin with what no other tenant's do. The data format
   number stays.

`queuetopic.ValidateIdentity` holds the rule for a topic, and
`queuetopic.ValidateMessageTopic` the one for a topic that takes messages.
`TopicStore.topic`, which a publish and the subscriptions ask, answers for the
second kind only.

This amends ADR 0020, where a topic names a queue, and leaves ADR 0025 as it is:
the names in the command of a subscription's queue are labels.

## Consequences

- The queue of every command of up to 136 characters can have a policy, with two
  exceptions that have their policy elsewhere: the queue of a subscription, and a
  command with the tenant in front.
- A command of the form `<label>:<label>` that is not the queue of a
  subscription still runs with the defaults of the server. Give such a queue a
  policy by creating the topic and the subscription, or name the command
  otherwise.
- A topic and a subscription that take messages keep the stricter rule, and a
  client that checks names before it sends them has two rules now. The OpenAPI
  document has a schema for each: `QueueName` and `Label`.
- A node of the release before stores and reads such a topic when it gets one
  from a newer leader, because it reads a topic by the key and checks a name
  only on the way in. It refuses the request to create one.

## Alternatives considered

- **Say in the documents that a queue with a policy needs a command that is a
  label.** Nothing to build, and the limitation stays for every installation
  whose commands are namespaced with a dot, which is a common way to name them.
- **Any command name for every topic, also those with subscriptions.** The
  command of a subscription's queue and the ids of the subscriptions would have
  two readings as soon as a topic has a colon in its name, and the stored keys
  would have to change to tell them apart.
- **Escape the name in the key.** It would allow a slash and upper case too, and
  it changes how every topic is stored, for names that no command can have.
