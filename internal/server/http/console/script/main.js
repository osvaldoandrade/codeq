import { go, here, onArrival } from './address.js';
import { onRefusedToken } from './api.js';
import { audit } from './audit.js';
import { callbacks } from './callbacks.js';
import { cluster } from './cluster.js';
import { deadLetters } from './dead-letters.js';
import { drawing, h } from './dom.js';
import { since } from './format.js';
import { button, empty, facts, field, named, problem, when } from './parts.js';
import { queues } from './queues.js';
import { schedules } from './schedules.js';
import { hush, screen } from './screen.js';
import { can, lastToken, signIn, signOut, who } from './session.js';
import { tasks } from './tasks.js';
import { topics } from './topics.js';

// The views by the name they have in the address.
const views = { queues, tasks, 'dead-letters': deadLetters, callbacks, schedules, topics, audit, cluster };

const main = document.getElementById('main');
const menu = document.getElementById('views');
const person = document.getElementById('who');

// The entries of the navigation. The server writes one for each view it has the
// routes for. Any of the scopes of an entry opens its view.
const entries = [...menu.querySelectorAll('a')].map((link) => ({ link, view: link.getAttribute('href'), scopes: link.dataset.scope.split(' ') }));

const known = entries.filter(({ view }) => Object.hasOwn(views, view));

const opens = ({ scopes }) => scopes.some(can);

// -------------------------------------------------------------------- places

// The place that is shown, and the ones somebody can go back to: they come back
// with the list, the scroll position and the focus they had.
let current;
const kept = new Map();
const memory = 20;

function leave() {
  for (const dialog of document.querySelectorAll('dialog[open]')) dialog.close();
  if (!current) return;
  current.scroll = scrollY;
  current.focus = document.activeElement;
  current.screen.leave();
}

function show() {
  const { view, params } = here();
  if (view === '') {
    go(known.find(opens).view, { replace: true });
    return;
  }
  const first = !current;
  leave();
  const place = history.state?.place ?? Math.random();
  history.replaceState({ place }, '');
  const visited = kept.get(place);
  current = visited ?? { screen: screenOf(view, params) };
  kept.delete(place);
  kept.set(place, current);
  if (kept.size > memory) kept.delete(kept.keys().next().value);

  const { element, heading } = current.screen;
  main.replaceChildren(element);
  // A list of failed tasks has given itself the address of the dead letters.
  const shown = here().view;
  for (const { link, view: other } of entries) {
    if (other === shown) link.setAttribute('aria-current', 'page');
    else link.removeAttribute('aria-current');
  }
  document.title = `${heading.textContent} – codeQ`;
  current.screen.enter();
  scrollTo(0, visited?.scroll ?? 0);
  if (first) return;
  const focus = visited?.focus;
  (element.contains(focus) ? focus : heading).focus({ preventScroll: true });
}

function screenOf(view, params) {
  const entry = known.find((one) => one.view === view);
  if (!entry) return notice('There is no such view', 'This server has no view with the name ', named(view), '.');
  if (opens(entry)) return views[view](params);
  const scopes = entry.scopes.map((scope, i) => [i > 0 && ' or ', named(scope)]);
  return notice(entry.link.textContent, 'This view takes a token with the scope ', scopes, ', and yours does not hold it.');
}

const notice = (title, ...text) => screen({ title, refreshes: 'never', render: () => ({ body: empty(h('p', {}, text)) }) });

// A link of the console changes the screen and not the page. With a key held down
// it is a link like any other, for a new tab.
document.addEventListener('click', (event) => {
  const link = event.target.closest('a[href]');
  if (!link || event.defaultPrevented || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  event.preventDefault();
  if (link.hash) document.querySelector(link.hash).focus();
  else go(link.href, { replace: link.href === location.href });
});

// ------------------------------------------------------------------- session

// How long before its end the console says that a token ends.
const notable = 10 * 60 * 1000;

let ending;

// begin shows the console of somebody who has signed in.
function begin() {
  const { subject, email, tenantId, role, scopes, eventTypes, expiresAt } = who();
  for (const entry of entries) entry.link.hidden = !known.includes(entry) || !opens(entry);
  menu.hidden = false;
  // A token without the claim eventTypes has no such list.
  const lines = (texts) => texts?.length > 0 && texts.map((text) => h('div', {}, named(text)));
  const ends = h('span', { class: 'ends', hidden: true }, 'Token ends ', when(expiresAt));
  person.replaceChildren(
    ends,
    button(['Tenant ', named(tenantId), ' ', drawing('down')], undefined, { popovertarget: 'token' }),
    h(
      'div', { id: 'token', popover: 'auto', class: 'menu' },
      facts([
        ['Subject', subject && named(subject)],
        ['Email', email],
        ['Tenant', named(tenantId)],
        ['Role', role && named(role)],
        ['Scopes', lines(scopes)],
        ['Event types', lines(eventTypes)],
        ['Token ends', expiresAt ? when(expiresAt) : 'never'],
      ]),
      button('Sign out', () => end()),
    ),
  );
  const warn = () => { ends.hidden = !expiresAt || since(expiresAt) < -notable; };
  warn();
  ending = setInterval(warn, 10_000);
  onArrival(show);
  addEventListener('popstate', show);
  show();
}

// end forgets the token and everything that was read with it.
function end(error) {
  leave();
  clearInterval(ending);
  removeEventListener('popstate', show);
  current = undefined;
  kept.clear();
  signOut();
  hush();
  menu.hidden = true;
  person.replaceChildren();
  askForToken(error);
}

onRefusedToken(end);

// ------------------------------------------------------------------- sign-in

const sentence = 'It stays in this tab until you sign out or close the tab, and goes to no other server.';

function askForToken(error) {
  document.title = 'Sign in – codeQ';
  const token = h('input', { type: 'password', required: true, autocomplete: 'off', spellcheck: 'false' });
  const send = h('button', { type: 'submit', class: 'primary' }, 'Sign in');
  const outcome = h('div', {}, error && problem(error));

  async function submit(event) {
    event.preventDefault();
    const given = token.value.trim().replace(/^Bearer\s+/i, '');
    // A header cannot carry anything else.
    if (!/^[\x21-\x7e]+$/.test(given)) {
      outcome.replaceChildren(h('p', { class: 'error', role: 'alert' }, 'This is not one token: there is a space or another character in it that no token has.'));
      return;
    }
    send.disabled = true;
    outcome.replaceChildren();
    try {
      await signIn(given);
    } catch (refusal) {
      outcome.replaceChildren(problem(refusal));
      send.disabled = false;
      token.select();
      return;
    }
    begin();
    current.screen.heading.focus();
  }

  main.replaceChildren(h(
    'form', { class: 'sign-in', onsubmit: submit },
    h('h1', {}, 'Sign in'), field('Bearer token', token, sentence), outcome, h('div', { class: 'buttons' }, send),
  ));
  token.focus();
}

// resume goes on with the token the tab has from before the page was loaded.
async function resume() {
  const token = lastToken();
  if (!token) {
    askForToken();
    return;
  }
  try {
    await signIn(token);
  } catch (error) {
    if (error.status === 401) end(error);
    else main.replaceChildren(problem(error, resume));
    return;
  }
  begin();
}

history.scrollRestoration = 'manual';

// Without JSON.rawJSON the console would round the long numbers of a payload. A
// browser that lacks it keeps the text that the page has for that case.
if (JSON.rawJSON) resume();
