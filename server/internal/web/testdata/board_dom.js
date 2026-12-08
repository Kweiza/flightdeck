"use strict";
// 보드 그리기 시험의 가짜 문서다(node 내장만 - 외부 패키지 없음). 보드 스크립트가 실제로 부르는 만큼만 흉내 낸다:
//   - 마디: 요소 · 글 마디, appendChild · insertBefore · removeChild · replaceChild · remove, firstChild · children · textContent
//   - 속성: get/set/has/removeAttribute, 속성과 같이 가는 성질(id · className · hidden · open · disabled · title · href · tabIndex · colSpan …),
//     classList, select 의 options · value · remove, input 의 value · checked
//   - 고르기(querySelector · All · closest · matches): 꼴 이름 · #id · .class · [속성] · [속성="값"] · 자손( ) · 자식(>) · 쉼표 · *
//   - 사건: addEventListener · dispatchEvent(조상 · 문서로 올라간다), click() 은 disabled 단추면 아무것도 안 한다, preventDefault · stop*
//   - 초점: focus() 가 document.activeElement 를 옮긴다
//   - parseBody: 보드 문서 body 의 마크업(우리가 쓴 고정 마크업 - 빈 요소 · 속성 · 주석 · 몇 엔티티)을 나무로 짓는다
// 흉내 내지 않는 것(한계): CSS(겹침 · 특정도 · display - 숨김은 hidden 속성만 본다), 배치(getClientRects 는 hidden 조상이 없으면 한 칸),
// details 를 눌러 여닫기(open 을 바꿔도 toggle 사건이 저절로 안 난다 - 시험이 보낸다), 폼 제출, 스크롤.
const VOID = new Set(["area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr"]);
const BOOL_ATTRS = { hidden: "hidden", open: "open", disabled: "disabled", inert: "inert" };
const STR_ATTRS = { id: "id", className: "class", title: "title", href: "href", type: "type", rel: "rel", target: "target", src: "src", alt: "alt",
  placeholder: "placeholder", scope: "scope", name: "name", lang: "lang", role: "role" };
const NUM_ATTRS = { tabIndex: "tabindex", colSpan: "colspan", rowSpan: "rowspan" };

class Ev {
  constructor(type, init) {
    Object.assign(this, init || {});
    this.type = type;
    this.bubbles = !init || init.bubbles !== false;
    this.defaultPrevented = false;
    this._stop = false;
    this._stopNow = false;
    this._path = [];
  }
  preventDefault() { this.defaultPrevented = true; }
  stopPropagation() { this._stop = true; }
  stopImmediatePropagation() { this._stop = true; this._stopNow = true; }
  composedPath() { return this._path.slice(); }
}

class Node {
  // 잇는 칸(문서 · 부모 · 자식 · 처리기)은 셀 수 없는 칸이다 - assert 가 틀린 값을 찍을 때(customInspect 없이) 문서 전체를 훑지 않게.
  constructor(doc) {
    for (const [k, v] of [["ownerDocument", doc], ["parentNode", null], ["childNodes", []], ["_on", {}]]) {
      Object.defineProperty(this, k, { value: v, writable: true, enumerable: false });
    }
  }
  get firstChild() { return this.childNodes[0] || null; }
  get lastChild() { return this.childNodes[this.childNodes.length - 1] || null; }
  get nextSibling() { const p = this.parentNode; return p ? p.childNodes[p.childNodes.indexOf(this) + 1] || null : null; }
  get previousSibling() { const p = this.parentNode; return p ? p.childNodes[p.childNodes.indexOf(this) - 1] || null : null; }
  get parentElement() { return this.parentNode && this.parentNode.nodeType === 1 ? this.parentNode : null; }
  appendChild(k) { return this.insertBefore(k, null); }
  insertBefore(k, ref) {
    if (!(k instanceof Node)) throw new TypeError("insertBefore: 마디가 아니다 - " + String(k));
    if (k === ref) return k;
    if (k.contains(this)) throw new Error("HierarchyRequestError: 마디를 제 자손 아래에 넣는다"); // 브라우저와 같다 - 고리를 만들지 않는다
    if (k.parentNode) k.parentNode.removeChild(k);
    const i = ref ? this.childNodes.indexOf(ref) : -1;
    if (ref && i < 0) throw new Error("insertBefore: ref 가 이 마디의 자식이 아니다");
    if (i < 0) this.childNodes.push(k); else this.childNodes.splice(i, 0, k);
    k.parentNode = this;
    return k;
  }
  removeChild(k) {
    const i = this.childNodes.indexOf(k);
    if (i < 0) throw new Error("removeChild: 자식이 아니다");
    this.childNodes.splice(i, 1);
    k.parentNode = null;
    return k;
  }
  replaceChild(nu, old) { this.insertBefore(nu, old); return this.removeChild(old); }
  remove() { if (this.parentNode) this.parentNode.removeChild(this); }
  contains(n) { for (let x = n; x; x = x.parentNode) if (x === this) return true; return false; }
  addEventListener(t, f) { (this._on[t] = this._on[t] || []).push(f); }
  removeEventListener(t, f) { this._on[t] = (this._on[t] || []).filter((g) => g !== f); }
  listeners(t) { return (this._on[t] || []).length; }
  dispatchEvent(e) {
    const path = [];
    for (let x = this; x; x = x.parentNode) path.push(x);
    e.target = this;
    e._path = path;
    for (const x of e.bubbles ? path : [this]) {
      e.currentTarget = x;
      for (const f of (x._on[e.type] || []).slice()) {
        f.call(x, e);
        if (e._stopNow) break;
      }
      if (e._stop) break;
    }
    return !e.defaultPrevented;
  }
}

