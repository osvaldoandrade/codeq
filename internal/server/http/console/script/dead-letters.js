import { addressable, call, each } from './api.js';
import { ask, repeat } from './dialog.js';
import { allQueues } from './directory.js';
import { h } from './dom.js';
import { number, plural } from './format.js';
import { button, empty, link, named, state, table, when } from './parts.js';
import { say, screen } from './screen.js';
import { can } from './session.js';
import { taskList } from './task-list.js';

export const deadLetters = (params) => (params.queue ? ofQueue(params) : overview());

// ------------------------------------------------------- queues that have some

function overview() {
  const read = new Map();
  let queues = [];
  return screen({
    title: 'Dead letters',
    async load({ signal, asked, paint }) {
      queues = (await allQueues({ signal, asked })).filter(({ dlq }) => dlq > 0).sort((a, b) => b.dlq - a.dlq);
      paint();
      await each(queues.filter(({ name }) => addressable(name)), async ({ name }) => {
        const [{ dlq }, last] = await Promise.all([call('GET', ['admin', 'queues', name], { signal }), latest(name, signal)]);
        read.set(name, { name, dlq, last });
      });
    },
    render: () => ({
      body: queues.length > 0
        ? list(queues.map((queue) => read.get(queue.name) ?? queue))
        : empty(h('p', {}, 'No queue has a dead letter. A task becomes one when its last attempt has failed, and stays one for 14 days unless the topic says otherwise.')),
    }),
  });
}

// latest is the task of the queue that failed last. A cluster that keeps no list
// of finished tasks yet has none.
async function latest(name, signal) {
  try {
    const { tasks } = await call('GET', ['admin', 'queues', name, 'tasks'], { signal, query: { state: 'failed', limit: 1 } });
    return tasks[0];
  } catch (error) {
    if (error.code === 'feature_unavailable') return undefined;
    throw error;
  }
}

const list = (queues) => table({
  label: 'Queues with dead letters',
  rows: queues,
  key: ({ name }) => name,
  columns: [
    { title: 'Queue', cell: ({ name }) => (addressable(name) ? link('dead-letters', { queue: name }, named(name)) : named(name)) },
    { title: 'Dead letters', kind: 'number', cell: ({ dlq }) => number(dlq) },
    { title: 'Last one', kind: 'number', cell: ({ last }) => when(last?.finishedAt) },
    { title: 'Its error', kind: 'long', cell: ({ last }) => last?.error },
  ],
});

// ------------------------------------------------------ dead letters of a queue

function ofQueue(params) {
  const { queue } = params;
  const requeued = new Set();
  const again = (self) => ({
    title: 'Action',
    kind: 'action',
    cell: ({ id }) => (requeued.has(id)
      ? state('good', 'check', 'Requeued')
      : button('Requeue', (event) => self.change(event, async () => {
        await call('POST', ['admin', 'tasks', id, 'requeue']);
        requeued.add(id);
        self.redraw();
      }), { 'aria-label': `Requeue ${id}` })),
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
      () => call('POST', ['admin', 'queues', queue, 'dlq', 'requeue'], { query: { limit: 1000 } }),
      (answer) => answer.requeued,
      { stopped, told: (n) => progress(`${number(n)} requeued so far`) },
    ),
  });
  if (done) say(`Requeued ${plural(done.done, 'task')} of `, named(queue), done.remaining ? '. Some remain.' : '.');
  self.refresh();
}
