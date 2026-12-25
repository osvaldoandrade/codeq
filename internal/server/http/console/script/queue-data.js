import { call } from './api.js';
import { who } from './session.js';

// What the API says about queues, for the views that show it.

const lifetime = 60_000;
let answered = { at: -Infinity };

// allQueues lists the queues with their depths. The API knows them from the tasks:
// a queue is there while it holds one that waits, is in progress or has failed.
//
// The server reads all of those tasks for the answer, so the console keeps it for a
// while, and asks again before that only when somebody wants it to.
export async function allQueues({ signal, asked } = {}) {
  if (asked || Date.now() - answered.at > lifetime || answered.of !== who()) {
    const counts = await call('GET', ['admin', 'queues'], { signal });
    answered = { at: Date.now(), of: who(), queues: sum(counts) };
  }
  return answered.queues;
}

// readQueue asks how a queue is doing, and for the task that is claimed next.
export async function readQueue(name, signal) {
  const path = ['admin', 'queues', name];
  const stats = await call('GET', path, { signal });
  if (stats.ready === 0) return { ...stats, name };
  const { tasks } = await call('GET', [...path, 'tasks'], { signal, query: { state: 'ready', limit: 1 } });
  return { ...stats, name, next: tasks[0] };
}

// lastFailure asks for the task of a queue that failed last. A cluster that keeps
// no list of finished tasks yet has none.
export async function lastFailure(name, signal) {
  try {
    const { tasks } = await call('GET', ['admin', 'queues', name, 'tasks'], { signal, query: { state: 'failed', limit: 1 } });
    return tasks[0];
  } catch (error) {
    if (error.code === 'feature_unavailable') return undefined;
    throw error;
  }
}

// topicOf returns the name of the topic that governs a queue: the queue may have it
// in upper case, or behind the name of the tenant and a dot. It returns undefined
// for a queue whose name no topic can have.
export function topicOf(queue) {
  const tenant = `${who().tenantId}.`;
  const name = (queue.startsWith(tenant) ? queue.slice(tenant.length) : queue).toLowerCase();
  return /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/.test(name) ? name : undefined;
}

// A count is under a label such as codeq:q:send_mail:acme:pending:5, with the
// tenant and, for the tasks that are ready, the priority.
const labels = /^codeq:q:(.+):(?:pending:\d+|(delayed|inprog|dlq))$/s;
const states = { delayed: 'delayed', inprog: 'inProgress', dlq: 'dlq' };

function sum(counts) {
  const tenant = `:${who().tenantId}`;
  const queues = new Map();
  for (const [label, count] of Object.entries(counts)) {
    const [, queue, state] = labels.exec(label) ?? [];
    if (queue === undefined) continue;
    const name = queue.endsWith(tenant) ? queue.slice(0, -tenant.length) : queue;
    if (!queues.has(name)) queues.set(name, { name, ready: 0, inProgress: 0, delayed: 0, dlq: 0 });
    queues.get(name)[states[state] ?? 'ready'] += count;
  }
  return [...queues.values()].sort((a, b) => a.name.localeCompare(b.name));
}
