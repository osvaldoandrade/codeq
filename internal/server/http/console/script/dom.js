// The page is made of elements, attributes and texts. Nothing here reads markup,
// so what a producer wrote into a task stays a text, whatever it holds.

// The attributes an element may get. What runs a script or loads something is not
// among them, and an address has a rule of its own.
const attributes = new Set([
  'autocomplete', 'autofocus', 'checked', 'class', 'colspan', 'datetime', 'disabled', 'for', 'hidden', 'id',
  'inputmode', 'list', 'max', 'maxlength', 'min', 'name', 'popover', 'popovertarget', 'readonly', 'required', 'role',
  'rows', 'scope', 'selected', 'spellcheck', 'step', 'tabindex', 'title', 'type', 'value',
]);

// What an element can listen to. A listener is a property and not one of many, so
// that patch can put another one in its place.
const listeners = ['onclick', 'onsubmit'];

// An address in the console, as address() in address.js writes it: the name of a
// view and a query. No scheme and no other place fits.
const inside = /^[a-z-]+(\?.*)?$/;

// Characters without a shape of their own, and those that turn the direction of
// the text around them. With them a task could show something else than it says.
const unseen = /[\u0000-\u0008\u000b-\u001f\u007f-\u009f\u00ad\u061c\u180e\u200b\u200e\u200f\u2028-\u202e\u2060-\u206f\ufeff\u{e0000}-\u{e007f}]/gu;

// visible writes such characters as their codes. A line that ends the Windows way
// is an ordinary line.
export function visible(text) {
  return text.replaceAll('\r\n', '\n').replace(unseen, (c) => `\\u{${c.codePointAt(0).toString(16)}}`);
}

// h makes an element: h('p', { class: 'hint' }, 'Nothing waits in ', name). A child
// is a node, a text, a number or a list of them; nothing is made of undefined, null
// and false. An attribute that is undefined, null or false is left out. onclick and
// onsubmit take a function.
export function h(tag, props, ...children) {
  const element = document.createElement(tag);
  for (const [name, value] of Object.entries(props ?? {})) {
    if (value !== undefined && value !== null && value !== false) set(element, name, value === true ? '' : value);
  }
  add(element, children);
  return element;
}

function set(element, name, value) {
  if (typeof value === 'function' && listeners.includes(name)) {
    element[name] = value;
  } else if (name === 'title' || name.startsWith('aria-')) {
    element.setAttribute(name, visible(String(value)));
  } else if (attributes.has(name) || name.startsWith('data-') || (name === 'href' && inside.test(value))) {
    element.setAttribute(name, value);
  } else {
    throw new TypeError(`the console makes no attribute ${name}="${value}"`);
  }
}

function add(element, children) {
  for (const child of children.flat(Infinity)) {
    if (child === undefined || child === null || child === false) continue;
    element.append(child instanceof Node ? child : document.createTextNode(visible(String(child))));
  }
}

const drawings = {
  dot: 'M8 3a5 5 0 1 0 0 10A5 5 0 0 0 8 3z',
  ring: 'M8 3a5 5 0 1 0 0 10A5 5 0 0 0 8 3zm0 1.6a3.4 3.4 0 1 1 0 6.8 3.4 3.4 0 0 1 0-6.8z',
  bars: 'M4 3h3v10H4zm5 0h3v10H9z',
  triangle: 'M8 2l6.6 12H1.4z',
  cross: 'M4.4 3L8 6.6 11.6 3 13 4.4 9.4 8l3.6 3.6-1.4 1.4L8 9.4 4.4 13 3 11.6 6.6 8 3 4.4z',
  check: 'M6.4 13L2 8.6l1.5-1.5 2.9 2.9 6.1-6.1L14 5.4z',
  slash: 'M12.5 2L14 3.5 3.5 14 2 12.5z',
  clock: 'M8 2a6 6 0 1 0 0 12A6 6 0 0 0 8 2zm0 1.6a4.4 4.4 0 1 1 0 8.8 4.4 4.4 0 0 1 0-8.8zM7.2 5v3.4l2.4 2.3 1.1-1.1-1.9-1.9V5z',
  down: 'M8 10.6L3 5.6l1.1-1.1L8 8.4l3.9-3.9L13 5.6z',
  copy: 'M5.5 1.5h8v10h-3v3h-8v-10h3zm1.4 1.4v1.6h3.6v5.6h1.6V2.9zM3.9 5.9v7.2h5.2V5.9z',
};

// drawing makes one of the few signs of the console. It is decoration: a word next
// to it, or the label of the button it is in, says the same.
export function drawing(name) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 16 16');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS('http://www.w3.org/2000/svg', 'path');
  path.setAttribute('d', drawings[name]);
  path.setAttribute('fill-rule', 'evenodd');
  svg.append(path);
  return svg;
}

// patch makes the node old look and work like fresh. What is the same already is
// left alone, so that a selection, the focus and the place of a scroll bar survive
// a refresh. Children with the same data-key are the same thing in another place.
export function patch(old, fresh) {
  if (old instanceof Text && fresh instanceof Text) {
    if (old.data !== fresh.data) old.data = fresh.data;
    return old;
  }
  if (!(old instanceof Element && fresh instanceof Element && alike(old, fresh))) {
    old.replaceWith(fresh);
    return fresh;
  }
  // The listeners of fresh know what it was made of. The ones of old know what
  // there was before.
  for (const name of listeners) old[name] = fresh[name];
  patchChildren(old, fresh);
  return old;
}

const alike = (a, b) => a.nodeName === b.nodeName && a.attributes.length === b.attributes.length
  && [...a.attributes].every(({ name, value }) => b.getAttribute(name) === value);

function patchChildren(old, fresh) {
  const keyed = new Map([...old.children].filter((child) => child.dataset.key).map((child) => [child.dataset.key, child]));
  // What is gone goes first. The others then need not move, and what has the focus
  // keeps it.
  const stay = new Set([...fresh.children].map((child) => child.dataset.key));
  for (const [key, child] of keyed) if (!stay.has(key)) child.remove();
  let at = old.firstChild;
  for (const child of [...fresh.childNodes]) {
    const key = child.dataset?.key;
    const same = key ? keyed.get(key) : !at?.dataset?.key && at;
    if (same) {
      if (same !== at) old.insertBefore(same, at);
      at = patch(same, child).nextSibling;
    } else {
      old.insertBefore(child, at);
    }
  }
  while (at) {
    const next = at.nextSibling;
    at.remove();
    at = next;
  }
}
