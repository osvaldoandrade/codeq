import { address, rename } from './address.js';
import { addressable, call, each } from './api.js';
import { condition } from './condition.js';
import { ask, repeat } from './dialog.js';
import { allQueues, topicOf } from './directory.js';
import { h } from './dom.js';
import { number, plural } from './format.js';
import { button, copyButton, empty, facts, field, link, named, section, state, table, when } from './parts.js';
import { say, screen } from './screen.js';
import { can } from './session.js';

export const queues = (params) => (params.name ? queue(params.name) : list(params));

// The states a task can wait or work in, in the order of its life.
const depths = [['ready', 'Ready'], ['inProgress', 'In progress'], ['delayed', 'Delayed'], ['dlq', 'Dead letters']];

const amount = (n) => h('span', { class: n === 0 && 'zero' }, number(n));

const shortly = ({ tone, sign, word }) => state(tone, sign, word);

// readQueue asks how a queue is doing, and for the task that is claimed next.
export async function readQueue(name, signal) {
  const path = ['admin', 'queues', name];
  const stats = await call('GET', path, { signal });
  if (stats.ready === 0) return { ...stats, name };
  const { tasks } = await call('GET', [...path, 'tasks'], { signal, query: { state: 'ready', limit: 1 } });
  return { ...stats, name, next: tasks[0] };
}

// ------------------------------------------------------------- all the queues

const orders = {
  name: (a, b) => a.name.localeCompare(b.name),
  ...Object.fromEntries(depths.map(([key]) => [key, (a, b) => b[key] - a[key] || a.name.localeCompare(b.name)])),
};

// More rows than this take a browser too long, and a person too.
const most = 500;

// The rows that are in view. Only they are kept up to date, because the server
// counts the tasks of a queue one by one.
const inView = (element) => [...element.querySelectorAll('tbody tr')].filter((row) => {
  const { top, bottom } = row.getBoundingClientRect();
  return bottom > 0 && top < innerHeight;
}).map((row) => row.dataset.key);

function list({ sort = 'name', filter = '' }) {
  const order = orders[sort] ?? orders.name;
  const wanted = h('input', { type: 'search', value: filter, autocomplete: 'off', spellcheck: 'false' });
  const read = new Map();
  let names = [];

  // What the per-queue route says is newer than the list and says more.
  const matching = () => names
    .filter((queue) => queue.name.includes(wanted.value.trim().toLowerCase()))
    .map((queue) => read.get(queue.name) ?? queue);

  const self = screen({
    title: 'Queues',
    tools: h('div', { class: 'tools' }, field('Filter by name', wanted)),
    follow: true,
    // The names come once, and again with the button. After that only the rows that
    // are in view are asked for, each by itself.
    async load({ signal, asked, paint }) {
      names = (await allQueues({ signal, asked })).toSorted(order);
      if (asked) read.clear();
      paint();
      await each(inView(self.element).filter(addressable), async (name) => {
        read.set(name, await readQueue(name, signal));
      });
    },
    render() {
      const rows = matching();
      if (rows.length === 0) return { body: nothing(names.length, wanted.value.trim()) };
      return { body: [totals(rows), overview(rows.slice(0, most), sort, wanted.value), tooMany(rows.length)] };
    },
  });

  wanted.addEventListener('input', () => {
    rename(address('queues', { sort: sort === 'name' ? '' : sort, filter: wanted.value }));
    self.redraw();
    self.refresh();
  });
  return self;
}

function overview(rows, sort, filter) {
  const by = (key) => ({
    sort: address('queues', { sort: key === 'name' ? '' : key, filter }),
    sorted: sort === key && (key === 'name' ? 'ascending' : 'descending'),
  });
  return table({
    label: 'Queues',
    rows,
    key: ({ name }) => name,
    columns: [
      { title: 'Queue', ...by('name'), cell: ({ name }) => (addressable(name) ? link('queues', { name }, named(name)) : named(name)) },
      // The list of all queues does not say whether one is paused.
      { title: 'State', cell: (row) => ('paused' in row ? shortly(condition(row, row.next)) : '…') },
      ...depths.map(([key, title]) => ({ title, kind: 'number', ...by(key), cell: (row) => amount(row[key]) })),
      { title: 'Next task created', kind: 'number', cell: ({ next: task }) => when(task?.createdAt) },
    ],
  });
}

function totals(rows) {
  const sum = (key) => rows.reduce((total, row) => total + row[key], 0);
  return h('p', { class: 'hint' }, `${plural(rows.length, 'queue')} with ${depths.map(([key, title]) => `${number(sum(key))} ${title.toLowerCase()}`).join(', ')}`);
}

const tooMany = (count) => count > most && h('p', { class: 'hint' }, `These are the first ${number(most)} of ${number(count)} queues. Filter by name to find another one.`);

function nothing(others, name) {
  if (name === '') return empty(h('p', {}, 'No queue holds a task. A queue appears here with its first task, and is gone when no task of it waits, is in progress or has failed.'));
  return empty(
    h('p', {}, others > 0 ? 'No queue that holds a task has this in its name.' : 'No queue holds a task.'),
    addressable(name) && h('p', {}, link('queues', { name }, 'Open the queue ', named(name))),
  );
}

