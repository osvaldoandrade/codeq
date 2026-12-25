#!/usr/bin/env node
"use strict";

// Downloads the codeq binary of the release that this package belongs to, and
// checks it against the SHA256SUMS.txt of that release. A binary that cannot be
// checked, or that does not match, is refused: the script says why and ends
// with status 1, which makes npm fail the installation.
//
// install.sh in the repository follows the same rules.

const crypto = require("crypto");
const fs = require("fs");
const https = require("https");
const path = require("path");
const { pipeline } = require("stream/promises");

const pkg = require("../package.json");

const CHECKSUMS = "SHA256SUMS.txt";
const API_HOST = "api.github.com";
const MAX_REDIRECTS = 5;
const IDLE_TIMEOUT_MS = 60 * 1000;
// A release with its notes, and a list of checksums, are far smaller.
const MAX_TEXT_BYTES = 8 * 1024 * 1024;

function goosFromPlatform(platform) {
  switch (platform) {
    case "darwin":
      return "darwin";
    case "linux":
      return "linux";
    case "win32":
      return "windows";
    default:
      return null;
  }
}

function goarchFromArch(arch) {
  switch (arch) {
    case "x64":
      return "amd64";
    case "arm64":
      return "arm64";
    default:
      return null;
  }
}

// attempt runs an action and says in its error what could not be done.
async function attempt(what, action) {
  try {
    return await action();
  } catch (err) {
    throw new Error(`${what}: ${err.message}`, { cause: err });
  }
}

// open requests url and resolves to the response once it has status 200. It
// follows redirects and speaks HTTPS only. The token goes to the API alone: a
// download is redirected to another host, which has no business with it.
function open(url, options, redirects = MAX_REDIRECTS) {
  const { accept, token, get, idleTimeout } = options;
  return new Promise((resolve, reject) => {
    const target = new URL(url);
    if (target.protocol !== "https:") {
      reject(new Error(`refusing to download from ${target.href}: it is not HTTPS`));
      return;
    }
    const headers = { "User-Agent": "codeq-npm-installer", Accept: accept };
    if (token && target.host === API_HOST) {
      headers.Authorization = `Bearer ${token}`;
    }
    let active; // what an idle connection breaks off: the request, then its response
    const request = get(target, { headers }, (response) => {
      active = response;
      const status = response.statusCode || 0;
      if (status === 200) {
        resolve(response);
        return;
      }
      response.destroy();
      if (status < 300 || status > 399 || !response.headers.location) {
        reject(new Error(`HTTP ${status} for ${target.href}`));
        return;
      }
      if (redirects === 0) {
        reject(new Error(`too many redirects, the last one to ${target.href}`));
        return;
      }
      open(new URL(response.headers.location, target), options, redirects - 1).then(resolve, reject);
    });
    active = request;
    request.setTimeout(idleTimeout, () => {
      active.destroy(new Error(`${target.host} sent nothing for ${idleTimeout / 1000} seconds`));
    });
    request.on("error", reject);
  });
}

// readText returns the body of a response.
async function readText(response) {
  const chunks = [];
  let size = 0;
  for await (const chunk of response) {
    size += chunk.length;
    if (size > MAX_TEXT_BYTES) {
      throw new Error(`the answer is longer than ${MAX_TEXT_BYTES} bytes`);
    }
    chunks.push(chunk);
  }
  return Buffer.concat(chunks).toString("utf8");
}

// writeFile writes the body of a response to a new file and returns its
// SHA-256 checksum. It fails when the transfer ends early.
async function writeFile(response, file) {
  const hash = crypto.createHash("sha256");
  response.on("data", (chunk) => hash.update(chunk));
  await pipeline(response, fs.createWriteStream(file, { flags: "wx", mode: 0o600 }));
  return hash.digest("hex");
}

// checksumOf returns the checksum that sums, the text of the SHA256SUMS.txt of
// a release, lists for a file. Every line has to be "<checksum>  <name>", as
// sha256sum writes it: an error page or half a file is not a list of
// checksums, whatever it says about this file.
function checksumOf(name, sums, tag) {
  const malformed = (why) =>
    new Error(`${CHECKSUMS} of ${tag} is malformed, so ${name} cannot be checked: ${why}`);
  const lines = sums.split("\n");
  if (lines.pop() !== "") {
    throw malformed("it ends in the middle of a line");
  }
  let found = null;
  lines.forEach((line, i) => {
    // The files of releases up to v0.6.0 are listed as dist/<name>.
    const match = /^([0-9a-f]{64}) [ *](?:dist\/)?([A-Za-z0-9._+-]+)$/.exec(line);
    if (!match) {
      throw malformed(`line ${i + 1} is not a checksum and a file name`);
    }
    if (match[2] !== name) {
      return;
    }
    if (found) {
      throw malformed(`it lists ${name} twice`);
    }
    found = match[1];
  });
  if (!found) {
    throw new Error(`${CHECKSUMS} of ${tag} does not list ${name}, so it cannot be checked`);
  }
  return found;
}

