import { base } from './address.js';
import { call, useToken } from './api.js';

// The token lives in the session storage of the tab. It is gone when the tab is
// closed, no other site can read it, and no cookie is set. The name has the path
// of the console in it, because two servers behind one host share the storage.
const place = `codeq token ${base.pathname}`;

// What the token says, as whoami answers it, and undefined without one.
let caller;

export const who = () => caller;

const administers = () => caller.role === 'ADMIN' || caller.scopes.includes('codeq:admin');

// can says whether the token opens what asks for the scope, by the rules of
// docs/security/scopes.md. It only decides what the console offers. The server
// checks every request by itself.
export function can(scope) {
  return !scope || caller.scopes.includes(scope) || (scope !== 'codeq:operator' && administers());
}

// signIn asks the server what the token says, and keeps it when it is a good one.
export async function signIn(token) {
  caller = await call('GET', ['whoami'], { as: token });
  useToken(token);
  sessionStorage.setItem(place, token);
}

// lastToken is the token that the tab still has from before it was reloaded.
export const lastToken = () => sessionStorage.getItem(place);

export function signOut() {
  sessionStorage.removeItem(place);
  useToken('');
  caller = undefined;
}
