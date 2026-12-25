import { h, patch } from './dom.js';
import { button, field, named, problem } from './parts.js';

let dialogs = 0;

// ask opens a dialog about one change and makes the change in it, so that an error
// appears where the change can be tried again. It returns what run returned, or
// undefined if the dialog was closed before.
//
// word has to be typed before the change can be made. fields are controls that
// run reads. run gets a function that says how far it is, and one that says whether
// somebody pressed "Stop", which a change of many requests asks between them.
export function ask({ title, text, fields = [], word, action, danger, long, run }) {
  dialogs += 1;
  const heading = `dialog-${dialogs}`;
  const typed = word && h('input', { type: 'text', autocomplete: 'off', spellcheck: 'false', class: 'name' });
  const go = h('button', { type: 'submit', class: danger ? 'danger' : 'primary', disabled: Boolean(word) }, action);
  const close = button('Close', () => (busy ? stop() : dialog.close()));
  const progress = h('p', { class: 'hint', role: 'status' });
  const outcome = h('div');
  const form = h(
    'form', { onsubmit: submit },
    h('h2', { id: heading }, title), text.map((line) => h('p', {}, line)), fields,
    word && field(['Type ', named(word), ' to confirm'], typed),
    progress, outcome, h('div', { class: 'buttons' }, go, close),
  );
  const dialog = h('dialog', { 'aria-labelledby': heading }, form);
  let busy = false;
  let stopped = false;
  let result;

  const unlock = () => { go.disabled = busy || Boolean(word) && typed.value.trim() !== word.trim(); };
  typed?.addEventListener('input', unlock);

  function stop() {
    stopped = true;
    close.disabled = true;
  }

  function work(on) {
    busy = on;
    unlock();
    for (const control of form.elements) if (control !== go && control !== close) control.disabled = on;
    close.disabled = on && !long;
    patch(close.firstChild, document.createTextNode(on && long ? 'Stop' : 'Close'));
  }

  async function submit(event) {
    event.preventDefault();
    if (busy || go.disabled) return;
    outcome.replaceChildren();
    stopped = false;
    const focused = document.activeElement;
    work(true);
    try {
      result = await run({ progress: (line) => progress.replaceChildren(line), stopped: () => stopped });
      dialog.close();
    } catch (error) {
      outcome.replaceChildren(problem(error));
    }
    work(false);
    // What is disabled for a while loses the focus.
    if (dialog.open) focused.focus();
  }

  // Escape closes the dialog, but not on a request that is on its way: its answer
  // would have nowhere to go.
  dialog.addEventListener('cancel', (event) => { if (busy) event.preventDefault(); });
  return new Promise((resolve) => {
    dialog.addEventListener('close', () => {
      stopped = true;
      dialog.remove();
      resolve(result);
    });
    document.body.append(dialog);
    dialog.showModal();
    (form.querySelector('input, select, textarea') ?? go).focus();
  });
}

// repeat sends the request of a bulk change until nothing remains, because one of
// them takes a thousand tasks at most. It returns how many there were in all and
// whether some remain.
export async function repeat(request, count, { stopped, told }) {
  let done = 0;
  for (;;) {
    const answer = await request();
    done += count(answer);
    told(done);
    // An answer without a task would go on for ever.
    if (!answer.remaining || stopped() || count(answer) === 0) return { done, remaining: answer.remaining };
  }
}
