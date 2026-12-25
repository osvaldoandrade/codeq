"use strict";

const assert = require("assert");
const { execFile } = require("child_process");
const crypto = require("crypto");
const fs = require("fs");
const os = require("os");
const path = require("path");
const { after, afterEach, before, beforeEach, test } = require("node:test");

const { checksumOf, install } = require("../scripts/postinstall.js");
const { start } = require("./github.js");

const REPO = "osvaldoandrade/codeq";
const TAG = "v1.2.3";
const ASSET = "codeq-linux-amd64";
const BINARY = "the program of v1.2.3";
const DOWNLOADS = `github.com/${REPO}/releases/download/${TAG}/`;
const RELEASE = `api.github.com/repos/${REPO}/releases/tags/${TAG}`;

const sha256 = (text) => crypto.createHash("sha256").update(text).digest("hex");
const LINE = `${sha256(BINARY)}  ${ASSET}\n`;

let github;
let dir;

before(async () => {
  github = await start();
});

after(() => github.stop());

beforeEach(() => {
  github.requests.length = 0;
  // Like the real one, github.com sends a download to another host.
  const redirect = (name) => (_, response) => {
    response.writeHead(302, { location: `https://objects.example.com/${name}?signature=x` });
    response.end();
  };
  github.routes = {
    [DOWNLOADS + ASSET]: redirect(ASSET),
    [`${DOWNLOADS}SHA256SUMS.txt`]: redirect("SHA256SUMS.txt"),
    [`objects.example.com/${ASSET}`]: BINARY,
    "objects.example.com/SHA256SUMS.txt": `${sha256("other")}  codeq-darwin-arm64\n${LINE}`,
  };
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "codeq-npm-test-"));
});

afterEach(() => fs.rmSync(dir, { recursive: true }));

// run installs codeq for linux/x64 into dir/native, where an older one is.
async function run(options) {
  const native = path.join(dir, "native");
  fs.mkdirSync(native, { recursive: true });
  fs.writeFileSync(path.join(native, "codeq"), "the old program");
  await install({
    repo: REPO,
    tag: TAG,
    platform: "linux",
    arch: "x64",
    dir: native,
    get: github.get,
    log: () => {},
    ...options,
  });
}

// installed returns what the directory holds, by file name.
function installed() {
  const native = path.join(dir, "native");
  const files = {};
  for (const name of fs.readdirSync(native)) {
    files[name] = fs.readFileSync(path.join(native, name), "utf8");
  }
  return files;
}

test("installs a binary that matches", async () => {
  await run();
  assert.strictEqual(fs.statSync(path.join(dir, "native", "codeq")).mode & 0o777, 0o755);
  assert.deepStrictEqual(installed(), { codeq: BINARY });
});

test("installs the binary of Windows with its extension", async () => {
  const name = "codeq-windows-arm64.exe";
  github.routes[DOWNLOADS + name] = "a windows program";
  github.routes["objects.example.com/SHA256SUMS.txt"] = `${sha256("a windows program")}  ${name}\n`;
  await run({ platform: "win32", arch: "arm64" });
  assert.deepStrictEqual(installed(), { codeq: "the old program", "codeq.exe": "a windows program" });
});

