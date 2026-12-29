import { number, plural, relative, since } from './format.js';

// condition says how a queue is doing, from the statistics of the API and the task
// that is claimed next: a word for a list, and a sentence about what holds the queue
// up. What stops every task comes before what stops some of them.
export function condition(queue, next) {
  const { ready, inProgress, delayed, dlq } = queue;
  if (queue.paused) return pausedBy(queue);
  if (ready === 0) {
    if (inProgress > 0) return { tone: 'good', sign: 'dot', word: 'Working', sentence: `Workers hold ${plural(inProgress, 'task')}, and none is waiting for one.` };
    if (delayed > 0) return { tone: 'quiet', sign: 'clock', word: 'Delayed', sentence: `Nothing is ready. ${plural(delayed, 'task')} will be, when the time of each has come.` };
    return { tone: 'quiet', sign: 'ring', word: dlq > 0 ? 'Only dead letters' : 'Empty', sentence: 'No task waits, and none is in progress.' };
  }
  return heldBack(queue) ?? moving(queue, next);
}

function pausedBy({ inProgress, pausedAt, pausedBy: by, pauseReason }) {
  const pause = ['Paused', pausedAt && relative(new Date(pausedAt)), by && `by ${by}`].filter(Boolean).join(' ');
  return {
    tone: 'warn',
    sign: 'bars',
    word: 'Paused',
    sentence: [
      `${pause}${pauseReason ? `: “${pauseReason}”` : ''}.`,
      'Workers get no task of this queue until somebody resumes it.',
      inProgress > 0 && `What is in progress (${number(inProgress)}) goes on.`,
    ].filter(Boolean).join(' '),
  };
}

// heldBack names the limit that the next task waits for (docs/dispatch-limits.md).
function heldBack(queue) {
  const { ready, parked = 0, throttled, inFlight, maxInFlight, tenantInFlight, tenantMaxInFlight } = queue;
  if (maxInFlight && inFlight >= maxInFlight) {
    return { tone: 'warn', sign: 'triangle', word: 'At its limit', sentence: `${number(inFlight)} tasks are in progress, and the policy of the queue allows ${number(maxInFlight)} at once. The next one starts when one of them ends.` };
  }
  if (tenantMaxInFlight && tenantInFlight >= tenantMaxInFlight) {
    return { tone: 'warn', sign: 'triangle', word: 'Tenant at its limit', sentence: `All queues of the tenant together have ${number(tenantInFlight)} tasks in progress, which is as many as the server allows a tenant.` };
  }
  if (parked >= ready) {
    return { tone: 'warn', sign: 'triangle', word: 'Waiting for a key', sentence: 'Every task that is ready shares a concurrency key with tasks in progress, and waits until one of them ends.' };
  }
  if (throttled) {
    return { tone: 'good', sign: 'dot', word: 'Held to its rate', sentence: `The policy of the queue lets ${number(queue.maxDispatchPerSecond)} tasks go out per second, and the next one waits for its turn.` };
  }
  return undefined;
}

function moving({ ready, inProgress }, next) {
  const are = ready === 1 ? 'is' : 'are';
  if (inProgress > 0) {
    return { tone: 'good', sign: 'dot', word: 'Working', sentence: `Workers hold ${plural(inProgress, 'task')}, and ${number(ready)} more ${are} ready.` };
  }
  // Without the next task nobody knows for how long they have been ready.
  if (!next) return { tone: 'quiet', sign: 'ring', word: 'Ready', sentence: `${plural(ready, 'task')} ${are} ready.` };
  // Between the arrival of a task and its claim there is always a moment.
  if (since(next.createdAt) < 10_000) {
    return { tone: 'good', sign: 'dot', word: 'Just arrived', sentence: `${plural(ready, 'task')} ${are} ready. The next one was created a moment ago.` };
  }
  return { tone: 'bad', sign: 'triangle', word: 'No worker', sentence: `${plural(ready, 'task')} ${are} ready, and no worker holds one. Look whether the workers of this queue are running and may claim it.` };
}
