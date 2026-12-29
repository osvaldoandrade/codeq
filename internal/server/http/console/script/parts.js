import { address } from './address.js';
import { ApiError, each } from './api.js';
import { drawing, h } from './dom.js';
import { exact, number, relative } from './format.js';

// The parts that all views are made of.

export const link = (view, params, ...children) => h('a', { href: address(view, params) }, children);

export const button = (label, onclick, props) => h('button', { type: 'button', onclick, ...props }, label);

// An ID that the server makes is shorter than this. A longer name may break in a table.
const lengthy = 48;

// named shows a name or an ID, which is somebody's data and no word of the console.
export const named = (text) => h('code', { class: text?.length > lengthy && 'lengthy' }, text);

// state shows the state of something as a sign, a color and a word. The word says
// it alone.
export const state = (tone, sign, word) => h('span', { class: `state ${tone}` }, drawing(sign), word);

// none stands where there is no value.
const none = () => h('span', { class: 'none' }, '–');

const missing = (value) => value === undefined || value === null || value === false || value === '';

// when shows a time as its distance from now. The exact one is next to it on the
// page of one thing. In a table it appears under the pointer, and for the keyboard
// in the row that has the focus.
export function when(time) {
  const at = new Date(time ?? NaN);
  // The zero time of Go stands for "never".
  if (Number.isNaN(at.getTime()) || at.getUTCFullYear() < 1970) return none();
  const [here, utc] = exact(at);
  return h(
    'time', { datetime: time },
    h('span', { class: 'relative' }, relative(at)), ' ',
    h('span', { class: 'exact' }, utc ? [h('span', {}, here, ','), ' ', h('span', {}, utc)] : h('span', {}, here)),
  );
}

// The distances go on while nothing else changes.
setInterval(() => {
  for (const text of document.querySelectorAll('time > .relative')) {
    const fresh = relative(new Date(text.parentElement.dateTime));
    if (text.textContent !== fresh) text.textContent = fresh;
  }
}, 1000);

async function copyText(text) {
  if (navigator.clipboard) return navigator.clipboard.writeText(text);
  // Browsers have the clipboard only over HTTPS and on localhost. A server inside a
  // network often has neither, and there the old command still works.
  const area = h('textarea', { class: 'unseen', readonly: true });
  area.value = text;
  (document.querySelector('dialog[open]') ?? document.body).append(area);
  area.select();
  document.execCommand('copy');
  area.remove();
  return undefined;
}

// copyButton copies a text. what says which one, for example "the ID".
export function copyButton(text, what) {
  const copy = async (event) => {
    const pressed = event.currentTarget;
    await copyText(pressed.dataset.text);
    pressed.replaceChildren(drawing('check'), h('span', { class: 'unseen', role: 'status' }, 'Copied'));
    setTimeout(() => pressed.replaceChildren(drawing('copy')), 1500);
  };
  return button(drawing('copy'), copy, { class: 'copy', 'aria-label': `Copy ${what}`, title: `Copy ${what}`, 'data-text': text });
}

// How much of a text that is cut in a table appears under the pointer.
const glimpse = 1000;

// table makes a table. A column has a title and a function that makes its cell.
// sort is the address that sorts by it, and sorted how the table is sorted now. The
// first column names the row. The kind of a column has one or more of these words:
//
//   number   is aligned to the right.
//   long     is a text that is cut at the width that is left, and most gets more
//            of it than the others.
//   how      is the state of the row. On a narrow screen it is next to its name.
//   wide     takes a line for itself on a narrow screen.
//   breaks   has a name in its title, which can be long and may break.
//
// There a row is laid out as a block, and a browser then forgets that it is a row.
// The roles keep it one for a screen reader.
export function table({ label, columns, rows, key }) {
  const title = ({ title: text, kind, sort, sorted }) => h(
    'th', { scope: 'col', role: 'columnheader', class: kind, 'aria-sort': sorted },
    sort ? h('a', { href: sort }, text) : text,
  );
  const cell = ({ title: text, kind, cell: make }, row, first) => {
    const content = make(row);
    return h(
      first ? 'th' : 'td',
      {
        scope: first && 'row', role: first ? 'rowheader' : 'cell', class: kind, 'data-label': text,
        title: kind?.startsWith('long') && !missing(content) && content.slice(0, glimpse),
      },
      missing(content) ? none() : content,
    );
  };
  return h('div', { class: 'table' }, h(
    'table', { role: 'table', 'aria-label': label },
    h('thead', { role: 'rowgroup' }, h('tr', { role: 'row' }, columns.map(title))),
    h('tbody', { role: 'rowgroup' }, rows.map((row) => h(
      'tr', { role: 'row', 'data-key': key(row) }, columns.map((column, i) => cell(column, row, i === 0)),
    ))),
  ));
}

const rowsInView = (element) => [...element.querySelectorAll('tbody tr')].filter((row) => {
  const { top, bottom } = row.getBoundingClientRect();
  return bottom > 0 && top < innerHeight;
}).map((row) => row.dataset.key);