const refusals = {
  "another binary": {
    prepare: () => (github.routes[`objects.example.com/${ASSET}`] = "another program"),
    reason: [
      `the checksum of ${ASSET} is not the one in SHA256SUMS.txt of ${TAG}`,
      `expected: ${sha256(BINARY)}`,
      `got:      ${sha256("another program")}`,
    ],
  },
  "a binary that ends early": {
    prepare: () =>
      (github.routes[`objects.example.com/${ASSET}`] = (_, response) => {
        response.writeHead(200, { "content-length": BINARY.length });
        response.write(BINARY.slice(0, 5), () => response.destroy());
      }),
    reason: [`${ASSET} of ${TAG} could not be downloaded completely`],
  },
  "a binary that stops arriving": {
    prepare: () =>
      (github.routes[`objects.example.com/${ASSET}`] = (_, response) => {
        response.writeHead(200, { "content-length": BINARY.length });
        response.write(BINARY.slice(0, 5));
      }),
    options: { idleTimeout: 200 },
    reason: ["could not be downloaded completely", "objects.example.com sent nothing for 0.2 seconds"],
  },
  "no binary": {
    prepare: () => delete github.routes[DOWNLOADS + ASSET],
    reason: [`${ASSET} of ${TAG} could not be downloaded completely`, "HTTP 404"],
  },
  "no checksums": {
    prepare: () => delete github.routes[`${DOWNLOADS}SHA256SUMS.txt`],
    reason: [`SHA256SUMS.txt of ${TAG} could not be downloaded, so ${ASSET} cannot be checked`, "HTTP 404"],
  },
  "checksums that end early": {
    prepare: () =>
      (github.routes["objects.example.com/SHA256SUMS.txt"] = (_, response) => {
        response.writeHead(200, { "content-length": 2 * LINE.length });
        response.write(LINE, () => response.destroy());
      }),
    reason: [`SHA256SUMS.txt of ${TAG} could not be downloaded`],
  },
  "a page instead of checksums": {
    prepare: () => (github.routes["objects.example.com/SHA256SUMS.txt"] = `<html>\n${LINE}</html>\n`),
    reason: ["is malformed", "line 1 is not a checksum and a file name"],
  },
  "a redirect to plain HTTP": {
    prepare: () =>
      (github.routes[DOWNLOADS + ASSET] = (_, response) => {
        response.writeHead(302, { location: `http://objects.example.com/${ASSET}` });
        response.end();
      }),
    reason: [`refusing to download from http://objects.example.com/${ASSET}: it is not HTTPS`],
  },
  "a redirect without end": {
    prepare: () =>
      (github.routes[DOWNLOADS + ASSET] = (_, response) => {
        response.writeHead(302, { location: `/${REPO}/releases/download/${TAG}/${ASSET}` });
        response.end();
      }),
    reason: ["too many redirects"],
  },
  "a platform without a binary": {
    prepare: () => {},
    options: { platform: "sunos" },
    reason: ["there is no prebuilt binary for sunos/x64", "install.sh"],
  },
};

for (const [name, { prepare, options, reason }] of Object.entries(refusals)) {
  test(`refuses ${name}`, async () => {
    prepare();
    await assert.rejects(run(options), (err) => {
      for (const part of reason) {
        assert.ok(err.message.includes(part), `${JSON.stringify(part)} is missing in: ${err.message}`);
      }
      return true;
    });
    assert.deepStrictEqual(installed(), { codeq: "the old program" });
  });
}

test("does not download a binary that it could not check", async () => {
  github.routes["objects.example.com/SHA256SUMS.txt"] = "";
  await assert.rejects(run(), /does not list codeq-linux-amd64/);
  assert.ok(!github.requests.some(({ name }) => name.endsWith(ASSET)));
  assert.deepStrictEqual(installed(), { codeq: "the old program" });
});

test("reads the checksums as sha256sum writes them", () => {
  const sum = sha256(BINARY);
  assert.strictEqual(checksumOf(ASSET, LINE, TAG), sum);
  assert.strictEqual(checksumOf(ASSET, `${sum} *${ASSET}\n`, TAG), sum);
  assert.strictEqual(checksumOf(ASSET, `${sum}  dist/${ASSET}\n`, TAG), sum, "the form of v0.6.0 and older");
});

for (const [name, sums] of Object.entries({
  "a line cut off": LINE + LINE.slice(0, 70),
  "an empty line": `${LINE}\n`,
  "a Windows line end": LINE.replace("\n", "\r\n"),
  "a short checksum": LINE.slice(1),
  "a checksum in capitals": LINE.slice(0, 64).toUpperCase() + LINE.slice(64),
  "one space": LINE.replace("  ", " "),
  "a file of another directory": LINE.replace(ASSET, `other/${ASSET}`),
  "two checksums for the file": `${LINE}${sha256("other")}  dist/${ASSET}\n`,
})) {
  test(`takes checksums with ${name} for malformed`, () => {
    assert.throws(() => checksumOf(ASSET, sums, TAG), /is malformed, so codeq-linux-amd64 cannot be checked/);
  });
}

