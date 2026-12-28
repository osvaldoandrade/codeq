import { address } from './address.js';
import { call } from './api.js';
import { ask } from './dialog.js';
import { h } from './dom.js';
import { number, plural } from './format.js';
import { button, copyButton, empty, link, named, paging, state, table, when } from './parts.js';
import { say, screen } from './screen.js';

// The callbacks that have not arrived (docs/callbacks.md). The server tells the webhook
// of a task how the task has ended, and tries for a day. What it gives up after that
// stays with the task, until somebody has it sent again or the task is gone.

const states = [['failed', 'Given up'], ['pending', 'On their way']];

const pageSize = 50;

const path = ['admin', 'callbacks'];

export function callbacks(params) {
  const chosen = params.state === 'pending' ? 'pending' : 'failed';
  // The rows whose callback somebody has sent again. One that the server gives up once
  // more comes with a later answer, in a row of its own.
  const sent = new WeakSet();
  return screen({
    title: 'Callbacks',
    load: ({ signal }) => call('GET', path, { signal, query: { state: chosen, limit: pageSize, cursor: params.cursor } }),
    render({ callbacks: listed, nextCursor }, self) {
      const left = listed.filter((one) => !sent.has(one));
      return {
        actions: chosen === 'failed' && left.length > 1 && button('Send all of these again …', () => sendAll(left, sent, self)),
        tabs: tabs(chosen),
        body: [
          listed.length > 0 ? overview(chosen, listed, (one) => again(one, sent, self)) : nothing(chosen, params.cursor),
          paging('callbacks', params, nextCursor),
        ],
      };
    },
  });
}

const tabs = (chosen) => h('nav', { class: 'tabs', 'aria-label': 'States' }, states.map(([key, title]) => h(
  'a', { href: address('callbacks', { state: key === 'failed' ? '' : key }), 'aria-current': key === chosen && 'page' }, title,
)));

// ---------------------------------------------------------------------- list

// How the task has ended, which is what the callback tells.
const ends = {
  'task.completed': ['good', 'check', 'Completed'],
  'task.failed': ['bad', 'cross', 'Failed'],
  'task.dead_lettered': ['bad', 'cross', 'Dead letter'],
  'task.cancelled': ['quiet', 'slash', 'Cancelled'],
  'task.expired': ['quiet', 'clock', 'Expired'],
};

const about = [
  { title: 'Task', cell: ({ taskId }) => [link('tasks', { id: taskId }, named(taskId)), copyButton(taskId, 'the ID')] },
  // On a narrow screen the ID of a task leaves no room for its state next to it.
  { title: 'Outcome', kind: 'wide', cell: ({ type }) => state(...(ends[type] ?? ['quiet', 'ring', type])) },
  { title: 'Queue', kind: 'wide', cell: ({ command }) => named(command) },
  { title: 'Webhook', kind: 'long most', cell: ({ webhook }) => webhook },
  { title: 'Last error', kind: 'long', cell: ({ lastError }) => lastError },
];

const columns = {
  failed: (action) => [
    ...about,
    { title: 'Last attempt', kind: 'number', cell: ({ lastAttemptAt }) => when(lastAttemptAt) },
    { title: 'Action', kind: 'action', cell: action },
  ],
  pending: () => [
    ...about,
    { title: 'Attempts', kind: 'number', cell: ({ attempts }) => number(attempts) },
    { title: 'Next attempt', kind: 'number', cell: ({ nextAttemptAt }) => when(nextAttemptAt) },
  ],
};

const overview = (chosen, listed, action) => table({
  label: chosen === 'failed' ? 'Callbacks that were given up' : 'Callbacks on their way',
  rows: listed,
  key: ({ id }) => id,
  columns: columns[chosen](action),
});

function nothing(chosen, later) {
  if (later) return empty(h('p', {}, 'The list ends here.'));
  return empty(h('p', {}, chosen === 'pending'
    ? 'No callback is on its way. One is listed here from the end of its task until the webhook has accepted it.'
    : 'No callback was given up. The server gives one up when the webhook has not accepted it for a day, unless it is set up otherwise, and at once when it may not call that webhook.'));
}

// ------------------------------------------------------------------- changes

const send = ({ id }, options) => call('POST', [...path, id, 'redeliver'], options);

const again = (one, sent, self) => (sent.has(one)
  ? state('good', 'check', 'On its way')
  : button('Send again', (event) => self.change(event, async () => {
    await send(one);
    sent.add(one);
    self.redraw();
  }), { 'aria-label': `Send the callback of ${one.taskId} again` }));

// sendAll goes through what is on the page, because the API takes one at a time.
async function sendAll(left, sent, self) {
  let count = 0;
  const done = await ask({
    title: `Send ${number(left.length)} callbacks again`,
    text: ['These are the ones on this page. Each webhook gets the event that it has missed, with the same ID, and the server tries for as long as it did before.'],
    action: 'Send them again',
    long: true,
    async run({ progress, stopped }) {
      for (const one of left.filter((row) => !sent.has(row))) {
        if (stopped()) break;
        try {
          await send(one, { bulk: true });
          count += 1;
        } catch (error) {
          // It has arrived since, or its task is gone.
          if (error.status !== 404) throw error;
        }
        sent.add(one);
        progress(`${number(count)} sent again so far`);
      }
      return true;
    },
  });
  if (done) say(`Sent ${plural(count, 'callback')} again.`);
  self.refresh();
}
