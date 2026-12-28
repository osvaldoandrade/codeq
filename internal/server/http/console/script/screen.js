import { drawing, h, patch } from './dom.js';
import { button, copyButton, link, named, problem, state } from './parts.js';

// ------------------------------------------------------------------ messages

// How a change ended is said at the lower edge of the window, where it moves
// nothing. A message about an error stays until somebody closes it.
const messages = document.getElementById('messages');
let fading;

function message(content, stays) {
  clearTimeout(fading);
  const close = button(drawing('cross'), hush, { class: 'close', 'aria-label': 'Close this message' });
  messages.replaceChildren(h('div', { class: 'message' }, content, close));
  if (!stays) fading = setTimeout(hush, 8000);
}

export const say = (...text) => message(h('p', {}, state('good', 'check', ''), text), false);

const complain = (error, again) => message(problem(error, again), true);

export function hush() {
  clearTimeout(fading);
  messages.replaceChildren();
}

// ------------------------------------------------------------------- calmness

// When somebody last moved the pointer, touched the page or turned the wheel.
let moved = -Infinity;
for (const kind of ['pointermove', 'pointerdown', 'touchmove', 'wheel']) {
  addEventListener(kind, () => { moved = performance.now(); }, { passive: true });
}

const hasPointer = matchMedia('(hover: hover)');

// layout names what would move under a pointer: the rows of an element and what can
// be pressed in it. When it is the same before and after, only values change.
const layout = (element) => [...element.querySelectorAll('[data-key], a, button')].map(nameOf);
const nameOf = (e) => e.dataset.key ?? e.dataset.text ?? e.getAttribute('href') ?? e.getAttribute('aria-label') ?? e.textContent;

// disturbs says that putting fresh in the place of old would move something, or take
// it away, while somebody may be about to press it: a dialog about it is open, the
// keyboard is on something that would be gone, the pointer is on something that can
// be pressed, or it was moved over the element a moment ago.
function disturbs(old, fresh) {
  const after = layout(fresh);
  if (layout(old).join('\n') === after.join('\n')) return false;
  if (document.querySelector('dialog[open]')) return true;
  const focused = old.querySelector(':is(a, button):focus-visible');
  if (focused && !after.includes(nameOf(focused))) return true;
  const recent = performance.now() - moved < 3000;
  if (!hasPointer.matches) return recent;
  return old.matches(':hover') && (recent || old.querySelector(':is(a, button):hover') !== null);
}

// ------------------------------------------------------------------- freshness

// How long the console waits before it asks again, in milliseconds.
const interval = 5000;

// A request that takes long is work for the server. After one the console waits
// this many times as long as it took, so it never keeps the server busy for more
// than a twentieth of the time.
const rest = 19;

// put shows the content in a part of the screen, or returns false when it has to
// wait. now says that it need not.
function put(part, content, now) {
  const fresh = h('div', { class: part.className }, content);
  if (!now && disturbs(part, fresh)) return false;
  const focused = document.activeElement;
  patch(part, fresh);
  // A row that has moved among the others loses the focus on the way.
  if (focused.isConnected && focused !== document.activeElement) focused.focus({ preventScroll: true });
  return true;
}

// Why a screen is painted. Somebody who has opened it, has pressed "Refresh" or has
// closed a dialog waits for all of it. Somebody who has pressed a button that does
// something at once waits for the heading, and may be about to press the next one in
// the list. Otherwise nobody waits.
const byRequest = Symbol('request');
const byChange = Symbol('change');
const byTime = Symbol('time');
const byMove = Symbol('move');

// How long a button stays pressed at least. The second click of a double click must
// not hit what comes in its place.
const moment = 400;

const setting = 'codeq live';
let live = localStorage.getItem(setting) !== 'off';

// ---------------------------------------------------------------------- screen

