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

export const complain = (error, again) => message(problem(error, again), true);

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
const pressable = ':is(a, button, input, select, textarea, label)';

// inUse says that somebody may be about to press something in the element: a
// dialog about it is open, the keyboard is in it, the pointer is on something that
// can be pressed, or was moved over it a moment ago.
function inUse(element) {
  if (document.querySelector('dialog[open]') || element.querySelector(':focus-visible')) return true;
  const recent = performance.now() - moved < 3000;
  if (!hasPointer.matches) return recent;
  return element.matches(':hover') && (recent || element.querySelector(`${pressable}:hover`) !== null);
}

// layout says what of an element would move under a pointer: its rows and what
// can be pressed. When it is the same before and after, only values changed.
const layout = (element) => [...element.querySelectorAll('[data-key], a, button')]
  .map((e) => e.dataset.key ?? e.getAttribute('href') ?? e.textContent).join('\n');

// ------------------------------------------------------------------- freshness

// How long the console waits before it asks again, in milliseconds.
const interval = 5000;

// A request that takes long is work for the server. After one the console waits
// this many times as long as it took, so it never keeps the server busy for more
// than a twentieth of the time.
const rest = 19;

// Why a screen is refreshed.
const byTime = Symbol('time');
const byHand = Symbol('hand');
const byArrival = Symbol('arrival');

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
//            pressed "Refresh", and paint shows a part of it already.
//   render   makes { state, actions, tabs, body } of it. It is called again with
//            every refresh, and only what differs is changed.
//   refreshes  when load runs again: 'live' is every few seconds, 'asked' only when
//            somebody presses "Refresh", and 'never' is for a form, which must not
//            change while it is filled in.
//   follow   says that load only gets what is in view, so it has to run again
//            when the page is scrolled.
export function screen({ title, named: isName, trail, tools, load = () => undefined, render, refreshes = 'live', follow }) {
  const heading = h('h1', { tabindex: '-1' }, isName ? [named(title), copyButton(title, 'the name')] : title);
  const status = h('span', { class: 'updated' });
  const condition = h('div', { class: 'condition' });
  const actions = h('div', { class: 'actions' });
  const tabs = h('div', { class: 'above' });
  const body = h('div', { class: 'body' }, h('p', { class: 'hint', role: 'status' }, 'Loading …'));
  const toggle = h('input', { type: 'checkbox', checked: live });
  const refreshing = refreshes !== 'never' && h(
    'div', { class: 'refreshing' }, status, button('Refresh', () => refresh(byHand)),
    refreshes === 'live' && h('label', { title: 'Refresh every few seconds while this tab is visible' }, toggle, 'Live'),
  );
  const element = h(
    'div', { class: 'screen' },
    h('div', { class: 'top' }, trail && h('p', { class: 'trail' }, link(...trail)), !trail && heading, refreshing),
    trail && h('div', { class: 'title' }, heading, condition, actions),
    tabs, tools, body,
  );

  let entered = false;
  let request;
  let timer;
  let retry;
  let settled;
  let data;
  let loaded = 0;
  let failures = 0;

  toggle.addEventListener('change', () => {
    live = toggle.checked;
    localStorage.setItem(setting, live ? 'on' : 'off');
    if (live) refresh();
    else clearTimeout(timer);
  });

  // paint shows the data. While somebody is about to press something, a change
  // that would move it has to wait.
  function paint(fresh, now = false) {
    clearTimeout(retry);
    data = fresh;
    const { state: how, actions: buttons, tabs: above, body: content } = render(data, self);
    const next = [
      h('div', { class: 'condition' }, how), h('div', { class: 'actions' }, buttons),
      h('div', { class: 'above' }, above), h('div', { class: 'body' }, content),
    ];
    const shown = [condition, actions, tabs, body];
    const waits = !now && loaded > 0 && shown.some((old, i) => inUse(old) && layout(old) !== layout(next[i]));
    if (waits) retry = setTimeout(() => paint(data), 500);
    else shown.forEach((old, i) => patch(old, next[i]));
    tell(waits ? 'Changes wait while you point at the list' : `Updated ${lately()}`);
  }

  const lately = () => new Date(loaded).toTimeString().slice(0, 8);

  function tell(text, old = false) {
    status.textContent = loaded > 0 ? text : '';
    status.classList.toggle('old', old);
  }

  // refresh asks the API again. When somebody is waiting for it, because of the
  // button or because the screen has just opened, the answer is shown at once.
  async function refresh(why = byTime) {
    clearTimeout(timer);
    // A dialog can end after its screen is gone.
    if (!entered) return;
    request?.abort();
    const mine = new AbortController();
    request = mine;
    const began = performance.now();
    const now = why !== byTime;
    try {
      const fresh = await load({ signal: mine.signal, asked: why === byHand, paint: (part) => paint(part, now) });
      if (mine.signal.aborted) return;
      loaded = Date.now();
      paint(fresh, now);
      if (failures > 0) hush();
      failures = 0;
    } catch (error) {
      if (mine.signal.aborted) return;
      failures += 1;
      fail(error);
    }
    plan(performance.now() - began);
  }

  // fail says that the data could not be read. What is shown already stays, with
  // a note that it is old: it is better than nothing.
  function fail(error) {
    if (loaded > 0) {
      complain(error, () => { hush(); refresh(byHand); });
      tell(`Not updated since ${lately()}`, true);
    } else {
      body.replaceChildren(problem(error, () => refresh(byHand)));
    }
  }

  function plan(took) {
    clearTimeout(timer);
    if (!live || refreshes !== 'live' || document.hidden) return;
    timer = setTimeout(() => refresh(byTime), Math.max(interval, rest * took) * 2 ** Math.min(failures, 4));
  }

  function watch() {
    if (document.hidden) clearTimeout(timer);
    else if (live) refresh();
  }

  function scrolled() {
    clearTimeout(settled);
    settled = setTimeout(refresh, 300);
  }

  const self = {
    element,
    heading,
    refresh,
    // redraw shows the same data again, after something else has changed.
    redraw: () => paint(data, true),
    // enter starts the screen, also one that somebody comes back to.
    enter() {
      entered = true;
      if (refreshes === 'live') {
        toggle.checked = live;
        document.addEventListener('visibilitychange', watch);
      }
      if (follow) addEventListener('scroll', scrolled, { passive: true });
      if (refreshes === 'live' || loaded === 0) refresh(byArrival);
    },
    leave() {
      entered = false;
      clearTimeout(timer);
      clearTimeout(retry);
      clearTimeout(settled);
      request?.abort();
      document.removeEventListener('visibilitychange', watch);
      removeEventListener('scroll', scrolled);
    },
    // change makes a change that needs no dialog. The button waits for the answer.
    async change(event, work) {
      const pressed = event.currentTarget;
      pressed.disabled = true;
      clearTimeout(timer);
      try {
        await work();
      } catch (error) {
        // With a token that is not accepted any more this screen is gone.
        if (error.status === 401) return;
        complain(error);
        pressed.disabled = false;
      }
      refresh();
    },
  };
  return self;
}
