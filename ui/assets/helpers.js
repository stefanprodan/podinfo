// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Helpers shared by the modules of the web UI.

export const prefix = document.body.dataset.prefix;
export const $ = (selector) => document.querySelector(selector);
export const still = matchMedia("(prefers-reduced-motion: reduce)");
// Requests to the API give up after TIMEOUT_MS.
export const TIMEOUT_MS = 10000;

export function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

export function setText(node, text) {
  if (node.textContent !== text) node.textContent = text;
}

// Fetches a path under the prefix. The timeout, in milliseconds, also covers
// reading the body, so a stalled response cannot hang the caller. A response
// that is not ok rejects with an error that carries its status.
export function request(path, options, timeout) {
  const abort = new AbortController();
  setTimeout(() => abort.abort(), timeout);
  return fetch(prefix + path, { ...options, signal: abort.signal }).then(
    (res) => {
      if (!res.ok)
        throw Object.assign(new Error(`HTTP ${res.status}`), {
          status: res.status,
        });
      return res;
    },
  );
}
