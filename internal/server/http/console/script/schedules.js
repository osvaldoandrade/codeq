import { address, go } from './address.js';
import { call } from './api.js';
import { trailOf } from './audit.js';
import { ask } from './dialog.js';
import { h } from './dom.js';
import { number, relative, seconds, since } from './format.js';
import { choiceField, editor, jsonField, numberField, textField } from './form.js';
import { indent } from './json.js';
import { block, button, copyButton, empty, facts, link, named, paging, section, state, table, when } from './parts.js';
import { say, screen } from './screen.js';

export function schedules({ name, edit, ...params }) {
  if (!name) return list(params);
  return edit ? editing(name) : schedule(name);
}

const pathOf = (name) => ['admin', 'schedules', name];

const condition = ({ spec }) => (spec.paused ? state('warn', 'bars', 'Paused') : state('good', 'dot', 'Active'));

const zone = ({ timezone }) => timezone ?? 'UTC';

// ---------------------------------------------------------------------- list

const pageSize = 100;

const list = (params) => screen({
  title: 'Schedules',
  load: ({ signal }) => call('GET', ['admin', 'schedules'], { signal, query: { limit: pageSize, cursor: params.cursor } }),
  render: ({ schedules: listed, nextCursor }) => ({
    body: [listed.length > 0 ? overview(listed) : nothing(params.cursor), paging('schedules', params, nextCursor)],
  }),
});

const overview = (listed) => table({
  label: 'Schedules',
  rows: listed,
  key: ({ name }) => name,
  columns: [
    { title: 'Schedule', cell: ({ name }) => link('schedules', { name }, named(name)) },
    { title: 'State', kind: 'how', cell: condition },
    { title: 'Rule', kind: 'wide', cell: ({ spec }) => [named(spec.cron), ' ', h('span', { class: 'hint' }, zone(spec))] },
    { title: 'Queue', kind: 'wide', cell: ({ spec }) => named(spec.command) },
    { title: 'Next run', kind: 'number wide', cell: ({ nextRunAt }) => when(nextRunAt) },
    // The list of the server does not have the runs by hand.
    { title: 'Last run by rule', kind: 'number wide', cell: ({ lastRunAt }) => when(lastRunAt) },
  ],
});

const nothing = (later) => empty(later
  ? h('p', {}, 'The list ends here.')
  : h('p', {}, 'There is no schedule. A schedule creates tasks by a cron rule; ', named('PUT /v1/codeq/admin/schedules/{name}'), ' makes one.'));

// -------------------------------------------------------------- one schedule

const schedule = (name) => screen({
  title: name,
  named: true,
  trail: ['schedules', {}, 'Schedules'],
  load: ({ signal }) => call('GET', pathOf(name), { signal }),
  render: (found, self) => ({
    state: condition(found),
    actions: [
      found.spec.paused
        ? button('Resume', (event) => self.change(event, () => setPaused(name, false)))
        : button('Pause', (event) => self.change(event, () => setPaused(name, true))),
      button('Run now …', () => run(found, self)),
      h('a', { href: address('schedules', { name, edit: 1 }), class: 'button' }, 'Edit'),
    ],
    body: [
      h('p', { class: 'sentence' }, sentence(found)),
      h('div', { class: 'columns' }, h('div', { class: 'main' }, lastRuns(found), payload(found.spec)), h('div', { class: 'aside' }, about(found))),
    ],
  }),
});

// refusedLately says that the server refused the task of the last slot. A run by hand
// is no slot. A change of the schedule comes after the slot and may have mended it.
function refusedLately({ recentRuns = [], updatedAt }) {
  const last = recentRuns.find(({ slot }) => slot);
  return last?.outcome === 'refused' && new Date(updatedAt) < new Date(last.slot);
}

function sentence(found) {
  const { spec, nextRunAt } = found;
  if (spec.paused) return 'It creates no task until somebody resumes it, and never catches up what it leaves out.';
  if (!nextRunAt) return 'Its rule has no time left, so it creates no task any more.';
  // The server gets to a slot a moment after its time.
  const due = since(nextRunAt) < 0 ? relative(new Date(nextRunAt)) : 'now';
  if (!refusedLately(found)) return `It creates the next task ${due}.`;
  return `The server refused its last task. The next one is due ${due} and is refused too, unless somebody changes the topic or the schedule before.`;
}

const outcomes = {
  fired: ['good', 'check', 'Fired'],
  manual: ['good', 'check', 'Run by hand'],
  skipped_overlap: ['quiet', 'slash', 'Skipped, the task before was not finished'],
  missed: ['warn', 'triangle', 'Missed'],
  refused: ['bad', 'cross', 'Refused'],
};

// A slot without a task can have a reason in its place.
const taskOr = ({ taskId, error }) => (taskId ? [link('tasks', { id: taskId }, named(taskId)), copyButton(taskId, 'the ID')] : error);

const lastRuns = ({ recentRuns }) => section('Last runs', recentRuns
  ? table({
    label: 'Last runs',
    rows: recentRuns,
    key: ({ slot, firedAt, taskId }) => `${slot} ${firedAt} ${taskId}`,
    columns: [
      { title: 'Time', kind: 'number', cell: ({ slot, firedAt }) => when(slot ?? firedAt) },
      { title: 'Outcome', kind: 'how', cell: ({ outcome }) => state(...(outcomes[outcome] ?? ['quiet', 'ring', outcome])) },
      { title: recentRuns.some(({ error }) => error) ? 'Task, or why there is none' : 'Task', kind: 'wide', cell: taskOr },
    ],
  })
  : h('p', { class: 'hint' }, 'It has not run yet.'));

