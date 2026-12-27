// Runs the approvals page script against a fake DOM and one /approvals
// payload, then prints what the page shows. Used by serve_approval_page_test.go.
"use strict";
const fs = require("fs");
const [scriptPath, payloadPath] = process.argv.slice(2);
const script = fs.readFileSync(scriptPath, "utf8");
const payload = JSON.parse(fs.readFileSync(payloadPath, "utf8"));

class Txt { constructor(t) { this.t = String(t); } get textContent() { return this.t; } }
class El {
  constructor(tag) { this.tagName = tag; this.children = []; this.className = ""; this._t = ""; this.parent = null; this.hidden = false; }
  set textContent(v) { this._t = String(v); this.children = []; }
  get textContent() { return this._t + this.children.map(c => c.textContent).join(""); }
  append(...xs) {
    for (const x of xs) {
      if (x === undefined) continue;
      const kids = x instanceof Frag ? x.children.slice() : [typeof x === "string" ? new Txt(x) : x];
      for (const c of kids) { c.parent = this; this.children.push(c); }
    }
  }
  replaceChildren(...xs) { this.children = []; this._t = ""; this.append(...xs); }
  remove() { if (this.parent) { this.parent.children = this.parent.children.filter(c => c !== this); this.parent = null; } }
  get lastChild() { return this.children[this.children.length - 1] || null; }
  all() { return this.children.flatMap(c => c instanceof El ? [c, ...c.all()] : []); }
  querySelectorAll(sel) {
    if (sel === "button") return this.all().filter(e => e.tagName === "button");
    if (sel.startsWith(".")) return this.all().filter(e => e.className.split(" ").includes(sel.slice(1)));
    return [];
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
}
class Frag extends El { constructor() { super("#fragment"); } }

const ids = {};
for (const id of ["list", "status", "head", "alerts", "auto", "autoline", "dev", "recent"]) ids[id] = new El("div");
ids.auto.textContent = "Loading…";
const document = {
  title: "", hidden: false,
  getElementById: id => ids[id] || null,
  createElement: t => new El(t),
  createDocumentFragment: () => new Frag(),
  createTextNode: t => new Txt(t),
  addEventListener() {},
  querySelectorAll: sel => sel === "#auto button,#dev button"
    ? [...ids.auto.querySelectorAll("button"), ...ids.dev.querySelectorAll("button")] : [],
};
const window = {};
const navigator = {};
const realTimeout = setTimeout;
// A payload may ask for a failure: {"__status": 401} answers that status with
// an error body, {"__throw": true} fails the request like a network error.
// A list of payloads is one poll each, in order: the page's next poll and its
// once-a-second timers are run by hand between them.
const seq = Array.isArray(payload) ? payload : [payload];
let polled = 0, nextPoll = null, errors = 0;
const intervals = [];
const fetch = async () => {
  const p = seq[Math.min(polled++, seq.length - 1)];
  if (p.__throw) throw new TypeError("network down");
  if (p.__status) return { status: p.__status, json: async () => ({ error: { message: "no" } }) };
  return { status: 200, json: async () => JSON.parse(JSON.stringify(p)) };
};
const console = { error() { errors++; }, log() {} };

new Function("document", "window", "navigator", "fetch", "setTimeout", "setInterval", "clearTimeout", "console", script)(
  document, window, navigator, fetch, fn => { nextPoll = fn; return 0; }, fn => { intervals.push(fn); return 0; }, () => {}, console);

const settle = () => new Promise(r => realTimeout(r, 30));
(async () => {
  await settle();
  for (let i = 1; i < seq.length; i++) {
    for (let k = 0; k < 3; k++) for (const f of intervals) f();
    const f = nextPoll; nextPoll = null; if (f) f();
    await settle();
  }
  for (let k = 0; k < 3; k++) for (const f of intervals) f();
  process.stdout.write(JSON.stringify({
    status: ids.status.textContent,
    holds: ids.list.querySelectorAll(".hold").length,
    auto: ids.auto.textContent,
    autoButtons: ids.auto.querySelectorAll("button").map(b => b.textContent),
    dev: ids.dev.textContent,
    recent: ids.recent.textContent,
    polls: polled,
    errors,
  }));
})();
