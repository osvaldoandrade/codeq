import { address, go } from './address.js';
import { call } from './api.js';
import { trailOf } from './audit.js';
import { h } from './dom.js';
import { number, seconds } from './format.js';
import { checkField, choiceField, editor, numberField, numbersField, textField } from './form.js';
import { empty, facts, field, link, named, paging, section, table, when } from './parts.js';
import { say, screen } from './screen.js';
import { can } from './session.js';

export function topics({ name, edit, ...params }) {
  if (!name) return list(params);
  return edit && governs() ? editing(name) : topic(name);
}

// Whoever may read the queues may see the topics. Changing one takes an administrator.
const governs = () => can('codeq:admin');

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

const topic = (name) => screen({
  title: name,
  named: true,
  trail: ['topics', {}, 'Topics'],
  load: async ({ signal }) => ({ found: await find(name, signal) }),
  render: ({ found }) => ({
    actions: governs() && h('a', { href: address('topics', { name, edit: 1 }), class: 'button' }, found ? 'Edit' : 'Set a policy'),
    body: found ? policyOf(found) : empty(
      h('p', {}, 'There is no topic ', named(name), '. A queue of this name works by the settings of the server until somebody sets a policy for it.'),
    ),
  }),
});

const growths = [
  ['fixed', 'the same each time'],
  ['linear', 'grows by the first one each time'],
  ['exponential', 'doubles each time'],
  ['exp_full_jitter', 'doubles each time, and a random part of it counts'],
  ['exp_equal_jitter', 'doubles each time, and half of it is random'],
];

const retryOf = ({ policy, baseSeconds, maxSeconds }) => (
  `${seconds(baseSeconds)} at first, ${growths.find(([name]) => name === policy)?.[1] ?? policy}, ${seconds(maxSeconds)} at most`
);

function policyOf({ topicName, policy, version, createdAt, updatedAt }) {
  const unlimited = 'no limit';
  const { maxConsumers, maxDispatchPerSecond: rate, dispatchBurst: burst, maxInFlightPerKey: perKey } = policy;
  return h('div', { class: 'columns even' },
    h('div', {},
      section('Delivery', facts([
        ['Priorities', policy.priorityTiers.join(', ')],
        ['Attempts', number(policy.maxAttempts)],
        ['Wait before the next attempt', policy.retry ? retryOf(policy.retry) : 'as the server has it'],
        ['Dead letters', policy.deadLetterTopicRef
          ? ['stay here, and a new task goes to ', link('topics', { name: policy.deadLetterTopicRef }, named(policy.deadLetterTopicRef))]
          : 'stay here'],
      ])),
      section('Limits', facts([
        ['Tasks in progress', maxConsumers ? `at most ${number(maxConsumers)} at once` : unlimited],
        ['Tasks per second', rate ? `at most ${number(rate)}${burst ? `, ${number(burst)} at once after a quiet time` : ''}` : unlimited],
        ['Tasks of one concurrency key', policy.ordered ? 'one at a time, in the order of their creation' : `${number(perKey || 1)} at once, unless the task says otherwise`],
      ]))),
    h('div', {},
      section('Kept after the end', facts(policy.absoluteExpiry
        ? [
          ['Every task', `until its deadline, which is at most ${seconds(policy.retentionSeconds)} after its creation`],
          ['Older tasks', policy.visibilityFloor && ['hidden if created before ', when(policy.visibilityFloor)]],
        ]
        : [
          ['Finished tasks', policy.retentionSeconds ? seconds(policy.retentionSeconds) : '1 day, as the server has it'],
          ['Dead letters', policy.dlqRetentionSeconds ? seconds(policy.dlqRetentionSeconds) : '14 days, as the server has it'],
        ])),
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
  groups: fieldsOf,
  // What has no field stays as it is.
  write({ 'retry.policy': growth, 'retry.baseSeconds': baseSeconds, 'retry.maxSeconds': maxSeconds, ...values }, latest) {
    const retry = growth || baseSeconds || maxSeconds ? { policy: growth, baseSeconds, maxSeconds } : undefined;
    return call('PUT', pathOf(name), { body: { ...latest?.policy, ...values, retry } });
  },
  done() {
    say('Saved the policy of ', named(name), '.');
    go(address('topics', { name }), { replace: true });
  },
});

function fieldsOf(found) {
  const policy = found?.policy ?? { priorityTiers: [0, 1, 2, 3, 4, 5, 6, 7, 8, 9], maxAttempts: 5 };
  const retry = policy.retry ?? {};
  return [
    ['Delivery',
      numbersField('priorityTiers', 'Priorities', policy.priorityTiers, 'The ones a task of this queue may have, from 0 to 9. The highest one is claimed first.', { required: true }),
      numberField('maxAttempts', 'Attempts', policy.maxAttempts, 'How often a task runs before it is a dead letter, unless the task says otherwise.', { required: true, min: '1', max: '100' }),
      choiceField('retry.policy', 'Wait before the next attempt', retry.policy ?? '', [['', 'as the server has it'], ...growths]),
      numberField('retry.baseSeconds', 'First wait, in seconds', retry.baseSeconds),
      numberField('retry.maxSeconds', 'Longest wait, in seconds', retry.maxSeconds),
      textField('deadLetterTopicRef', 'Topic for its dead letters', policy.deadLetterTopicRef, 'Optional. The queue of that topic gets a new task for each dead letter of this one.', { maxlength: '63' }),
    ],
    ['Limits',
      numberField('maxConsumers', 'Tasks in progress at once', policy.maxConsumers, 'Empty is no limit.', { max: '10000' }),
      numberField('maxDispatchPerSecond', 'Tasks per second', policy.maxDispatchPerSecond, 'Empty is no limit. 0.5 is one task every two seconds.', { max: '100000', step: 'any' }),
      numberField('dispatchBurst', 'Tasks at once after a quiet time', policy.dispatchBurst, 'Only with a limit per second. Empty is what one second allows.', { max: '100000' }),
      numberField('maxInFlightPerKey', 'Tasks of one concurrency key at once', policy.maxInFlightPerKey, 'For a task that does not say it itself. Empty is 1.', { max: '10000' }),
      checkField('ordered', 'Run the tasks of a concurrency key in the order of their creation', policy.ordered, 'The queue can have only one priority then.'),
    ],
    ['Kept after the end',
      numberField('retentionSeconds', 'Finished tasks, in seconds', policy.retentionSeconds, policy.absoluteExpiry
        ? 'This topic keeps every task until its deadline, and this is the longest one that a task may ask for.'
        : 'Empty is 1 day.'),
      numberField('dlqRetentionSeconds', 'Dead letters, in seconds', policy.dlqRetentionSeconds, policy.absoluteExpiry
        ? 'It has no meaning in a topic that keeps every task until its deadline.'
        : 'Empty is 14 days.'),
    ],
  ];
}
