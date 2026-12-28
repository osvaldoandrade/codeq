import { address, go } from './address.js';
import { call } from './api.js';
import { trailOf } from './audit.js';
import { ask } from './dialog.js';
import { h } from './dom.js';
import { number, plural, relative, since, span } from './format.js';
import { indent } from './json.js';
import { block, button, copyButton, facts, field, link, named, section, state, table, when } from './parts.js';
import { say, screen } from './screen.js';
import { can } from './session.js';
import { listOf, ranFor } from './task-list.js';

// task is the screen of one task: how it is doing, why, and everything the server
// knows about it.
export const task = (id) => screen({
  title: id,
  named: true,
  trail: ['tasks', {}, 'Tasks'],
  async load({ signal }) {
    const found = await call('GET', ['tasks', id], { signal });
    return { ...found, outcome: found.resultKey && await resultOf(id, signal) };
  },
  render: (found, self) => ({
    state: state(...stateOf(found)),
    actions: actionsFor(found, self),
    body: [
      h('p', { class: 'sentence' }, sentence(found)),
      h('div', { class: 'columns' }, h('div', { class: 'main' }, story(found)), h('div', { class: 'aside' }, about(found))),
    ],
  }),
});

// resultOf is the result of a task. One that ended without a result, such as a
// task whose last lease ran out, has none.
async function resultOf(id, signal) {
  try {
    return (await call('GET', ['tasks', id, 'result'], { signal })).result;
  } catch (error) {
    if (error.status === 404) return undefined;
    throw error;
  }
}

// --------------------------------------------------------------------- states

const delayed = (found) => found.lastKnownLocation === 'DELAYED_ZSET';

const conditions = {
  IN_PROGRESS: ['good', 'dot', 'In progress'],
  COMPLETED: ['good', 'check', 'Completed'],
  FAILED: ['bad', 'cross', 'Failed'],
  CANCELLED: ['quiet', 'slash', 'Cancelled'],
};

function stateOf(found) {
  if (found.status !== 'PENDING') return conditions[found.status] ?? ['quiet', 'ring', found.status];
  return delayed(found) ? ['quiet', 'clock', 'Delayed'] : ['quiet', 'ring', 'Ready'];
}

const ago = (time) => relative(new Date(time));

function sentence(found) {
  const { status, attempts = 0, maxAttempts, finishedAt, updatedAt } = found;
  const tries = maxAttempts ? `${number(attempts)} of ${plural(maxAttempts, 'attempt')}` : plural(attempts, 'attempt');
  switch (status) {
    case 'PENDING':
      return waiting(found, tries);
    case 'IN_PROGRESS':
      return running(found);
    case 'COMPLETED':
      return `Completed ${ago(finishedAt ?? updatedAt)}, in attempt ${maxAttempts ? `${number(attempts)} of ${number(maxAttempts)}` : number(attempts)}.`;
    case 'FAILED':
      return `Failed ${ago(finishedAt ?? updatedAt)}, after ${tries}. It is a dead letter: no worker gets it again until somebody requeues it.`;
    case 'CANCELLED':
      return `Cancelled ${ago(finishedAt ?? updatedAt)}${found.error ? `: ${found.error}` : '.'}`;
    default:
      return '';
  }
}

function waiting(found, tries) {
  const before = found.attempts > 0 ? ` It has had ${tries}.` : '';
  // The API does not say when a delayed task is due.
  if (delayed(found)) return `It waits for its time, and then for a worker.${before}`;
  return `It waits for a worker.${before}`;
}

function running({ workerId, claimedAt, leaseUntil, cancelRequestedAt, cancelReason }) {
  return [
    claimedAt ? `Worker ${workerId} has held it for ${span(since(claimedAt))}.` : `Worker ${workerId} holds it.`,
    since(leaseUntil) > 0 ? 'Its lease has ended, so another worker gets it soon.' : `Its lease ends ${ago(leaseUntil)}.`,
    cancelRequestedAt && `Somebody asked to cancel it ${ago(cancelRequestedAt)}${cancelReason ? ` (${cancelReason})` : ''}. The worker decides how it ends.`,
  ].filter(Boolean).join(' ');
}

// ---------------------------------------------------------------------- story

function story(found) {
  const { error, attemptLog, progress, payload, outcome, status } = found;
  return [
    error && status !== 'CANCELLED' && section('Error', block(error, 'the error')),
    attemptLog && section('Attempts', attemptsOf(attemptLog)),
    progress !== undefined && section('Progress', json(JSON.stringify(progress), 'the progress')),
    outcome && section('Result', resultParts(outcome)),
    section('Payload', json(payload, 'the payload')),
  ];
}

// json shows JSON over lines. What the button copies is what the API sent.
const json = (text, what) => block(indent(text), what, text);

const outcomes = {
  completed: ['good', 'check', 'Completed'],
  failed: ['bad', 'cross', 'Failed'],
  nack: ['bad', 'cross', 'Given back as failed'],
  deferred: ['quiet', 'ring', 'Given back unused'],
  abandoned: ['quiet', 'ring', 'Abandoned'],
  lease_expired: ['bad', 'triangle', 'Lease ended'],
  cancelled: ['quiet', 'slash', 'Cancelled'],
};

// The API has the oldest attempt first. Whoever asks why a task failed wants the
// last one.
const attemptsOf = (log) => table({
  label: 'Attempts',
  rows: log.toReversed(),
  key: ({ n, endedAt }) => `${n} ${endedAt}`,
  columns: [
    { title: 'Attempt', kind: 'number', cell: ({ n }) => number(n) },
    { title: 'Outcome', kind: 'how', cell: ({ outcome }) => state(...(outcomes[outcome] ?? ['quiet', 'ring', outcome])) },
    { title: 'Ended', kind: 'number', cell: ({ endedAt }) => when(endedAt) },
    { title: 'Ran for', kind: 'number', cell: ranFor },
    { title: 'Worker', kind: 'wide', cell: ({ workerId }) => workerId && named(workerId) },
    { title: 'Error', kind: 'long', cell: ({ error }) => error },
  ],
});

