// Constant-arrival-rate load against the demo's edge service (keep-alive HTTP/1.1).
// 1% of requests carry an X-Test-Id header, the same in every setup, so the
// "tagged" capture mode has something to forward.
import http from 'k6/http';

const RATE = Number(__ENV.RATE || 100);
const DURATION = __ENV.DURATION || '60s';
const TARGET = __ENV.TARGET || 'http://web.bench.svc:8080/work';

export const options = {
  scenarios: {
    steady: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 50,
      maxVUs: 500,
    },
  },
  summaryTrendStats: ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
  const headers = {};
  if (__ITER % 100 === 0) headers['X-Test-Id'] = `bench-${__VU}-${__ITER}`;
  http.get(TARGET, { headers });
}

export function handleSummary(data) {
  const m = data.metrics;
  const v = (name, key) => (m[name] && m[name].values[key] !== undefined ? m[name].values[key] : null);
  const out = {
    rate_target: RATE,
    rps: v('http_reqs', 'rate'),
    requests: v('http_reqs', 'count'),
    failed_ratio: v('http_req_failed', 'rate'),
    dropped_iterations: v('dropped_iterations', 'count') || 0,
    p50_ms: v('http_req_duration', 'med'),
    p90_ms: v('http_req_duration', 'p(90)'),
    p95_ms: v('http_req_duration', 'p(95)'),
    p99_ms: v('http_req_duration', 'p(99)'),
    avg_ms: v('http_req_duration', 'avg'),
    max_ms: v('http_req_duration', 'max'),
  };
  return { stdout: '\nBENCH_JSON ' + JSON.stringify(out) + '\n' };
}
