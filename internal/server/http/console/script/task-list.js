import { address, go } from './address.js';
import { call } from './api.js';
import { h } from './dom.js';
import { number, span } from './format.js';
import { button, copyButton, empty, field, link, named, table, when } from './parts.js';
import { screen } from './screen.js';

// A list of the tasks of one queue in one state, a page at a time. The address has
// the queue, the state, the metadata that the tasks have to have and the place in
// the list, so it can be sent to somebody.

// The states in the order of a task's life. The API has one more, failed: a failed
// task is always a dead letter.
export const states = [
  ['ready', 'Ready'], ['inProgress', 'In progress'], ['delayed', 'Delayed'],
  ['dlq', 'Dead letters'], ['completed', 'Completed'], ['cancelled', 'Cancelled'],
];

export const listOf = (queue, state, more) => (state === 'dlq' ? ['dead-letters', { queue, ...more }] : ['tasks', { queue, state, ...more }]);

const pageSize = 50;

const marker = 'metadata.';

const filtersOf = (params) => Object.entries(params).filter(([name]) => name.startsWith(marker));

// ------------------------------------------------------------------- columns

const attempts = ({ attempts: made, maxAttempts: allowed }) => (allowed ? `${number(made)} of ${number(allowed)}` : number(made));

// The last run of a task that has ended.
export const lastRun = ({ attemptLog = [] }) => attemptLog.at(-1);

export function ranFor(attempt) {
  if (!attempt?.claimedAt || !attempt.endedAt) return undefined;
  return span(new Date(attempt.endedAt) - new Date(attempt.claimedAt));
}

const metadata = ({ metadata: pairs }) => pairs && Object.entries(pairs).map(([key, value]) => `${key}=${value}`).join(', ');

const columns = {
  id: { title: 'Task', cell: ({ id }) => [link('tasks', { id }, named(id)), copyButton(id, 'the ID')] },
  created: { title: 'Created', kind: 'number', cell: ({ createdAt }) => when(createdAt) },
  finished: { title: 'Finished', kind: 'number', cell: ({ finishedAt, updatedAt }) => when(finishedAt ?? updatedAt) },
  failed: { title: 'Failed', kind: 'number', cell: ({ finishedAt, updatedAt }) => when(finishedAt ?? updatedAt) },
  claimed: { title: 'Claimed', kind: 'number', cell: ({ claimedAt }) => when(claimedAt) },
  lease: { title: 'Lease ends', kind: 'number', cell: ({ leaseUntil }) => when(leaseUntil) },
  worker: { title: 'Worker', kind: 'wide', cell: ({ workerId }) => workerId && named(workerId) },
  priority: { title: 'Priority', kind: 'number', cell: ({ priority }) => number(priority) },
  attempts: { title: 'Attempts', kind: 'number', cell: attempts },
  took: { title: 'Ran for', kind: 'number', cell: (task) => ranFor(lastRun(task)) },
  key: { title: 'Concurrency key', kind: 'wide', cell: ({ concurrencyKey }) => concurrencyKey && named(concurrencyKey) },
  progress: { title: 'Progress', kind: 'long', cell: ({ progress }) => progress !== undefined && JSON.stringify(progress) },
  error: { title: 'Error', kind: 'long most', cell: ({ error }) => error },
  reason: { title: 'Reason', kind: 'long', cell: ({ error }) => error },
  metadata: { title: 'Metadata', kind: 'long', cell: metadata },
};

const columnsOf = {
  ready: ['id', 'created', 'priority', 'attempts', 'key', 'metadata'],
  inProgress: ['id', 'worker', 'claimed', 'lease', 'attempts', 'key', 'progress', 'metadata'],
  delayed: ['id', 'created', 'priority', 'attempts', 'key', 'metadata'],
  dlq: ['id', 'error', 'failed', 'attempts', 'metadata'],
  completed: ['id', 'finished', 'took', 'attempts', 'metadata'],
  cancelled: ['id', 'reason', 'finished', 'attempts', 'metadata'],
};

