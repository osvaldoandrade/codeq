// An address names the view, what it shows and its filters, so a link from an
// alert opens the right thing. It never holds the token.

// Where the console is, for example https://codeq.example.com/console/. A proxy
// may have put a path in front of it.
export const base = new URL('./', location.href);

// address writes the address of a view. Parameters without a value are left out.
export function address(view, params = {}) {
  const given = Object.entries(params).filter(([, value]) => value !== undefined && value !== '');
  const query = new URLSearchParams(given).toString();
  return query ? `${view}?${query}` : view;
}

// here reads the address of the page.
export function here() {
  return {
    view: location.pathname.slice(base.pathname.length),
    params: Object.fromEntries(new URLSearchParams(location.search)),
  };
}

// rename puts another address in place of the one the page has, and the page stays
// as it is.
export const rename = (to) => history.replaceState(history.state, '', to);

// The function that shows what the address names, which main.js sets.
let arrive = () => {};

export function onArrival(show) {
  arrive = show;
}

// go moves to another address of the console. With replace the way back does not
// lead through this one. The new place has no state yet, which tells main.js that
// nobody has been there.
export function go(to, { replace = false } = {}) {
  if (replace) history.replaceState(null, '', to);
  else history.pushState(null, '', to);
  arrive();
}
