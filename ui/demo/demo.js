// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Fake API for reviewing the UI with `make run-ui-demo`; not embedded in the binary.
// Plays a Flagger canary release from 7.0.0 in blue to 7.0.1 in green: the canary pods
// take a growing share of traffic up to half, the primary is promoted to the new
// version, then the API goes away for a few seconds.
// Echo answers with the calls of a weather service: satellite fails one call in three,
// forecast is sometimes slow, radar takes seconds every fifth echo from the first, every
// seventh echo fails and every thirteenth never answers. Echo answers carry Server-Timing,
// and every fifth echo from the fourth spends seconds on the network.

let step = 0,
  pings = 0,
  host = "";

function info() {
  step++;
  if (step > 46 && step <= 50) throw new TypeError("demo outage");
  const promoted = step > 36;
  const canary =
    !promoted && Math.random() < Math.max(0, Math.min(0.5, (step - 4) / 60));
  const pods = promoted
    ? [
        "podinfo-primary-5d8c7f6b94-m2xvd",
        "podinfo-primary-5d8c7f6b94-t9bqk",
        "podinfo-primary-5d8c7f6b94-w6rhn",
      ]
    : canary
      ? ["podinfo-6f8d7c9b54-h7xkq", "podinfo-6f8d7c9b54-r2m9d"]
      : [
          "podinfo-primary-7b5c6d8f9-4tzwn",
          "podinfo-primary-7b5c6d8f9-kq8sv",
          "podinfo-primary-7b5c6d8f9-zl2pj",
        ];
  const next = promoted || canary;
  host = pods[Math.floor(Math.random() * pods.length)];
  return {
    hostname: host,
    node: "kind-worker",
    version: next ? "7.0.1" : "7.0.0",
    revision: next
      ? "a4e2c7d9f1b3586e0c2d4f6a8b1c3e5d7f9a2b4c"
      : "59437a333ca331d7f50947a03d389dc26e7a5123",
    color: next ? "#2f7d4f" : "#1f4e8c",
    message: "greetings from podinfo",
    logo: "/ui/cuddle_clap.gif",
    goos: "linux",
    goarch: "amd64",
    runtime: "go1.27.4",
    num_goroutine: String(7 + Math.floor(Math.random() * 4)),
    num_cpu: "4",
  };
}

function json(body, status, headers) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json", ...headers },
  });
}

function env(hostname, color) {
  return {
    PATH: "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
    HOSTNAME: hostname,
    PODINFO_UI_COLOR: color,
    PODINFO_CACHE_SERVER: "rediss://podinfo-redis:6379",
    PODINFO_CACHE_PASSWORD: "[REDACTED]",
    OTEL_EXPORTER_OTLP_ENDPOINT: "http://otel-collector.monitoring:4318",
    OTEL_RESOURCE_ATTRIBUTES:
      "k8s.namespace.name=apps,k8s.pod.name=" +
      hostname +
      ",k8s.node.name=kind-worker",
    OTEL_SERVICE_NAME: "podinfo",
    KUBERNETES_SERVICE_HOST: "10.96.0.1",
    KUBERNETES_SERVICE_PORT: "443",
  };
}

const headers = {
  Accept: ["*/*"],
  Cookie: ["[REDACTED]"],
  Traceparent: ["00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"],
  "User-Agent": [navigator.userAgent],
  "X-Forwarded-For": ["203.0.113.24, 10.244.0.1"],
  "X-Forwarded-Host": ["podinfo.example.com"],
  "X-Forwarded-Proto": ["https"],
  "X-Request-Id": ["3f9c1b2e-7a4d-4c8e-9b1f-2d6e8a0c4f5b"],
};

function pod() {
  const { color, logo, message, ...runtime } = info();
  return json({ ...runtime, env: env(runtime.hostname, color), headers }, 200);
}

const between = (min, max) => min + Math.random() * (max - min);
const seconds = (ms) => `${(ms / 1000).toFixed(6)}s`;
const took = (calls) =>
  Math.max(0, ...calls.map((c) => parseFloat(c.duration) * 1000));

// A call takes its own time plus the slowest of the calls it makes.
function call(url, hostname, ms, backends = []) {
  return {
    url,
    status: backends.length ? 200 : 202,
    duration: seconds(ms + took(backends)),
    hostname,
    ...(backends.length ? { backends } : {}),
  };
}

function satellite() {
  const url = "http://satellite:9898/echo";
  const roll = Math.random();
  if (roll < 0.2)
    return {
      url,
      duration: seconds(between(1, 3)),
      error: `Post "${url}": dial tcp 10.96.122.242:9898: connect: connection refused`,
    };
  if (roll < 0.33)
    return {
      url,
      status: 500,
      duration: seconds(between(30, 60)),
      hostname: "satellite-5d7b9c6f8-q8wlr",
      error: "response status code 500",
    };
  return call(url, "satellite-5d7b9c6f8-q8wlr", between(10, 20));
}

function graph(slowRadar) {
  const slow = Math.random() < 0.15;
  return {
    // The pod that answered the last poll, renamed to the root of the graph.
    hostname: host.replace(/^podinfo(-primary)?/, "weather"),
    body: "{}",
    backends: [
      call(
        "http://nowcast:9898/echo",
        "nowcast-7b9d5c8f4-k2xvq",
        between(4, 9),
        [
          call(
            "http://station:9898/echo",
            "station-6c8f7d9b5-m4tzn",
            between(5, 12),
          ),
          satellite(),
          call(
            "http://radar:9898/echo",
            "radar-8f6c4d7b9-z5nkp",
            slowRadar ? between(2500, 4500) : between(8, 16),
          ),
        ],
      ),
      call(
        "http://forecast:9898/echo",
        "forecast-6d9f8b7c5-t7hxs",
        slow ? between(300, 600) : between(10, 20),
      ),
      call(
        "http://climate:9898/echo",
        "climate-7c5b8d6f9-w2jgm",
        between(6, 14),
      ),
    ],
  };
}

window.fetch = (url, options) => {
  if (String(url).endsWith("/api/info"))
    return new Promise((resolve) => resolve(json(info(), 200)));
  if (String(url).endsWith("/api/pod"))
    return new Promise((resolve) => resolve(pod()));
  return new Promise((resolve, reject) => {
    const n = ++pings;
    const answer = graph(n % 5 === 1);
    const app = between(6, 14) + took(answer.backends);
    const network = n % 5 === 4 ? between(1500, 3000) : between(1, 4);
    const timing = { "Server-Timing": `app;dur=${app.toFixed(1)}` };
    const answered = () => {
      if (n % 7 === 0) reject(new TypeError("demo failure"));
      else resolve(json(answer, 200, timing));
    };
    const timer = n % 13 === 0 ? 0 : setTimeout(answered, app + network);
    options?.signal?.addEventListener("abort", () => {
      clearTimeout(timer);
      reject(new DOMException("aborted", "AbortError"));
    });
  });
};
