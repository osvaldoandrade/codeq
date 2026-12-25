"use strict";

// A GitHub for the tests: an HTTP server on this machine that answers for
// github.com, api.github.com and the host that the downloads are redirected to.

const http = require("http");

// localGet returns a stand-in for https.get that sends every request to the
// local server on port, with the host it was meant for in the path.
function localGet(port) {
  return (url, options, callback) =>
    http.get(
      { host: "127.0.0.1", port, path: `/${url.host}${url.pathname}`, headers: options.headers, agent: false },
      callback
    );
}

// start runs a server that answers /<host>/<path> with routes["<host>/<path>"]:
// a text, or a function of the request and the response. requests collects what
// was asked for.
async function start() {
  const github = { routes: {}, requests: [] };
  const server = http.createServer((request, response) => {
    const name = request.url.slice(1);
    github.requests.push({ name, headers: request.headers });
    const route = github.routes[name];
    if (typeof route === "function") {
      route(request, response);
    } else if (typeof route === "string") {
      response.end(route);
    } else {
      response.statusCode = 404;
      response.end("Not Found");
    }
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  github.port = server.address().port;
  github.get = localGet(github.port);
  github.stop = () => {
    server.closeAllConnections();
    return new Promise((resolve) => server.close(resolve));
  };
  return github;
}

module.exports = { start };

// Loaded with node --require, it redirects the requests of a whole process to
// the server that the test started.
if (process.env.CODEQ_TEST_GITHUB_PORT) {
  require("https").get = localGet(process.env.CODEQ_TEST_GITHUB_PORT);
}
