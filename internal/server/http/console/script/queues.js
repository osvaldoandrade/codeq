import { address, rename } from './address.js';
import { addressable, call } from './api.js';
import { trailOf } from './audit.js';
import { condition } from './condition.js';
import { ask, repeat } from './dialog.js';
import { h } from './dom.js';
import { number, plural } from './format.js';
import { askForRows, block, button, copyButton, empty, facts, field, link, named, section, state, table, when } from './parts.js';
import { allQueues, lastFailure, nextTask, readQueue, subscriptionOf, topicOf } from './queue-data.js';
import { say, screen } from './screen.js';
import { can } from './session.js';

export const queues = (params) => (params.name ? queue(params.name) : list(params));

// The states a task can wait or work in, in the order of its life.
const depths = [['ready', 'Ready'], ['inProgress', 'In progress'], ['delayed', 'Delayed'], ['dlq', 'Dead letters']];

const amount = (n) => h('span', { class: n === 0 && 'zero' }, number(n));

const shortly = ({ tone, sign, word }) => state(tone, sign, word);

// ------------------------------------------------------------- all the queues

const orders = {
  name: (a, b) => a.name.localeCompare(b.name),
  ...Object.fromEntries(depths.map(([key]) => [key, (a, b) => b[key] - a[key] || a.name.localeCompare(b.name)])),
};

// More rows than this take a browser too long, and a person too.
const most = 500;

function list({ sort = 'name', filter = '' }) {
  const order = orders[sort] ?? orders.name;
  const wanted = h('input', { type: 'search', value: filter, autocomplete: 'off', spellcheck: 'false' });
  let all = [];
  // The task that is claimed next, by the name of the queue. The list of queues does
  // not have it, and each takes a request, so only the rows in view get one.
  let next = new Map();

  const matching = () => all.filter(({ name }) => name.includes(wanted.value.trim().toLowerCase()));

  const self = screen({
    title: 'Queues',
    tools: h('div', { class: 'tools' }, field('Filter by name', wanted)),
    follow: true,
    async load({ signal, moved, paint }) {
      if (!moved) {
        const first = all.length === 0;
        all = (await allQueues({ signal, asked: true })).toSorted(order);
        next = new Map();
        // What is in view is known once the rows are there.
        if (first) paint();
      }
      const waiting = new Set(all.filter(({ name, ready }) => ready > 0 && addressable(name)).map(({ name }) => name));
      await askForRows(self.element, { known: next, get: (name) => waiting.has(name) && nextTask(name, signal), paint });
    },
    render() {
      const rows = matching();
      if (rows.length === 0) return { body: nothing(all.length, wanted.value.trim()) };
      return { body: [totals(rows), overview(rows.slice(0, most), { next, sort, filter: wanted.value }), tooMany(rows.length)] };
    },
  });

  wanted.addEventListener('input', () => {
    rename(address('queues', { sort: sort === 'name' ? '' : sort, filter: wanted.value }));
    self.redraw();
    self.move();
  });
  return self;
}

function overview(rows, { next, sort, filter }) {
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
      { title: 'State', kind: 'how', cell: (row) => shortly(condition(row, next.get(row.name))) },
      ...depths.map(([key, title]) => ({ title, kind: 'number', ...by(key), cell: (row) => amount(row[key]) })),
      { title: 'Next task created', kind: 'number wide', cell: ({ name }) => when(next.get(name)?.createdAt) },
    ],
  });
}

function totals(rows) {
  const sum = (key) => rows.reduce((total, row) => total + row[key], 0);
  return h('p', { class: 'hint' }, `${plural(rows.length, 'queue')} with ${depths.map(([key, title]) => `${number(sum(key))} ${title.toLowerCase()}`).join(', ')}`);
}

const tooMany = (count) => count > most && h('p', { class: 'hint' }, `These are the first ${number(most)} of ${number(count)} queues. Filter by name to find another one.`);

function nothing(others, name) {
  if (name === '') return empty(h('p', {}, 'There is no queue. One appears here with its first task, and is gone when no task of it waits, is in progress or is a dead letter, unless it is paused.'));
  return empty(
    h('p', {}, others > 0 ? 'No queue in this list has this in its name.' : 'There is no queue.'),
    addressable(name) && h('p', {}, link('queues', { name }, 'Open the queue ', named(name))),
  );
}

// ----------------------------------------------------------------- one queue

const listOf = (name, key) => (key === 'dlq' ? ['dead-letters', { queue: name }] : ['tasks', { queue: name, state: key }]);

const queue = (name) => screen({
  title: name,
  named: true,
  trail: ['queues', {}, 'Queues'],
  async load({ signal }) {
    const stats = await readQueue(name, signal);
    return { ...stats, last: stats.dlq > 0 && await lastFailure(name, signal) };
  },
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
      body: [figures(stats), h('p', { class: 'sentence' }, how.sentence), limits(stats), next(stats.next), lastOne(stats.last), elsewhere(name)],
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

const taskLink = ({ id }) => [link('tasks', { id }, named(id)), copyButton(id, 'the ID')];

const next = (task) => task && section('Next to be claimed', facts([
  ['Task', taskLink(task)], ['Created', when(task.createdAt)], ['Priority', number(task.priority)],
]));

const lastOne = (task) => task && section('Last dead letter', facts([
  ['Task', taskLink(task)], ['Failed', when(task.finishedAt)], ['Error', task.error && block(task.error, 'the error')],
]));

const elsewhere = (name) => section('More of this queue', h('ul', { class: 'links' }, [
  h('li', {}, link('tasks', { queue: name, state: 'completed' }, 'Completed tasks')),
  h('li', {}, link('tasks', { queue: name, state: 'cancelled' }, 'Cancelled tasks')),
  policyOf(name),
  h('li', {}, trailOf(name)),
]));

// policyOf leads to what governs the queue.
function policyOf(name) {
  const of = subscriptionOf(name);
  if (of) return h('li', {}, link('topics', { name: of.topic, subscription: of.name }, 'Subscription of the topic'));
  return topicOf(name) && h('li', {}, link('topics', { name: topicOf(name) }, 'Policy of the topic'));
}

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
      const request = () => call('POST', ['admin', 'queues', name, 'purge'], { query: { state: chosen, limit: 1000 }, bulk: true });
      return repeat(request, (answer) => answer.purged, { stopped, told: (n) => progress(`${number(n)} deleted so far`) });
    },
  });
  if (done) say(`Deleted ${plural(done.done, 'task')} of `, named(name), done.remaining ? '. Some remain.' : '.');
  self.refresh();
}
