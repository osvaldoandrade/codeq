import { call, listAll } from './api.js';
import { who } from './session.js';

// What the API says about queues, for the views that show it.

const lifetime = 60_000;
let answered = { at: -Infinity };

// allQueues lists the queues with their statistics. The API has a queue in the list
// while a task of it waits, is in progress or is a dead letter, and while the queue
// is paused.
//
// The server counts all of those tasks for the answer. A view that only needs the
// names gets the last answer for a while, and with asked a new one.
export async function allQueues({ signal, asked } = {}) {
  if (asked || Date.now() - answered.at > lifetime || answered.of !== who()) {
    answered = { at: Date.now(), of: who(), queues: await listQueues(signal) };
  }
  return answered.queues;
}

async function listQueues(signal) {
  const queues = await listAll(['admin', 'queues'], 'queues', signal);
  return queues.map(({ command: name, ...stats }) => ({ ...stats, name }));
}

// readQueue asks how a queue is doing, and for the task that is claimed next.
export async function readQueue(name, signal) {
  const stats = await call('GET', ['admin', 'queues', name], { signal });
  return { ...stats, name, next: stats.ready > 0 ? await nextTask(name, signal) : undefined };
}

// nextTask asks for the task of a queue that is claimed next. There is none when
// the last one has been claimed meanwhile.
export async function nextTask(name, signal) {
  const { tasks } = await call('GET', ['admin', 'queues', name, 'tasks'], { signal, query: { state: 'ready', limit: 1 } });
  return tasks[0];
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

// What a topic can have for a name, and a subscription as well.
const plain = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/;

// topicOf returns the name of the topic that governs a queue: the queue may have it
// in upper case, or behind the name of the tenant and a dot. It returns undefined
// for a queue whose name no topic can have.
export function topicOf(queue) {
  const tenant = `${who().tenantId}.`;
  const name = (queue.startsWith(tenant) ? queue.slice(tenant.length) : queue).toLowerCase();
  return plain.test(name) ? name : undefined;
}

// subscriptionOf returns the topic and the name of the subscription that a queue
// belongs to, or undefined for any other queue.
export function subscriptionOf(queue) {
  const [topic, name = '', ...rest] = queue.split(':');
  return rest.length === 0 && plain.test(topic) && plain.test(name) ? { topic, name } : undefined;
}
