import { base } from './address.js';
import { setClock } from './format.js';
import { parseJSON } from './json.js';

// The API of the server that serves this page. Every request of the console goes
// there: the security policy of the page allows no other origin.
const root = new URL('../v1/codeq/', base);

// How long a request may take. After that nobody knows whether it did something.
const patience = 30_000;

let token = '';

// What happens when the server does not accept the token any more.
let refused = () => {};

// useToken sets the token of all requests that follow.
export function useToken(value) {
  token = value;
}

export function onRefusedToken(react) {
  refused = react;
}

// The codes that say that nothing was written, among those of a server that could
// not do what it was asked for (docs/errors.md). A test holds them to the codes of
// the API. A refusal has another status, and leaves everything as it was too.
const untouched = new Set(['auth_unavailable', 'feature_unavailable', 'leader_unavailable', 'not_leader', 'not_ready']);

// An ApiError is an answer that is none: a refusal of the API, or the lack of an
// answer, whose status is 0.
export class ApiError extends Error {
  constructor({ message, status = 0, code = '', field = '', requestId = '', retryAfter = 0, change = false, bulk = false }) {
    super(message);
    Object.assign(this, { status, code, field, requestId, retryAfter, change, bulk });
  }

  // open says that a change may have happened, or a part of it. Nobody knows.
  get open() {
    return this.change && (this.status === 0 || (this.status >= 500 && !untouched.has(this.code)));
  }
}

// call sends one request and returns the answer. path is a list of segments, and
// each of them can be a name. When signal is aborted nobody waits for the answer
// any more, and call throws the reason of the signal. as is another token than the
// one of the session, for the question whether it is a good one. bulk says that the
// request changes many things one after the other.
export async function call(method, path, { query, body, signal, as, bulk } = {}) {
  const kind = { change: method !== 'GET', bulk };
  const used = as ?? token;
  let response;
  let text;
  try {
    response = await fetch(target(path, query), {
      method,
      headers: { Authorization: `Bearer ${used}`, ...(body !== undefined && { 'Content-Type': 'application/json' }) },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
      redirect: 'error',
      signal: AbortSignal.any([AbortSignal.timeout(patience), ...(signal ? [signal] : [])]),
    });
    text = await response.text();
  } catch (error) {
    signal?.throwIfAborted();
    const late = error.name === 'TimeoutError';
    throw new ApiError({ message: late ? `No answer came in ${patience / 1000} s.` : 'The connection failed.', ...kind });
  }
  try {
    return read(response, text, kind);
  } catch (error) {
    // An answer to a token that was given up meanwhile says nothing about the one
    // in use.
    if (error.status === 401 && used === token) refused(error);
    throw error;
  }
}

// The API has at most this many entries on a page.
const most = 500;

// listAll follows a list of the API to its last page, and returns all of its entries.
// of is the name that they have in the answer.
export async function listAll(path, of, signal) {
  const entries = [];
  let cursor;
  do {
    const answer = await call('GET', path, { signal, query: { limit: most, cursor } });
    entries.push(...answer[of]);
    cursor = answer.nextCursor;
  } while (cursor);
  return entries;
}

// build asks which build answers, and for the cluster it belongs to. That address is not
// below the one of the API, so a proxy may lead to another place there: it gets no
// token, and what is no answer of codeQ is none.
export async function build(signal) {
  try {
    const response = await fetch(new URL('../version', base), { cache: 'no-store', redirect: 'error', signal });
    const answer = await response.json();
    return answer.dataFormatVersion === undefined ? undefined : answer;
  } catch {
    signal.throwIfAborted();
    return undefined;
  }
}

// each does the work for every item of a list, a few of them at a time.
export async function each(items, work) {
  const rest = [...items];
  const worker = async () => {
    while (rest.length > 0) await work(rest.shift());
  };
  await Promise.all(Array.from({ length: 4 }, worker));
}

function read(response, text, kind) {
  setClock(response.headers.get('Date'));
  let answer;
  try {
    answer = text === '' ? {} : parseJSON(text);
  } catch {
    // A proxy in front of the server answers in its own words.
  }
  if (response.ok && answer) return answer;
  throw new ApiError({
    message: answer?.message ?? `What answered is not codeQ: ${response.status} ${response.statusText}`.trim(),
    status: response.ok ? 502 : response.status,
    code: answer?.error,
    field: answer?.field,
    requestId: response.headers.get('X-Request-Id') ?? '',
    retryAfter: Number(response.headers.get('Retry-After')) || 0,
    ...kind,
  });
}

// addressable says whether the API has an address for a name. One with a slash, and
// the names "." and "..", would lead to another route than the one that is meant.
// Only the tasks of an old release can have such names.
export const addressable = (name) => name !== '' && name !== '.' && name !== '..' && !name.includes('/');

function target(path, query = {}) {
  const odd = path.find((segment) => !addressable(segment));
  if (odd !== undefined) throw new ApiError({ message: `The API has no address for the name "${odd}".`, status: 400 });
  const url = new URL(path.map(encodeURIComponent).join('/'), root);
  for (const [name, value] of Object.entries(query)) {
    if (value !== undefined && value !== '') url.searchParams.set(name, value);
  }
  return url;
}