for (const [name, sums] of Object.entries({
  nothing: "",
  "other files": `${sha256(BINARY)}  x${ASSET}\n${sha256(BINARY)}  ${ASSET}.exe\n`,
})) {
  test(`refuses checksums of ${name}`, () => {
    assert.throws(() => checksumOf(ASSET, sums, TAG), /does not list codeq-linux-amd64, so it cannot be checked/);
  });
}

test("asks the API when there is a token, and gives it to nobody else", async () => {
  const asset = (name) => `api.github.com/repos/${REPO}/releases/assets/${name}`;
  github.routes[RELEASE] = JSON.stringify({
    assets: [ASSET, "SHA256SUMS.txt"].map((name) => ({ name, url: `https://${asset(name)}` })),
  });
  github.routes[asset(ASSET)] = github.routes[DOWNLOADS + ASSET];
  github.routes[asset("SHA256SUMS.txt")] = github.routes[`${DOWNLOADS}SHA256SUMS.txt`];
  await run({ token: "a-secret" });
  assert.deepStrictEqual(installed(), { codeq: BINARY });
  assert.strictEqual(github.requests.length, 5);
  for (const { name, headers } of github.requests) {
    const want = name.startsWith("api.github.com/") ? "Bearer a-secret" : undefined;
    assert.strictEqual(headers.authorization, want, name);
  }
});

test("refuses a release without checksums when it asks the API", async () => {
  github.routes[RELEASE] = JSON.stringify({ assets: [{ name: ASSET, url: "https://api.github.com/x" }] });
  await assert.rejects(run({ token: "a-secret" }), /release v1.2.3 of osvaldoandrade\/codeq has no SHA256SUMS.txt/);
  assert.deepStrictEqual(installed(), { codeq: "the old program" });
});

// The package as npm unpacks it, for a release whose binary, the same for every
// platform, is a script. node runs one of its files as npm does, with the
// requests going to the server of the test.
const PROGRAM = '#!/bin/sh\necho "codeq got $*"\nexit 7\n';

function unpack() {
  for (const name of ["package.json", "scripts", "bin"]) {
    fs.cpSync(path.join(__dirname, "..", name), path.join(dir, name), { recursive: true });
  }
  const assets = ["linux", "darwin"].flatMap((system) => [`codeq-${system}-amd64`, `codeq-${system}-arm64`]);
  for (const asset of assets) {
    github.routes[DOWNLOADS + asset] = PROGRAM;
  }
  github.routes["objects.example.com/SHA256SUMS.txt"] = assets.map((name) => `${sha256(PROGRAM)}  ${name}\n`).join("");
  return assets;
}

function node(...args) {
  const env = { PATH: process.env.PATH, CODEQ_TEST_GITHUB_PORT: github.port, CODEQ_RELEASE_TAG: TAG };
  const options = { cwd: dir, env, timeout: 60 * 1000 };
  return new Promise((resolve) => {
    execFile(process.execPath, ["--require", path.join(__dirname, "github.js"), ...args], options, (err, stdout, stderr) =>
      resolve({ status: err ? err.code : 0, stdout, stderr })
    );
  });
}

test("gives npm a package that runs the binary", async () => {
  unpack();
  const installation = await node("scripts/postinstall.js");
  assert.strictEqual(installation.status, 0, installation.stderr);
  assert.match(installation.stdout, new RegExp(`checksum ${sha256(PROGRAM)}`));
  const run = await node("bin/codeq.js", "version", "--json");
  assert.deepStrictEqual(run, { status: 7, stdout: "codeq got version --json\n", stderr: "" });
});

test("makes npm fail when it refuses, and leaves nothing behind", async () => {
  for (const asset of unpack()) {
    github.routes[DOWNLOADS + asset] = "another program";
  }
  const installation = await node("scripts/postinstall.js");
  assert.strictEqual(installation.status, 1);
  assert.match(installation.stderr, /Install failed: the checksum of codeq-/);
  assert.match(installation.stderr, /Nothing was installed/);
  assert.deepStrictEqual(installed(), {});
});

test("says what to do when npm did not run its script", async () => {
  unpack();
  const run = await node("bin/codeq.js", "version");
  assert.strictEqual(run.status, 1);
  assert.match(run.stderr, /--allow-scripts=@osvaldoandrade\/codeq/);
});
