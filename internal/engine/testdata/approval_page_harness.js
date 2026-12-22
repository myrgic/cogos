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
const fetch = async () => ({ status: 200, json: async () => JSON.parse(JSON.stringify(payload)) });

new Function("document", "window", "navigator", "fetch", "setTimeout", "setInterval", "clearTimeout", script)(
  document, window, navigator, fetch, () => 0, () => 0, () => {});

realTimeout(() => {
  process.stdout.write(JSON.stringify({
    status: ids.status.textContent,
    holds: ids.list.querySelectorAll(".hold").length,
    auto: ids.auto.textContent,
    autoButtons: ids.auto.querySelectorAll("button").map(b => b.textContent),
    dev: ids.dev.textContent,
  }));
}, 50);
