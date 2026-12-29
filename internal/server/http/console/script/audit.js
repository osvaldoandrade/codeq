import { address, go } from './address.js';
import { addressable, call } from './api.js';
import { h } from './dom.js';
import { localMinute, number } from './format.js';
import { choice, copyButton, empty, facts, field, link, named, paging, section, state, table, when } from './parts.js';
import { subscriptionOf } from './queue-data.js';
import { screen } from './screen.js';
import { can, who } from './session.js';

// What administrators did, from the audit trail of the server (docs/audit.md).

export const audit = (params) => (params.id ? record(params) : list(params));

const path = ['admin', 'audit'];

const pageSize = 50;

const outcomes = {
  succeeded: ['quiet', 'check', 'Succeeded'],
  refused: ['quiet', 'slash', 'Refused'],
  partial: ['warn', 'triangle', 'In part'],
  unknown: ['warn', 'triangle', 'Unknown'],
};

const outcomeOf = ({ outcome }) => state(...(outcomes[outcome] ?? ['quiet', 'ring', outcome]));

// An operator reads the trail of every tenant. One who may read nothing of a single
// tenant always does.
const tenantsOf = ({ allTenants }) => allTenants || (can('codeq:queues:read') ? undefined : 'true');

// ---------------------------------------------------------------------- list

function list(params) {
  const { action, actor, target, since, until, cursor } = params;
  const allTenants = tenantsOf(params);
  const filtered = [action, actor, target, since, until].some(Boolean);
  return screen({
    title: 'Audit',
    tools: filter(params),
    load: ({ signal }) => call('GET', path, {
      signal, query: { action, actor, target, since, until, allTenants, cursor, limit: pageSize },
    }),
    render: ({ records, nextCursor }) => ({
      body: [
        records.length > 0 ? overview(records, allTenants) : nothing({ more: nextCursor, later: cursor, filtered }),
        paging('audit', params, nextCursor),
      ],
    }),
  });
}

const overview = (records, allTenants) => table({
  label: 'What administrators did',
  rows: records,
  key: ({ id }) => id,
  columns: [
    { title: 'Action', cell: ({ id, at, action }) => link('audit', { id, at, allTenants }, named(action)) },
    { title: 'Outcome', kind: 'how', cell: outcomeOf },
    { title: 'Time', kind: 'number wide', cell: ({ at }) => when(at) },
    { title: 'Target', kind: 'wide', cell: targetOf },
    ...(allTenants ? [{ title: 'Tenant', kind: 'wide', cell: ({ tenantId }) => named(tenantId) }] : []),
    { title: 'Actor', kind: 'wide', cell: ({ actor }) => actor && named(actor) },
    { title: 'Details', kind: 'long most', cell: (one) => detailsOf(one).map(({ label, text }) => `${label}: ${text}`).join(', ') },
  ],
});

function nothing({ more, later, filtered }) {
  if (more) return empty(h('p', {}, 'None of the records that the server has looked at so far fits. The next page goes on.'));
  if (later) return empty(h('p', {}, 'The trail ends here.'));
  if (filtered) return empty(h('p', {}, 'No record fits. The actor and the target have to be written in full, and the actor exactly as in its records.'));
  return empty(
    h('p', {}, 'There is no record. One appears here when an administrator changes a topic, a schedule, a queue or a task, and stays for 90 days unless the server says otherwise.'),
    h('p', {}, 'A cluster keeps none below cluster version 3.'),
  );
}

// -------------------------------------------------------------------- filter

// The actions that have a record (docs/audit.md). A later release adds some.
const actions = [
  'topic.upsert', 'topic.delete', 'subscription.upsert', 'subscription.delete', 'schedule.upsert', 'schedule.delete',
  'schedule.run', 'queue.pause', 'queue.resume', 'queue.purge', 'task.requeue', 'task.delete', 'task.cancel', 'task.cleanup',
  'dlq.requeue', 'callback.redeliver',
  'cluster.member_add', 'cluster.member_remove', 'cluster.transfer', 'cluster.backup',
];

function filter(params) {
  const known = params.action && !actions.includes(params.action) ? [...actions, params.action] : actions;
  const action = choice([['', 'All'], ...known.map((name) => [name, name])], params.action ?? '');
  const text = (value) => h('input', { type: 'text', value, maxlength: '256', autocomplete: 'off', spellcheck: 'false' });
  const actor = text(params.actor);
  const target = text(params.target);
  // The input has the time of this computer, and the address and the API have UTC.
  const time = (value) => h('input', { type: 'datetime-local', value: localMinute(value) });
  const utc = ({ value }) => value && new Date(value).toISOString();
  const since = time(params.since);
  const until = time(params.until);
  const all = h('input', { type: 'checkbox', checked: Boolean(params.allTenants) });
  const submit = (event) => {
    event.preventDefault();
    go(address('audit', {
      action: action.value, actor: actor.value.trim(), target: target.value.trim(), since: utc(since), until: utc(until),
      allTenants: all.checked ? 'true' : '',
    }));
  };
  return h(
    'form', { class: 'tools', onsubmit: submit },
    field('Action', action), field('Target', target), field('Actor', actor), field('From', since), field('Until', until),
    can('codeq:operator') && can('codeq:queues:read') && field('All tenants', all),
    h('button', { type: 'submit' }, 'Filter'),
  );
}

// ---------------------------------------------------------------- one record

