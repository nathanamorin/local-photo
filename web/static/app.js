// local-photo browser UI: browse directories and albums, view catalogs.
// Uploads are done with the local-photo CLI. Every string from the server
// is inserted with textContent (never innerHTML).
"use strict";

const main = document.getElementById("main");
const crumbs = document.getElementById("crumbs");
let serverConfig = { catalogs: ["raw", "processed"], view_catalog: "processed" };

function el(tag, attrs = {}, ...children) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined) continue;
    n.append(typeof c === "string" ? document.createTextNode(c) : c);
  }
  return n;
}

async function api(path, opts = {}) {
  const r = await fetch("/api/v1" + path, { credentials: "same-origin", ...opts });
  if (!r.ok) {
    let msg = r.status + " " + r.statusText;
    try { msg = (await r.json()).error || msg; } catch (_) { /* not JSON */ }
    const e = new Error(msg);
    e.status = r.status;
    throw e;
  }
  return r.status === 204 ? null : r.json();
}

function bytes(n) {
  if (!n) return "0 B";
  const u = ["B", "KB", "MB", "GB", "TB"];
  const i = Math.min(u.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return (n / Math.pow(1024, i)).toFixed(i ? 1 : 0) + " " + u[i];
}

function enc(p) { return p.split("/").map(encodeURIComponent).join("/"); }
function dec(p) { return p.split("/").map(decodeURIComponent).join("/"); }

function setCrumbs(path, isAlbum) {
  crumbs.replaceChildren();
  if (!path) return;
  const parts = path.split("/");
  parts.forEach((part, i) => {
    const sub = parts.slice(0, i + 1).join("/");
    const last = i === parts.length - 1;
    if (i > 0) crumbs.append(el("span", { class: "sep", text: "/" }));
    crumbs.append(last && isAlbum ? el("span", { text: part }) : el("a", { href: "#/d/" + enc(sub), text: part }));
  });
}

function totalFiles(album) {
  return Object.values(album.catalogs || {}).reduce((s, c) => s + c.files, 0);
}

async function showDir(path) {
  setCrumbs(path, false);
  const t = await api("/tree?path=" + encodeURIComponent(path));
  const newAlbum = el("button", { class: "btn", type: "button", onclick: async () => {
    const p = prompt("New album path (directories are created as needed):", path ? path + "/" : "");
    if (!p) return;
    try {
      const res = await api("/albums", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ path: p }) });
      location.hash = "#/a/" + enc(res.album.path);
    } catch (e) { alert(e.message); }
  } }, "New album");
  const nodes = [
    el("h1", { text: path ? path.split("/").pop() : "Library" }),
    el("p", { class: "sub", text: path ? path : "All albums, organized in directories." }),
    el("div", { class: "toolbar" }, newAlbum),
  ];
  if (t.directories.length) {
    nodes.push(el("h2", { text: "Directories" }), el("div", { class: "cards" },
      t.directories.map((d) => el("a", { class: "card", href: "#/d/" + enc(d.path) },
        el("div", { class: "icon", "aria-hidden": "true", text: "📁" }),
        el("div", { class: "name", text: d.name }),
        el("div", { class: "meta", text: d.albums + (d.albums === 1 ? " album" : " albums") })))));
  }
  if (t.albums.length) {
    nodes.push(el("h2", { text: "Albums" }), el("div", { class: "cards" },
      t.albums.map((a) => el("a", { class: "card", href: "#/a/" + enc(a.path) },
        el("div", { class: "icon", "aria-hidden": "true", text: "🖼" }),
        el("div", { class: "name", text: a.name }),
        el("div", { class: "meta", text: Object.entries(a.catalogs || {}).map(([c, s]) => s.files + " " + c).join(" · ") || "empty" }),
        a.description ? el("div", { class: "meta", text: a.description }) : null))));
  }
  if (!t.directories.length && !t.albums.length) {
    nodes.push(el("p", { class: "empty", text: "No albums yet. Create one here, or upload with the CLI: local-photo upload <album> <files…> --create" }));
  }
  main.replaceChildren(...nodes);
}

function healthDot(f) {
  const archived = f.archive_state === "present";
  const cached = f.cache_state === "present" || f.cache_state === "evicted";
  const cls = archived && cached ? "ok" : (archived || cached ? "warn" : "bad");
  return el("span", { class: "dot " + cls, title: "cache: " + f.cache_state + ", archive: " + f.archive_state });
}

