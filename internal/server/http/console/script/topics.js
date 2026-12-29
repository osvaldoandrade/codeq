import { address, go } from './address.js';
import { call } from './api.js';
import { trailOf } from './audit.js';
import { h } from './dom.js';
import { number } from './format.js';
import { editor } from './form.js';
import { askForRows, button, empty, facts, field, link, named, paging, section, table, when } from './parts.js';
import { deliveryOf, fieldsOf, governs, keptOf, limitsOf, policyFrom } from './policy.js';
import { readQueue } from './queue-data.js';
import { say, screen } from './screen.js';
import { add, overviewOf, subscription, subscriptionsOf } from './subscriptions.js';

export function topics(params) {
  const { name, edit } = params;
  if (!name) return list(params);
  if (params.subscription) return subscription(params);
  return edit && governs() ? editing(name) : topic(name);
}

const pathOf = (name) => ['admin', 'topics', name];

// find returns undefined for a topic that does not exist. Its queue works all the
// same, by the settings of the server.
async function find(name, signal) {
  try {
    return await call('GET', pathOf(name), { signal });
  } catch (error) {
    if (error.status === 404) return undefined;
    throw error;
  }
}

// ---------------------------------------------------------------------- list

const pageSize = 100;

const list = (params) => screen({
  title: 'Topics',
  tools: opener(),
  load: ({ signal }) => call('GET', ['admin', 'topics'], { signal, query: { limit: pageSize, cursor: params.cursor } }),
  render: ({ topics: listed, nextCursor }) => ({
    body: [listed.length > 0 ? overview(listed) : nothing(params.cursor), paging('topics', params, nextCursor)],
  }),
});

function opener() {
  const name = h('input', { type: 'text', required: true, maxlength: '63', autocomplete: 'off', spellcheck: 'false', class: 'name' });
  const submit = (event) => {
    event.preventDefault();
    go(address('topics', { name: name.value.trim().toLowerCase() }));
  };
  return h('form', { class: 'tools', onsubmit: submit }, field('Name of the topic', name), h('button', { type: 'submit' }, 'Open'));
}

const overview = (listed) => table({
  label: 'Topics',
  rows: listed,
  key: ({ topicName }) => topicName,
  columns: [
    { title: 'Topic', cell: ({ topicName }) => link('topics', { name: topicName }, named(topicName)) },
    { title: 'Priorities', cell: ({ policy }) => policy.priorityTiers.join(', ') },
    { title: 'Attempts', kind: 'number', cell: ({ policy }) => number(policy.maxAttempts) },
    { title: 'Most in progress', kind: 'number', cell: ({ policy }) => policy.maxConsumers && number(policy.maxConsumers) },
    { title: 'Most per second', kind: 'number', cell: ({ policy }) => policy.maxDispatchPerSecond && number(policy.maxDispatchPerSecond) },
    { title: 'Ordered', cell: ({ policy }) => policy.ordered && 'yes' },
    { title: 'Changed', kind: 'number', cell: ({ updatedAt }) => when(updatedAt) },
  ],
});

function nothing(later) {
  if (later) return empty(h('p', {}, 'The list ends here.'));
  return empty(
    h('p', {}, 'There is no topic. A topic is the policy of the queue with its name: attempts, retries, priorities, limits, and how long finished tasks are kept. A queue without one works by the settings of the server.'),
    governs() && h('p', {}, 'Open the name of a queue above to set a policy for it.'),
  );
}

// ----------------------------------------------------------------- one topic

function topic(name) {
  let found;
  let subscriptions;
  // How the queue of each subscription is doing, by its command. Each takes a request,
  // so only the rows in view get one.
  let queues = new Map();
  const self = screen({
    title: name,
    named: true,
    trail: ['topics', {}, 'Topics'],
    follow: true,
    async load({ signal, moved, paint }) {
      if (!moved) {
        const first = !found;
        found = await find(name, signal);
        // A topic with absolute deadlines cannot have any.
        subscriptions = found && !found.policy.absoluteExpiry ? await subscriptionsOf(name, signal) : undefined;
        queues = new Map();
        // What is in view is known once the rows are there.
        if (first) paint();
      }
      await askForRows(self.element, { known: queues, get: (command) => readQueue(command, signal), paint });
    },
    render: () => ({
      actions: governs() && [
        subscriptions && button('Add a subscription …', () => add(name)),
        h('a', { href: address('topics', { name, edit: 1 }), class: 'button' }, found ? 'Edit' : 'Set a policy'),
      ],
      body: found ? [subscriptions?.length > 0 && [overviewOf(subscriptions, queues), ownPolicy()], policyOf(found)] : empty(
        h('p', {}, 'There is no topic ', named(name), '. A queue of this name works by the settings of the server until somebody sets a policy for it.'),
      ),
    }),
  });
  return self;
}

// ownPolicy says what is left to the policy of a topic whose subscriptions have theirs.
const ownPolicy = () => h('p', { class: 'hint' }, 'Each subscription has a policy of its own. The one below says which priority a message may have, and governs the tasks that are created in the queue of the topic itself.');

function policyOf({ topicName, policy, version, createdAt, updatedAt }) {
  return h('div', { class: 'columns even' },
    h('div', {}, deliveryOf(policy), limitsOf(policy)),
    h('div', {},
      keptOf(policy),
      section('This topic', facts([
        ['Queue', link('queues', { name: topicName }, named(topicName))],
        ['Version', number(version)],
        ['Created', when(createdAt)],
        ['Changed', when(updatedAt)],
        ['Audit', trailOf(topicName)],
      ]))));
}

// ---------------------------------------------------------------------- form

const editing = (name) => editor({
  title: ['Policy of ', named(name)],
  trail: ['topics', { name }, named(name)],
  read: (signal) => find(name, signal),
  groups: (found) => fieldsOf(found?.policy),
  write: (values, latest) => call('PUT', pathOf(name), { body: policyFrom(values, latest?.policy) }),
  done() {
    say('Saved the policy of ', named(name), '.');
    go(address('topics', { name }), { replace: true });
  },
});
