import { address, go, rename } from './address.js';
import { deadLetters } from './dead-letters.js';
import { h } from './dom.js';
import { choice, field, named, section } from './parts.js';
import { allQueues } from './queue-data.js';
import { screen } from './screen.js';
import { can } from './session.js';
import { listOf, states, taskList } from './task-list.js';
import { task } from './task.js';

export function tasks(params) {
  if (params.id) return task(params.id);
  if (!params.queue) return chooser();
  // Failed tasks are the dead letters, and those have a view of their own.
  if (params.state === 'dlq' || params.state === 'failed') {
    const { state: failed, ...rest } = params;
    rename(address('dead-letters', rest));
    return deadLetters(rest);
  }
  const state = states.some(([key]) => key === params.state) ? params.state : 'ready';
  return taskList({
    view: 'tasks', title: ['Tasks of ', named(params.queue)], trail: ['queues', { name: params.queue }, named(params.queue)],
    params: { ...params, state }, queue: params.queue, state,
  });
}

// ---------------------------------------------------------------- the choice

// chooser is the view without a task and without a queue: it asks for one.
const chooser = () => screen({
  title: 'Tasks',
  refreshes: 'never',
  render: () => ({
    body: [
      section('Open a task', opener()),
      section('List the tasks of a queue', can('codeq:queues:read')
        ? lister()
        : h('p', { class: 'hint' }, 'This takes a token with the scope ', named('codeq:queues:read'), '.')),
    ],
  }),
});

function opener() {
  const id = h('input', { type: 'text', required: true, autocomplete: 'off', spellcheck: 'false', class: 'name' });
  const submit = (event) => {
    event.preventDefault();
    go(address('tasks', { id: id.value.trim() }));
  };
  return h('form', { class: 'tools', onsubmit: submit }, field('ID of the task', id), h('button', { type: 'submit' }, 'Open'));
}

function lister() {
  const queue = queueInput();
  const state = choice(states, 'ready');
  const submit = (event) => {
    event.preventDefault();
    go(address(...listOf(queue.control.value.trim(), state.value)));
  };
  return h(
    'form', { class: 'tools', onsubmit: submit },
    field('Queue', queue.control), queue.names, field('State', state), h('button', { type: 'submit' }, 'List'),
  );
}

// queueInput asks for a queue and offers the names of those that hold tasks. It
// reads them when somebody comes to the input, because the server has work with
// them.
export function queueInput() {
  const names = h('datalist', { id: 'queue-names' });
  const control = h('input', { type: 'text', required: true, list: 'queue-names', autocomplete: 'off', spellcheck: 'false', class: 'name' });
  control.addEventListener('focus', async () => {
    // Without the names the input still works.
    const known = await allQueues().catch(() => []);
    names.replaceChildren(...known.map(({ name }) => h('option', { value: name })));
  }, { once: true });
  return { control, names };
}