const meanings = {
  refused: 'A rule of the server refused it, and nothing was changed.',
  partial: 'It takes several steps, and one of them failed. What the steps before it did is done.',
  unknown: 'Nobody knows whether all of it was done. What is known to be done is counted here.',
};

const record = ({ id, at, allTenants }) => screen({
  title: 'Administrative action',
  trail: ['audit', { allTenants }, 'Audit'],
  refreshes: 'asked',
  // The API has no route for one record, and finds it by its time.
  async load({ signal }) {
    const time = Date.parse(at);
    if (Number.isNaN(time)) return {};
    const { records } = await call('GET', path, {
      signal, query: { since: at, until: new Date(time + 1).toISOString(), allTenants: tenantsOf({ allTenants }), limit: 500 },
    });
    return { found: records.find((one) => one.id === id) };
  },
  render: ({ found }) => ({
    state: found && outcomeOf(found),
    body: found ? whole(found, allTenants) : empty(h('p', {}, 'There is no such record. The server keeps one for 90 days unless it says otherwise.')),
  }),
});

function whole(found, allTenants) {
  const { action, target, outcome, at, actor, tenantId, requestId } = found;
  const others = (params) => link('audit', { ...params, allTenants }, 'all its records');
  return [
    meanings[outcome] && h('p', { class: 'sentence' }, meanings[outcome]),
    h('div', { class: 'columns even' },
      h('div', {}, section('What was done', facts([
        ['Action', named(action)],
        ['Target', target && [targetOf(found), copyButton(target, 'the target'), ' ', others({ target })]],
        ...detailsOf(found).map(({ label, text, view }) => [label, view ?? text]),
      ]))),
      h('div', {}, section('Who did it', facts([
        ['Actor', actor && [named(actor), copyButton(actor, 'the actor'), ' ', others({ actor })]],
        ['Tenant', named(tenantId)],
        ['Time', when(at)],
        ['Request', requestId && [named(requestId), copyButton(requestId, 'the request ID')]],
      ])))),
  ];
}

// ------------------------------------------------------------------- parts

// placeOf returns the place in the console that shows the target of a record. There
// is none for what is gone, for a thing of another tenant, and for what the token may
// not see.
function placeOf({ action, target, outcome, tenantId }) {
  const [kind, verb] = action.split('.');
  if (kind === 'cluster') return can('codeq:operator') && ['cluster', {}];
  if (tenantId !== who().tenantId || !addressable(target) || (verb === 'delete' && outcome !== 'refused')) return undefined;
  switch (kind) {
    case 'topic':
      return can('codeq:queues:read') && ['topics', { name: target }];
    case 'subscription': {
      const of = subscriptionOf(target);
      return can('codeq:queues:read') && of && ['topics', { name: of.topic, subscription: of.name }];
    }
    case 'schedule':
      return can('codeq:schedules:manage') && ['schedules', { name: target }];
    case 'queue':
    case 'dlq':
      return can('codeq:queues:read') && ['queues', { name: target }];
    case 'task':
      return ['tasks', { id: target }];
    default:
      return undefined;
  }
}

function targetOf(found) {
  if (!found.target) return undefined;
  const place = placeOf(found);
  return place ? link(...place, named(found.target)) : named(found.target);
}

// The names of the facts that a record can have, in the order in which they are
// shown. One that a later release adds comes after them, under its own name.
const labels = {
  reason: 'Reason', command: 'Queue', status: 'Status before', state: 'State', purged: 'Deleted', deleted: 'Deleted',
  requeued: 'Requeued', remaining: 'Some are left', before: 'Ended before', paused: 'Paused', taskId: 'Task', raftAddr: 'Raft address',
  groups: 'Shard groups', force: 'By force', planned: 'At the next start', bytes: 'Bytes', shards: 'Shards',
};

function textOf(value) {
  switch (typeof value) {
    case 'boolean':
      return value ? 'yes' : 'no';
    case 'number':
      return number(value);
    case 'string':
      return value;
    default:
      return JSON.stringify(value);
  }
}

// detailsOf lists what a record says besides who did what: a label, the text, and
// for some of it a view that says more.
function detailsOf({ code, versionBefore, versionAfter, detail = {}, tenantId }) {
  const views = {
    command: (name) => can('codeq:queues:read') && tenantId === who().tenantId && addressable(name) && link('queues', { name }, named(name)),
    taskId: (id) => [tenantId === who().tenantId ? link('tasks', { id }, named(id)) : named(id), copyButton(id, 'the ID')],
    before: when,
  };
  const names = [...Object.keys(labels).filter((name) => name in detail), ...Object.keys(detail).filter((name) => !(name in labels))];
  return [
    code && { label: 'Code', text: code, view: named(code) },
    (versionBefore || versionAfter) && { label: 'Version', text: versions(versionBefore, versionAfter) },
    ...names.map((name) => ({ label: labels[name] ?? name, text: textOf(detail[name]), view: views[name]?.(detail[name]) || undefined })),
  ].filter(Boolean);
}

function versions(before, after) {
  if (!before) return `${number(after)} (new)`;
  return after ? `${number(before)} → ${number(after)}` : `${number(before)} (gone)`;
}

// trailOf leads from a thing to what administrators did with it. The trail knows it
// by its name, so what else has the name is there too.
export const trailOf = (target) => can('codeq:queues:read') && link('audit', { target }, 'What administrators did');
