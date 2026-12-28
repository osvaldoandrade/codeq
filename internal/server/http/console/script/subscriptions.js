import { address, go } from './address.js';
import { call, listAll } from './api.js';
import { trailOf } from './audit.js';
import { condition } from './condition.js';
import { ask } from './dialog.js';
import { h } from './dom.js';
import { number, plural } from './format.js';
import { editor, jsonField } from './form.js';
import { button, empty, facts, field, link, named, section, state, table, when } from './parts.js';
import { deliveryOf, fieldsOf, governs, keptOf, limitsOf, policyFrom } from './policy.js';
import { readQueue } from './queue-data.js';
import { say, screen } from './screen.js';

// The subscriptions of a topic (docs/subscriptions.md). Each message that is published
// to the topic becomes a task in the queue of every subscription that wants it.

export function subscription({ name: topic, subscription: name, edit }) {
  return edit && governs() ? editing(topic, name) : one(topic, name);
}

const pathOf = (topic, name) => ['admin', 'topics', topic, 'subscriptions', name];

const pageOf = (topic, name, more) => ['topics', { name: topic, subscription: name, ...more }];

// The queue of a subscription has this name, and so do its page and its audit trail.
const commandOf = (topic, name) => `${topic}:${name}`;

const conditionOf = (queue) => {
  const { tone, sign, word } = condition(queue, queue.next);
  return state(tone, sign, word);
};

// --------------------------------------------------------------- on the topic

// subscriptionsOf returns undefined while a node of the cluster runs a release that
// has no subscriptions.
export async function subscriptionsOf(topic, signal) {
  try {
    return await listAll(['admin', 'topics', topic, 'subscriptions'], 'subscriptions', signal);
  } catch (error) {
    if (error.code === 'feature_unavailable') return undefined;
    throw error;
  }
}

const amount = (key) => ({ command }, queues) => queues.has(command) && number(queues.get(command)[key]);

const columns = [
  { title: 'Subscription', cell: ({ topicName, name }) => link(...pageOf(topicName, name), named(name)) },
  { title: 'State', kind: 'how', cell: ({ command }, queues) => queues.has(command) && conditionOf(queues.get(command)) },
  { title: 'Ready', kind: 'number', cell: amount('ready') },
  { title: 'In progress', kind: 'number', cell: amount('inProgress') },
  { title: 'Delayed', kind: 'number', cell: amount('delayed') },
  { title: 'Dead letters', kind: 'number', cell: amount('dlq') },
  { title: 'Messages', kind: 'long', cell: ({ filter }) => messagesOf(filter) },
];

const messagesOf = (filter) => (filter ? Object.entries(filter.metadata).map(([key, value]) => `${key}=${value}`).join(', ') : 'all of them');

// overviewOf is the table of the subscriptions on the page of their topic. queues says
// how the queue of each is doing, by its command.
export const overviewOf = (subscriptions, queues) => section('Subscriptions', table({
  label: 'Subscriptions',
  rows: subscriptions,
  key: ({ command }) => command,
  columns: columns.map(({ cell, ...column }) => ({ ...column, cell: (row) => cell(row, queues) })),
}));

// add asks for the name of a new subscription. Its policy comes after that, in a form.
export async function add(topic) {
  const name = h('input', { type: 'text', required: true, maxlength: '63', autocomplete: 'off', spellcheck: 'false', class: 'name' });
  const chosen = await ask({
    title: ['Add a subscription to ', named(topic)],
    text: ['It gets a task for each message that is published from then on, in a queue of its own.'],
    fields: [field('Name', name, 'Up to 63 lowercase letters, digits and dashes.')],
    action: 'Go on',
    run: () => name.value.trim().toLowerCase(),
  });
  if (chosen) go(address(...pageOf(topic, chosen, { edit: 1 })));
}

// ---------------------------------------------------------- one subscription

async function find(topic, name, signal) {
  try {
    return await call('GET', pathOf(topic, name), { signal });
  } catch (error) {
    if (error.status === 404) return undefined;
    throw error;
  }
}