const payload = ({ payload: value }) => {
  const text = JSON.stringify(value ?? null);
  return section('Payload of its tasks', block(indent(text), 'the payload', text));
};

const missedSlots = { none: 'None runs later', one: 'The first one runs later', all: 'All of them run later' };

const about = ({ name, spec, nextRunAt, lastRunAt, lastTaskId, createdAt, updatedAt, version }) => [
  section('Rule', facts([
    ['Rule', named(spec.cron)],
    ['Time zone', zone(spec)],
    ['Next run', nextRunAt && when(nextRunAt)],
    ['Last run by rule', lastRunAt && when(lastRunAt)],
    ['Its task', lastTaskId && link('tasks', { id: lastTaskId }, named(lastTaskId))],
    ['Random delay', spec.jitterSeconds && `up to ${seconds(spec.jitterSeconds)}`],
    ['Missed slots', `${missedSlots[spec.catchUp?.policy ?? 'one']}${spec.catchUp?.max ? `, up to ${number(spec.catchUp.max)}` : ''}`],
    ['Overlap', spec.overlap === 'skip' ? 'Skips a slot while its last task is not finished' : 'Runs next to its last task'],
  ])),
  section('Its tasks', facts([
    ['Queue', link('queues', { name: spec.command }, named(spec.command))],
    ['Priority', number(spec.priority)],
    ['Attempts', spec.maxAttempts ? number(spec.maxAttempts) : 'as the queue has it'],
    ['Webhook', spec.webhook && [named(spec.webhook), copyButton(spec.webhook, 'the webhook')]],
  ])),
  section('This schedule', facts([
    ['Version', number(version)], ['Created', when(createdAt)], ['Changed', when(updatedAt)], ['Audit', trailOf(name)],
  ])),
];

// ------------------------------------------------------------------- changes

// The API pauses a schedule by storing it again with another value in it.
async function setPaused(name, paused) {
  const { spec } = await call('GET', pathOf(name));
  await call('PUT', pathOf(name), { body: { ...spec, paused } });
  say(paused ? 'Paused ' : 'Resumed ', named(name), '.');
}

async function run({ name, spec }, self) {
  const created = await ask({
    title: ['Run ', named(name), ' now'],
    text: [`This creates one task in the queue ${spec.command} at once. The next run stays as it is.`],
    action: 'Run now',
    run: () => call('POST', [...pathOf(name), 'run']),
  });
  if (created) say('Created the task ', link('tasks', { id: created.id }, named(created.id)), '.');
  self.refresh();
}

const editing = (name) => editor({
  title: ['Edit ', named(name)],
  trail: ['schedules', { name }, named(name)],
  read: (signal) => call('GET', pathOf(name), { signal }),
  groups: ({ spec }) => [
    ['When it runs',
      textField('cron', 'Rule', spec.cron, 'Minute, hour, day of the month, month and day of the week, such as 0 3 * * 1-5. Or @hourly, or @every 30s.', { required: true }),
      timezoneField(spec.timezone),
      numberField('jitterSeconds', 'Random delay in seconds', spec.jitterSeconds, 'Each task waits up to this long, so that many schedules do not start in the same second.', { max: '3600' }),
      choiceField('catchUp.policy', 'Slots missed while no server led', spec.catchUp?.policy ?? 'one', Object.entries(missedSlots)),
      numberField('catchUp.max', 'Missed slots that run later at most', spec.catchUp?.max, 'Only when all of them run later. Empty is 10.', { max: '100' }),
      choiceField('overlap', 'When the last task is not finished', spec.overlap ?? 'allow', [['allow', 'Create the next one all the same'], ['skip', 'Skip the slot']]),
    ],
    ['The tasks it creates',
      textField('command', 'Queue', spec.command, undefined, { required: true, maxlength: '200' }),
      numberField('priority', 'Priority', spec.priority, 'From 0 to 9, and empty is 0. The higher one is claimed first.', { max: '9' }),
      numberField('maxAttempts', 'Attempts', spec.maxAttempts, 'Empty is what the queue has.', { max: '100' }),
      textField('webhook', 'Webhook', spec.webhook, 'Where the server posts the result. Optional.', { type: 'url' }),
      jsonField('payload', 'Payload', spec.payload, 'Any JSON.'),
    ],
  ],
  write({ 'catchUp.policy': policy, 'catchUp.max': max, ...values }, { spec }) {
    return call('PUT', pathOf(name), { body: { ...spec, ...values, catchUp: { policy, max } } });
  },
  done() {
    say('Saved ', named(name), '.');
    go(address('schedules', { name }), { replace: true });
  },
});

function timezoneField(value) {
  const zones = Intl.supportedValuesOf('timeZone').map((zoneName) => h('option', { value: zoneName }));
  const made = textField('timezone', 'Time zone', value, 'A name such as America/Sao_Paulo. Empty is UTC.', { list: 'time-zones' });
  made.view.append(h('datalist', { id: 'time-zones' }, zones));
  return made;
}