// What an empty list says: that there is nothing, and what makes a task appear.
const absent = {
  ready: ['No task of ', ' is ready. A task is ready when it is created without a delay, or when its delay has passed.'],
  inProgress: ['No task of ', ' is in progress. A task is in progress while a worker holds it.'],
  delayed: ['No task of ', ' is delayed. A task is delayed when it is created for later, and while it waits for its next attempt.'],
  dlq: ['No task of ', ' is a dead letter. A task becomes one when its last attempt has failed.'],
  completed: ['No completed task of ', ' is kept. One is listed for a day after its end, unless the topic says otherwise.'],
  cancelled: ['No cancelled task of ', ' is kept. One is listed for a day after its end, unless the topic says otherwise.'],
};

// ---------------------------------------------------------------------- tools

// tabs leads to the lists of the other states. What the statistics count has its
// number.
const tabs = (queue, current, stats = {}) => h('nav', { class: 'tabs', 'aria-label': 'States' }, states.map(([key, title]) => h(
  'a', { href: address(...listOf(queue, key)), 'aria-current': key === current && 'page' },
  title, stats[key] !== undefined && [' ', h('span', { class: 'count' }, number(stats[key]))],
)));

// filter is the form that adds one pair of metadata, with a button for each that is
// there already.
function filter(view, params) {
  const { cursor, ...kept } = params;
  const key = h('input', { type: 'text', required: true, maxlength: '64', autocomplete: 'off', spellcheck: 'false' });
  const value = h('input', { type: 'text', maxlength: '256', autocomplete: 'off', spellcheck: 'false' });
  const submit = (event) => {
    event.preventDefault();
    go(address(view, { ...kept, [marker + key.value.trim()]: value.value }));
  };
  const without = (name) => () => go(address(view, { ...kept, [name]: undefined }));
  return h(
    'form', { class: 'tools', onsubmit: submit },
    field('Metadata key', key), field('Value', value), h('button', { type: 'submit' }, 'Filter'),
    filtersOf(params).map(([name, wanted]) => button(
      [named(`${name.slice(marker.length)}=${wanted}`), ' ×'], without(name),
      { class: 'chip', 'aria-label': `Remove the filter ${name.slice(marker.length)}=${wanted}` },
    )),
  );
}

// --------------------------------------------------------------------- screen

// taskList makes the screen. source are the states of the API to ask for, the next
// one when the server cannot list the one before. extra adds columns, and actions
// makes the buttons.
export function taskList({ view, title, trail, params, queue, state, source = [state], extra = () => [], actions = () => [] }) {
  const filters = filtersOf(params);
  const path = ['admin', 'queues', queue];
  return screen({
    title,
    trail,
    tools: filter(view, params),
    async load({ signal }) {
      const page = (from) => call('GET', [...path, 'tasks'], {
        signal, query: { state: from, limit: pageSize, cursor: params.cursor, ...Object.fromEntries(filters) },
      });
      const [stats, listed] = await Promise.all([call('GET', path, { signal }), firstOf(source, page)]);
      return { stats, ...listed };
    },
    render({ stats, tasks, nextCursor }, self) {
      const shown = columnsOf[state].map((name) => columns[name])
        .filter((column) => column !== columns.key || tasks.some((task) => task.concurrencyKey));
      const rows = tasks.length > 0 && table({
        label: `Tasks of ${queue}`, rows: tasks, key: ({ id }) => id, columns: [...shown, ...extra(self)],
      });
      return {
        actions: actions(stats, self, filters.length > 0),
        tabs: tabs(queue, state, stats),
        body: [
          rows || nothing({ queue, state, filtered: filters.length > 0, more: nextCursor, later: params.cursor }),
          paging(view, params, nextCursor),
        ],
      };
    },
  });
}

async function firstOf([state, ...others], page) {
  try {
    return await page(state);
  } catch (error) {
    if (error.code === 'feature_unavailable' && others.length > 0) return firstOf(others, page);
    throw error;
  }
}

function nothing({ queue, state, filtered, more, later }) {
  if (more) return empty(h('p', {}, 'None of the tasks the server has looked at so far has this metadata. The next page goes on.'));
  if (later) return empty(h('p', {}, 'The list ends here.'));
  if (filtered) return empty(h('p', {}, 'No task in this list has this metadata.'));
  const [before, after] = absent[state];
  return empty(h('p', {}, before, named(queue), after));
}

function paging(view, params, next) {
  const { cursor, ...first } = params;
  if (!cursor && !next) return undefined;
  return h(
    'nav', { class: 'paging', 'aria-label': 'Pages' },
    cursor && link(view, first, 'First page'), next && link(view, { ...params, cursor: next }, 'Next page'),
  );
}