class Text extends Node {
  constructor(doc, data) { super(doc); this.nodeType = 3; this.nodeName = "#text"; this.data = String(data); }
  get textContent() { return this.data; }
  set textContent(v) { this.data = String(v); }
}

class ClassList {
  constructor(e) { this.e = e; }
  _all() { return (this.e.getAttribute("class") || "").split(/\s+/).filter(Boolean); }
  _set(xs) { this.e.setAttribute("class", xs.join(" ")); }
  contains(c) { return this._all().indexOf(c) >= 0; }
  add(...cs) { const xs = this._all(); cs.forEach((c) => { if (xs.indexOf(c) < 0) xs.push(c); }); this._set(xs); }
  remove(...cs) { this._set(this._all().filter((c) => cs.indexOf(c) < 0)); }
  toggle(c, force) {
    const on = force === undefined ? !this.contains(c) : !!force;
    if (on) this.add(c); else this.remove(c);
    return on;
  }
  get length() { return this._all().length; }
  toString() { return this._all().join(" "); }
}

class Element extends Node {
  constructor(doc, tag, ns) {
    super(doc);
    this.nodeType = 1;
    this.namespaceURI = ns || "http://www.w3.org/1999/xhtml";
    this.tagName = ns && ns !== "http://www.w3.org/1999/xhtml" ? tag : tag.toUpperCase();
    this.nodeName = this.tagName;
    this.localName = tag.toLowerCase();
    this.attrs = new Map();
    this.style = {};
    this.dataset = {};
    this._value = null;
    this.checked = false;
    this.draggable = false;
    this.classList = new ClassList(this);
  }
  get children() { return this.childNodes.filter((n) => n.nodeType === 1); }
  get firstElementChild() { return this.children[0] || null; }
  getAttribute(k) { return this.attrs.has(k) ? this.attrs.get(k) : null; }
  setAttribute(k, v) { this.attrs.set(k, String(v)); }
  hasAttribute(k) { return this.attrs.has(k); }
  removeAttribute(k) { this.attrs.delete(k); }
  get textContent() { return this.childNodes.map((n) => n.textContent).join(""); }
  set textContent(v) {
    this.childNodes.slice().forEach((n) => this.removeChild(n));
    if (v !== null && v !== undefined && String(v) !== "") this.appendChild(new Text(this.ownerDocument, v));
  }
  get innerHTML() { throw new Error("innerHTML 은 보드 스크립트가 쓰지 않는다"); }
  set innerHTML(v) { throw new Error("innerHTML 은 보드 스크립트가 쓰지 않는다"); }
  // value: input · textarea 는 성질, option 은 속성(없으면 글), select 는 고른 option 의 값, progress 는 수.
  get value() {
    if (this.localName === "option") return this.hasAttribute("value") ? this.getAttribute("value") : this.textContent;
    if (this.localName === "select") { const o = this.options[this.selectedIndex]; return o ? o.value : ""; }
    if (this._value !== null) return this._value;
    return this.getAttribute("value") || (this.localName === "progress" ? 0 : "");
  }
  set value(v) {
    if (this.localName === "option") { this.setAttribute("value", v); return; }
    if (this.localName === "select") { this.selectedIndex = this.options.findIndex((o) => o.value === String(v)); return; }
    this._value = this.localName === "progress" ? Number(v) : String(v);
  }
  get options() { return this.localName === "select" ? this.querySelectorAll("option") : undefined; }
  get selectedIndex() {
    if (this._sel !== undefined && this._sel < this.options.length) return this._sel;
    return this.options.length ? 0 : -1;
  }
  set selectedIndex(i) { this._sel = i; }
  remove(i) {
    if (this.localName === "select" && typeof i === "number") { const o = this.options[i]; if (o) o.remove(); return; }
    super.remove();
  }
  get selectionStart() { return 0; }
  get selectionEnd() { return 0; }
  setSelectionRange() {}
  matches(sel) { return parseSelector(sel).some((cx) => matchComplex(this, cx)); }
  closest(sel) {
    const cxs = parseSelector(sel);
    for (let x = this; x && x.nodeType === 1; x = x.parentNode) if (cxs.some((cx) => matchComplex(x, cx))) return x;
    return null;
  }
  querySelectorAll(sel) {
    const cxs = parseSelector(sel), out = [];
    const walk = (n) => n.childNodes.forEach((k) => { if (k.nodeType === 1) { if (cxs.some((cx) => matchComplex(k, cx, this))) out.push(k); walk(k); } });
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  focus() { this.ownerDocument.activeElement = this; }
  blur() { if (this.ownerDocument.activeElement === this) this.ownerDocument.activeElement = this.ownerDocument.body; }
  click() {
    if (this.disabled) return;
    this.dispatchEvent(new Ev("click", { bubbles: true }));
  }
  scrollIntoView() { this.ownerDocument.scrolled.push(this); }
  getClientRects() { for (let x = this; x && x.nodeType === 1; x = x.parentNode) if (x.hidden) return []; return [{}]; }
  showModal() { this.open = true; }
  close() { this.open = false; }
  get isConnected() { return this.ownerDocument.documentElement.contains(this); }
}
for (const [p, a] of Object.entries(BOOL_ATTRS)) {
  Object.defineProperty(Element.prototype, p, {
    get() { return this.hasAttribute(a); },
    set(v) { if (v) this.setAttribute(a, ""); else this.removeAttribute(a); },
  });
}
for (const [p, a] of Object.entries(STR_ATTRS)) {
  Object.defineProperty(Element.prototype, p, {
    get() { return this.getAttribute(a) || ""; },
    set(v) { this.setAttribute(a, v); },
  });
}
for (const [p, a] of Object.entries(NUM_ATTRS)) {
  Object.defineProperty(Element.prototype, p, {
    get() {
      const v = this.getAttribute(a);
      if (v !== null) return Number(v);
      return a === "tabindex" ? (/^(A|BUTTON|INPUT|SELECT|TEXTAREA|SUMMARY)$/.test(this.tagName) ? 0 : -1) : 1;
    },
    set(v) { this.setAttribute(a, String(v)); },
  });
}
Object.defineProperty(Element.prototype, "max", {
  get() { return Number(this.getAttribute("max") || 1); },
  set(v) { this.setAttribute("max", String(v)); },
});

// ---- 고르기 ----
const SEL_CACHE = new Map();
function parseSelector(src) {
  if (SEL_CACHE.has(src)) return SEL_CACHE.get(src);
  const list = [];
  for (const part of splitTop(src, ",")) {
    const toks = [];
    let i = 0, s = part.trim(), comb = null;
    while (i < s.length) {
      if (/\s/.test(s[i]) || s[i] === ">") {
        let c = " ";
        while (i < s.length && (/\s/.test(s[i]) || s[i] === ">")) { if (s[i] === ">") c = ">"; i++; }
        comb = c;
        continue;
      }
      const cp = { tag: null, id: null, cls: [], attrs: [] };
      while (i < s.length && !/[\s>]/.test(s[i])) {
        if (s[i] === "*") { i++; continue; }
        if (s[i] === "#" || s[i] === ".") {
          const k = s[i++];
          let j = i;
          while (j < s.length && /[\w-]/.test(s[j])) j++;
          if (k === "#") cp.id = s.slice(i, j); else cp.cls.push(s.slice(i, j));
          i = j;
          continue;
        }
        if (s[i] === "[") {
          const j = s.indexOf("]", i);
          const m = /^\[\s*([\w-]+)\s*(?:=\s*(?:"([^"]*)"|'([^']*)'|([\w-]+)))?\s*\]$/.exec(s.slice(i, j + 1));
          if (!m) throw new Error("고르기를 못 읽는다: " + src);
          cp.attrs.push({ k: m[1], v: m[2] !== undefined ? m[2] : m[3] !== undefined ? m[3] : m[4] });
          i = j + 1;
          continue;
        }
        let j = i;
        while (j < s.length && /[\w-]/.test(s[j])) j++;
        if (j === i) throw new Error("고르기를 못 읽는다: " + src);
        cp.tag = s.slice(i, j).toLowerCase();
        i = j;
      }
      if (toks.length) toks.push(comb || " ");
      toks.push(cp);
      comb = null;
    }
    list.push(toks);
  }
  SEL_CACHE.set(src, list);
  return list;
}
function splitTop(s, ch) {
  const out = [];
  let d = 0, q = "", cur = "";
  for (const c of s) {
    if (q) { if (c === q) q = ""; cur += c; continue; }
    if (c === '"' || c === "'") { q = c; cur += c; continue; }
    if (c === "[") d++;
    if (c === "]") d--;
    if (c === ch && !d) { out.push(cur); cur = ""; continue; }
    cur += c;
  }
  out.push(cur);
  return out;
}
function matchCompound(e, cp) {
  if (e.nodeType !== 1) return false;
  if (cp.tag && e.localName !== cp.tag) return false;
  if (cp.id && e.getAttribute("id") !== cp.id) return false;
  for (const c of cp.cls) if (!e.classList.contains(c)) return false;
  for (const a of cp.attrs) {
    if (!e.hasAttribute(a.k)) return false;
    if (a.v !== undefined && e.getAttribute(a.k) !== a.v) return false;
  }
  return true;
}
// matchComplex 는 오른쪽부터 맞춘다. scope 가 있으면(querySelectorAll 의 바탕) 조상은 그 안팎 어디든 된다(브라우저와 같다).
function matchComplex(e, toks) {
  const at = (x, i) => {
    if (!matchCompound(x, toks[i])) return false;
    if (i === 0) return true;
    const comb = toks[i - 1];
    if (comb === ">") return !!x.parentNode && x.parentNode.nodeType === 1 && at(x.parentNode, i - 2);
    for (let p = x.parentNode; p && p.nodeType === 1; p = p.parentNode) if (at(p, i - 2)) return true;
    return false;
  };
  return at(e, toks.length - 1);
}

// ---- 문서 ----
class Document extends Node {
  constructor() {
    super(null);
    this.ownerDocument = this;
    this.nodeType = 9;
    this.documentElement = new Element(this, "html");
    this.appendChild(this.documentElement);
    this.body = new Element(this, "body");
    this.documentElement.appendChild(this.body);
    this.activeElement = this.body;
    this.visibilityState = "visible";
    this.scrolled = [];
    this.defaultView = null;
  }
  createElement(tag) { return new Element(this, tag); }
  createElementNS(ns, tag) { return new Element(this, tag, ns); }
  createTextNode(t) { return new Text(this, t); }
  getElementById(id) { return this.documentElement.querySelectorAll("#" + id)[0] || null; }
  querySelectorAll(sel) { return this.documentElement.querySelectorAll(sel); }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  get textContent() { return null; }
}

// ---- body 마크업 읽기 ----
const ENT = { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'", nbsp: " " };
function unent(s) {
  return s.replace(/&(#x[0-9a-f]+|#\d+|\w+);/gi, (m, k) => k[0] === "#"
    ? String.fromCodePoint(k[1] === "x" || k[1] === "X" ? parseInt(k.slice(2), 16) : parseInt(k.slice(1), 10))
    : ENT[k] !== undefined ? ENT[k] : m);
}
// parseBody 는 body 안 마크업 html 을 doc.body 아래에 짓는다(script 는 건너뛴다 - 스크립트는 따로 돈다).
function parseBody(doc, html) {
  const re = /<!--[\s\S]*?-->|<script\b[\s\S]*?<\/script>|<\/([a-zA-Z][\w-]*)\s*>|<([a-zA-Z][\w-]*)((?:\s+[^\s=>\/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*(\/?)>|([^<]+)/g;
  const stack = [doc.body];
  let m;
  while ((m = re.exec(html))) {
    const top = stack[stack.length - 1];
    if (m[5] !== undefined) { top.appendChild(doc.createTextNode(unent(m[5]))); continue; }
    if (m[1]) {
      const tag = m[1].toLowerCase();
      for (let i = stack.length - 1; i > 0; i--) if (stack[i].localName === tag) { stack.length = i; break; }
      continue;
    }
    if (!m[2]) continue; // 주석 · script
    const e = doc.createElement(m[2].toLowerCase());
    const ar = /([^\s=>\/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g;
    let a;
    while ((a = ar.exec(m[3] || ""))) e.setAttribute(a[1].toLowerCase(), unent(a[2] !== undefined ? a[2] : a[3] !== undefined ? a[3] : a[4] !== undefined ? a[4] : ""));
    top.appendChild(e);
    if (!VOID.has(e.localName) && !m[4]) stack.push(e);
  }
  return doc.body;
}

module.exports = { Document, Element, Text, Ev, parseBody };