const resultParts = ({ result, error, artifacts }) => [
  result !== undefined && json(JSON.stringify(result), 'the result'),
  error && block(error, 'the error of the result'),
  artifacts?.length > 0 && facts(artifacts.map(({ name, url }) => [name, [named(url), copyButton(url, 'the address')]])),
];

// ---------------------------------------------------------------------- about

function about(found) {
  const { command, metadata = {}, deadLetter } = found;
  const pairs = Object.entries(metadata);
  return [
    section('Details', facts([
      ['Queue', link('queues', { name: command }, named(command))],
      ['Created', when(found.createdAt)],
      ['Changed', when(found.updatedAt)],
      ['Finished', found.finishedAt && when(found.finishedAt)],
      ['Deadline', found.expiresAt && when(found.expiresAt)],
      ['Priority', number(found.priority)],
      ['Attempts', found.maxAttempts ? `${number(found.attempts)} of ${number(found.maxAttempts)}` : number(found.attempts)],
      ['Given back unused', found.deferrals && (found.maxDeferrals ? `${number(found.deferrals)} of ${number(found.maxDeferrals)}` : number(found.deferrals))],
      ['Worker', found.workerId && named(found.workerId)],
      ['Claimed', found.claimedAt && when(found.claimedAt)],
      ['Lease ends', found.leaseUntil && when(found.leaseUntil)],
      ['Concurrency key', found.concurrencyKey && [named(found.concurrencyKey), found.concurrencyLimit && `, at most ${number(found.concurrencyLimit)} at once`]],
      ['Deduplication key', found.deduplicationKey && named(found.deduplicationKey)],
      ['Message', found.messageId && [named(found.messageId), copyButton(found.messageId, 'the ID of the message')]],
      ['Went to', found.recipients?.flat().map((name, i) => [i > 0 && ', ', copyFor(found, name)])],
      ['Webhook', found.webhook && [named(found.webhook), copyButton(found.webhook, 'the webhook')]],
      // The API cannot be asked for the callback of one task.
      ['Callback', found.webhook && found.finishedAt && can('codeq:dlq:manage') && link('callbacks', {}, 'Callbacks that have not arrived')],
      ['Trace', found.traceParent && [named(found.traceParent), copyButton(found.traceParent, 'the trace')]],
      ['Audit', trailOf(found.id)],
    ])),
    pairs.length > 0 && section('Metadata', facts(pairs.map(([key, value]) => [named(key), named(value)]))),
    deadLetter && section('Copy of a dead letter', facts([
      ['Task', [link('tasks', { id: deadLetter.taskId }, named(deadLetter.taskId)), copyButton(deadLetter.taskId, 'the ID')]],
      ['Of the queue', link('queues', { name: deadLetter.sourceCommand }, named(deadLetter.sourceCommand))],
      ['Failed', when(deadLetter.failedAt)],
      ['Attempts', number(deadLetter.attempts)],
      ['Error', deadLetter.error],
      ['Came through', deadLetter.path?.map((name, i) => [i > 0 && ', ', named(name)])],
    ])),
  ];
}

// copyFor leads to the task that another subscription got for the same message.
const copyFor = ({ messageId, subscription }, name) => (
  name === subscription ? named(name) : link('tasks', { id: `${messageId}:${name}` }, named(name))
);

// -------------------------------------------------------------------- changes

function actionsFor(found, self) {
  const open = found.status === 'PENDING' || found.status === 'IN_PROGRESS';
  return [
    found.status === 'FAILED' && can('codeq:dlq:manage') && button('Requeue', (event) => self.change(event, () => requeue(found.id))),
    // The API lets every token cancel the tasks it may create. The console offers
    // it to those who may cancel all of them, so that a token which only reads has
    // nothing to press.
    open && can('codeq:tasks:cancel') && button('Cancel …', () => cancel(found, self), { class: 'danger' }),
    found.status !== 'IN_PROGRESS' && can('codeq:dlq:manage') && button('Delete …', () => remove(found), { class: 'danger' }),
  ];
}

async function requeue(id) {
  await call('POST', ['admin', 'tasks', id, 'requeue']);
  say('Requeued ', named(id), '.');
}

async function cancel({ id, status }, self) {
  const reason = h('input', { type: 'text', maxlength: '500', autocomplete: 'off' });
  const done = await ask({
    title: 'Cancel this task',
    text: [status === 'PENDING'
      ? 'It ends as cancelled, and no worker gets it.'
      : 'Its worker hears of it with its next heartbeat, and decides how the task ends.'],
    fields: [field('Reason', reason, 'Optional. It stays with the task.')],
    word: id,
    action: 'Cancel the task',
    danger: true,
    run: () => call('POST', ['tasks', id, 'cancel'], { body: { reason: reason.value.trim() } }),
  });
  if (done) say(done.status === 'CANCELLED' ? 'Cancelled ' : 'Asked the worker to stop ', named(id), '.');
  self.refresh();
}

async function remove({ id, command, status }) {
  const done = await ask({
    title: 'Delete this task',
    text: ['It is deleted for good, with its result and the log of its attempts.'],
    word: id,
    action: 'Delete the task',
    danger: true,
    run: () => call('DELETE', ['admin', 'tasks', id]),
  });
  if (!done) return;
  say('Deleted ', named(id), '.');
  go(address(...listOf(command, status === 'FAILED' ? 'dlq' : 'ready')));
}
