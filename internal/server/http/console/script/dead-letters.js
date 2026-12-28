import { addressable, call } from './api.js';
import { ask, repeat } from './dialog.js';
import { h } from './dom.js';
import { number, plural } from './format.js';
import { askForRows, button, empty, link, named, state, table, when } from './parts.js';
import { allQueues, lastFailure } from './queue-data.js';
import { say, screen } from './screen.js';
import { can } from './session.js';
import { taskList } from './task-list.js';

export const deadLetters = (params) => (params.queue ? ofQueue(params) : overview());

// ------------------------------------------------------- queues that have some

function overview() {
  let queues = [];
  // The task that failed last, by the name of the queue. Each takes a request, so
  // only the rows in view get one.
  let last = new Map();
  const self = screen({
    title: 'Dead letters',
    follow: true,
    async load({ signal, moved, paint }) {
      if (!moved) {
        const first = queues.length === 0;
        queues = (await allQueues({ signal, asked: true })).filter(({ dlq }) => dlq > 0).sort((a, b) => b.dlq - a.dlq);
        last = new Map();
        // What is in view is known once the rows are there.
        if (first) paint();
      }
      await askForRows(self.element, { known: last, get: (name) => addressable(name) && lastFailure(name, signal), paint });
    },
    render: () => ({
      body: queues.length > 0
        ? list(queues, last)
        : empty(h('p', {}, 'No queue has a dead letter. A task becomes one when its last attempt has failed, and stays one for 14 days unless the policy of its queue says otherwise.')),
    }),
  });
  return self;
}

const list = (queues, last) => table({
  label: 'Queues with dead letters',
  rows: queues,
  key: ({ name }) => name,
  columns: [
    { title: 'Queue', cell: ({ name }) => (addressable(name) ? link('dead-letters', { queue: name }, named(name)) : named(name)) },
    { title: 'Dead letters', kind: 'number', cell: ({ dlq }) => number(dlq) },
    { title: 'Last one', kind: 'number', cell: ({ name }) => when(last.get(name)?.finishedAt) },
    { title: 'Its error', kind: 'long', cell: ({ name }) => last.get(name)?.error },
  ],
});

// ------------------------------------------------------ dead letters of a queue

function ofQueue(params) {
  const { queue } = params;
  // The rows whose task somebody has requeued. One that fails again comes with a later
  // answer, in a row of its own.
  const requeued = new WeakSet();
  const again = (self) => ({
    title: 'Action',
    kind: 'action',
    cell: (task) => (requeued.has(task)
      ? state('good', 'check', 'Requeued')
      : button('Requeue', (event) => self.change(event, async () => {
        await call('POST', ['admin', 'tasks', task.id, 'requeue']);
        requeued.add(task);
        self.redraw();
      }), { 'aria-label': `Requeue ${task.id}` })),
  });
  return taskList({
    view: 'dead-letters',
    title: ['Dead letters of ', named(queue)],
    trail: ['dead-letters', {}, 'Dead letters'],
    params,
    queue,
    state: 'dlq',
    // The finished tasks come with the last one first. The dead-letter queue itself
    // is in the order of the IDs, and all there is before cluster version 2.
    source: ['failed', 'dlq'],
    extra: (self) => (can('codeq:dlq:manage') ? [again(self)] : []),
    actions: (stats, self, filtered) => can('codeq:dlq:manage') && stats.dlq > 0
      && [button('Requeue all …', () => requeueAll(queue, stats.dlq, self, filtered))],
  });
}

async function requeueAll(queue, count, self, filtered) {
  const done = await ask({
    title: ['Requeue the dead letters of ', named(queue)],
    text: [
      `All ${number(count)} go back to the queue${filtered ? ', whatever the filter shows' : ''}. Each of them runs as if it was new: without its attempts, its error and its result.`,
    ],
    action: 'Requeue all of them',
    long: true,
    run: ({ progress, stopped }) => repeat(
      () => call('POST', ['admin', 'queues', queue, 'dlq', 'requeue'], { query: { limit: 1000 }, bulk: true }),
      (answer) => answer.requeued,
      { stopped, told: (n) => progress(`${number(n)} requeued so far`) },
    ),
  });
  if (done) say(`Requeued ${plural(done.done, 'task')} of `, named(queue), done.remaining ? '. Some remain.' : '.');
  self.refresh();
}