function isImage(f) { return /^image\/(jpeg|png|gif|webp|tiff|bmp)/.test(f.content_type); }

async function showAlbum(path, catalog) {
  setCrumbs(path, true);
  const album = await api("/albums/lookup?path=" + encodeURIComponent(path));
  const cats = Object.keys(album.catalogs || {});
  const ordered = serverConfig.catalogs.filter((c) => cats.includes(c)).concat(cats.filter((c) => !serverConfig.catalogs.includes(c)));
  if (!catalog) catalog = ordered.find((c) => album.catalogs[c].files > 0 && c === serverConfig.view_catalog)
    || ordered.find((c) => album.catalogs[c].files > 0) || ordered[0];
  const files = (await api("/albums/" + album.id + "/files?catalog=" + encodeURIComponent(catalog))).files;

  const tabs = el("div", { class: "tabs", role: "tablist" }, ordered.map((c) => el("button", {
    class: "tab", role: "tab", type: "button", "aria-selected": String(c === catalog),
    onclick: () => { location.hash = "#/a/" + enc(path) + "?c=" + encodeURIComponent(c); },
  }, c + " (" + album.catalogs[c].files + ")")));

  const verifyBtn = el("button", { class: "btn", type: "button", onclick: () => verify(album, verifyBtn) }, "Verify integrity");
  const nodes = [
    el("h1", { text: album.name }),
    el("p", { class: "sub", text: (album.description ? album.description + " · " : "") + totalFiles(album) + " files · " +
      bytes(Object.values(album.catalogs).reduce((s, c) => s + c.bytes, 0)) }),
    el("div", { class: "toolbar" }, verifyBtn,
      el("span", { class: "sub", text: "Upload: local-photo upload " + JSON.stringify(album.path) + " <files…>" })),
    el("div", { id: "verify-result" }),
    tabs,
  ];
  if (!files.length) {
    nodes.push(el("p", { class: "empty", text: "No files in " + catalog + "." }));
  } else if (files.some(isImage)) {
    nodes.push(el("div", { class: "grid" }, files.map((f) => {
      const thumb = el("div", { class: "thumb" });
      if (isImage(f)) {
        thumb.append(el("img", { src: "/api/v1/files/" + f.id + "/thumbnail?size=512", alt: f.name, loading: "lazy",
          onerror: (e) => { e.target.replaceWith(document.createTextNode(f.name.split(".").pop().toUpperCase())); } }));
      } else {
        thumb.textContent = f.name.split(".").pop().toUpperCase();
      }
      return el("button", { class: "tile", type: "button", title: f.path, onclick: () => openViewer(f) },
        thumb, healthDot(f), el("div", { class: "cap", text: f.path }));
    })));
  } else {
    nodes.push(fileTable(files));
  }
  main.replaceChildren(...nodes);
}

function fileTable(files) {
  return el("div", { class: "table-wrap" }, el("table", {},
    el("thead", {}, el("tr", {}, el("th", { text: "Path" }), el("th", { class: "num", text: "Size" }),
      el("th", { text: "Cache" }), el("th", { text: "Archive" }), el("th", { text: "" }))),
    el("tbody", {}, files.map((f) => el("tr", {},
      el("td", { class: "path", text: f.path }),
      el("td", { class: "num", text: bytes(f.size) }),
      el("td", {}, badge(f.cache_state)),
      el("td", {}, badge(f.archive_state)),
      el("td", {}, el("a", { href: "/api/v1/files/" + f.id + "/content?download=1", text: "Download" })))))));
}

function badge(state) {
  const cls = state === "present" || state === "ok" || state === "repaired" ? "ok" : (state === "evicted" ? "warn" : "bad");
  return el("span", { class: "badge " + cls, text: state });
}

async function verify(album, btn) {
  const out = document.getElementById("verify-result");
  btn.disabled = true;
  out.replaceChildren(el("p", { class: "sub", text: "Verifying… (re-hashing cached copies and checking the archive)" }));
  try {
    const r = await fetch("/api/v1/albums/" + album.id + "/verify", { method: "POST", credentials: "same-origin" });
    const text = await r.text();
    const lines = text.trim().split("\n").map((l) => JSON.parse(l));
    const summary = (lines.find((l) => l.summary) || {}).summary || {};
    const bad = lines.filter((l) => !l.summary && !l.ok);
    out.replaceChildren(el("p", { class: summary.ok ? "sub" : "error",
      text: summary.ok ? "✓ All " + summary.files + " files verified in the cache and the archive."
        : summary.problems + " of " + summary.files + " files have problems" + (summary.error ? " (" + summary.error + ")" : "") + "." }));
    if (bad.length) out.append(fileTable(bad.map((b) => ({ ...b, cache_state: b.cache, archive_state: b.archive, id: b.file_id }))));
  } catch (e) {
    out.replaceChildren(el("p", { class: "error", text: e.message }));
  } finally {
    btn.disabled = false;
  }
}

