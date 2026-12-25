// A task can hold numbers with more digits than a JavaScript number keeps, such
// as 1234567890123456789. They are carried as the text they are, so nothing the
// console shows or sends back is rounded.

// parseJSON reads JSON. A number that JavaScript would change stays as its text:
// JSON.stringify writes it the way it came.
export function parseJSON(text) {
  return JSON.parse(text, (key, value, { source }) => (
    typeof value === 'number' && String(value) !== source ? JSON.rawJSON(source) : value
  ));
}

// The pieces of JSON that decide where a line ends: strings, which are skipped,
// white space, which is dropped, empty lists and objects, and punctuation.
const pieces = /"(?:[^"\\]|\\.)*"|\s+|\[\s*\]|\{\s*\}|[{}[\],:]/g;

// indent lays JSON out over lines. It works on the text, so the digits, the order
// of the keys and a key that is there twice stay as they are. A text that is no
// JSON comes back unchanged.
export function indent(text) {
  try {
    JSON.parse(text);
  } catch {
    return text;
  }
  let depth = 0;
  const line = () => `\n${'  '.repeat(depth)}`;
  return text.replace(pieces, (piece) => {
    switch (piece[0]) {
      case '"':
        return piece;
      case '{':
      case '[':
        if (piece.length > 1) return piece[0] + piece.at(-1);
        depth += 1;
        return piece + line();
      case '}':
      case ']':
        depth -= 1;
        return line() + piece;
      case ',':
        return piece + line();
      case ':':
        return ': ';
      default:
        return '';
    }
  });
}