// assetURLs returns a function from the name of a release asset to its URL.
// With a token it asks the API, the only way to the assets of a private
// repository.
async function assetURLs(repo, tag, options) {
  if (!options.token) {
    return (name) => `https://github.com/${repo}/releases/download/${tag}/${name}`;
  }
  const url = `https://${API_HOST}/repos/${repo}/releases/tags/${tag}`;
  const release = await attempt(`release ${tag} of ${repo} could not be read`, async () =>
    JSON.parse(await readText(await open(url, { ...options, accept: "application/vnd.github+json" })))
  );
  const assets = Array.isArray(release.assets) ? release.assets : [];
  return (name) => {
    const asset = assets.find((a) => a && a.name === name);
    if (!asset || !asset.url) {
      throw new Error(`release ${tag} of ${repo} has no ${name}`);
    }
    return asset.url;
  };
}

function replaceFile(from, to) {
  try {
    fs.renameSync(from, to);
  } catch (_) {
    // Windows can fail to replace an existing file in use; try to remove and retry.
    fs.rmSync(to, { force: true });
    fs.renameSync(from, to);
  }
}

// install puts the binary of a release for a platform, both named as in
// process, into the directory dir. The binary gets its name last, when it has
// passed the check.
async function install({
  repo,
  tag,
  platform,
  arch,
  dir,
  token = "",
  get = https.get,
  idleTimeout = IDLE_TIMEOUT_MS,
  log = console.log,
}) {
  const goos = goosFromPlatform(platform);
  const goarch = goarchFromArch(arch);
  if (!goos || !goarch) {
    throw new Error(
      [
        `there is no prebuilt binary for ${platform}/${arch}. Build it from source instead:`,
        "  curl -fsSL https://raw.githubusercontent.com/osvaldoandrade/codeq/main/install.sh | sh",
      ].join("\n")
    );
  }
  const exe = goos === "windows" ? ".exe" : "";
  const asset = `codeq-${goos}-${goarch}${exe}`;
  const file = path.join(dir, `codeq${exe}`);
  const temporary = `${file}.${process.pid}.tmp`;
  const options = { accept: "application/octet-stream", token, get, idleTimeout };

  log(`[codeq] Installing ${asset} (${tag})`);
  const urlOf = await assetURLs(repo, tag, options);
  const sums = await attempt(`${CHECKSUMS} of ${tag} could not be downloaded, so ${asset} cannot be checked`, async () =>
    readText(await open(urlOf(CHECKSUMS), options))
  );
  const expected = checksumOf(asset, sums, tag);

  fs.mkdirSync(dir, { recursive: true });
  try {
    const actual = await attempt(`${asset} of ${tag} could not be downloaded completely`, async () =>
      writeFile(await open(urlOf(asset), options), temporary)
    );
    if (actual !== expected) {
      throw new Error(
        [
          `the checksum of ${asset} is not the one in ${CHECKSUMS} of ${tag}`,
          `  expected: ${expected}`,
          `  got:      ${actual}`,
        ].join("\n")
      );
    }
    fs.chmodSync(temporary, 0o755);
    replaceFile(temporary, file);
  } finally {
    fs.rmSync(temporary, { force: true });
  }
  log(`[codeq] Installed the native binary, checksum ${expected}`);
}

module.exports = { checksumOf, install };

if (require.main === module) {
  install({
    repo: process.env.CODEQ_GITHUB_REPO || "osvaldoandrade/codeq",
    tag: process.env.CODEQ_RELEASE_TAG || `v${pkg.version}`,
    platform: process.platform,
    arch: process.arch,
    dir: path.join(__dirname, "..", "native"),
    token: (process.env.CODEQ_GITHUB_TOKEN || process.env.GITHUB_TOKEN || "").trim(),
  }).catch((err) => {
    console.error(`[codeq] Install failed: ${err.message}`);
    console.error("[codeq] Nothing was installed.");
    process.exitCode = 1;
  });
}