// screen makes what one address shows: a heading with the actions, the tools that
// choose what is listed, and a body.
//
//   title    the heading. With named: true it is a name of the installation.
//   trail    what the screen belongs to: [view, params, title].
//   tools    an element that stays as it is while the body is refreshed.
//   load     gets what the screen shows from the API. asked says that somebody
//            pressed "Refresh", moved that only what is in view has changed since
//            the last time, and paint shows a part of it already.
//   render   makes { state, actions, tabs, body } of it. It is called again with
//            every refresh, and only what differs is changed.
//   refreshes  when load runs again: 'live' is every few seconds, 'asked' only when
//            somebody presses "Refresh", and 'never' is for a form, which must not
//            change while it is filled in.
//   follow   says that load gets a part of it only for what is in view, so it has
//            to run again when the page is scrolled.
//   idle     says that the server only waits when load takes long.
export function screen({ title, named: isName, trail, tools, load = () => undefined, render, refreshes = 'live', follow, idle }) {
  const heading = h('h1', { tabindex: '-1' }, isName ? [named(title), copyButton(title, 'the name')] : title);
  const status = h('span', { class: 'updated' });
  const condition = h('div', { class: 'condition' });
  const actions = h('div', { class: 'actions' });
  const tabs = h('div');
  const body = h('div', { class: 'body' }, h('p', { class: 'hint', role: 'status' }, 'Loading …'));
  const toggle = h('input', { type: 'checkbox', checked: live });
  const refreshing = refreshes !== 'never' && h(
    'div', { class: 'refreshing' }, status, button('Refresh', () => refresh(byRequest, true)),
    refreshes === 'live' && h('label', { title: 'Refresh every few seconds while this tab is visible' }, toggle, 'Live'),
  );
  const element = h(
    'div', { class: 'screen' },
    h('div', { class: 'top' }, trail ? h('p', { class: 'trail' }, link(...trail)) : [heading, condition], refreshing),
    trail && h('div', { class: 'title' }, heading, condition, actions),
    // Without a title of its own the actions of a screen are next to its tabs.
    h('div', { class: 'above' }, tabs, !trail && actions),
    tools, body,
  );

  let entered = false;
  let request;
  let timer;
  let retry;
  let settled;
  // When it is time to ask for everything again. Without an answer it is.
  let due;
  let loaded = 0;
  let failures = 0;
  let changes = 0;
  // What the body shows, once there is something.
  let painted = false;
  let data;

  toggle.addEventListener('change', () => {
    live = toggle.checked;
    localStorage.setItem(setting, live ? 'on' : 'off');
    if (live) refresh(byTime);
    else clearTimeout(timer);
  });

  // paint shows fresh data, except for what somebody is about to use.
  function paint(fresh, why) {
    clearTimeout(retry);
    const next = render(fresh, self);
    const now = why === byRequest || !painted;
    const above = [[condition, next.state], [actions, next.actions], [tabs, next.tabs]]
      .map(([part, content]) => put(part, content, now || why === byChange));
    const below = put(body, next.body, now);
    if (below) data = fresh;
    painted = true;
    const whole = below && above.every(Boolean);
    if (!whole) retry = setTimeout(() => paint(fresh, byTime), 500);
    tell(whole ? `Updated ${lately()}` : 'Changes wait until you move away');
  }

  const lately = () => new Date(loaded).toTimeString().slice(0, 8);

  function tell(text, old = false) {
    status.textContent = loaded > 0 ? text : '';
    status.classList.toggle('old', old);
  }

  // pause stops everything that would change the screen by itself.
  function pause() {
    clearTimeout(timer);
    clearTimeout(retry);
    clearTimeout(settled);
    request?.abort();
  }

  // refresh asks the API again. asked says that somebody pressed "Refresh".
  async function refresh(why, asked = false) {
    // A dialog can end after its screen is gone, and one change before another.
    if (!entered || changes > 0) return;
    pause();
    const mine = new AbortController();
    request = mine;
    const began = performance.now();
    const moved = why === byMove && due !== undefined && (began < due || !live);
    if (!moved) due = undefined;
    try {
      const fresh = await load({ signal: mine.signal, asked, moved, paint: (part) => paint(part, why) });
      if (mine.signal.aborted) return;
      if (!moved) loaded = Date.now();
      paint(fresh, why);
      if (failures > 0) hush();
      failures = 0;
    } catch (error) {
      if (mine.signal.aborted) return;
      failures += 1;
      fail(error);
    }
    const ended = performance.now();
    const wait = Math.max(interval, idle ? 0 : rest * (ended - began)) * 2 ** Math.min(failures, 4);
    if (failures > 0) due = undefined;
    else if (!moved) due = ended + wait;
    plan(due === undefined ? wait : due - ended);
  }

  // fail says that the data could not be read. What is shown already stays, with
  // a note that it is old: it is better than nothing.
  function fail(error) {
    if (loaded > 0) {
      complain(error, () => { hush(); refresh(byRequest); });
      tell(`Not updated since ${lately()}`, true);
    } else {
      painted = false;
      body.replaceChildren(problem(error, () => refresh(byRequest)));
    }
  }

  function plan(wait) {
    clearTimeout(timer);
    if (live && refreshes === 'live' && !document.hidden) timer = setTimeout(() => refresh(byTime), wait);
  }

  function watch() {
    if (document.hidden) clearTimeout(timer);
    else if (live) refresh(byTime);
  }

  function move() {
    clearTimeout(settled);
    settled = setTimeout(() => refresh(byMove), 300);
  }

  const self = {
    element,
    heading,
    // refresh shows how things are after a dialog.
    refresh: () => refresh(byRequest),
    // redraw shows the same data again, after something else has changed.
    redraw: () => painted && put(body, render(data, self).body, true),
    // move says that something else is in view now.
    move,
    // enter starts the screen, also one that somebody comes back to.
    enter() {
      entered = true;
      if (refreshes === 'live') {
        toggle.checked = live;
        document.addEventListener('visibilitychange', watch);
      }
      if (follow) addEventListener('scroll', move, { passive: true });
      if (refreshes === 'live' || loaded === 0) refresh(byRequest);
    },
    leave() {
      entered = false;
      pause();
      document.removeEventListener('visibilitychange', watch);
      removeEventListener('scroll', move);
    },
    // change makes a change that needs no dialog. The button waits for the answer.
    // It keeps the focus meanwhile, which a disabled one would lose.
    async change(event, work) {
      const pressed = event.currentTarget;
      if (pressed.ariaDisabled) return;
      pressed.ariaDisabled = 'true';
      changes += 1;
      pause();
      try {
        await Promise.all([work(), new Promise((done) => { setTimeout(done, moment); })]);
      } catch (error) {
        // With a token that is not accepted any more this screen is gone.
        if (error.status !== 401) complain(error);
      }
      pressed.ariaDisabled = null;
      changes -= 1;
      refresh(byChange);
    },
  };
  return self;
}
