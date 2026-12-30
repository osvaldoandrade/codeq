// Not part of the repository. The workflow of the branch trial/perf-full puts a
// copy of this file beside each scenario of loadtest/k6. It runs that scenario
// as it is, and asks k6 to report the requests of each kind by themselves.
import * as scenario from "./SCRIPT";

const thresholds = Object.assign({}, scenario.options.thresholds);
const always = { http_req_duration: "max>=0", http_reqs: "count>=0", http_req_failed: "rate>=0" };
for (const kind of ["create", "claim", "result"]) {
  for (const metric in always) {
    const name = `${metric}{endpoint:${kind}}`;
    thresholds[name] = thresholds[name] || [always[metric]];
  }
}

export const options = Object.assign({}, scenario.options, {
  thresholds,
  summaryTrendStats: ["avg", "min", "med", "p(90)", "p(95)", "p(99)", "max"],
});

export function handleSummary(data) {
  return { [__ENV.PERF_SUMMARY]: JSON.stringify(data) };
}
