#!/usr/bin/env node
"use strict";

const fs = require("fs");
const path = require("path");
const { spawnSync } = require("child_process");

const exe = process.platform === "win32" ? ".exe" : "";
const binPath = path.join(__dirname, "..", "native", `codeq${exe}`);

if (!fs.existsSync(binPath)) {
  console.error("[codeq] Native binary not found. The install script of this package downloads it,");
  console.error("[codeq] and npm 12 and newer run such a script only when it is allowed:");
  console.error("  npm install -g --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq");
  process.exit(1);
}

const res = spawnSync(binPath, process.argv.slice(2), { stdio: "inherit" });
if (res.error) {
  console.error(`[codeq] Failed to run native binary: ${res.error.message}`);
  process.exit(1);
}
process.exit(typeof res.status === "number" ? res.status : 1);

