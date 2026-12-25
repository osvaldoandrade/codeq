import { address } from './address.js';
import { h } from './dom.js';
import { indent, parseJSON } from './json.js';
import { button, choice, field, problem } from './parts.js';
import { screen } from './screen.js';

// Forms over one object of the API: a schedule, or the policy of a topic. A field
// has the name that the API uses for it, so a refusal finds the field it is about.

// A Mistake is something in a field that cannot be sent at all.
class Mistake extends Error {
  constructor(name, text) {
    super(text);
    this.field = name;
  }
}

export function textField(name, label, value, hint, props) {
  const control = h('input', { type: 'text', value, autocomplete: 'off', spellcheck: 'false', ...props });
  return { name, control, view: field(label, control, hint), value: () => control.value.trim() || undefined };
}

// numberField leaves a zero out, because the API takes it for "not set".
export function numberField(name, label, value, hint, props) {
  const control = h('input', { type: 'number', value: value || undefined, min: '0', step: '1', ...props });
  return { name, control, view: field(label, control, hint), value: () => (control.value === '' ? undefined : Number(control.value)) };
}

export function choiceField(name, label, value, options, hint) {
  const control = choice(options, value);
  return { name, control, view: field(label, control, hint), value: () => control.value || undefined };
}

export function checkField(name, label, value, hint) {
  const control = h('input', { type: 'checkbox', checked: Boolean(value) });
  return { name, control, view: field(label, control, hint), value: () => control.checked || undefined };
}

// numbersField is for a list of numbers such as "0, 5, 9".
export function numbersField(name, label, value, hint, props) {
  const made = textField(name, label, value?.join(', '), hint, { inputmode: 'numeric', ...props });
  return {
    ...made,
    value() {
      const parts = made.control.value.split(/[\s,;]+/).filter(Boolean);
      const odd = parts.find((part) => !/^\d+$/.test(part));
      if (odd !== undefined) throw new Mistake(name, `"${odd}" is not a whole number.`);
      return parts.map(Number);
    },
  };
}

export function jsonField(name, label, value, hint) {
  const control = h('textarea', { rows: '8', spellcheck: 'false' });
  control.value = value === undefined ? '' : indent(JSON.stringify(value));
  return {
    name,
    control,
    view: field(label, control, hint),
    value() {
      if (control.value.trim() === '') return undefined;
      try {
        return parseJSON(control.value);
      } catch (error) {
        throw new Mistake(name, `This is not JSON: ${error.message}`);
      }
    },
  };
}

// editor is the screen of a form over one object.
//
//   trail    where the object is shown: [view, params, title].
//   read     gets the object, with its version, or undefined if there is none.
//   groups   makes the fields of it: [title, field, field, …] for each group.
//   write    sends the values. It gets them by the name of their fields, and the
//            object as it is now, for what is in no field.
//   done     goes on after that.
export function editor({ title, trail, read, groups, write, done }) {
  return screen({
    title,
    trail,
    refreshes: 'never',
    load: ({ signal }) => read(signal),
    render: (object) => ({ body: form({ object, trail, groups: groups(object), read, write, done }) }),
  });
}

function form({ object, trail: [view, params], groups, read, write, done }) {
  const fields = groups.flatMap(([, ...rest]) => rest);
  const outcome = h('div');
  const save = h('button', { type: 'submit', class: 'primary' }, 'Save');
  let version = object?.version;

  // refuse puts the message at the field it is about, or at the end of the form.
  function refuse(error) {
    const wrong = fields.find(({ name }) => name === error.field);
    if (!wrong) {
      outcome.replaceChildren(problem(error));
      return;
    }
    wrong.control.setAttribute('aria-invalid', 'true');
    wrong.view.append(h('p', { class: 'error', role: 'alert' }, error.message));
    wrong.control.focus();
  }

  function clear() {
    outcome.replaceChildren();
    for (const { control, view } of fields) {
      control.removeAttribute('aria-invalid');
      view.querySelector('.error')?.remove();
    }
  }

  // The API has no way to change an object only if nobody else has done so
  // meanwhile. Reading it again right before leaves a moment, not an hour.
  function changedMeanwhile(latest) {
    const over = () => {
      version = latest?.version;
      element.requestSubmit(save);
    };
    outcome.replaceChildren(h(
      'div', { class: 'problem', role: 'alert' },
      h('p', { class: 'title' }, 'Somebody else has changed this since you opened it.'),
      h('p', {}, 'Open it again to see what it is now, or save what you have here over it.'),
      button('Save over it', over),
    ));
  }

  async function submit(event) {
    event.preventDefault();
    clear();
    save.disabled = true;
    try {
      const values = Object.fromEntries(fields.map(({ name, value }) => [name, value()]));
      const latest = await read();
      if (latest?.version === version) done(await write(values, latest));
      else changedMeanwhile(latest);
    } catch (error) {
      refuse(error);
    } finally {
      save.disabled = false;
    }
  }

  const element = h(
    'form', { class: 'editor', onsubmit: submit },
    groups.map(([title, ...rest]) => h('fieldset', {}, h('legend', {}, title), h('div', { class: 'grid' }, rest.map(({ view }) => view)))),
    outcome, h('div', { class: 'buttons' }, save, h('a', { href: address(view, params), class: 'button' }, 'Leave it as it is')),
  );
  return element;
}