const viewer = document.getElementById("viewer");
document.getElementById("viewer-close").addEventListener("click", () => viewer.close());
viewer.addEventListener("close", () => { document.getElementById("viewer-img").removeAttribute("src"); });

function openViewer(f) {
  document.getElementById("viewer-title").textContent = f.path;
  const img = document.getElementById("viewer-img");
  img.alt = f.name;
  if (isImage(f)) img.src = "/api/v1/files/" + f.id + "/thumbnail?size=2048";
  else img.removeAttribute("src");
  document.getElementById("viewer-download").href = "/api/v1/files/" + f.id + "/content?download=1";
  document.getElementById("viewer-meta").textContent = bytes(f.size) + " · sha256 " + f.sha256 + " · cache " + f.cache_state +
    " · archive " + f.archive_state + (f.archive_verified_at ? " (verified " + new Date(f.archive_verified_at).toLocaleString() + ")" : "") +
    " · uploaded " + new Date(f.created_at).toLocaleString();
  viewer.showModal();
}

async function showStatus() {
  setCrumbs("", false);
  const s = await api("/status");
  const stateTable = (title, m) => el("div", {}, el("h2", { text: title }), el("table", {},
    el("thead", {}, el("tr", {}, el("th", { text: "State" }), el("th", { class: "num", text: "Blobs" }), el("th", { class: "num", text: "Size" }))),
    el("tbody", {}, Object.entries(m).map(([k, v]) => el("tr", {}, el("td", {}, badge(k)), el("td", { class: "num", text: String(v.blobs) }),
      el("td", { class: "num", text: bytes(v.bytes) }))))));
  const nodes = [
    el("h1", { text: "Storage status" }),
    el("p", { class: "sub", text: s.albums + " albums · " + Object.entries(s.files).map(([c, n]) => n + " " + c).join(" · ") +
      " · " + s.blobs + " unique blobs (" + bytes(s.bytes) + ") · view catalog: " + (s.view_catalog || "disabled") }),
    stateTable("Local cache", s.cache),
    stateTable("Archive", s.archive),
    el("h2", { text: "Uploads in progress" }),
    el("p", { text: Object.keys(s.uploads).length ? Object.entries(s.uploads).map(([k, v]) => v + " " + k).join(", ") : "None." }),
    el("h2", { text: "Integrity events (7 days)" }),
  ];
  if (!s.recent_problems.length) nodes.push(el("p", { class: "sub", text: "None. Every check has passed." }));
  else nodes.push(el("div", { class: "table-wrap" }, el("table", {},
    el("thead", {}, el("tr", {}, ["When", "Where", "What", "Blob", "Detail"].map((h) => el("th", { text: h })))),
    el("tbody", {}, s.recent_problems.map((e) => el("tr", {}, el("td", { text: new Date(e.at).toLocaleString() }),
      el("td", { text: e.target }), el("td", {}, badge(e.kind)), el("td", {}, el("code", { text: e.sha256.slice(0, 12) })),
      el("td", { class: "path", text: e.detail })))))));
  main.replaceChildren(...nodes);
}

async function route() {
  const h = location.hash.slice(1) || "/";
  const [p, query] = h.split("?");
  const params = new URLSearchParams(query || "");
  main.replaceChildren(el("p", { class: "sub", text: "Loading…" }));
  try {
    if (p.startsWith("/a/")) await showAlbum(dec(p.slice(3)), params.get("c"));
    else if (p.startsWith("/d/")) await showDir(dec(p.slice(3)));
    else if (p === "/status") await showStatus();
    else await showDir("");
  } catch (e) {
    main.replaceChildren(el("h1", { text: e.status === 404 ? "Not found" : "Something went wrong" }), el("p", { class: "error", text: e.message }));
  }
  window.scrollTo(0, 0);
}

(async () => {
  try {
    const [cfg, me] = await Promise.all([api("/config"), api("/me")]);
    serverConfig = cfg;
    document.getElementById("user").textContent = me.email || me.user_id;
  } catch (_) { /* route() will show the error */ }
  window.addEventListener("hashchange", route);
  route();
})();