// ----------------------------------------------------------------- one queue

const listOf = (name, key) => (key === 'dlq' ? ['dead-letters', { queue: name }] : ['tasks', { queue: name, state: key }]);

const queue = (name) => screen({
  title: name,
  named: true,
  trail: ['queues', {}, 'Queues'],
  load: ({ signal }) => readQueue(name, signal),
  render(stats, self) {
    const how = condition(stats, stats.next);
    return {
      state: shortly(how),
      actions: can('codeq:queues:manage') && [
        stats.paused
          ? button('Resume', (event) => self.change(event, () => resume(name)))
          : button('Pause …', () => pause(name, self)),
        button('Purge …', () => purge(name, stats, self), { class: 'danger' }),
      ],
      body: [figures(stats), h('p', { class: 'sentence' }, how.sentence), limits(stats), next(stats.next), elsewhere(name)],
    };
  },
});

const figures = (stats) => h('ul', { class: 'figures' }, depths.map(([key, title]) => h(
  'li', {}, link(...listOf(stats.name, key), h('span', { class: 'label' }, title), ' ', h('span', { class: 'value' }, amount(stats[key]))),
)));

function limits(stats) {
  const of = (n, most) => most && `${number(n)} of ${number(most)}`;
  const known = [
    ['Tasks in progress', of(stats.inFlight, stats.maxInFlight)],
    ['In all queues of the tenant', of(stats.tenantInFlight, stats.tenantMaxInFlight)],
    ['Tasks per second', stats.maxDispatchPerSecond && `at most ${number(stats.maxDispatchPerSecond)}`],
    ['Ready, and waiting for their key', stats.parked && number(stats.parked)],
    ['Delayed, and holding their key', stats.held && number(stats.held)],
  ].filter(([, value]) => value);
  return known.length > 0 && section('Limits', facts(known));
}

const next = (task) => task && section('Next to be claimed', facts([
  ['Task', [link('tasks', { id: task.id }, named(task.id)), copyButton(task.id, 'the ID')]],
  ['Created', when(task.createdAt)],
  ['Priority', number(task.priority)],
]));

const elsewhere = (name) => section('More of this queue', h('ul', { class: 'links' }, [
  h('li', {}, link('tasks', { queue: name, state: 'completed' }, 'Completed tasks')),
  h('li', {}, link('tasks', { queue: name, state: 'failed' }, 'Failed tasks')),
  h('li', {}, link('tasks', { queue: name, state: 'cancelled' }, 'Cancelled tasks')),
  can('codeq:admin') && topicOf(name) && h('li', {}, link('topics', { name: topicOf(name) }, 'Policy of the topic')),
]));

// ------------------------------------------------------------------- changes

async function resume(name) {
  await call('POST', ['admin', 'queues', name, 'resume']);
  say('Resumed ', named(name), '.');
}

async function pause(name, self) {
  const reason = h('input', { type: 'text', maxlength: '500', autocomplete: 'off' });
  const done = await ask({
    title: ['Pause ', named(name)],
    text: ['Workers get no task of this queue until somebody resumes it. New tasks are accepted, and what is in progress goes on.'],
    fields: [field('Reason', reason, 'Optional. Whoever opens this queue sees it.')],
    action: 'Pause',
    run: () => call('POST', ['admin', 'queues', name, 'pause'], { body: { reason: reason.value.trim() } }),
  });
  if (done) say('Paused ', named(name), '.');
  self.refresh();
}

async function purge(name, stats, self) {
  const waiting = depths.filter(([key]) => key !== 'inProgress');
  const first = (waiting.find(([key]) => stats[key] > 0) ?? waiting[0])[0];
  const choices = waiting.map(([key, title]) => h(
    'label', { class: 'choice' }, h('input', { type: 'radio', name: 'state', value: key, checked: key === first }), `${title} (${number(stats[key])})`,
  ));
  const fields = h('fieldset', {}, h('legend', {}, 'Tasks to delete'), choices);
  const done = await ask({
    title: ['Purge ', named(name)],
    text: [
      'The tasks are deleted for good, with their results. Nobody can bring them back.',
      stats.paused ? 'Tasks that arrive meanwhile are deleted too.' : 'Tasks that arrive meanwhile are deleted too, and workers go on claiming, because the queue is not paused.',
    ],
    fields: [fields],
    word: name,
    action: 'Delete the tasks',
    danger: true,
    long: true,
    run({ progress, stopped }) {
      const chosen = fields.querySelector('input:checked').value;
      const request = () => call('POST', ['admin', 'queues', name, 'purge'], { query: { state: chosen, limit: 1000 } });
      return repeat(request, (answer) => answer.purged, { stopped, told: (n) => progress(`${number(n)} deleted so far`) });
    },
  });
  if (done) say(`Deleted ${plural(done.done, 'task')} of `, named(name), done.remaining ? '. Some remain.' : '.');
  self.refresh();
}