// askForRows puts into known what get finds out about each row of a table that is in
// view, for what takes a request of its own. Painting it can bring other rows into
// view, such as one that is new, so it looks twice.
export async function askForRows(element, { known, get, paint }) {
  const ask = () => each(rowsInView(element).filter((key) => !known.has(key)), async (key) => {
    known.set(key, await get(key));
  });
  await ask();
  paint();
  await ask();
}

// paging leads through a list that the API hands out in pages. params are the ones of
// the address, with the place in the list as the cursor, and next is the cursor of the
// page after this one.
export function paging(view, params, next) {
  const { cursor, ...first } = params;
  if (!cursor && !next) return undefined;
  return h(
    'nav', { class: 'paging', 'aria-label': 'Pages' },
    cursor && link(view, first, 'First page'), next && link(view, { ...params, cursor: next }, 'Next page'),
  );
}

// facts lists what is known about one thing. A fact without a value is left out.
export function facts(list) {
  return h('dl', { class: 'facts' }, list
    .filter(([, value]) => !missing(value))
    .map(([name, value]) => h('div', {}, h('dt', {}, name), h('dd', {}, value))));
}

export const section = (title, ...children) => h('section', {}, h('h2', {}, title), children);

// How much of a text is shown at first. A browser takes long to lay out a payload
// of some megabytes, and few people read it to the end.
const much = 100_000;

// The long texts that somebody wanted to see whole.
const wanted = new Set();

// block shows a text of any length as it is, with a button that copies original,
// which may be laid out in another way.
export function block(text, what, original = text) {
  const cut = text.length > much && !wanted.has(text);
  const whole = (event) => {
    wanted.add(text);
    event.currentTarget.parentElement.replaceWith(block(text, what, original));
  };
  return h(
    'div', { class: 'block' },
    copyButton(original, what),
    h('pre', { tabindex: '0', 'aria-label': what }, cut ? `${text.slice(0, much)}…` : text),
    cut && button(`Show all ${number(text.length)} characters`, whole),
  );
}

// empty says that there is nothing, and what would make something appear.
export const empty = (...children) => h('div', { class: 'empty' }, children);

// A request over many tasks that ends early has worked on some of them.
const partly = 'A part of it may be done. The same button goes on from there.';

// What an error means, for somebody who has to decide what to do now.
function meaning(error) {
  if (!(error instanceof ApiError)) {
    return ['The console made a mistake', 'Reload the page. If it happens again, please report it with this text.'];
  }
  if (error.open) {
    return ['Nobody knows whether this happened', error.bulk ? partly : 'Look at how things are before you repeat it.'];
  }
  const untouched = error.change && !error.bulk && 'Nothing was changed.';
  const later = [error.bulk ? partly : untouched, error.retryAfter > 0 && `Try again in ${error.retryAfter} s.`];
  switch (error.status) {
    case 0:
      return ['The server does not answer'];
    case 400:
    case 422:
      return ['The server refused this', untouched];
    case 401:
      return ['The server does not accept this token', untouched];
    case 403:
      return ['This token may not do that', untouched];
    case 404:
      return ['Not found', error.code === 'task_not_found' && 'A finished task is deleted a day after its end, unless the policy of its queue says otherwise.'];
    case 409:
    case 410:
      return ['This is not possible now', untouched];
    case 429:
      return ['The server takes no more at the moment', ...later];
    default:
      return [error.change ? 'The server cannot do this now' : 'The server could not answer', ...later];
  }
}

// sentenceOf makes a sentence of a message of the server, which begins and ends like
// a part of one.
export const sentenceOf = (message) => message.charAt(0).toUpperCase() + message.slice(1) + (/[.!?]$/.test(message) ? '' : '.');

// problem shows an error: what it means, what the server said, and the code and
// the request ID, under which the log of the server has more. again repeats what
// failed.
export function problem(error, again) {
  const [title, ...advice] = meaning(error);
  return h(
    'div', { class: 'problem', role: 'alert' },
    h('p', { class: 'title' }, state('bad', 'triangle', title)),
    h('p', {}, [sentenceOf(error.message), ...advice].filter(Boolean).join(' ')),
    (error.code || error.requestId) && h(
      'p', { class: 'hint' },
      error.code && ['Code ', named(error.code)], error.code && error.requestId && ', ',
      error.requestId && ['request ', named(error.requestId), copyButton(error.requestId, 'the request ID')],
    ),
    again && button('Try again', again),
  );
}

let fields = 0;

// field puts a label and a hint to a control of a form.
export function field(label, control, hint) {
  fields += 1;
  control.id = `field-${fields}`;
  if (hint) control.setAttribute('aria-describedby', `hint-${fields}`);
  return h(
    'div', { class: 'field' },
    h('label', { for: control.id }, label), control,
    hint && h('p', { class: 'hint', id: `hint-${fields}` }, hint),
  );
}

// choice makes a list to choose from. options has the values and their names.
export const choice = (options, value, props) => h(
  'select', props, options.map(([name, label]) => h('option', { value: name, selected: name === value }, label)),
);