const one = (topic, name) => screen({
  title: commandOf(topic, name),
  named: true,
  trail: ['topics', { name: topic }, named(topic)],
  async load({ signal }) {
    const found = await find(topic, name, signal);
    return { found, queue: found && await readQueue(found.command, signal) };
  },
  render({ found, queue }, self) {
    const edit = (label) => h('a', { href: address(...pageOf(topic, name, { edit: 1 })), class: 'button' }, label);
    if (!found) {
      return {
        actions: governs() && edit('Add it'),
        body: empty(h('p', {}, 'The topic ', named(topic), ' has no subscription ', named(name), '.')),
      };
    }
    return {
      state: conditionOf(queue),
      actions: governs() && [edit('Edit'), button('Delete …', () => remove(found, queue, self), { class: 'danger' })],
      body: [h('p', { class: 'sentence' }, condition(queue, queue.next).sentence), about(found)],
    };
  },
});

function about({ topicName, command, policy, filter, version, createdAt, updatedAt }) {
  const wanted = Object.entries(filter?.metadata ?? {});
  return h('div', { class: 'columns even' },
    h('div', {},
      section('Messages', wanted.length > 0
        ? [h('p', {}, 'It gets the messages whose metadata has all of this.'), facts(wanted.map(([key, value]) => [named(key), named(value)]))]
        : h('p', {}, 'It gets every message of the topic.')),
      deliveryOf(policy),
      limitsOf(policy)),
    h('div', {},
      keptOf(policy),
      section('This subscription', facts([
        ['Topic', link('topics', { name: topicName }, named(topicName))],
        ['Queue', link('queues', { name: command }, named(command))],
        ['Version', number(version)],
        ['Created', when(createdAt)],
        ['Changed', when(updatedAt)],
        ['Audit', trailOf(command)],
      ]))));
}

// While tasks wait in its queue the server keeps a subscription, unless it is told to
// delete them as well. It works on that for some seconds at a time.
async function remove({ topicName, name, command }, { ready, delayed, dlq }, self) {
  const waiting = ready + delayed + dlq;
  const query = { deletionPolicy: 'Delete', purge: waiting > 0 ? 'true' : undefined };
  const done = await ask({
    title: ['Delete the subscription ', named(command)],
    text: [
      'It gets no more messages, and nobody can bring back what it has. Workers can finish the tasks that they hold.',
      waiting > 0 && `${plural(waiting, 'task')} ${waiting === 1 ? 'waits' : 'wait'} in its queue, dead letters included. They are deleted for good, and so is what arrives meanwhile.`,
    ].filter(Boolean),
    word: command,
    action: waiting > 0 ? 'Delete it with its tasks' : 'Delete the subscription',
    danger: true,
    long: waiting > 0,
    async run({ progress, stopped }) {
      for (;;) {
        try {
          await call('DELETE', pathOf(topicName, name), { query, bulk: waiting > 0 });
          return true;
        } catch (error) {
          if (error.code !== 'subscription_in_use' || waiting === 0 || stopped()) throw error;
          progress('There are many tasks. The server is still deleting them.');
        }
      }
    },
  });
  if (!done) {
    self.refresh();
    return;
  }
  say('Deleted the subscription ', named(command), '.');
  go(address('topics', { name: topicName }));
}

// ---------------------------------------------------------------------- form

const editing = (topic, name) => editor({
  title: ['Policy of ', named(commandOf(topic, name))],
  trail: [...pageOf(topic, name), named(commandOf(topic, name))],
  read: (signal) => find(topic, name, signal),
  groups: (found) => [
    ['Messages',
      jsonField('filter.metadata', 'Metadata that a message must have', found?.filter?.metadata, 'Optional. For example {"region": "eu"}. A message needs all of the pairs. Without any the subscription gets every message.'),
    ],
    ...fieldsOf(found?.policy, 'From 0 to 9. They refuse no message: which priority one may have is in the policy of the topic.'),
  ],
  write: ({ 'filter.metadata': metadata, ...values }, latest) => call('PUT', pathOf(topic, name), {
    body: { ...policyFrom(values, latest?.policy), filter: metadata && { metadata } },
  }),
  done() {
    say('Saved the subscription ', named(commandOf(topic, name)), '.');
    go(address(...pageOf(topic, name)), { replace: true });
  },
});
