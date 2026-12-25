import { call } from './api.js';
import { who } from './session.js';

// Which queues there are. The API knows it from the tasks: a queue is there while
// it holds one that waits, is in progress or has failed.
//
// The server reads all of them for the answer, so it is kept for a while, and the
// views that only need the names do with it.
const lifetime = 60_000;
let answered = { at: -Infinity };

export async function allQueues({ signal, asked } = {}) {
  if (asked || Date.now() - answered.at > lifetime || answered.of !== who()) {
    const counts = await call('GET', ['admin', 'queues'], { signal });
    answered = { at: Date.now(), of: who(), queues: sum(counts) };
  }
  return answered.queues;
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
