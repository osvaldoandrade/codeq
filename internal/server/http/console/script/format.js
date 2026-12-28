// How the console writes numbers and times. The interface is in English, so they
// are written the English way whatever the language of the browser is: next to
// English words, 1.204 would be read as a little more than one.

const digits = new Intl.NumberFormat('en-US', { maximumFractionDigits: 3 });

export const number = (n) => digits.format(n ?? 0);

export const plural = (n, noun, nouns = `${noun}s`) => `${number(n)} ${n === 1 ? noun : nouns}`;

// How far the clock of the server is ahead of the one of this computer, in
// milliseconds. An age is the time of the server minus a time of the server, and
// a laptop that is five minutes off must not add to it.
let ahead = 0;

// setClock learns the time from the Date header of an answer. The header has
// whole seconds and the answer took a moment, so a small difference is none.
export function setClock(date) {
  const difference = Date.parse(date) - Date.now();
  if (!Number.isNaN(difference)) ahead = Math.abs(difference) < 3000 ? 0 : difference;
}

const now = () => Date.now() + ahead;

// since says how long ago a time was, in milliseconds.
export const since = (time) => now() - new Date(time);

// span writes a length of time in one unit. It goes to the next one late, because
// "95 min" says more than "2 h".
export function span(milliseconds) {
  const seconds = Math.abs(milliseconds) / 1000;
  if (seconds < 1) return `${Math.round(seconds * 1000)} ms`;
  if (seconds < 10) return `${digits.format(Math.round(seconds * 10) / 10)} s`;
  if (seconds < 120) return `${Math.floor(seconds)} s`;
  if (seconds < 120 * 60) return `${Math.floor(seconds / 60)} min`;
  if (seconds < 48 * 3600) return `${Math.floor(seconds / 3600)} h`;
  return `${number(Math.floor(seconds / 86400))} days`;
}

// relative writes a time as its distance from now.
export function relative(date) {
  const distance = date - now();
  if (Math.abs(distance) < 1000) return distance > 0 ? 'now' : 'just now';
  const whole = span(Math.trunc(distance / 1000) * 1000);
  return distance < 0 ? `${whole} ago` : `in ${whole}`;
}

const pad = (n) => String(n).padStart(2, '0');
const dayOf = (date) => `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
const timeOf = (date) => `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;

// localMinute writes a time the way an input for a time has it, and nothing for a text
// that is no time.
export function localMinute(time) {
  const date = new Date(time ?? NaN);
  return Number.isNaN(date.getTime()) ? '' : `${dayOf(date)}T${timeOf(date).slice(0, 5)}`;
}

// exact writes a time in full: where the user is, and in UTC, which is what logs
// have. Where that is the same there is only one.
export function exact(date) {
  const local = `${dayOf(date)} ${timeOf(date)}`;
  if (date.getTimezoneOffset() === 0) return [`${local} UTC`];
  const [day, time] = date.toISOString().split('T');
  return [local, `${day === dayOf(date) ? '' : `${day} `}${time.slice(0, 8)} UTC`];
}

// seconds writes a setting that is a number of seconds.
export function seconds(n) {
  for (const [size, unit] of [[86400, 'day'], [3600, 'hour'], [60, 'minute']]) {
    if (n >= size && n % size === 0) return plural(n / size, unit);
  }
  return plural(n, 'second');
}
