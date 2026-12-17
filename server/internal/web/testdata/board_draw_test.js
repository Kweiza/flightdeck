"use strict";
// 보드 그리기 시험이다. Go 시험(board_test.go 의 TestBoardDrawJS)이 렌더한 보드 문서와 그 인라인 스크립트를 파일로 쓰고 넘긴다:
// node board_draw_test.js <문서> <스크립트> <영어 문서> <영어 스크립트>. 시험마다 가짜 문서(board_dom.js)에 문서 body 를 짓고 스크립트 전체를
// 돌린 뒤(init 까지 - 읽기는 끝나지 않는 fetch 라 아무것도 그리지 않는다), 스크립트 닫힘 안의 이름(S · 그리는 함수)을 D("이름") 으로 집어
// 대표 응답으로 그리고 지은 나무를 단정한다. 끝에 「OK <수>」 한 줄을 찍는다.
const fs = require("node:fs");
const vm = require("node:vm");
const assert = require("node:assert/strict");
const { Document, Ev, parseBody } = require("./board_dom.js");

const PAGES = {
  ko: { html: fs.readFileSync(process.argv[2], "utf8"), script: fs.readFileSync(process.argv[3], "utf8") },
  en: { html: fs.readFileSync(process.argv[4], "utf8"), script: fs.readFileSync(process.argv[5], "utf8") },
};
// HOOK 은 스크립트 닫힘 끝(init 을 문서 다 읽음 - DOMContentLoaded - 에 거는 줄 바로 앞)에 넣는 시험 문이다: 닫힘 안 이름을 읽고 바꾸는 직접 eval
// 하나. 제품 코드는 그대로다. 스크립트는 머리에 있어 init 은 문서를 다 읽은 뒤에 돈다 - boot 가 그 사건을 보낸다.
const TAIL = "\n  document.addEventListener(\"DOMContentLoaded\", init);";
const HOOK = "\n  globalThis.__fdIn = function (src) { return eval(src); };";

// LANG 은 화면 도우미(kanban · table · …)가 세우는 문서다 - 영어 화면 시험이 같은 도우미로 영어 문서를 그린다.
let LANG = "ko";
// browserOf 는 판 시험의 브라우저다: 저장소(Map - stored 가 있으면 fd-board-theme 에 넣고, broken 이면 읽기 · 쓰기가 던진다)와 매체 질의
// (prefers-color-scheme: light 는 light, 그 밖은 늘 아님 - flip(v) 이 시스템 밝음을 바꾸고 change 를 보낸다). env 가 없으면(다른 시험) 매체 질의가
// 없는 브라우저 · 늘 빈 저장소다. 창(window)의 사건은 boot 가 받아 두고 fire(종류, 사건)가 보낸다(다른 탭의 저장 - storage, 캐시 복귀 - pageshow).
function browserOf(env) {
  if (!env) return { localStorage: { getItem: () => null, setItem() {} } };
  const store = new Map(env.stored === undefined || env.stored === null ? [] : [["fd-board-theme", env.stored]]);
  const guard = (f) => (...a) => { if (env.broken) throw new Error("저장소를 못 쓴다"); return f(...a); };
  const mqs = [];
  return {
    store,
    localStorage: { getItem: guard((k) => (store.has(k) ? store.get(k) : null)), setItem: guard((k, v) => { store.set(k, String(v)); }),
      removeItem: guard((k) => { store.delete(k); }) },
    matchMedia: (q) => {
      const m = { media: q, matches: q === "(prefers-color-scheme: light)" ? !!env.light : false, on: [],
        addEventListener(t, f) { if (t === "change") this.on.push(f); } };
      mqs.push(m);
      return m;
    },
    flip: (v) => mqs.filter((m) => m.media === "(prefers-color-scheme: light)").forEach((m) => {
      m.matches = v;
      m.on.forEach((f) => f({ matches: v, media: m.media }));
    }),
  };
}
function boot(lang, env) {
  const page = PAGES[lang || "ko"];
  const doc = new Document();
  const body = /<body[^>]*>([\s\S]*)<\/body>/.exec(page.html);
  assert.ok(body, "문서에 body 가 없다");
  const at = page.script.lastIndexOf(TAIL);
  assert.ok(at > 0 && /^[^\n]*\n\}\)\(\);\s*$/.test(page.script.slice(at + TAIL.length)),
    "스크립트 끝이 「document.addEventListener(\"DOMContentLoaded\", init); })();」 가 아니다 - 시험 문을 넣을 자리가 없다");
  const src = page.script.slice(0, at) + HOOK + page.script.slice(at);
  const timers = [], br = browserOf(env), wins = {};
  const ctx = {
    addEventListener: (type, f) => { (wins[type] = wins[type] || []).push(f); },
    document: doc, URL, URLSearchParams, TextDecoder, console,
    location: { search: "", href: "http://board.test/", hostname: "board.test" },
    history: { replaceState() {} },
    localStorage: br.localStorage,
    fetch: () => new Promise(() => {}), // 읽기는 끝나지 않는다 - 그리기는 시험이 부른다
    setTimeout: (f) => { timers.push(f); return timers.length; }, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
    crypto: { getRandomValues: (b) => b },
  };
  if (br.matchMedia) ctx.matchMedia = br.matchMedia;
  vm.createContext(ctx);
  ctx.window = vm.runInContext("this", ctx);
  doc.defaultView = ctx.window;
  // 브라우저와 같은 차례: 스크립트(머리)가 몸보다 먼저 돌고, 몸을 다 지은 뒤 DOMContentLoaded 가 init 을 부른다
  vm.runInContext(src, ctx, { filename: "board-script.js" });
  const early = doc.documentElement.getAttribute("data-theme");
  parseBody(doc, body[1]);
  doc.dispatchEvent(new Ev("DOMContentLoaded", { bubbles: false }));
  const D = (s) => ctx.__fdIn(s);
  const fire = (type, e) => (wins[type] || []).forEach((f) => f(e));
  return { doc, D, S: D("S"), P: D("P"), $: (id) => doc.getElementById(id), timers, store: br.store, flip: br.flip, fire, early };
}

// ---- 나무 읽기 도우미 ----
const all = (root, sel) => root.querySelectorAll(sel);
const one = (root, sel) => {
  const e = root.querySelector(sel);
  assert.ok(e, "「" + sel + "」 가 없다");
  return e;
};
const texts = (root, sel) => all(root, sel).map((e) => e.textContent);
const kids = (root, sel) => root.children.filter((e) => e.matches(sel)); // 바로 아래 자식만
const cls = (e) => e.getAttribute("class") || "";
const HANGUL = /[ㄱ-ㆎ가-힣]/;

const tests = [];
const test = (name, f) => tests.push([name, f]);

test("가짜 문서가 선다 - init 이 돌고 고정 요소가 있다", () => {
  const { $, S } = boot();
  assert.equal(S.page, "kanban");
  assert.ok($("board") && $("strip") && $("detail"));
  assert.equal(all($("strip"), "button").length, 6);
});

// ---- 판(밝게 · 어둡게) ----
const themeOn = (b) => b.doc.documentElement.getAttribute("data-theme");
const themePressed = (b) => all(b.$("account-menu"), "button[data-theme-pick]").filter((x) => x.getAttribute("aria-pressed") === "true")
  .map((x) => x.getAttribute("data-theme-pick"));
const themeBtn = (b, k) => one(b.$("account-menu"), 'button[data-theme-pick="' + k + '"]');

test("판: 저장 값(fd-board-theme)이 먼저, 없거나 모르는 값이면 시스템 설정 - 문서의 data-theme 과 눌린 밝기 단추", () => {
  const d = boot(); // 매체 질의가 없는 브라우저 · 저장 값 없음
  assert.equal(themeOn(d), "dark");
  assert.deepEqual(themePressed(d), ["system"]);
  for (const [stored, light, want, pressed] of [["light", false, "light", "light"], ["dark", true, "dark", "dark"], [null, true, "light", "system"],
    [null, false, "dark", "system"], ["x", true, "light", "system"], ["", false, "dark", "system"]]) {
    const b = boot("ko", { stored, light });
    assert.equal(b.early, want, "판은 몸을 읽기 전(스크립트 맨 앞)에 단다 " + JSON.stringify([stored, light]));
    assert.equal(themeOn(b), want, JSON.stringify([stored, light]));
    assert.deepEqual(themePressed(b), [pressed], JSON.stringify([stored, light]));
  }
});

test("판: 시스템 설정이 바뀌면 고른 판이 없을 때만 따라가고, 단추는 저장 값을 쓰고(밝게 · 어둡게) 지우며(시스템), 다른 탭의 고름(storage)을 따른다", () => {
  const b = boot("ko", { stored: null, light: false });
  b.flip(true);
  assert.equal(themeOn(b), "light", "시스템이 밝아지면 따라간다");
  b.flip(false);
  assert.equal(themeOn(b), "dark");
  themeBtn(b, "light").click();
  assert.equal(b.store.get("fd-board-theme"), "light");
  assert.equal(themeOn(b), "light");
  assert.deepEqual(themePressed(b), ["light"]);
  b.flip(false);
  assert.equal(themeOn(b), "light", "고른 판은 시스템이 바뀌어도 그대로다");
  themeBtn(b, "dark").click();
  assert.equal(b.store.get("fd-board-theme"), "dark");
  b.flip(true);
  assert.equal(themeOn(b), "dark");
  assert.deepEqual(themePressed(b), ["dark"]);
  b.$("account-menu").open = true;
  themeBtn(b, "system").click();
  assert.equal(b.$("account-menu").open, true, "단추를 눌러도 계정 메뉴가 열린 채다(바뀐 판을 보며 다시 고른다)");
  assert.equal(b.store.has("fd-board-theme"), false, "시스템은 저장 값을 지운다");
  assert.equal(themeOn(b), "light", "시스템을 고르면 지금 시스템 설정(밝음)으로 돌아간다");
  assert.deepEqual(themePressed(b), ["system"]);
  b.flip(false);
  assert.equal(themeOn(b), "dark");
  // 다른 탭이 고른 판(storage 사건 - 같은 키, 저장소를 통째 지우면 key 가 null)을 따른다. 다른 키는 판을 건드리지 않는다
  b.store.set("fd-board-theme", "light");
  b.fire("storage", { key: "other" });
  assert.equal(themeOn(b), "dark", "다른 키의 저장은 판과 상관없다");
  b.fire("storage", { key: "fd-board-theme" });
  assert.equal(themeOn(b), "light", "다른 탭에서 밝게를 고르면 이 탭도 밝다");
  assert.deepEqual(themePressed(b), ["light"]);
  b.store.clear();
  b.fire("storage", { key: null });
  assert.equal(themeOn(b), "dark", "다른 탭이 저장소를 지우면 시스템 설정(어두움)으로 돌아온다");
  assert.deepEqual(themePressed(b), ["system"]);
  // 뒤로 · 앞으로 캐시에서 돌아온 탭(pageshow persisted)은 잠든 사이의 storage 를 못 받았다 - 저장 값을 다시 읽는다. 처음 연 쪽(persisted 아님)은 그대로
  b.store.set("fd-board-theme", "light");
  b.fire("pageshow", { persisted: false });
  assert.equal(themeOn(b), "dark", "캐시 복귀가 아닌 pageshow 는 판을 다시 읽지 않는다");
  b.fire("pageshow", { persisted: true });
  assert.equal(themeOn(b), "light", "캐시에서 돌아온 탭이 잠든 사이 고른 판을 따른다");
  assert.deepEqual(themePressed(b), ["light"]);
  b.store.clear();
  b.fire("storage", { key: null });
  // 저장소를 못 쓰는 브라우저: 시스템 설정으로 열고, 고른 판은 이 창에서 선다
  const n = boot("ko", { stored: "dark", light: true, broken: true });
  assert.equal(themeOn(n), "light");
  themeBtn(n, "dark").click();
  assert.equal(themeOn(n), "dark");
  assert.deepEqual(themePressed(n), ["dark"]);
});

// ---- 칸반 · 내 차례 ----
const NOW = "2026-01-02T12:00:00Z";
const card = (o) => Object.assign({ project: "p", title: "", summary: "", column: "waiting", state: "open", owner_state: "", my_turn: "", labels: [],
  status_labels: [], owner: [], commits: [], people: {}, created_at: "2026-01-02T11:00:00Z" }, o);
function boardV(cards, o) {
  return Object.assign({ project: "p", at: NOW, cards, labels: [], failures: [], done_read: 0, viewer: { account: { id: "me" } },
    counts: { mine: 1, owner: 2, blocked: 1, running: 1, waiting: 1, done: 0, answered: 1 },
    glance: { running: [{ id: "r1", title: "도는 일", at: "2026-01-02T11:58:00Z" }], blocked: [{ id: "b1", title: "막힌 일", line: "키 없음", at: "2026-01-02T10:00:00Z" }],
      answered: [{ id: "a1", title: "돌아간 일", at: "2026-01-02T11:00:00Z" }], my_answered: [] } }, o || {});
}
const KCARDS = [
  card({ id: "w1", title: "대기 하나", column: "waiting", summary: "요약 글" }),
  card({ id: "h1", title: "고를 것", column: "owner", owner_state: "todo", my_turn: "todo", turn_at: "2026-01-02T10:00:00Z",
    choices: ["가", "나"], links: [{ name: "문서", url: "https://a.example/d" }] }),
  card({ id: "h2", title: "남의 할 일", column: "owner", owner_state: "todo", owner: ["화면 봐 줘", "둘째"], blocked: true,
    people: { assignee: { id: "u2", login: "bo", name: "보라" } } }),
  card({ id: "h3", title: "돌아간 것", column: "owner", owner_state: "back", my_turn: "back", back_at: "2026-01-02T11:00:00Z" }),
  card({ id: "r1", title: "도는 일", column: "running", mark: { rev: 1, column: "running" }, people: { worker: { signal_at: "2026-01-02T11:58:00Z" } } }),
  card({ id: "d1", title: "끝난 일", column: "done", state: "done", closed_at: "2026-01-01T12:00:00Z" }),
];
function kanban(o) {
  const b = boot(LANG);
  b.S.project = "p";
  b.S.mine = !!(o && o.mine);
  b.S.board = boardV(KCARDS);
  b.D("renderBoard")();
  return b;
}
const col = (b, k) => one(b.$("board"), 'section.col[data-col="' + k + '"]');

test("전체 칸반: 열마다 카드 · 수, 사람 차례 열은 할 일 묶음과 「Claude 가 받아 감」 접힘", () => {
  const b = kanban();
  assert.equal(b.$("mine-view").hidden, true);
  assert.equal(one(col(b, "waiting"), ".n").textContent, "1");
  assert.equal(one(col(b, "owner"), ".n").textContent, "2");
  assert.deepEqual(texts(col(b, "waiting"), "button.card .title"), ["대기 하나"]);
  const owner = col(b, "owner");
  assert.equal(one(owner, ".group-title").textContent, "할 일");
  assert.deepEqual(all(owner, ".cards > .cards button.card, .cards > .cards .cardbox > button.card").map((e) => e.getAttribute("data-id")), ["h1", "h2"]);
  const fold = one(owner, "details.backfold");
  assert.equal(one(fold, "summary").textContent, "Claude 가 받아 감 1");
  assert.deepEqual(all(fold, "button.card").map((e) => e.getAttribute("data-id")), ["h3"]);
  assert.equal(fold.open, false);
  fold.open = true;
  fold.dispatchEvent(new Ev("toggle", { bubbles: false }));
  assert.equal(b.S.backOpen, true, "편 접힘이 다시 그려도 남게 S.backOpen 에 적는다");
  b.D("renderBoard")();
  assert.equal(one(col(b, "owner"), "details.backfold").open, true);
  assert.deepEqual(all(col(b, "done"), "button.card").map((e) => e.getAttribute("data-id")), ["d1"]);
});

test("at_unknown: 진입 시각을 못 읽은 할 일은 기다림이 「미확인」, 표지가 false · 없으면 진입 없음(빈 칸) - 행 · 칸반 카드 · 1분 다시 그리기 모두", () => {
  const todo = (id, o) => card(Object.assign({ id, title: id, column: "owner", owner_state: "todo", my_turn: "todo", turn_at: null }, o));
  const cards = [todo("u1", { at_unknown: true }), todo("u2", { at_unknown: false }), todo("u3", {})];
  const draw = (mine) => {
    const b = boot(LANG);
    b.S.project = "p";
    b.S.mine = mine;
    b.S.board = boardV(cards);
    b.D("renderBoard")();
    return b;
  };
  const m = draw(true), wait = (id) => one(one(m.$("mine-rows"), 'li.trow[data-id="' + id + '"]'), ".wait");
  assert.equal(wait("u1").textContent, "미확인");
  assert.equal(cls(one(wait("u1"), "small")), "unk");
  assert.equal(wait("u1").hasAttribute("data-at-unknown"), true);
  for (const id of ["u2", "u3"]) {
    assert.equal(wait(id).textContent, "", id + " 은 진입 없음");
    assert.equal(wait(id).hasAttribute("data-at-unknown"), false, id);
  }
  // 1분마다 기다림 칸만 다시 그려도 모름이 빈 칸으로 접히지 않는다 - 첫 그림과 가르려고 칸 글을 먼저 가짜로 덮는다(다시 그렸다는 증거).
  for (const id of ["u1", "u2", "u3"]) wait(id).textContent = "옛 글";
  m.D("tickWaits")();
  assert.deepEqual(["u1", "u2", "u3"].map((id) => wait(id).textContent), ["미확인", "", ""]);
  const k = draw(false), when = (id) => one(one(k.$("board"), 'button.card[data-id="' + id + '"]'), ".ctop .when");
  assert.equal(when("u1").textContent, "미확인");
  assert.ok(cls(when("u1")).split(" ").indexOf("unk") >= 0, cls(when("u1")));
  assert.deepEqual(["u2", "u3"].map((id) => when(id).textContent), ["", ""]);
});

test("cardEl: 상태 칸 · 때 · 제목 · 다음 행동 · 작업 줄 · 담당 · 칩, 끝남 카드는 제목 · 때만, 누르면 그 카드 서랍", () => {
  const b = kanban();
  const h1 = one(b.$("board"), 'button.card[data-id="h1"]');
  assert.ok(cls(h1).split(" ").indexOf("todo") >= 0, "내 차례 카드는 my_turn 클래스");
  assert.equal(one(h1, ".ctop .slot").textContent, "고를 것");
  assert.equal(one(h1, ".ctop .when").textContent, "기다림 2시간");
  assert.equal(one(h1, ".ctop .when .vh").textContent, "기다림 ");
  assert.equal(one(h1, ".title").textContent, "고를 것");
  assert.equal(one(h1, ".act em").textContent, "2개 보기 중 하나");
  // 바로 가기 링크는 카드 단추 밖 붙은 줄이다(단추 안에 링크를 못 넣는다)
  const box = h1.parentNode;
  assert.equal(cls(box), "cardbox");
  const a = one(box, ".qa a");
  assert.equal(a.textContent, "문서");
  assert.equal(a.href, "https://a.example/d");
  assert.equal(a.rel, "noopener noreferrer");
  assert.equal(h1.querySelector("a"), null);
  const h2 = one(b.$("board"), 'button.card[data-id="h2"]');
  assert.equal(one(h2, ".slot").textContent, "할 일");
  assert.equal(one(h2, ".act").textContent, "화면 봐 줘 외 1줄");
  assert.equal(one(h2, ".who").textContent, "담당 보라");
  assert.deepEqual(texts(h2, ".chips .chip"), ["막힘"]);
  assert.equal(cls(one(h2, ".chips .chip")), "chip bad");
  const r1 = one(b.$("board"), 'button.card[data-id="r1"]');
  assert.equal(one(r1, ".slot").textContent, "작업 중");
  assert.equal(cls(one(r1, ".slot")), "slot run");
  assert.equal(one(r1, ".work").textContent, "작업 중 · 신호 2분 전");
  assert.equal(r1.draggable, true, "데스크톱 칸반 카드는 끈다");
  const d1 = one(b.$("board"), 'button.card[data-id="d1"]');
  assert.ok(cls(d1).indexOf("done") >= 0);
  assert.equal(d1.querySelector(".slot"), null);
  assert.equal(one(d1, ".ctop .title").textContent, "끝난 일");
  assert.equal(one(d1, ".when").textContent, "1일 전");
  h2.click();
  assert.equal(b.S.item, "h2");
  assert.equal(b.$("detail").hidden, false);
});

test("내 차례: 행 표 · 기다림 · 열기 단추(접근 이름) · 행 누름, 아래 판 둘의 머리 수 · 줄 · 「외 N장」", () => {
  const b = kanban({ mine: true });
  assert.equal(b.$("mine-view").hidden, false);
  assert.ok(all(b.$("board"), "section.col").every((s) => s.hidden), "내 차례는 열 대신 행 표");
  const rows = all(b.$("mine-rows"), "li.trow");
  assert.deepEqual(rows.map((r) => r.getAttribute("data-id")), ["h1"]);
  const r = rows[0];
  assert.equal(one(r, ".wait").textContent, "기다림 2시간");
  assert.equal(one(r, ".wait").getAttribute("data-at"), "2026-01-02T10:00:00Z");
  assert.equal(one(r, ".sc .slot").textContent, "고를 것");
  assert.equal(one(r, ".tt").textContent, "고를 것");
  assert.equal(one(r, ".act em").textContent, "2개 보기 중 하나");
  assert.deepEqual(texts(r, ".go a"), ["문서"]);
  const open = one(r, ".go button.primary");
  assert.equal(open.textContent, "열기");
  assert.equal(open.getAttribute("aria-label"), "열기: 고를 것");
  assert.equal(b.$("mine-table").hidden, false);
  assert.equal(b.$("mine-empty").hidden, true);
  assert.equal(b.$("mine-note").hidden, true, "계정 있는 로그인은 안내 줄이 없다");
  // 링크 누름은 행을 열지 않는다, 행 누름(열기 단추에서 올라온 누름)은 연다
  one(r, ".go a").click();
  assert.equal(b.S.item, "");
  open.click();
  assert.equal(b.S.item, "h1");

  const run = b.$("glance-run"), stop = b.$("glance-stop");
  assert.equal(run.hidden, false);
  assert.equal(one(run, "h2 .n").textContent, "1");
  const m = one(run, "button.mini");
  assert.equal(m.getAttribute("data-id"), "r1");
  assert.equal(one(m, ".slot").textContent, "작업 중");
  assert.equal(one(m, ".mt").textContent, "도는 일");
  assert.equal(one(m, ".r").textContent, "2분 전");
  assert.equal(one(stop, "h2 .n").textContent, "2");
  assert.deepEqual(all(stop, "button.mini").map((e) => e.getAttribute("data-id")), ["b1", "a1"]);
  assert.equal(one(stop, 'button.mini[data-id="b1"] .ml').textContent, " · 키 없음");
  assert.equal(one(stop, 'button.mini[data-id="b1"] .r').textContent, "2시간");
  one(stop, 'button.mini[data-id="a1"]').click();
  assert.equal(b.S.item, "a1");
});

test("내 차례 행 안 고르기: 「고르기」가 칸을 펴 그 카드 상세를 읽고(행은 안 열린다), 보기 단추(추천 강조) → 확정 줄 → 칸이 읽은 표지로 고르기, 409 면 다시 읽고 성공이면 접는다", async () => {
  const b = kanban({ mine: true });
  const g = stubIO(b);
  b.D("getJSON = function (path) { globalThis.__gets.push(path); var r = path.indexOf('ui/item.json') === 0 && globalThis.__item; return r ? Promise.resolve(JSON.parse(JSON.stringify(r))) : new Promise(function () {}); }");
  const item = (view, extra) => ({ status: 200, body: Object.assign({ project: "p", at: NOW, judgments: [], media: [], failures: [], revisions: [],
    item: { State: "open" }, claim: null, view: Object.assign({ human_state: "todo", acted: false, column: "owner", rev: 2, turn: "t9", chosen: "" }, view),
    card: card({ id: "h1", title: "고를 것", column: "owner", owner_state: "todo",
      decision: { question: "어느 쪽?", recommendation: "", judges: [], split: false,
        options: [{ name: "가 안", choice: "가", recommended: true }, { name: "나 안", choice: "나" }, { name: "짝 없음", choice: "" }] } }) }, extra || {}) });
  const row = () => one(b.$("mine-rows"), 'li.trow[data-id="h1"]');
  const pickBtn = () => one(row(), ".go button[aria-expanded]");
  assert.equal(pickBtn().textContent, "고르기");
  assert.equal(pickBtn().getAttribute("aria-label"), "고르기: 고를 것");
  assert.equal(pickBtn().getAttribute("aria-expanded"), "false");
  assert.equal(row().querySelector(".rpick"), null, "접힌 행에는 칸이 없다");

  pickBtn().click();
  assert.equal(b.S.item, "", "「고르기」 누름은 서랍을 열지 않는다");
  assert.deepEqual(g.__gets, ["ui/item.json?project=p&id=h1"]);
  assert.equal(pickBtn().getAttribute("aria-expanded"), "true");
  assert.equal(one(row(), ".rpick .hint").textContent, "읽는 중...");
  g.__item = item();
  b.D("loadRowPick")();
  await tick();
  const g0 = g.__gets.length;
  let pick = one(row(), ".rpick");
  assert.deepEqual(texts(pick, "button"), ["가 안추천", "나 안"], "짝 없는 보기는 단추가 없다");
  assert.ok(cls(all(pick, "button")[0]).includes("primary"), "추천 보기는 강조 단추");
  assert.deepEqual(texts(pick, ".chip.rec"), ["추천"]);
  pick.click();
  assert.equal(b.S.item, "", "칸 안 누름은 행으로 올라가지 않는다");

  // 보기 → 확정 줄(서랍과 같은 줄) → 취소하면 보기로 돌아온다
  all(pick, "button")[1].click();
  let cf = one(row(), ".rpick .confirm");
  assert.equal(one(cf, "strong").textContent, "「나」 로 확정한다");
  assert.deepEqual(texts(cf, "button"), ["확정", "취소"]);
  assert.equal(b.doc.activeElement, one(cf, "button.primary"), "확정 단추에 초점");
  all(cf, "button")[1].click();
  assert.equal(row().querySelector(".rpick .confirm"), null);

  // 409: 같은 요청을 다시 보내지 않고 칸을 다시 읽는다
  g.__post = conflict("turn_mismatch", { rev: 2, column: "owner", human_state: "todo", turn: "t10" });
  all(one(row(), ".rpick"), "button")[1].click();
  one(row(), ".rpick .confirm button.primary").click();
  assert.equal(g.__posts.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(g.__posts[0])), ["ui/act", { project: "p", id: "h1", action: "choose", expected_rev: 2, expected_column: "owner", expected_turn: "t9",
    expected_human_state: "todo", choice: "나" }], "기대값은 칸이 읽은 상세의 표지다");
  await tick();
  await tick();
  assert.equal(g.__gets.length, g0 + 1, "409 뒤 칸을 다시 읽는다");
  assert.ok(b.$("notice").textContent.startsWith("그사이 카드가 바뀌었다 - 보기를 다시 읽는다."));
  assert.equal(g.__posts.length, 1);
  assert.equal(row().querySelector(".rpick .confirm"), null, "다시 읽은 칸에는 확정 줄이 없다");

  // 성공: 칸을 접고 알린 뒤 다시 읽는다
  g.__post = { kind: "ok", status: 200, sig: "", key: "k", body: { outcome: "chosen", view: {} } };
  all(one(row(), ".rpick"), "button")[0].click();
  one(row(), ".rpick .confirm button.primary").click();
  await tick();
  assert.equal(g.__posts[1][1].choice, "가");
  assert.equal(b.S.rpick, null);
  assert.equal(g.__reloads, 1);
  assert.equal(b.$("notice").textContent, "「가」 로 골랐다 - 조정자 차례로 돌아갔다.");
  assert.equal(row().querySelector(".rpick"), null);
  assert.equal(pickBtn().getAttribute("aria-expanded"), "false");

  // 이미 고른 차례 · 못 읽음은 단추 없이 한 줄, 다시 누르면 접힌다
  g.__item = item({ acted: true });
  pickBtn().click();
  await tick();
  assert.equal(one(row(), ".rpick .hint").textContent, "지금은 여기서 못 고른다 - 열어서 본다.");
  assert.equal(all(one(row(), ".rpick"), "button").length, 0);
  pickBtn().click();
  assert.equal(b.S.rpick, null);
  g.__item = { status: 500, body: { error: { message: "망가짐" } } };
  pickBtn().click();
  await tick();
  assert.equal(one(row(), ".rpick .bad-text").textContent, "보기를 못 읽었다: 망가짐 (HTTP 500)");
  assert.deepEqual(texts(one(row(), ".rpick"), "button"), ["다시 읽기"]);

  // 칸반 다시 그리기: 칸은 남고, 표지가 바뀌면 다시 읽고, 행에서 빠지면 접힌다
  g.__item = item();
  b.D("loadRowPick")();
  await tick();
  const n = g.__gets.length;
  b.S.board = boardV(KCARDS.map((c) => (c.id === "h1" ? { ...c, mark: { rev: 2, column: "owner" } } : c)));
  b.D("renderBoard")();
  assert.equal(g.__gets.length, n, "표지가 같으면 다시 읽지 않는다");
  assert.equal(all(one(row(), ".rpick"), "button").length, 2, "다시 그려도 칸이 남는다");
  b.S.board = boardV(KCARDS.map((c) => (c.id === "h1" ? { ...c, mark: { rev: 3, column: "owner" } } : c)));
  b.D("renderBoard")();
  assert.equal(g.__gets.length, n + 1, "개정이 바뀌면 칸을 다시 읽는다");
  b.S.board = boardV(KCARDS.filter((c) => c.id !== "h1"));
  b.D("renderBoard")();
  assert.equal(b.S.rpick, null, "행에서 빠진 카드의 칸은 접힌다");
  // 보기가 없는 할 일 행에는 「고르기」가 없다
  const k2 = kanban({ mine: true });
  k2.S.board = boardV([card({ id: "o1", title: "할 일", column: "owner", owner_state: "todo", my_turn: "todo", owner: ["봐 줘"] })]);
  k2.D("renderBoard")();
  assert.equal(one(k2.$("mine-rows"), "li.trow").querySelector(".go button[aria-expanded]"), null);
});

test("아래 판: 목록이 잘리면 「외 N장」이 그 열로 · 막힘 표로 가고, 못 읽은 목록은 모름 줄, 줄 없는 판은 숨는다", () => {
  const b = boot();
  b.S.project = "p";
  b.S.mine = true;
  b.S.board = boardV([], { counts: { mine: 0, owner: 0, blocked: 3, running: 4, waiting: 0, done: 0, answered: 0 },
    glance: { running: [{ id: "r1", title: "도는 일", at: NOW }], blocked: null, answered: [], my_answered: [] } });
  b.D("renderBoard")();
  assert.equal(b.$("mine-table").hidden, true);
  assert.equal(b.$("mine-empty").hidden, false);
  const em = b.$("mine-empty").firstChild;
  assert.equal(cls(em), "dimg dimg-empty", "빈 내 차례는 빈 그림(판을 따르는 배경 그림 자리)");
  assert.equal(em.getAttribute("aria-hidden"), "true");
  b.D("renderBoard")();
  assert.equal(all(b.$("mine-empty"), ".dimg").length, 1, "다시 그려도 빈 그림은 하나다");
  const run = b.$("glance-run");
  assert.equal(one(run, "h2 .n").textContent, "1 / 4");
  const more = one(run, "button.mini.more");
  assert.equal(more.textContent, "외 3장 보기");
  const stop = b.$("glance-stop");
  assert.equal(stop.hidden, false);
  assert.equal(one(stop, "h2 .n").textContent, "", "전체를 모르면 머리 수가 없다");
  assert.equal(one(stop, ".mini.unk").textContent, "막힘 미확인 - 못 읽었다(위 실패 줄)");
  more.click();
  assert.equal(b.S.stripCol, "running", "「외 N장」은 그 열 띠를 누른 것과 같다");
  assert.equal(b.S.mine, false);
  // 판에 줄이 없으면 숨는다
  b.S.mine = true;
  b.S.board = boardV([], { glance: { running: [], blocked: [], answered: [], my_answered: [] }, counts: { mine: 0, running: 0, blocked: 0, answered: 0 } });
  b.D("renderBoard")();
  assert.equal(b.$("glance-run").hidden, true);
  assert.equal(b.$("glance-stop").hidden, true);
});

test("상태 띠: 수 · 흐림 · 눌림, 열 띠를 누르면 전체 보기의 그 열이 눌리고 막힘은 내 차례로", () => {
  const b = kanban({ mine: true });
  const s = (k) => one(b.$("strip"), 'button[data-strip="' + k + '"]');
  assert.equal(one(s("mine"), "b").textContent, "1");
  assert.equal(one(s("done"), "b").textContent, "0");
  assert.ok(s("done").classList.contains("zero"));
  assert.ok(!s("mine").classList.contains("zero"));
  assert.equal(s("mine").getAttribute("aria-pressed"), "true");
  assert.equal(s("blocked").getAttribute("aria-pressed"), null);
  s("waiting").click();
  assert.equal(b.S.mine, false);
  assert.equal(b.S.stripCol, "waiting");
  b.S.board = boardV(KCARDS);
  b.D("renderBoard")();
  assert.equal(s("waiting").getAttribute("aria-pressed"), "true");
  assert.equal(s("mine").getAttribute("aria-pressed"), "false");
  assert.ok(col(b, "waiting").classList.contains("picked"));
  s("blocked").click();
  assert.equal(b.S.mine, true);
});

// ---- 표 ----
const TCOLS = ["title", "column", "assignee", "branch", "parent", "after", "last_judgment", "updated_at", "age"];
const TDEF = ["column", "title", "assignee", "parent", "after", "last_judgment", "updated_at"]; // 기본 열(갈래 없는 프로젝트)
const TCARDS = [
  // 모름: 가족 · 선행 · 마지막 판단을 못 읽었다(null · undefined) - 칸은 「미확인」이지 빈칸이 아니다
  card({ id: "t1", title: "막힌 할 일", column: "owner", owner_state: "todo", owner: ["키"], blocked: true, family: null, after: null,
    updated_at: "2026-01-02T11:50:00Z" }),
  // 없음: 가족 · 선행 · 마지막 판단이 없다 - 그 셋은 빈칸, 담당자 없음은 「없음」
  card({ id: "t2", title: "도는 일", column: "running", family: { children: { total: 0, open: 0 } }, after: [], blocks: { total: 0, items: [], hidden: 0 },
    last_judgment: null, updated_at: "2026-01-01T12:00:00Z" }),
];
function table(o) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", page: "table", viewCols: TCOLS.slice(), viewGroups: ["column", "assignee"], boardPage: "table" }, o || {});
  b.S.board = boardV(TCARDS, { failures: [{ axis: "subproject_health" }] });
  b.D("renderTable")();
  return b;
}
const cell = (b, id, k) => one(b.$("table"), 'tr[data-id="' + id + '"] td.c-' + k);

test("표 칸: 상태 칸(열 이름 title · 막힘 칩) · 미확인과 빈칸을 가른다 · 없음 · 상대 시각(절대는 title) · 수 칸", () => {
  const b = table();
  const s = cell(b, "t1", "column");
  assert.equal(one(s, ".slot").textContent, "할 일");
  assert.equal(one(s, ".slot").title, "사람 차례");
  assert.deepEqual(texts(s, ".chip"), ["막힘"]);
  assert.equal(cell(b, "t2", "column").querySelector(".chip"), null);
  // t1: 가족 · 마지막 판단은 미확인, 선행은 좌표 칩이 미확인을 말한다
  assert.equal(one(cell(b, "t1", "parent"), ".unk").textContent, "미확인");
  assert.equal(one(cell(b, "t1", "last_judgment"), ".unk").textContent, "미확인");
  assert.deepEqual(texts(cell(b, "t1", "after"), ".chip"), ["선행 미확인", "막히는 것 미확인"]);
  // t2: 가족 · 선행 · 마지막 판단은 빈칸, 담당자는 「없음」
  for (const k of ["parent", "after", "last_judgment"]) assert.equal(cell(b, "t2", k).textContent, "", k);
  assert.equal(one(cell(b, "t2", "assignee"), ".hint").textContent, "없음");
  const at = one(cell(b, "t1", "updated_at"), "span");
  assert.equal(at.textContent, "10분 전");
  assert.ok(/^\d{4}-\d\d-\d\d \d\d:\d\d$/.test(at.title), "절대 시각은 title: " + at.title);
  assert.equal(cls(cell(b, "t1", "updated_at")), "c-updated_at num");
  assert.equal(cls(cell(b, "t1", "assignee")), "c-assignee");
  assert.equal(b.$("notice").hidden, false, "못 읽은 축 줄");
});

test("표 여는 단추: 글은 제목 · 접근 이름 「열기: 제목」 · title 은 id · 초점 열쇠 card:id, 제목 없는 열이면 앞 칸이 id 단추, 줄 누름도 연다", () => {
  const b = table();
  const o = one(cell(b, "t1", "title"), "button.opener");
  assert.equal(o.textContent, "막힌 할 일");
  assert.equal(o.getAttribute("aria-label"), "열기: 막힌 할 일");
  assert.equal(o.title, "t1");
  assert.equal(o.getAttribute("data-dk"), "card:t1");
  o.click();
  assert.equal(b.S.item, "t1");
  b.S.item = "";
  cell(b, "t2", "assignee").click();
  assert.equal(b.S.item, "t2", "줄의 빈 칸 누름도 연다");
  const c = table({ cols: ["column", "assignee"] });
  assert.deepEqual(texts(c.$("table"), "thead th").slice(0, 1), ["카드"]);
  const lead = one(c.$("table"), 'tr[data-id="t1"] td button.opener.mono');
  assert.equal(lead.textContent, "t1");
  assert.equal(lead.getAttribute("data-dk"), "card:t1");
  assert.equal(lead.getAttribute("aria-label"), "열기: t1");
});

test("표 머리: 정렬 단추 · aria-sort · 누르면 오름 → 내림, 수 열 머리는 num, 묶음 머리 줄, 표 칸 메뉴의 방향 · 켜진 수", () => {
  const b = table();
  const ths = all(b.$("table"), "thead th");
  assert.deepEqual(ths.map((t) => one(t, "button.sorth").textContent), TDEF.map((k) => b.P.colName(k)));
  assert.ok(ths.every((t) => t.getAttribute("aria-sort") === "none" && t.scope === "col"));
  assert.equal(cls(ths[TDEF.indexOf("updated_at")]), "num");
  assert.equal(cls(ths[TDEF.indexOf("assignee")]), "");
  assert.equal(b.$("tdir").disabled, true);
  const sortBtn = () => one(b.$("table"), 'button.sorth[data-dk="sort:updated_at"]');
  sortBtn().click();
  assert.deepEqual(JSON.parse(JSON.stringify(b.S.sort)), { key: "updated_at", desc: false });
  assert.equal(sortBtn().textContent, "바뀐 시각 (오름)");
  assert.equal(sortBtn().parentNode.getAttribute("aria-sort"), "ascending");
  assert.deepEqual(all(b.$("table"), "tbody tr.crow").map((r) => r.getAttribute("data-id")), ["t2", "t1"]);
  assert.equal(b.$("tdir").disabled, false);
  assert.equal(b.$("tdir").textContent, "오름");
  assert.equal(b.$("tdir").getAttribute("aria-label"), "정렬 방향: 오름");
  assert.equal(b.$("table-n").textContent, " 1");
  assert.ok(one(b.$("table-menu"), "summary").classList.contains("on"));
  b.$("tdir").click();
  assert.equal(sortBtn().parentNode.getAttribute("aria-sort"), "descending");
  assert.equal(b.$("tdir").getAttribute("aria-label"), "정렬 방향: 내림");
  const g = table({ tgroup: ["column"] });
  const heads = all(g.$("table"), "tr.grow th");
  assert.deepEqual(heads.map((h) => h.textContent), ["열: 사람 차례 · 1장", "열: 진행 중 · 1장"]);
  assert.equal(heads[0].colSpan, TDEF.length);
  assert.equal(heads[0].scope, "colgroup");
});

// mediaBlocks 는 문서 CSS 에서 @media query 덩이들의 속이다(괄호 짝으로 자른다). 가짜 문서는 CSS 를 안 풀므로, 그리기가 기대는 폰 규칙만 글로 잰다.
function mediaBlocks(html, query) {
  const css = (/<style[^>]*>([\s\S]*?)<\/style>/.exec(html) || [])[1] || "", head = "@media " + query + " {", out = [];
  for (let i = css.indexOf(head); i >= 0; i = css.indexOf(head, i + 1)) {
    let d = 0, j = i + head.length - 1;
    for (; j < css.length; j++) { if (css[j] === "{") d++; else if (css[j] === "}" && --d === 0) break; }
    out.push(css.slice(i + head.length, j));
  }
  return out;
}

test("표: 폰 너비(640px)는 카드 목록이라 열 고르기 칸을 CSS 가 숨긴다 - narrowEl 과 같은 문턱", () => {
  const phone = mediaBlocks(PAGES.ko.html, "(max-width: 640px)");
  assert.ok(phone.length, "폰 너비 @media 가 없다");
  assert.ok(phone.some((b) => /(^|\n)\s*#tcols \{ display: none; \}/.test(b)), "폰 너비 덩이에 #tcols { display: none; } 이 없다");
  assert.ok(/matchMedia\("\(max-width: 640px\)"\)/.test(PAGES.ko.script), "표를 카드 목록으로 접는 문턱이 CSS 와 같은 640px 가 아니다");
});

test("표: 폰 너비는 칸반 카드 목록, 카드가 없으면 빈 줄, 열 고르기 칸이 켜진 열을 표시한다", () => {
  const n = table({ narrow: true });
  assert.equal(n.$("table").querySelector("table"), null);
  assert.deepEqual(all(n.$("table"), ".cards button.card").map((e) => e.getAttribute("data-id")), ["t1", "t2"]);
  const b = table();
  const boxes = all(b.$("tcol-list"), "input");
  assert.deepEqual(boxes.map((x) => x.value), TCOLS);
  assert.deepEqual(boxes.filter((x) => x.checked).map((x) => x.value), TCOLS.filter((k) => TDEF.indexOf(k) >= 0));
  boxes[TCOLS.indexOf("age")].checked = true;
  boxes[TCOLS.indexOf("age")].dispatchEvent(new Ev("change"));
  assert.ok(b.S.cols.indexOf("age") >= 0);
  assert.ok(b.$("table").querySelector("td.c-age"));
  b.S.board = boardV([]);
  b.D("renderTable")();
  assert.equal(one(b.$("table"), ".empty").textContent, "거르기에 맞는 카드가 없다.");
});

// ---- 타임라인 ----
const TL_AT = "2026-01-02T06:00:00Z";
function tlV(o) {
  const pt = (k, kind) => ({ key: k, kind: "judgment", judgment_kind: kind, at: TL_AT, items: ["c1"], line: "줄 " + k, session: "s1" });
  return Object.assign({ project: "p", at: NOW, start: "2026-01-01T12:00:00Z", end: NOW, live: true, failures: [],
    cards: [card({ id: "c1", title: "첫 카드" }), card({ id: "c2", title: "빈 카드" })],
    sessions: [{ id: "s1", label: "세션1", found: true, machine: "m1" }],
    spans: [{ item: "c1", session: "s1", start: "2026-01-01T18:00:00Z", end: null }],
    // 같은 자리에 점 다섯 - 점 칸 줄(3)을 넘는 것은 마지막 점에 「+n」으로 묶인다
    points: [pt("j1", "decision"), pt("j2", "handoff"), pt("j3", "handoff"), pt("j4", "handoff"), pt("j5", "handoff")],
    omitted: { spans: 2 } }, o || {});
}
function timeline(o, v) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", page: "timeline", boardPage: "timeline" }, o || {});
  b.S.board = v || tlV();
  b.D("renderTimeline")();
  return b;
}

test("타임라인 판: 머리는 줄 묶기 이름 · 줄 수, 안 그린 것 줄(순서 그대로) 다음 표, 눈금은 P.timeTicks 의 글 · 칸", () => {
  const b = timeline();
  const pan = one(b.$("timeline"), "section.gpanel");
  assert.equal(one(pan, "h2").firstChild.textContent, "카드");
  assert.equal(one(pan, "h2 .n").textContent, "1");
  const v = b.S.board;
  assert.deepEqual(texts(pan, ".note"), ["표시 상한으로 뺌: 막대 2개 - 기간을 좁혀라", "줄 없는 카드 1장 - 활동 미확인"]);
  const t = one(pan, ".tlwrap table.tl");
  assert.equal(all(t, "colgroup col").length, 97);
  const ths = all(t, "thead th");
  assert.equal(ths[0].textContent, "카드");
  assert.equal(cls(ths[0]), "tl-name");
  const ticks = JSON.parse(JSON.stringify(b.P.timeTicks(v.start, v.end, 96, 8)));
  assert.deepEqual(ths.slice(1).map((h) => h.textContent), ticks.map((k) => k.text));
  assert.ok(ticks.every((k) => k.text), "눈금 글이 빈 것이 없다");
  assert.deepEqual(ths.slice(1).map((h) => h.colSpan), ticks.map((k) => k.w));
  const name = one(t, "tbody th.tl-name");
  assert.equal(name.scope, "row");
  assert.equal(one(name, "div").textContent, "첫 카드");
  assert.equal(one(name, ".sub").textContent, "c1");
  assert.equal(name.rowSpan, all(t, "tbody tr").length);
  assert.ok(all(t, "tbody tr").pop().classList.contains("tl-last"));
  // 칸 너비 합은 줄마다 칸 수다
  for (const tr of all(t, "tbody tr")) {
    const w = all(tr, "td").reduce((a, td) => a + td.colSpan, 0);
    assert.equal(w, 96);
  }
});

test("타임라인 막대 · 점: 막대 글 · title · 누름, 점 하나는 그 판단을 강조해 열고, 「+n」은 점 목록 판을 편다 · 닫는다", () => {
  const b = timeline();
  const bar = one(b.$("timeline"), "button.tlb");
  assert.equal(bar.textContent, "세션1");
  assert.ok(bar.classList.contains("open"));
  assert.ok(bar.title.indexOf("첫 카드 · c1 · 세션 s1") === 0, bar.title);
  assert.ok(bar.title.endsWith("지금도 쥐고 있다"), bar.title);
  bar.click();
  assert.equal(b.S.item, "c1", "막대를 누르면 그 카드 서랍");
  b.S.item = "";
  const pts = all(b.$("timeline"), "button.tlp");
  assert.equal(pts[0].textContent, "결정");
  assert.ok(pts[0].classList.contains("dec"));
  const plus = pts.filter((p) => / \+\d+$/.test(p.textContent));
  assert.equal(plus.length, 1, "묶인 점 칩 하나");
  assert.ok(plus[0].title.split("\n").length > 1, "묶인 점은 title 에 점마다 한 줄");
  pts[0].click();
  assert.equal(b.S.item, "c1");
  assert.equal(b.S.focusJ, "j1");
  const n = Number(/\+(\d+)$/.exec(plus[0].textContent)[1]);
  plus[0].click();
  assert.ok(b.S.tlPick, "편 점 목록");
  const pans = all(b.$("timeline"), "section.gpanel");
  assert.equal(pans.length, 2);
  assert.equal(one(pans[0], "h2").firstChild.textContent, "이 자리의 점");
  assert.equal(one(pans[0], "h2 .n").textContent, String(n + 1));
  const rows = all(pans[0], ".prow button.cardline");
  assert.equal(rows.length, n + 1);
  b.S.item = "";
  rows[rows.length - 1].click();
  assert.equal(b.S.item, "c1");
  assert.equal(b.S.focusJ, b.S.tlPick.points[n].key);
  one(pans[0], ".pbar button").click();
  assert.equal(b.S.tlPick, null);
  assert.equal(all(b.$("timeline"), "section.gpanel").length, 1);
});

test("타임라인: 줄이 없으면 표 대신 빈 줄 글, 폰은 줄 이름이 막대 위 한 줄", () => {
  const e = timeline({}, tlV({ spans: [], points: [], omitted: {} }));
  assert.equal(e.$("timeline").querySelector("table"), null);
  assert.equal(one(e.$("timeline"), ".gpanel .empty").textContent, "이 기간에 거른 카드의 선점 · 판단 · 랜딩이 없다.");
  assert.equal(one(e.$("timeline"), "h2 .n").textContent, "0");
  assert.equal(e.$("timeline").querySelector(".note"), null, "다 그렸으면 줄 없는 카드를 말하지 않는다");
  const n = timeline({ narrow: true });
  const t = one(n.$("timeline"), "table.tl");
  assert.equal(t.querySelector("col.tl-name"), null);
  assert.equal(all(t, "thead th").length, 4);
  const lab = one(t, "tr.tl-label th");
  assert.equal(lab.colSpan, 48);
  assert.equal(one(lab, "div").textContent, "첫 카드");
});

// ---- 진행 ----
const AGO10 = "2026-01-02T11:50:00Z";
function progV(o) {
  const sess = { id: "s1", label: "", found: true, state: "active", machine_name: "m1", signals: { prompt: AGO10 }, in_span: null };
  return Object.assign({ project: "p", at: NOW, failures: [],
    health: { api_version: "1.0", db_ok: true, disk: { level: "ok", text: "디스크 여유 50%" } },
    blocked: [{ ID: "jb", Kind: "blocked", Title: "키가 없다", Body: "**본문** 글", At: AGO10, Links: [{ TargetKind: "item", TargetID: "k1" }],
      cards: [{ id: "k1", title: "서버가 준 제목", project: "p", here: true }] }],
    asks: [],
    coordinator: { rule: "coordinators", degraded: false, accounts: [{ account_id: "u1", account: { id: "u1", login: "al", name: "앨리스" }, rung: 3, name: "", sessions: [] }] },
    people: [{ account: { id: "u1", login: "al", name: "앨리스" }, sessions: [Object.assign({ claimed: [{ id: "k1", title: "선점 카드", since: AGO10 }], workers: [] }, sess)] }],
    footless: ["s9"], out_of_window: 2, window_sec: 7200, oldest_outside: "2026-01-01T12:00:00Z",
    claims: [{ item: "k1", title: "선점 카드", holder: "s1", since: AGO10, session: sess, close_declared: { Done: 0, Dropped: 0 } }],
    lane: { resources: [{ resource: "main", holder: { session_id: "s1", acquired_at: AGO10 }, entries: [{ row_id: 7, session_id: "s1", enqueued_at: AGO10 }] }] },
    held: [], rejections: { evals: 0 }, jobs: [], snapshots: { rows: [] } }, o || {});
}
const JUDG = { ID: "j1", Kind: "decision", Title: "정한 것", At: AGO10, Body: "결정 본문", via: "web", author: { id: "u1", login: "al", name: "앨리스" },
  superseded_by: "j9", SessionID: "s1", Links: [{ TargetKind: "item", TargetID: "k1" }, { TargetKind: "item", TargetID: "x1", TargetProject: "q" }],
  cards: [{ id: "k1", title: "판단 목록 제목", project: "p", here: true }, { id: "x1", title: "", project: "q", here: false }] };
function progress(v, o) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", page: "progress" }, o || {});
  b.S.progress = v || progV();
  b.S.judgments = { results: [JUDG], query: "", failures: [] };
  b.D("drawProgress")();
  return b;
}
const panel = (root, name) => {
  const p = all(root, "section.gpanel").filter((s) => one(s, "h2").firstChild.textContent === name)[0];
  assert.ok(p, "판 「" + name + "」 가 없다");
  return p;
};
const panelN = (p) => { const n = p.querySelector("h2 .n"); return n ? n.textContent : null; };

test("진행: 머리 한 줄과 판 차례 · 판 머리는 h2(이름 · 수)", () => {
  const b = progress();
  assert.deepEqual(texts(b.$("progress"), ".ophealth span"), ["API 1.0", "DB 정상", "디스크 여유 50%"]);
  assert.deepEqual(all(b.$("progress"), "section.gpanel").map((s) => one(s, "h2").firstChild.textContent),
    ["막힘 · 물음", "조정 세션", "진행 현황", "선점 · 회수", "레인", "판단 · 기록"]);
  assert.ok(all(b.$("progress"), "section.gpanel").every((s) => s.firstChild.tagName === "H2"));
  const bad = progress(progV({ health: { api_version: "", db_ok: false, db_error: "끊김", disk: { level: "unknown" } } }));
  const hs = all(bad.$("progress"), ".ophealth span");
  assert.deepEqual(hs.map((h) => h.textContent), ["API 미확인", "DB 실패: 끊김", "디스크 미확인"]);
  assert.deepEqual(hs.map(cls), ["", "bad-text", "lvl-unknown"]);
});

test("진행 막힘 · 물음 판: 수 · 상태 칸 · 제목 · 걸린 카드(응답 cards 의 제목) · 본문 인라인 · 「자세히」 펼침 유지, 못 읽은 축은 줄로 · 수 없음, 비면 빈 글", () => {
  const b = progress();
  const p = panel(b.$("progress"), "막힘 · 물음");
  assert.equal(panelN(p), "1");
  const row = one(p, ".prow");
  assert.equal(one(row, ".line .slot").textContent, "막힘");
  assert.equal(cls(one(row, ".line .slot")), "slot stop");
  assert.equal(one(row, ".line .who").textContent, "키가 없다");
  assert.equal(all(row, ".line span").filter((s) => s.title)[0].textContent, "10분 전");
  const line = one(row, "button.cardline");
  assert.equal(line.textContent, "k1 서버가 준 제목", "제목은 응답 cards 의 것이다(진행 한 장이 아는 「선점 카드」가 아니다)");
  const body = all(row, ".md").filter((m) => m.parentNode === row);
  assert.equal(body.length, 1, "본문은 줄 아래 그대로");
  assert.equal(one(body[0], "strong").textContent, "본문");
  const det = one(row, "details");
  assert.equal(one(det, "summary").textContent, "자세히");
  assert.equal(det.open, false);
  assert.equal(det.querySelector(".md"), null, "본문을 인라인으로 그렸으면 「자세히」에 또 싣지 않는다");
  det.open = true;
  det.dispatchEvent(new Ev("toggle", { bubbles: false }));
  assert.equal(b.S.openBodies.jb, true);
  b.D("drawProgress")();
  assert.equal(one(panel(b.$("progress"), "막힘 · 물음"), "details").open, true, "다시 그려도 펼친 채");
  one(panel(b.$("progress"), "막힘 · 물음"), "button.cardline").click();
  assert.equal(b.S.item, "k1");

  const u = progress(progV({ blocked: null }));
  const up = panel(u.$("progress"), "막힘 · 물음");
  assert.equal(panelN(up), null, "한 축이라도 못 읽었으면 수를 안 단다");
  assert.deepEqual(texts(up, ".empty"), ["막힘 - 못 읽었다(아래 「못 읽은 축」)."]);
  assert.ok(one(up, ".empty").classList.contains("bad-text"));
  const e = progress(progV({ blocked: [] }));
  const ep = panel(e.$("progress"), "막힘 · 물음");
  assert.equal(panelN(ep), "0");
  assert.deepEqual(texts(ep, ".empty"), ["막힘 · 물음 판단이 없다."]);

  // 걸린 카드: 서버가 제목을 못 찾은 이 프로젝트 카드는 「미확인」(누르면 서랍), 진행 한 장이 그 카드를 알아도 채우지 않는다 · 남의 프로젝트는
  // 누르지 않는 좌표 · 건 카드가 없으면 카드 줄이 없다 · cards 가 없는 응답(모름)은 「카드 미확인」 한 줄이고 링크를 펴지 않는다.
  const jb = (id, cards, links) => Object.assign({ ID: id, Kind: "blocked", Title: id, At: AGO10, Links: links || [] }, cards === undefined ? {} : { cards: cards });
  const c = progress(progV({ asks: [
    jb("j-unk", [{ id: "k1", title: "", project: "p", here: true }, { id: "x1", title: "", project: "q", here: false }]),
    jb("j-none", []),
    jb("j-gone", undefined, [{ TargetKind: "item", TargetID: "k1" }])] }));
  const rows = kids(panel(c.$("progress"), "막힘 · 물음"), ".prow");
  const at = (id) => rows.filter((r) => one(r, ".line .who").textContent === id)[0];
  const unk = all(at("j-unk"), ".line")[1];
  assert.equal(unk.firstChild.textContent, "카드");
  assert.deepEqual(texts(unk, "button.cardline"), ["k1 미확인"]);
  assert.deepEqual(kids(unk, ".mono").map((x) => x.textContent), ["q / x1"]);
  assert.equal(all(at("j-none"), ".line").length, 1, "건 카드가 없으면 카드 줄이 없다(미확인이 아니다)");
  assert.equal(all(at("j-none"), "button.cardline").length, 0);
  const gone = all(at("j-gone"), ".line")[1];
  assert.deepEqual([gone.firstChild.textContent, one(gone, ".unk").textContent], ["카드", "미확인"]);
  assert.equal(all(at("j-gone"), "button.cardline").length, 0, "cards 가 없으면 링크를 펴서 그리지 않는다");
});

test("진행 현황 · 선점 · 레인: 계정 묶음 · 세션 줄 · 선점 카드 줄, 발자국 · 창 밖 세션 줄, 회수 · 줄 회수 단추가 사유 칸을 편다", () => {
  const b = progress();
  const pp = panel(b.$("progress"), "진행 현황");
  assert.equal(panelN(pp), null);
  assert.equal(one(pp, ".group-title").textContent, "앨리스");
  assert.equal(one(pp, ".prow .line .who").textContent, "s1");
  assert.equal(one(pp, ".prow .kids button.cardline").textContent, "k1 선점 카드 · 선점 10분 전");
  const foot = all(pp, ".prow").filter((r) => r.textContent.indexOf("발자국 없는 세션") === 0);
  assert.equal(foot.length, 1);
  assert.equal(one(foot[0], ".mono").textContent, "s9");
  assert.deepEqual(kids(pp, ".note").map((e) => e.textContent), ["창 120분 밖 세션 2개 · 가장 오래된 신호 1일 전"]);
  const cp = panel(b.$("progress"), "선점 · 회수");
  assert.equal(panelN(cp), "1");
  assert.equal(one(cp, "button.cardline").textContent, "k1 선점 카드");
  const rec = one(cp, ".wbar button.wbtn");
  assert.equal(rec.textContent, "회수");
  rec.click();
  assert.equal(b.S.recover.key, "reclaim\n" + b.P.cardKey("p", "k1"));
  const cp2 = panel(b.$("progress"), "선점 · 회수");
  const ta = one(cp2, ".confirm textarea");
  assert.equal(ta.getAttribute("aria-label"), "회수 사유");
  assert.deepEqual(texts(cp2, ".confirm .wbar button"), ["회수 확정", "접기"]);
  all(cp2, ".confirm .wbar button")[1].click();
  assert.equal(b.S.recover, null);
  assert.equal(panel(b.$("progress"), "선점 · 회수").querySelector("textarea"), null);
  const lp = panel(b.$("progress"), "레인");
  assert.equal(one(lp, ".line .who").textContent, "main");
  const lr = all(lp, "button.wbtn").filter((x) => x.textContent === "줄 회수");
  assert.equal(lr.length, 1);
  lr[0].click();
  assert.equal(b.S.recover.key, "lane\np\n7");
  // 곁 절: 발자국 · 쥐어진 자원을 못 읽으면 「못 읽었다」, 비면 절째 없다
  const u = progress(progV({ footless: null, held: null, lane: null, out_of_window: 0 }));
  const up = panel(u.$("progress"), "진행 현황");
  assert.deepEqual(texts(up, ".empty.bad-text"), ["발자국 - 못 읽었다(아래 「못 읽은 축」)."]);
  assert.equal(kids(up, ".note").length, 0, "창 밖 세션이 0 이면 그 줄이 없다");
  assert.deepEqual(texts(panel(u.$("progress"), "레인"), ".empty.bad-text"), ["레인 - 못 읽었다(아래 「못 읽은 축」).", "쥐어진 자원 - 못 읽었다(아래 「못 읽은 축」)."]);
});

test("선점 · 회수: 쥔 대화의 끝 관측은 신호 줄 아래 보조 줄 하나, 칸이 없으면(남의 계정 카드 · 옛 서버) 줄이 없고 회수 단추는 그대로다", () => {
  const sess = progV().claims[0].session;
  const claim = (end) => Object.assign({ item: "k1", title: "선점 카드", holder: "s1", since: AGO10, session: sess, close_declared: { Done: 0, Dropped: 0 } },
    end === undefined ? {} : { holder_end: end });
  const endNotes = (b) => all(panel(b.$("progress"), "선점 · 회수"), ".prow > .note");
  const ended = progress(progV({ claims: [claim({ how: "session_end", at: AGO10 })] }));
  const n = endNotes(ended);
  assert.equal(n.length, 1);
  assert.equal(n[0].textContent, "쥔 대화는 10분 전에 끝났다고 보고됐다(SessionEnd) · 선점은 그대로다");
  assert.equal(n[0].previousSibling.className, "line", "신호 줄 바로 아래다");
  assert.equal(one(panel(ended.$("progress"), "선점 · 회수"), ".wbar button.wbtn").textContent, "회수");
  const none = endNotes(progress(progV({ claims: [claim({ how: "none" })] })));
  assert.deepEqual(none.map((e) => e.textContent), ["쥔 대화의 끝 보고 없음"]);
  const unread = endNotes(progress(progV({ claims: [claim({ how: "unread" })] })));
  assert.ok(unread[0].classList.contains("bad-text"));
  assert.equal(endNotes(progress(progV({ claims: [claim()] }))).length, 0);
});

test("판단 줄(진행 판단 · 기록): 상태 칸 · 쓴 사람 · 정정됨 · 걸린 카드(이 프로젝트만 누름) · 「자세히」의 시각 · 표면 · 세션 · 판단 id", () => {
  const b = progress();
  const p = panel(b.$("progress"), "판단 · 기록");
  assert.ok(one(p, ".pbar input[type=search]"));
  const row = one(p, ".prow");
  assert.equal(one(row, ".slot").textContent, "결정");
  assert.equal(cls(one(row, ".slot")), "slot read");
  assert.equal(one(row, ".who").textContent, "정한 것");
  assert.ok(all(row, ".line span").some((s) => s.textContent === "쓴 사람 앨리스"));
  assert.deepEqual(texts(row, ".chip.bad"), ["정정됨"]);
  const cards = all(row, ".line")[1];
  assert.equal(cards.firstChild.textContent, "카드");
  assert.equal(one(cards, "button.cardline").textContent, "k1 판단 목록 제목", "판단 목록도 응답 cards 의 제목이다");
  assert.deepEqual(kids(cards, ".mono").map((e) => e.textContent), ["q / x1"]);
  const det = one(row, "details");
  assert.equal(one(det, ".md").textContent, "결정 본문", "본문은 「자세히」 안");
  const more = one(det, ".note.mono").textContent.split(" · ");
  assert.ok(/^\d{4}-\d\d-\d\d \d\d:\d\d$/.test(more[0]), "나이로 그린 줄은 절대 시각도 「자세히」에");
  assert.deepEqual(more.slice(1), ["표면 web", "세션 s1", "판단 j1", "정정한 판단 j9"]);
});

test("결정 기록: 거르기 수 · on, 쪽 글, 줄은 상태 칸 없이 시각, 빈 결과 · 거른 빈 결과 · 실패 글, 「거르기 지우기」는 메뉴 안 넷만", () => {
  const b = boot();
  Object.assign(b.S, { project: "p", page: "decisions" });
  Object.assign(b.S.dec, { q: "찾기", card: "k1" });
  b.S.decisions = { project: "p", total: 1, offset: 0, limit: 50, results: [JUDG], authors: [], failures: [] };
  b.D("renderDecisions")();
  assert.equal(b.$("dfilter-n").textContent, " 1");
  assert.ok(one(b.$("dfilter-menu"), "summary").classList.contains("on"));
  assert.equal(b.$("dsummary").textContent, b.P.decisionPageText(1, 0, 1));
  const row = one(b.$("dlist"), ".prow");
  assert.equal(row.querySelector(".slot"), null);
  assert.ok(/^\d{4}-\d\d-\d\d \d\d:\d\d$/.test(all(row, ".line span").filter((s) => s.title)[0].textContent));
  assert.equal(one(row, ".who").textContent, "정한 것");
  b.S.decisions = { project: "p", total: 0, offset: 0, results: [], authors: [], failures: [] };
  b.D("renderDecisions")();
  assert.equal(one(b.$("dlist"), ".empty").textContent, "거르기에 맞는 결정이 없다.");
  b.$("dclear").click();
  assert.equal(b.S.dec.card, "");
  assert.equal(b.S.dec.q, "찾기", "메뉴 밖 검색 칸은 둔다");
  b.S.dec.q = "";
  b.S.decisions = { project: "p", total: 0, offset: 0, results: [], authors: [], failures: [] };
  b.D("renderDecisions")();
  assert.equal(b.$("dfilter-n").textContent, "");
  assert.ok(!one(b.$("dfilter-menu"), "summary").classList.contains("on"));
  assert.equal(one(b.$("dlist"), ".empty").textContent, "이 프로젝트에 결정(decision 판단)이 없다.");
  b.S.decisions = { error: "끊김" };
  b.D("renderDecisions")();
  assert.equal(one(b.$("dlist"), ".empty.bad-text").textContent, "결정을 못 읽었다: 끊김");
});

// ---- 갈래 정의 ----
function subsV(o) {
  return Object.assign({ project: "p", at: NOW, rev: 3, root: "/ws", failures: [], shadowed: [],
    subprojects: [{ name: "web", paths: ["web/"] }], members: [{ id: "m1", path: "libs/m1" }],
    branches: { branches: [{ kind: "subproject", name: "web", text: "web", open: 2, pinned: 1, coordinator: 0 }, { kind: "member", name: "m1", text: "m1", open: 1, coordinator: 1 }],
      coordinators: [{ rule: "coordinators_sub", degraded: false, accounts: [{ account_id: "u1", account: { id: "u1", login: "al", name: "앨리스" }, rung: 3, name: "", sessions: [] }] },
        { rule: "coordinators", degraded: false, accounts: [{ account_id: "u1", account: { id: "u1", login: "al", name: "앨리스" }, rung: 3, name: "", sessions: [] }] }],
      project_share_open: 4, project_coordinator: 1, notes: ["가려진 정의가 있다"] },
    health: { line: "서브 프로젝트 낡음 1건", warn: 1, unknown: 0,
      items: [{ kind: "stale", subproject: "web", level: "warn" }, { kind: "loose", level: "info" }], texts: ["web 범위가 낡았다", "이름 없는 낡음"] },
    history: [{ rev: 3, op: "ack", name: "", at: AGO10, reason: "기준 확인", via: "web", author_login: "al" },
      { rev: 2, op: "set", name: "web", before: null, after: ["web/"], at: AGO10, reason: "처음 정함", via: "cli" }],
    history_more: true, history_open: "" }, o || {});
}
function subs(v) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", page: "subprojects" });
  b.S.subs = v || subsV();
  b.D("drawSubs")();
  return b;
}

test("갈래 화면 머리: 개정 · 루트 한 줄(비면 없다), 낡음 한 줄은 경고면 붉게, 서버 알림 줄", () => {
  const b = subs();
  assert.deepEqual(texts(b.$("subs"), ".ophealth span"), ["개정 3", "워크스페이스 루트 /ws"]);
  const top = kids(b.$("subs"), "div");
  assert.deepEqual(top.slice(1, 3).map((e) => [cls(e), e.textContent]), [["bad-text", "서브 프로젝트 낡음 1건"], ["bad-text", "가려진 정의가 있다"]]);
  const z = subs(subsV({ rev: 0, root: "", health: { line: "낡음 없음", warn: 0, unknown: 0, items: [], texts: [] } }));
  assert.equal(z.$("subs").querySelector(".ophealth"), null);
  assert.equal(cls(kids(z.$("subs"), "div")[0]), "note");
});

test("서브 프로젝트 판: 수 · 더하기 · 확인(ack, 줄이 있을 때만) · 이름 없는 낡음 · 줄(칩 · 범위 · 조정 세션 · 낡음 · 고치기 · 지우기), 없으면 한 줄", () => {
  const b = subs();
  const p = panel(b.$("subs"), "서브 프로젝트");
  assert.equal(panelN(p), "1");
  assert.deepEqual(texts(kids(p, ".pbar")[0], "button"), ["서브 프로젝트 더하기", "확인(ack)"]);
  const loose = kids(p, ".prow")[0];
  assert.deepEqual(texts(loose, ".chip"), ["아직 없음"]);
  assert.ok(loose.textContent.indexOf("이름 없는 낡음") >= 0);
  const row = kids(p, ".prow")[1];
  assert.equal(one(row, ".who").textContent, "web");
  assert.deepEqual(texts(kids(row, ".line")[0], ".chip"), ["열린 2", "고정 1"]);
  assert.equal(one(row, ".scope").textContent, "범위: web/");
  assert.deepEqual(texts(kids(row, ".prow")[0], ".who"), ["받는 계정: 24시간 안에 이 서브 프로젝트에서 조정 세션을 띄운 계정",
    "계정 앨리스: 서브 프로젝트 web 조정 세션 없음 → 프로젝트 조정 세션으로 올림"], "받는 계정을 고른 줄과 계정마다 첫 칸");
  const drift = all(row, ".line").filter((l) => l.querySelector(".lvl-warn"))[0];
  assert.deepEqual([one(drift, ".chip").textContent, one(drift, ".lvl-warn").textContent], ["낡음", "web 범위가 낡았다"]);
  assert.deepEqual(texts(kids(row, ".wbar")[0], "button"), ["범위 고치기", "지우기"]);
  kids(row, ".wbar")[0].firstChild.click();
  assert.equal(b.S.subForm.t.kind, "edit");
  const form = one(panel(b.$("subs"), "서브 프로젝트"), ".confirm");
  assert.equal(one(form, "strong").textContent, "「web」 범위 고치기 - 범위 전체를 이 목록으로 바꾼다");
  assert.equal(form.querySelectorAll("textarea").length, 2);
  assert.deepEqual(texts(form, ".wbar button"), ["고치기", "접기"]);
  all(form, ".wbar button")[1].click();
  assert.equal(b.S.subForm, null);
  one(panel(b.$("subs"), "서브 프로젝트"), ".pbar button").click();
  assert.equal(b.S.subForm.t.kind, "add");

  const e = subs(subsV({ subprojects: [], health: null, branches: { branches: [], coordinators: [], notes: [] }, members: [] }));
  const ep = panel(e.$("subs"), "서브 프로젝트");
  assert.equal(panelN(ep), "0");
  assert.deepEqual(texts(ep, ".pbar button"), ["서브 프로젝트 더하기"]);
  assert.deepEqual(texts(ep, ".empty"), ["서브 프로젝트가 없다"]);
  assert.equal(all(e.$("subs"), "section.gpanel").filter((s) => one(s, "h2").firstChild.textContent === "멤버 · 프로젝트 몫").length, 0,
    "멤버도 갈래도 없으면 멤버 판이 없다");
});

test("멤버 · 프로젝트 몫 판: 멤버 수 · 줄(경로 · 열린 · 명부 파일에서만 고친다 · 조정 세션) · 프로젝트 몫 줄, 멤버가 없어도 갈래가 있으면 선다", () => {
  const b = subs();
  const p = panel(b.$("subs"), "멤버 · 프로젝트 몫");
  assert.equal(panelN(p), "1");
  const m = kids(p, ".prow")[0];
  assert.equal(one(m, ".who").textContent, "멤버 m1");
  assert.equal(one(m, ".scope").textContent, "libs/m1");
  assert.deepEqual(texts(kids(m, ".line")[0], ".chip"), ["열린 1"]);
  assert.equal(one(m, ".note").textContent, "명부 파일에서만 고친다");
  assert.deepEqual(texts(kids(m, ".prow")[0], ".who"), ["받는 계정: 24시간 안에 이 프로젝트에서 조정 세션을 띄운 계정", "계정 앨리스: 프로젝트 조정 세션"]);
  const share = kids(p, ".prow")[1];
  assert.equal(one(share, ".who").textContent, "프로젝트 몫");
  assert.deepEqual(texts(share, ".chip"), ["열린 4"]);
  const nm = subs(subsV({ members: [] }));
  const np = panel(nm.$("subs"), "멤버 · 프로젝트 몫");
  assert.equal(panelN(np), "0");
  assert.equal(kids(np, ".prow").length, 1);
});

test("개정 이력 판: 수(잘렸으면 +) · 사슬 어긋남은 붉은 첫 줄 · 개정 줄(누가 · 어디서 · 사유) · set 만 되돌리기 · 더 오래된 개정 줄", () => {
  const b = subs(subsV({ history_open: "개정 2 가 없다" }));
  const p = panel(b.$("subs"), "개정 이력");
  assert.equal(panelN(p), "2+");
  const first = p.children[1];
  assert.equal(cls(first), "bad-text");
  assert.equal(first.textContent, "이력 사슬이 지금 정의와 안 맞는다: 개정 2 가 없다");
  const rows = kids(p, ".prow");
  assert.equal(rows.length, 2);
  assert.deepEqual(texts(kids(rows[0], ".line")[0], "span"), ["개정 3", b.D("fmtAt")(AGO10), "확인(ack)"]);
  assert.deepEqual(texts(kids(rows[0], ".line")[1], "span"), ["누가 al", "어디서 웹"]);
  assert.equal(kids(rows[0], "div.note")[0].textContent, "사유: 기준 확인");
  assert.equal(rows[0].querySelector("button"), null, "ack 는 되돌릴 앞 값이 없다");
  assert.deepEqual(texts(rows[1], "button"), ["이 개정 앞으로 되돌리기"]);
  assert.equal(one(rows[1], ".line span").textContent, "개정 2");
  assert.equal(kids(rows[1], ".line")[1].firstChild.textContent, "누가 미확인");
  rows[1].querySelector("button").click();
  assert.equal(b.S.subForm.t.kind, "revert");
  assert.equal(b.S.subForm.t.revert, 2);
  const last = p.lastChild;
  assert.equal(last.textContent, "더 오래된 개정은 fd project sub ls --history 로 본다.");
  const n = subs(subsV({ history_more: false }));
  const np = panel(n.$("subs"), "개정 이력");
  assert.equal(panelN(np), "2");
  assert.equal(kids(np, ".note").length, 0);
  assert.equal(kids(np, ".bad-text").length, 0, "사슬이 맞으면 경고 줄이 없다");
  const none = subs(subsV({ history: [], history_more: false }));
  assert.equal(all(none.$("subs"), "section.gpanel").filter((s) => one(s, "h2").firstChild.textContent === "개정 이력").length, 0);
});

// ---- 대시보드 ----
function dashV(o) {
  return Object.assign({ project: "p", at: NOW, failures: [], filter: { project: "p" }, cards: [card({ id: "a1" })], outside_read: 0,
    tiles: [{ key: "open", count: 3, query: "project=p" }, { key: "running", count: null }],
    period: { day_starts: ["2026-01-01", "2026-01-02"], tz: "UTC" },
    turns: { entries: 3, answered: 2, waiting: 1, unanswered: 0, p50: 90, p90: 3000, days: [{ n: 1, p50: 60, p90: 60 }, { n: 1, p50: 120, p90: 3000 }] },
    landings: { days: [1, 2], unmatched: 0 },
    judgments: { series: ["decision", "other"], days: [[1, 0], [2, 1]] },
    machines: { list: [], stale: 0, unknown: 0, fresh: 1, threshold_s: 120 }, subprojects: { defined: false },
    blocked: { cards: [{ id: "b1", title: "막힌 일", line: "키 없음", at: AGO10 }], more: 2 } }, o || {});
}
function dash(v, o) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", page: "dashboard", boardPage: "dashboard" }, o || {});
  b.S.boardFrom = b.P.boardPath(b.S);
  b.S.board = v || dashV();
  b.D("renderDashboard")();
  return b;
}
const chartOf = (b, title) => {
  const c = all(b.$("dashboard"), ".chart").filter((x) => one(x, "h2").textContent === title)[0];
  assert.ok(c, "차트 「" + title + "」 가 없다");
  return c;
};

test("대시보드 타일: 수 · 이름 · 갈 표가 있으면 단추(title · 초점 열쇠 · 누르면 표), 모르면 「미확인」, 그린 질의가 아니면 안 연다", () => {
  const b = dash();
  const tiles = all(b.$("dashboard"), ".tiles > *");
  assert.equal(tiles.length, 2);
  assert.equal(tiles[0].tagName, "BUTTON");
  assert.equal(one(tiles[0], ".tn").textContent, "3");
  assert.equal(one(tiles[0], ".tname").textContent, "열림");
  assert.equal(tiles[0].title, "끝나지 않은 카드 - 표 보기로 연다");
  assert.equal(tiles[0].getAttribute("data-dk"), "tile:open");
  assert.equal(cls(tiles[0].firstChild), "dimg dimg-tile-open");
  assert.equal(tiles[0].firstChild.getAttribute("aria-hidden"), "true", "그림은 꾸밈이다 - 수 · 이름이 글로 있다");
  assert.equal(cls(tiles[1].firstChild), "dimg dimg-tile-" + b.S.board.tiles[1].key);
  assert.equal(tiles[1].tagName, "DIV");
  assert.equal(one(tiles[1], ".tn").textContent, "미확인");
  b.S.boardFrom = "다른 질의";
  tiles[0].click();
  assert.equal(b.S.page, "dashboard", "새 답을 읽는 중의 타일은 옛 표를 열지 않는다");
  b.S.boardFrom = b.P.boardPath(b.S);
  tiles[0].click();
  assert.equal(b.S.page, "table");
});

test("대시보드 막힌 카드 · 차트 셋: 판 머리는 h2, 막힌 카드 줄은 여는 단추(초점 열쇠) · 그 밖 N장, 넷째 판은 볼 것이 있을 때만", () => {
  const b = dash();
  const bl = chartOf(b, "막힌 카드 3장");
  const o = one(bl, ".bline button.opener");
  assert.equal(o.getAttribute("aria-label"), "열기: 막힌 일");
  assert.equal(o.getAttribute("data-dk"), "card:b1");
  assert.equal(one(bl, ".bline .hint").textContent, "키 없음 · 10분 전");
  assert.equal(kids(bl, ".hint")[0].textContent, "그 밖 2장");
  o.click();
  assert.equal(b.S.item, "b1");
  const charts = one(b.$("dashboard"), ".charts");
  assert.deepEqual(charts.children.map((c) => c.firstChild.tagName + " " + c.firstChild.textContent),
    ["H2 사람 차례 응답 시간", "H2 날마다 끝낸 일", "H2 날마다 판단(종류별)"]);
  const s = dash(dashV({ machines: { list: [{ machine: "m9", state: "stale" }], stale: 1, unknown: 0, fresh: 0, threshold_s: 120 } }));
  assert.equal(one(s.$("dashboard"), ".charts").children.length, 4);
  assert.equal(one(s.$("dashboard"), ".charts").children[3].firstChild.textContent, "낡은 관측 기기 · 서브 프로젝트 낡음(지금)");
  const nb = dash(dashV({ blocked: { cards: [], more: 0 } }));
  assert.equal(all(nb.$("dashboard"), ".chart").length, 3);
});

test("응답 시간 차트: 범례 · 끝 이름표는 화면 이름(보통 · 늦을 때), 요약 줄, 표로 보기(초점 · 펼침 열쇠), 답이 없으면 그림 없이 수 줄, 못 읽으면 미확인", () => {
  const b = dash();
  const c = chartOf(b, "사람 차례 응답 시간");
  assert.deepEqual(texts(c, ".legend > span"), ["보통", "늦을 때"]);
  assert.deepEqual(all(c, ".legend .sw").map(cls), ["sw c0", "sw c1"]);
  const svg = one(c, "svg");
  assert.equal(svg.getAttribute("role"), "img");
  assert.equal(svg.getAttribute("aria-label"), "사람 차례 응답 시간");
  assert.deepEqual(texts(svg, "text.lbl"), ["보통", "늦을 때"]);
  assert.equal(all(svg, "path.ln").length, 2);
  assert.deepEqual(kids(c, ".hint").map((e) => e.textContent), [b.P.turnLine(b.S.board.turns)]);
  const det = one(c, "details");
  assert.equal(det.getAttribute("data-dk"), "table:turns");
  assert.equal(one(det, "summary").textContent, "표로 보기");
  assert.equal(one(det, "summary").getAttribute("data-dk"), "sum:turns");
  assert.deepEqual(texts(det, "th"), ["날", "답", "보통", "늦을 때"]);
  const n = dash(dashV({ turns: { entries: 5, answered: 0, waiting: 5, unanswered: 0, p50: null, p90: null, days: [{ n: 0 }, { n: 0 }] } }));
  const nc = chartOf(n, "사람 차례 응답 시간");
  assert.equal(nc.querySelector("svg"), null);
  assert.deepEqual(texts(nc, ".hint"), ["아직 답한 것이 없다", "진입 5 · 답 0 · 지금 기다림 5 · 답 없이 끝남 0"]);
  const u = dash(dashV({ turns: null, failures: [{ axis: "dashboard_turns", detail: "기간을 좁혀라" }] }));
  const uc = chartOf(u, "사람 차례 응답 시간");
  assert.equal(one(uc, ".unk").textContent, "미확인 - 이 차트의 재료를 못 읽었다.");
  assert.deepEqual(texts(uc, ".hint"), ["dashboard_turns: 기간을 좁혀라"]);
  const j = chartOf(b, "날마다 판단(종류별)");
  assert.deepEqual(texts(j, ".legend > span"), ["결정", "그 밖"]);
  assert.deepEqual(texts(j, ".hint"), ["판단 4"]);
  assert.deepEqual(texts(chartOf(b, "날마다 끝낸 일"), ".hint"), ["끝낸 일 3"]);
});

test("대시보드: 빈 거르기는 빈 그림 · 거르기 지우기(거른 것이 있을 때만), 날 경계 칩은 브라우저와 다를 때만, 저장 단추 · 해명이 없다", () => {
  const e = dash(dashV({ cards: [], filter: { project: "p", label: "x" } }));
  const em = one(e.$("dashboard"), ".dempty");
  assert.equal(cls(em.firstChild), "dimg dimg-empty");
  assert.equal(kids(em, "div")[0].textContent, "이 거르기에 카드가 없다 - 셀 것이 없다.");
  assert.deepEqual(texts(em, "button"), ["거르기 지우기"]);
  assert.equal(e.$("dashboard").querySelector(".tiles"), null);
  const e2 = dash(dashV({ cards: [] }));
  assert.equal(one(e2.$("dashboard"), ".dempty").querySelector("button"), null);
  const zone = e.D("browserZone")();
  const same = dash(dashV({ period: { day_starts: ["2026-01-01", "2026-01-02"], tz: zone } }));
  assert.equal(same.$("dzone").hidden, !!zone);
  const other = dash(dashV({ period: { day_starts: ["2026-01-01", "2026-01-02"], tz: "Etc/Other" } }));
  assert.equal(other.$("dzone").hidden, false);
  assert.equal(other.$("dzone").textContent, "날 경계 Etc/Other");
  // 보기 탭 줄: 칸반이면 「보기 저장」이 있고, 대시보드면 저장 단추도 해명 글도 없다
  const k = boot();
  Object.assign(k.S, { project: "p", views: { project: "p", can_write: true, views: [], order: [], hidden: [] } });
  k.D("renderTabs")();
  assert.ok(texts(k.$("tablist"), "button").indexOf("보기 저장") >= 0);
  k.S.page = "dashboard";
  k.D("renderTabs")();
  assert.deepEqual(texts(k.$("tablist"), "button").filter((t) => t === "보기 저장" || t === "탭 관리"), []);
  assert.equal(k.$("tablist").querySelector(".hint"), null);
});

// ---- 카드 서랍: 고르기 · 확정 줄 ----
function detailV() {
  return { project: "p", at: NOW, judgments: [], media: [], failures: [], revisions: [], item: { State: "open", Parent: "" }, claim: null,
    view: { human_state: "todo", acted: false, column: "owner", rev: 1, turn: "t1", chosen: "" },
    card: card({ id: "k1", title: "고를 카드", column: "owner", owner_state: "todo",
      decision: { question: "무엇으로?", recommendation: "가가 낫다", judges: [], split: false,
        options: [{ name: "가 안", choice: "가", recommended: true, body: "가 설명" }, { name: "나 안", choice: "나" }, { name: "짝 없음", choice: "" }] } }) };
}
function detail(o) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", item: "k1" }, o || {});
  b.D("showDetail")();
  b.S.detail = detailV();
  b.D("renderDetail")(b.S.detail);
  return b;
}
const key = (b, k) => b.doc.dispatchEvent(new Ev("keydown", { key: k, bubbles: true }));
const opts = (b) => all(b.$("detail-act"), ".opt");

test("서랍 결정: 보기 번호 · 추천 · 짝 없는 보기 · 고르기 자리, 「이것으로 고르기」 → 확정 줄(확정 · 취소), 취소하면 접힌다", () => {
  const b = detail();
  assert.equal(one(b.$("detail-head"), ".dslot .slot").textContent, "고를 것");
  assert.equal(b.$("detail-title").textContent, "고를 카드");
  assert.equal(b.$("detail-head").querySelector(".sub"), null, "열 이름 줄은 없다 - 상태 칸이 말한다");
  const os = opts(b);
  assert.deepEqual(os.map((o) => o.firstChild.textContent), ["1", "2", ""]);
  assert.ok(os[0].classList.contains("rec"));
  assert.deepEqual(texts(os[0], ".oname .chip"), ["추천"]);
  assert.equal(one(os[0], ".why").textContent, "가가 낫다");
  // 서버가 지은 추천 절의 첫 줄 「→ 추천 이름」은 추천 보기 카드 안에서 다시 안 쓴다(이름 · 추천 칩이 말한다)
  b.S.detail.card.decision.recommendation = "→ 가 안\n가가 낫다";
  b.D("renderDetail")(b.S.detail);
  assert.equal(one(opts(b)[0], ".why").textContent, "가가 낫다");
  b.S.detail.card.decision.recommendation = "가가 낫다";
  b.D("renderDetail")(b.S.detail);
  assert.equal(one(os[2], ".hint").textContent, "고를 수 없음 - 선택: 줄에 이 이름이 없다");
  assert.equal(os[2].querySelector("[data-write]"), null);
  assert.equal(one(os[1], '[data-write="choose"]').getAttribute("data-choice"), "나");
  one(os[1], '[data-write="choose"] button').click();
  assert.equal(b.S.confirm.choice, "나");
  const cf = one(opts(b)[1], ".confirm");
  assert.equal(one(cf, "strong").textContent, "「나」 로 확정한다");
  assert.deepEqual(texts(cf, "button"), ["확정", "취소"]);
  assert.ok(one(cf, "button.primary").textContent === "확정");
  assert.equal(b.doc.activeElement, one(cf, "button.primary"), "확정 단추에 초점");
  assert.equal(opts(b)[0].querySelector(".confirm"), null, "확정 줄은 고른 보기 하나에만");
  all(cf, "button")[1].click();
  assert.equal(b.S.confirm, null);
  assert.equal(b.$("detail").querySelector(".confirm"), null);
});

test("서랍 키: 숫자 키는 그 번째 보기의 확정 줄, Esc 는 확정 줄만 접고 다음 Esc 가 서랍을 닫는다", () => {
  const b = detail();
  key(b, "1");
  assert.equal(b.S.confirm.choice, "가");
  assert.ok(one(opts(b)[0], ".confirm"));
  key(b, "9");
  assert.equal(b.S.confirm.choice, "가", "범위 밖 숫자는 아무것도 안 한다");
  key(b, "Escape");
  assert.equal(b.S.confirm, null);
  assert.equal(b.$("detail").hidden, false, "첫 Esc 는 확정 줄만");
  assert.equal(b.S.item, "k1");
  key(b, "Escape");
  assert.equal(b.$("detail").hidden, true);
  assert.equal(b.S.item, "");
  key(b, "2");
  assert.equal(b.S.confirm, null, "닫힌 서랍은 숫자 키를 안 받는다");
});

// ---- 받는 대화 · 넘기기 ----
const rcvD = (o) => Object.assign({ state: "none", session: "", label: "", turn: 7, mark: 9, waiting: { count: 2, since: "2026-01-02T10:00:00Z" } }, o);
const candD = (o) => Object.assign({ session: "s-b", machine: "m", machine_name: "맥", cc: "cc-b", label: "맥/cc-b", rung: 3, reachable: true,
  last_seen: "2026-01-02T11:58:00Z", alive_until: "2026-01-02T12:13:00Z", claims: [], cleared_of_current: false, recommended: false }, o);
// handoffDetail 은 받는 대화 r 인 카드의 상세를 그린다 - 받을 세션 없음이면 칸이 저절로 펴져 후보를 읽는다(읽기는 끝나지 않는다). rv 를 주면 그
// 후보 읽기가 끝난 것처럼 칸에 싣고(openHandoff 의 성공 갈래와 같은 값) 다시 그린다.
function handoffDetail(r, rv) {
  const b = boot(LANG);
  Object.assign(b.S, { project: "p", item: "k1" });
  b.D("showDetail")();
  const v = detailV();
  v.card.receiver = r;
  b.S.detail = v;
  b.D("renderDetail")(v);
  if (rv) {
    const hf = b.S.handoff || b.D("openHandoff")("detail", "p\nk1", "p", "k1", "고를 카드");
    Object.assign(hf, { loading: false, rv, pick: b.P.handoffPick(rv) });
    hf.on["p\nk1"] = true;
    b.D("renderDetail")(v);
  }
  return b;
}
const RV = (r, o) => Object.assign({ project: "p", item: "k1", at: NOW, receiver: r, hold: { holder: "s-x", since: "2026-01-02T11:00:00Z", label: "맥/cc-x" },
  same_asker: [{ project: "p", item: "k2", title: "둘째", turn: 3, mark: 4, hold: null }], candidates: [candD({}), candD({ session: "s-c", label: "맥/cc-c", recommended: true })],
  truncated: false }, o);

test("받는 대화: 받을 세션 없음이면 칸이 저절로 펴져 후보를 읽고, 후보(추천 칩 · 처음 고름) · 「이 대화가 물은 카드 n장 모두」 · [넘기기] · [닫기]", () => {
  const b = handoffDetail(rcvD({}));
  const sec = one(b.$("detail"), '[data-write="receiver"]');
  assert.equal(one(sec, "h3").textContent, "받는 대화");
  assert.match(one(sec, ".bad-text").textContent, /^받을 세션 없음 - 이 차례를 연 쓰기에 조정 세션이 없었다/);
  assert.deepEqual(texts(sec, ".sub"), ["답 대기 2건 · 가장 오래 2시간 전", "넘길 후보를 읽는 중이다."]);
  assert.equal(b.S.handoff.key, "p\nk1");
  const c = handoffDetail(rcvD({}), RV(rcvD({})));
  const form = one(c.$("detail"), '[data-write="receiver"] .handoff');
  assert.deepEqual(texts(form, "label").map((t) => t.trim()), ["이 대화가 물은 카드 2장 모두 넘기기", "맥/cc-b · 맥 · 초인종 닿음 · 마지막 관측 2분 전", "맥/cc-c · 맥 · 초인종 닿음 · 마지막 관측 2분 전 추천"]);
  const radios = all(form, 'input[type="radio"]');
  assert.deepEqual(radios.map((r) => r.checked), [false, true], "추천 후보를 처음 고른다");
  assert.equal(radios[0].name, radios[1].name);
  assert.deepEqual(texts(form, ".wbar button"), ["넘기기", "닫기"]);
  // 닫으면 그 카드 · 그 세대(mark)에서 다시 저절로 펴지 않는다 - 단추가 남는다
  all(form, ".wbar button")[1].click();
  assert.equal(c.S.handoff, null);
  const after = one(c.$("detail"), '[data-write="receiver"]');
  assert.equal(after.querySelector(".handoff"), null);
  assert.deepEqual(texts(after, ".wbar button"), ["넘길 대화 고르기"]);
  // 살아 있는 물은 대화는 단추를 눌러야 후보를 읽는다(처음 고름 없음)
  const alive = handoffDetail(rcvD({ state: "alive", session: "s-a", label: "맥/cc-a", last_seen: "2026-01-02T11:57:00Z", alive_until: "2026-01-02T12:12:00Z" }));
  assert.equal(alive.S.handoff, null);
  assert.deepEqual(texts(one(alive.$("detail"), '[data-write="receiver"]'), ".wbar button"), ["다른 대화로 넘기기"]);
  // 닫힌 카드는 넘기기 칸이 없다(글만)
  const done = boot(LANG);
  Object.assign(done.S, { project: "p", item: "k1" });
  done.D("showDetail")();
  const dv = detailV();
  dv.card.state = "done";
  dv.card.receiver = rcvD({});
  done.S.detail = dv;
  done.D("renderDetail")(dv);
  assert.equal(one(done.$("detail"), '[data-write="receiver"]').querySelector("button"), null);
  assert.equal(done.S.handoff, null);
});

// stubIO 는 넘기기 칸의 읽기 · 쓰기를 잡는다: getJSON 은 기록하고 후보 읽기(ui/receivers.json)만 globalThis.__rvNext(없으면 끝나지 않는 읽기)로
// - 칸반 읽기 등 다른 읽기는 끝나지 않는다 -, postJSON 은 기록하고
// globalThis.__post(없으면 끝나지 않는 쓰기)로 답한다. R.reload 는 센다. tick 은 그 답(약속)이 다 돌 때까지 기다린다.
function stubIO(b) {
  const g = b.D("globalThis");
  Object.assign(g, { __posts: [], __gets: [], __reloads: 0, __rvNext: null, __post: null });
  b.D("getJSON = function (path) { globalThis.__gets.push(path); var r = path.indexOf('ui/receivers.json') === 0 && globalThis.__rvNext; return r ? Promise.resolve(JSON.parse(JSON.stringify(r))) : new Promise(function () {}); }");
  b.D("postJSON = function (path, body) { globalThis.__posts.push([path, JSON.parse(JSON.stringify(body))]); return globalThis.__post ? Promise.resolve(globalThis.__post) : new Promise(function () {}); }");
  b.D("R.reload = function () { globalThis.__reloads++; }");
  return g;
}
const tick = () => new Promise((r) => setImmediate(r));
const rvGets = (g) => g.__gets.filter((x) => x.startsWith("ui/receivers.json"));
const recvForm = (b) => one(b.$("detail"), '[data-write="receiver"] .handoff');
const pickRadio = (form, i) => {
  const r = all(form, 'input[type="radio"]')[i];
  r.checked = true;
  r.dispatchEvent(new Ev("change", { bubbles: true }));
};
const conflict = (code, current) => ({ kind: "conflict", status: 409, sig: "", key: "k", body: { error: { code, message: code, current } } });

test("넘기기 확인 창: [넘기기]가 후보를 다시 읽고(읽는 동안 단추를 막는다) 그 값으로 받는 대화 · 장 수 · 쥠(선점 회수) · 지금 물은 대화 · /clear 힌트를 보이고, 누르면 그 계획대로 보낸다", async () => {
  const asked = rcvD({ state: "alive", session: "s-a", label: "맥/cc-a", last_seen: "2026-01-02T11:57:00Z", alive_until: "2026-01-02T12:12:00Z", cleared: "cc-new" });
  const b = handoffDetail(asked, RV(asked));
  const g = stubIO(b);
  g.__rvNext = { status: 200, body: RV(asked) };
  let form = recvForm(b);
  assert.deepEqual(all(form, 'input[type="radio"]').map((r) => r.checked), [false, false], "살아 있는 물은 대화면 처음 고름을 비운다");
  one(form, ".wbar button.primary").click();
  assert.equal(b.doc.querySelector("dialog[open]"), null, "후보를 안 골랐으면 창을 안 띄운다");
  assert.deepEqual(rvGets(g), [], "고르지 않았으면 다시 읽지도 않는다");
  pickRadio(form, 1);
  const every = one(form, 'input[type="checkbox"]');
  every.checked = true;
  every.dispatchEvent(new Ev("change", { bubbles: true }));
  one(form, ".wbar button.primary").click();
  assert.equal(b.doc.querySelector("dialog[open]"), null, "다시 읽기 전에는 창을 안 띄운다");
  assert.equal(one(recvForm(b), ".wbar button.primary").disabled, true, "읽는 동안 [넘기기]를 막는다");
  await tick();
  assert.deepEqual(rvGets(g), ["ui/receivers.json?project=p&item=k1"]);
  const dlg = one(b.doc, "dialog[open]");
  assert.equal(dlg.getAttribute("aria-label"), "넘기기 확인");
  assert.deepEqual(texts(dlg, "p"), [
    "받는 대화: 맥/cc-c · 2장 · 초인종이 닿는다",
    "쥐고 있음: 맥/cc-x · 선점 1시간 전 · 카드 k1 - 넘기면 이 쥠도 푼다(선점 회수)",
    "지금 물은 대화: 맥/cc-a · 마지막 관측 3분 전 · 살아 있음(유예 끝까지 12분)",
    "/clear 힌트: 맥/cc-a 는 /clear 됐다(같은 세션에 새 대화가 있다).",
    "맥/cc-a 는 넘긴 카드를 더 집거나 닫지 못한다(한 일은 판단으로 남기라는 409 를 받는다).",
  ]);
  assert.deepEqual(texts(dlg, ".wbar button"), ["선점 회수하고 넘기기 (1장 풀기)", "닫기"]);
  assert.equal(one(recvForm(b), ".wbar button.primary").disabled, false, "다 읽으면 단추를 푼다");
  // 보내는 본문은 창의 계획이다(받을 대상 · 장마다 receiver.turn · mark · 창이 「선점 회수」로 보인 쥠)
  one(dlg, ".wbar button.primary").click();
  assert.equal(dlg.open, false);
  assert.deepEqual(JSON.parse(JSON.stringify(g.__posts)), [["ui/handoff", { to: { session: "s-c", cc: "cc-b" }, cards: [
    { project: "p", item: "k1", expected_turn: 7, expected_mark: 9, release: { holder: "s-x", since: "2026-01-02T11:00:00Z" } },
    { project: "p", item: "k2", expected_turn: 3, expected_mark: 4 }] }]]);
});

test("확인 창은 띄우는 순간의 값이다: 칸을 연 뒤 물은 대화가 살아났으면 다시 읽은 관측 · 시계로 그리고, 상세를 닫았다 다시 열면 칸을 새로 읽는다", async () => {
  const quiet = rcvD({ state: "quiet", session: "s-a", label: "맥/cc-a", last_seen: "2026-01-02T11:00:00Z", alive_until: "2026-01-02T11:15:00Z" });
  const b = handoffDetail(quiet, RV(quiet, { hold: null, same_asker: [] }));
  const g = stubIO(b);
  const alive = rcvD({ state: "alive", session: "s-a", label: "맥/cc-a", last_seen: "2026-01-02T12:29:00Z", alive_until: "2026-01-02T12:44:00Z" });
  g.__rvNext = { status: 200, body: RV(alive, { at: "2026-01-02T12:30:00Z", hold: null, same_asker: [] }) };
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  assert.deepEqual(texts(one(b.doc, "dialog[open]"), "p").filter((t) => t.startsWith("지금 물은 대화")),
    ["지금 물은 대화: 맥/cc-a · 마지막 관측 1분 전 · 살아 있음(유예 끝까지 14분)"]);
  all(one(b.doc, "dialog[open]"), ".wbar button")[1].click();
  b.D("closeItem")();
  assert.equal(b.S.handoff, null, "상세를 닫으면 넘기기 칸도 닫는다 - 다시 열면 후보를 새로 읽는다");
});

test("넘기기 409: 지금 값(current)을 칸의 덮개로 싣고 후보 · 상세를 다시 읽는다(다시 읽은 후보가 이긴다) - 같은 요청을 저절로 다시 보내지 않는다", async () => {
  const rv0 = RV(rcvD({}), { hold: null, same_asker: [] });
  const b = handoffDetail(rcvD({}), rv0);
  const g = stubIO(b);
  g.__rvNext = { status: 200, body: rv0 };
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  g.__post = conflict("receiver_changed", { cards: [
    { project: "p", item: "k1", result: "receiver_changed", turn: 7, mark: 12, receiver: rcvD({ state: "alive", label: "맥/cc-z", mark: 12 }) }] });
  g.__rvNext = { status: 200, body: RV(rcvD({ state: "alive", session: "s-z", label: "맥/cc-z", mark: 12 }), { hold: null, same_asker: [] }) };
  one(b.doc, "dialog[open] .wbar button.primary").click();
  await tick();
  assert.equal(g.__posts.length, 1, "409 뒤 저절로 다시 보내지 않는다");
  assert.equal(g.__posts[0][1].cards[0].expected_mark, 9);
  assert.equal(rvGets(g).length, 2, "후보를 다시 읽는다");
  assert.deepEqual(JSON.parse(JSON.stringify(b.S.handoff.over)), {}, "상세는 다시 읽은 후보가 차례 · 세대 · 쥠을 다 싣는다 - 덮개를 비운다");
  assert.equal(g.__reloads, 1, "카드 · 상세를 다시 읽는다");
  assert.match(b.$("detail-notice").textContent, /^그사이 바뀌어 넘기지 않았다 - 지금 값으로 다시 그렸다/);
  // 다시 띄운 확인 창은 지금 값(살아 있는 물은 대화)을 보이고, 보내는 값은 지금 세대다
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  assert.ok(texts(one(b.doc, "dialog[open]"), "p").some((t) => t.startsWith("지금 물은 대화: 맥/cc-z")));
  g.__post = { kind: "ok", status: 200, sig: "", key: "k2", body: { to: { label: "맥/cc-c" }, cards: [{ result: "handed" }] } };
  one(b.doc, "dialog[open] .wbar button.primary").click();
  await tick();
  assert.equal(g.__posts[1][1].cards[0].expected_mark, 12);
  assert.equal(b.S.handoff, null, "성공이면 칸을 닫는다");
  assert.equal(g.__reloads, 2);
});

test("넘기기 409 target_changed: 고른 대화의 세션 행이 그사이 /clear 됐으면 다시 읽은 새 대화를 골라진 채 두지 않는다 - [넘기기]는 「받을 대화를 먼저 골라라」", async () => {
  const rv0 = RV(rcvD({}), { hold: null, same_asker: [] });
  const b = handoffDetail(rcvD({}), rv0);
  const g = stubIO(b);
  g.__rvNext = { status: 200, body: rv0 };
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  g.__post = conflict("target_changed", { to: { session: "s-c", cc: "cc-new", label: "맥/cc-new" } });
  g.__rvNext = { status: 200, body: RV(rcvD({}), { hold: null, same_asker: [], candidates: [candD({}), candD({ session: "s-c", cc: "cc-new", label: "맥/cc-new" })] }) };
  one(b.doc, "dialog[open] .wbar button.primary").click();
  await tick();
  assert.match(b.$("detail-notice").textContent, /^받을 대화가 그사이 \/clear 됐다 - 후보를 다시 읽었다/);
  assert.deepEqual(all(recvForm(b), 'input[type="radio"]').map((r) => r.checked), [false, false], "같은 행 · 다른 cc 는 고름을 비운다");
  const gets = rvGets(g).length;
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  assert.equal(b.doc.querySelector("dialog[open]"), null);
  assert.equal(b.$("detail-notice").textContent, "받을 대화를 먼저 골라라.");
  assert.equal(rvGets(g).length, gets);
  assert.equal(g.__posts.length, 1);
  // 다시 읽어도 비운 고름을 추천으로 다시 채우지 않는다
  g.__post = { kind: "refused", status: 404, sig: "", key: "k3", body: { error: { code: "not_found", message: "없다" } } };
  pickRadio(recvForm(b), 0);
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  one(b.doc, "dialog[open] .wbar button.primary").click();
  await tick();
  assert.match(b.$("detail-notice").textContent, /^못 넘겼다: /);
  assert.equal(rvGets(g).length, gets + 2, "409 아닌 거절(404)도 후보를 다시 읽는다");
  assert.equal(g.__reloads, 2);
});

test("넘기기 409 target_gone: 받을 대화가 그사이 끝났으면 다시 읽은 목록에 그 후보가 남아 있어도 고름을 비운다", async () => {
  const rv0 = RV(rcvD({}), { hold: null, same_asker: [] });
  const b = handoffDetail(rcvD({}), rv0);
  const g = stubIO(b);
  g.__rvNext = { status: 200, body: rv0 };
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  g.__post = conflict("target_gone", { cards: [{ project: "p", item: "k1", result: "target_gone", why: "target_gone", turn: 7, mark: 9 }] });
  one(b.doc, "dialog[open] .wbar button.primary").click();
  await tick();
  assert.match(b.$("detail-notice").textContent, /^받을 대화가 그사이 끝났다/);
  assert.deepEqual(all(recvForm(b), 'input[type="radio"]').map((r) => r.checked), [false, false]);
});

test("표지만 같은 두 대화: 쥔 대화와 받는 대화의 표지가 같아도 다른 대화면 확인 창이 「선점 회수」를 보이고 그때만 release 를 싣는다, 이름은 cc 전체로 가른다", async () => {
  const twinHold = { holder: "s-t", since: "2026-01-02T11:00:00Z", label: "맥/cc-bbbbb", machine: "m", cc: "cc-bbbbbbbb-2" };
  const to = candD({ session: "s-b", machine: "m", cc: "cc-bbbbbbbb-1", label: "맥/cc-bbbbb", recommended: true });
  for (const [hold, ok, release] of [[twinHold, "선점 회수하고 넘기기", true], [{ ...twinHold, holder: "s-b", cc: "cc-bbbbbbbb-1" }, "넘기기", false]]) {
    // 쌍둥이 대화는 후보로도 보인다 - 목록과 창이 같은 이름(cc 전체)으로 가른다
    const rv = RV(rcvD({}), { hold, same_asker: [], candidates: [to, candD({ session: "s-t", machine: "m", cc: "cc-bbbbbbbb-2", label: "맥/cc-bbbbb" })] });
    const b = handoffDetail(rcvD({}), rv);
    const g = stubIO(b);
    g.__rvNext = { status: 200, body: rv };
    assert.deepEqual(texts(recvForm(b), "label").map((t) => t.trim().split(" · 맥 · ")[0]), ["맥/cc-bbbbb · cc cc-bbbbbbbb-1", "맥/cc-bbbbb · cc cc-bbbbbbbb-2"]);
    one(recvForm(b), ".wbar button.primary").click();
    await tick();
    const dlg = one(b.doc, "dialog[open]");
    assert.equal(texts(dlg, "p")[0], "받는 대화: 맥/cc-bbbbb · cc cc-bbbbbbbb-1 · 1장 · 초인종이 닿는다");
    assert.equal(texts(dlg, ".wbar button")[0], ok);
    assert.equal(texts(dlg, "p").some((t) => t.startsWith("쥐고 있음: 맥/cc-bbbbb · cc cc-bbbbbbbb-2")), release);
    one(dlg, ".wbar button.primary").click();
    assert.equal(!!g.__posts[0][1].cards[0].release, release, "확인 창이 보인 회수만 보낸다");
  }
});

test("넘기기 상한: 같은 대화가 물은 카드가 그 카드 포함 51장이면 「모두」는 앞 50장을 보내고 남은 1장을 적는다, 다시 읽어 늘어난 카드도 「모두」에 든다", async () => {
  const many = Array.from({ length: 50 }, (_, i) => ({ project: "p", item: "s" + i, title: "같은 " + i, turn: 3, mark: 4, hold: null }));
  const b = handoffDetail(rcvD({}), RV(rcvD({}), { hold: null, same_asker: many.slice(0, 2) }));
  const g = stubIO(b);
  const every = one(recvForm(b), 'input[type="checkbox"]');
  assert.equal(every.parentNode.textContent.trim(), "이 대화가 물은 카드 3장 모두 넘기기");
  every.checked = true;
  every.dispatchEvent(new Ev("change", { bubbles: true }));
  g.__rvNext = { status: 200, body: RV(rcvD({}), { hold: null, same_asker: many, truncated: true }) };
  one(recvForm(b), ".wbar button.primary").click();
  await tick();
  assert.equal(one(recvForm(b), 'input[type="checkbox"]').parentNode.textContent.trim(), "이 대화가 물은 카드 50장 모두 넘기기(보이는 것만)");
  assert.ok(texts(recvForm(b), ".sub").includes("한 번에 넘기는 상한에 닿았다 - 남은 1장은 넘긴 뒤 다시 넘긴다"));
  const dlg = one(b.doc, "dialog[open]");
  assert.equal(texts(dlg, "p")[0], "받는 대화: 맥/cc-c · 50장 · 초인종이 닿는다");
  one(dlg, ".wbar button.primary").click();
  const sent = g.__posts[0][1].cards.map((c) => c.item);
  assert.equal(sent.length, 50, "요청은 상한 안이다");
  assert.equal(sent[0], "k1", "그 카드가 맨 앞");
  assert.equal(sent[49], "s48");
});

test("머리 대기열의 못 넘긴 카드 · 상한: 409 target_unfit 카드는 그 대상 줄에 「못 넘김」을 달고 다음 요청에서 뺀다, 51장이면 앞 50장만 고른다", async () => {
  const b = boot(LANG);
  b.S.project = "p";
  Object.assign(b.S, { mine: false, page: "kanban", boardPage: "kanban" });
  const qs = Array.from({ length: 51 }, (_, i) => card({ id: "q" + String(i).padStart(2, "0"), title: "대기 " + i, column: "waiting", receiver: rcvD({ turn: 7, mark: 9 }) }));
  b.S.board = boardV(KCARDS.concat(qs), { receiver_waits: { cards: 51, count: 102, oldest: "2026-01-02T09:00:00Z", clipped: false } });
  const g = stubIO(b);
  b.D("renderBoard")();
  one(b.$("queue"), "button").click();
  const rv = RV(rcvD({}), { item: "q00", hold: null, same_asker: [] });
  Object.assign(b.S.queue, { loading: false, rv, pick: b.P.handoffPick(rv) });
  b.D("renderBoard")();
  let panel = one(b.$("queue"), ".qpanel");
  assert.equal(all(panel, '.cards-pick input[type="checkbox"]').length, 50);
  assert.ok(texts(panel, ".sub").includes("한 번에 넘기는 상한에 닿았다 - 남은 1장은 넘긴 뒤 다시 넘긴다"));
  g.__rvNext = { status: 200, body: rv };
  one(panel, ".wbar button.primary").click();
  await tick();
  g.__post = conflict("target_unfit", { cards: [{ project: "p", item: "q00", result: "ok", turn: 7, mark: 9 },
    { project: "p", item: "q01", result: "target_unfit", why: "not_recipient", turn: 7, mark: 9 }] });
  one(b.doc, "dialog[open] .wbar button.primary").click();
  await tick();
  assert.equal(g.__posts[0][1].cards.length, 50);
  assert.match(b.$("notice").textContent, /그 대화로는 못 넘기는 카드가 있다/);
  panel = one(b.$("queue"), ".qpanel");
  assert.deepEqual(texts(panel, ".bad-text"), ["못 넘김: 대기 1 · 대상 맥/cc-c - 그 세션의 계정은 이 카드의 알림을 받지 않는다 (그 대화를 고르면 이 카드는 빼고 보낸다)"]);
  one(panel, ".wbar button.primary").click();
  await tick();
  g.__post = null;
  one(b.doc, "dialog[open] .wbar button.primary").click();
  const again = g.__posts[1][1].cards.map((c) => c.item);
  assert.equal(again.length, 49);
  assert.ok(!again.includes("q01"), "그 대상으로 못 넘긴 카드는 뺀다");
});

test("머리 답 대기열: 「받을 세션 없음 n장 · 가장 오래 t」 줄(보낸 알림 다음), 누르면 대기열 카드마다 고르는 칸이 펴지고 다시 누르면 접는다, 없으면 숨는다", () => {
  const b = boot(LANG);
  b.S.project = "p";
  Object.assign(b.S, { mine: false, page: "kanban", boardPage: "kanban" });
  const q = card({ id: "q1", title: "대기 카드", column: "waiting", receiver: rcvD({}) });
  b.S.board = boardV(KCARDS.concat([q]), { receiver_waits: { cards: 1, count: 2, oldest: "2026-01-02T09:00:00Z", clipped: false } });
  b.D("renderBoard")();
  const box = b.$("queue");
  assert.equal(box.hidden, false);
  assert.deepEqual(texts(box, "button"), ["받을 세션 없음 1장 · 가장 오래 3시간 전"]);
  assert.equal(box.previousSibling, b.$("sent"), "보낸 알림 줄 다음");
  assert.ok(texts(one(b.$("board"), '.card[data-id="q1"]'), ".chip").indexOf("받을 세션 없음") >= 0, "카드 칩");
  one(box, "button").click();
  assert.equal(b.S.queue.item, "q1");
  assert.equal(one(b.$("queue"), ".qpanel").textContent, "넘길 후보를 읽는 중이다.");
  Object.assign(b.S.queue, { loading: false, rv: RV(rcvD({}), { item: "q1", hold: null, same_asker: [] }), pick: "s-c" });
  b.D("renderBoard")();
  const panel = one(b.$("queue"), ".qpanel");
  assert.deepEqual(texts(panel, ".cards-pick label").map((t) => t.trim()), ["대기 카드 · 답 대기 2건 · 가장 오래 2시간 전"]);
  assert.ok(one(panel, '.cards-pick input[type="checkbox"]').checked, "대기열 카드는 처음에 모두 고른다");
  one(b.$("queue"), "button").click();
  assert.equal(b.S.queue, null);
  assert.equal(b.$("queue").querySelector(".qpanel"), null);
  b.S.board = boardV(KCARDS, { receiver_waits: { cards: 0, count: 0, oldest: null, clipped: false } });
  b.D("renderBoard")();
  assert.equal(b.$("queue").hidden, true);
  // 앞 카드에 대기가 없고 뒤를 안 셌으면 누를 것 없는 한 줄이다(실제 0장의 침묵과 가른다)
  b.S.board = boardV(KCARDS, { receiver_waits: { cards: 0, count: 0, oldest: null, clipped: true } });
  b.D("renderBoard")();
  assert.equal(b.$("queue").hidden, false);
  assert.equal(b.$("queue").querySelector("button"), null);
  assert.equal(b.$("queue").textContent, "받을 세션 없음 카드: 앞 카드에 없음 · 뒤 카드는 안 셌다");
});

test("영어 화면: 받는 대화 칸 · 넘기기 칸 · 확인 창 · 머리 대기열에 한글이 남지 않는다", async () => {
  const asked = rcvD({ state: "quiet", session: "s-a", label: "mac/cc-a", last_seen: "2026-01-02T11:00:00Z", alive_until: "2026-01-02T11:15:00Z", cleared: "x", handed: "board" });
  const many = Array.from({ length: 50 }, (_, i) => ({ project: "p", item: "k" + (i + 2), title: "t" + i, turn: 3, mark: 4, hold: null }));
  const rv = RV(asked, { truncated: true, hold: { holder: "s-x", since: "2026-01-02T11:00:00Z", label: "mac/cc-x" }, same_asker: many,
    candidates: [candD({ label: "mac/cc-b", machine_name: "mac", reachable: false, claims: [{ project: "p", item: "z" }], cleared_of_current: true })] });
  const b = english(() => handoffDetail(asked, rv));
  const g = stubIO(b);
  b.S.handoff.unfit = b.P.handoffUnfit({ cards: [{ project: "p", item: "k2", result: "target_unfit", why: "not_recipient" }] }, rv.candidates[0], null);
  b.D("renderDetail")(b.S.detail);
  const bad = leftHangul(b.$("detail"), [b.S.detail, rv]).map((t) => "detail: " + t);
  const form = one(b.$("detail"), '[data-write="receiver"] .handoff');
  assert.ok(texts(form, ".bad-text").length && texts(form, ".sub").some((t) => /limit/.test(t)), "못 넘김 · 상한 줄도 잰다");
  all(form, 'input[type="radio"]')[0].checked = true;
  all(form, 'input[type="radio"]')[0].dispatchEvent(new Ev("change", { bubbles: true }));
  g.__rvNext = { status: 200, body: rv };
  one(form, ".wbar button.primary").click();
  await tick();
  const dlg = one(b.doc, "dialog[open]");
  leftHangul(dlg, [rv]).forEach((t) => bad.push("dialog: " + t));
  const k = english(() => {
    const x = boot(LANG);
    x.S.project = "p";
    Object.assign(x.S, { mine: false, page: "kanban", boardPage: "kanban" });
    x.S.board = boardV([card({ id: "q1", title: "queued", column: "waiting", receiver: rcvD({}) })],
      { receiver_waits: { cards: 1, count: 2, oldest: "2026-01-02T09:00:00Z", clipped: true } });
    x.D("renderBoard")();
    one(x.$("queue"), "button").click();
    return x;
  });
  leftHangul(k.$("queue"), [k.S.board]).forEach((t) => bad.push("queue: " + t));
  leftHangul(k.$("board"), [k.S.board]).forEach((t) => bad.push("board: " + t));
  k.S.board = boardV([], { receiver_waits: { cards: 0, count: 0, oldest: null, clipped: true } });
  english(() => k.D("renderBoard")());
  assert.notEqual(k.$("queue").textContent, "");
  leftHangul(k.$("queue"), [k.S.board]).forEach((t) => bad.push("queue clipped: " + t));
  assert.deepEqual(bad, []);
});

test("폰 서랍: 아래 띠가 추천 보기를 올리고, 보기 이름 단추가 띠 보기를 바꾸며(aria-pressed), 띠 단추가 확정 줄이 된다", () => {
  const b = detail({ narrow: true });
  const bar = b.$("pick-bar");
  assert.equal(bar.hidden, false);
  assert.equal(one(bar, ".sel").textContent, "추천이 골라져 있다");
  assert.equal(one(bar, "button.primary").textContent, "「가 안」 로 고르기");
  const names = opts(b).slice(0, 2).map((o) => one(o, "button.oname"));
  assert.deepEqual(names.map((n) => n.getAttribute("aria-pressed")), ["true", "false"]);
  assert.equal(opts(b)[2].querySelector("button.oname"), null, "짝 없는 보기는 누를 이름이 없다");
  names[1].click();
  assert.equal(one(b.$("pick-bar"), ".sel").textContent, "고른 보기");
  assert.equal(one(b.$("pick-bar"), "button.primary").textContent, "「나 안」 로 고르기");
  assert.deepEqual(opts(b).slice(0, 2).map((o) => one(o, "button.oname").getAttribute("aria-pressed")), ["false", "true"]);
  one(b.$("pick-bar"), "button.primary").click();
  assert.equal(b.S.confirm.choice, "나");
  assert.equal(one(b.$("pick-bar"), ".confirm strong").textContent, "「나」 로 확정한다");
  const wide = detail();
  assert.equal(opts(wide)[0].querySelector("button.oname"), null, "넓은 화면의 보기 카드는 띠를 안 바꾼다(띠는 CSS 가 숨긴다)");
});

// ---- 화면 바꾸기 · 거르기 줄 ----
test("화면 바꾸기: 운영 화면이면 요약에 그 이름 · on, 화면 자리 셋의 숨김, 대시보드는 「내 차례」 탭을 숨긴다", () => {
  const b = boot();
  const go = (p) => one(b.doc.body, 'button[data-page="' + p + '"]').click();
  go("progress");
  assert.equal(b.S.page, "progress");
  assert.equal(b.$("progress").hidden, false);
  assert.equal(b.$("decisions").hidden, true);
  assert.equal(b.$("ops-name").textContent, " · 진행");
  assert.ok(one(b.$("ops-menu"), "summary").classList.contains("on"));
  assert.equal(one(b.doc.body, 'button[data-page="progress"]').getAttribute("aria-pressed"), "true");
  assert.equal(b.doc.body.getAttribute("data-page"), "progress");
  go("dashboard");
  assert.equal(b.$("mine").hidden, true);
  assert.equal(b.$("progress").hidden, true);
  assert.equal(b.$("ops-name").textContent, "");
  assert.ok(!one(b.$("ops-menu"), "summary").classList.contains("on"));
  go("kanban");
  assert.equal(b.$("mine").hidden, false);
});

test("주소 거르기 줄: 칩 · 끄기 · 거르기 지우기, 대시보드에서는 turn 칩을 숨긴다, 거절이면 칸반 대신 거절 글", () => {
  const b = boot();
  Object.assign(b.S, { extra: [["author", "al"], ["turn", "mine"]] });
  b.D("renderFilterBar")();
  const bar = b.$("filterbar");
  assert.equal(bar.hidden, false);
  assert.deepEqual(texts(bar, ".chip"), ["author=al", "turn=mine"]);
  assert.deepEqual(texts(bar, "button"), ["끄기", "끄기", "거르기 지우기"]);
  assert.equal(b.$("filter-n").textContent, " 2");
  all(bar, "button")[0].click();
  assert.deepEqual(JSON.parse(JSON.stringify(b.S.extra)), [["turn", "mine"]]);
  b.S.page = "dashboard";
  b.D("renderFilterBar")();
  assert.equal(b.$("filterbar").hidden, true, "대시보드의 turn 칩은 질의에서 빠져 숨긴다");
  b.S.page = "kanban";
  b.S.refused = "모르는 키";
  b.D("renderFilterBar")();
  assert.equal(b.$("board").hidden, true);
  assert.equal(one(b.$("filterbar"), ".bad-text").textContent, "거르기를 못 풀었다: 모르는 키 - 카드를 그리지 않았다.");
  b.$("filterbar").lastChild.click();
  assert.equal(b.S.extra.length, 0);
});

// ---- 영어 화면 ----
// strings 는 응답 x 의 글 잎 전부다(사람 · 서버가 쓴 글 - 영어 화면에도 그대로 나온다). 마크다운 글은 강조 표지로 갈린 조각도 넣는다.
function strings(x, out) {
  if (typeof x === "string") out.push(x, ...x.split(/[*`]+/));
  else if (x && typeof x === "object") Object.values(x).forEach((y) => strings(y, out));
  return out;
}
// leftHangul 은 box 가 그린 글(글 마디 · title · aria-label · placeholder)에서 응답의 글을 지운 뒤 한글이 남은 조각이다 - 그리는 쪽 리터럴이
// 언어 표를 안 거쳤다는 뜻이다.
function leftHangul(box, data) {
  const ds = strings(data, []).filter((s) => s.length).sort((a, b) => b.length - a.length);
  const strip = (t) => ds.reduce((acc, d) => acc.split(d).join(""), t);
  const out = [];
  const walk = (n) => {
    if (n.nodeType === 3) { if (HANGUL.test(strip(n.data))) out.push(n.data); return; }
    for (const a of ["title", "aria-label", "placeholder"]) {
      const v = n.getAttribute(a);
      if (v && HANGUL.test(strip(v))) out.push(a + "=" + v);
    }
    n.childNodes.forEach(walk);
  };
  walk(box);
  return out;
}
const english = (f) => { LANG = "en"; try { return f(); } finally { LANG = "ko"; } };

test("영어 화면: 그린 화면마다 응답의 글을 빼면 한글이 남지 않는다(칸반 · 내 차례 · 표 · 타임라인 · 진행 · 갈래 · 대시보드 · 서랍)", () => {
  const cases = [
    ["칸반", () => kanban(), (b) => b.$("board")],
    ["내 차례", () => kanban({ mine: true }), (b) => b.$("board")],
    ["표", () => table({ tgroup: ["column"] }), (b) => b.$("table")],
    ["타임라인", () => timeline(), (b) => b.$("timeline")],
    ["진행", () => progress(progV({ asks: null })), (b) => b.$("progress")],
    ["갈래", () => subs(subsV({ history_open: "x" })), (b) => b.$("subs")],
    ["대시보드", () => dash(dashV({ machines: { list: [{ machine: "m9", state: "stale" }], stale: 1, unknown: 0, fresh: 0, threshold_s: 120 } })), (b) => b.$("dashboard")],
    ["서랍", () => detail({ narrow: true }), (b) => b.$("detail")],
  ];
  const bad = [];
  for (const [name, make, boxOf] of cases) {
    const b = english(make);
    assert.ok(boxOf(b).childNodes.length, name + " 이 그려지지 않았다");
    const data = [b.S.board, b.S.progress, b.S.judgments, b.S.subs, b.S.detail];
    leftHangul(boxOf(b), data).forEach((t) => bad.push(name + ": " + t));
  }
  assert.deepEqual(bad, []);
});

test("채팅 답: 후보 줄의 [이대로 확정]이 고르기 관문에 후보 토큰을 싣고, 원문은 텍스트 노드, 후보 · 엇갈림이 없으면 단추 0", async () => {
  const b = detail();
  assert.equal(b.$("detail-act").textContent.indexOf("채팅 답"), -1, "답 사실이 없으면 절이 없다");
  assert.equal(b.$("detail").querySelectorAll('[data-write="candidate"]').length, 0);
  assert.equal(b.$("detail").querySelectorAll('[data-write="correct"]').length, 0);
  const g = stubIO(b);
  const v = detailV();
  v.answers = { candidate: { token: "c0123abcd", choice: "나", quote: "<img src=x onerror=alert(1)>\u0007나로 해", at: NOW }, conflict: null };
  b.S.detail = v;
  b.D("renderDetail")(v);
  const box = one(b.$("detail-act"), '[data-write="candidate"]').parentNode;
  assert.equal(box.firstChild.textContent, "채팅 후보: 「나」 · 원문 「<img src=x onerror=alert(1)> 나로 해」 · 0초 전");
  assert.equal(b.$("detail").querySelectorAll("img").length, 0, "원문은 글이다 - 요소가 되지 않는다");
  const ok = one(box, '[data-write="candidate"] button.wbtn');
  assert.equal(ok.textContent, "이대로 확정");
  ok.click();
  assert.equal(g.__posts.length, 1);
  const [path, body] = g.__posts[0];
  assert.equal(path, "ui/act");
  assert.equal(body.action, "choose");
  assert.equal(body.choice, "나");
  assert.equal(body.candidate, "c0123abcd");
  assert.equal(body.expected_turn, "t1");
  assert.equal(body.expected_human_state, "todo");
});

test("채팅 답: 엇갈림 줄의 [정정]은 correct 로 늦은 답을 싣고, 전달 미확인 줄은 단추가 없다", () => {
  const b = detail();
  const g = stubIO(b);
  const v = detailV();
  v.view = { ...v.view, human_state: "", acted: true, chosen: "가" };
  v.answers = { candidate: null, conflict: { kept: "가", kept_via: "board", late: "나", late_via: "chat", quote: "아니 나", at: NOW } };
  v.card = { ...v.card, delivery_unconfirmed: { id: "d1", emit_count: 3, last_emit_at: NOW } };
  b.S.detail = v;
  b.D("renderDetail")(v);
  assert.equal(b.$("detail").querySelectorAll('[data-write="candidate"] button').length, 0);
  const fix = one(b.$("detail-act"), '[data-write="correct"] button.wbtn');
  assert.equal(fix.textContent, "「나」 로 정정");
  assert.ok(texts(b.$("detail-act"), ".bad-text").some((t) => t.indexOf("전달 미확인: 보드 답을 받을 대화에 3번") === 0));
  fix.click();
  const [path, body] = g.__posts[0];
  assert.equal(path, "ui/act");
  assert.equal(body.action, "correct");
  assert.equal(body.choice, "나");
  assert.equal(body.expected_turn, "t1");
  assert.equal(body.expected_human_state, "");
  assert.equal(body.candidate, undefined);
});

test("채팅 답: 채팅 확정으로 닫힌 카드의 엇갈림에도 [정정]이 서고, 여럿 고름 늦은 답은 choices 로 싣는다 - 알림 글은 제어 문자를 걷는다", () => {
  const b = detail();
  const g = stubIO(b);
  const v = detailV();
  v.card = { ...v.card, state: "done", column: "done", decision: undefined, choices: ["가", "나", "다"] };
  v.view = { ...v.view, column: "done", human_state: "", acted: true, chosen: "가" };
  v.answers = { candidate: null, conflict: { kept: "가", kept_via: "chat", late: "나, 다", late_via: "chat", quote: "아니 나랑 다", at: NOW } };
  b.S.detail = v;
  b.D("renderDetail")(v);
  const fix = one(b.$("detail-act"), '[data-write="correct"] button.wbtn');
  assert.equal(fix.textContent, "「나, 다」 로 정정");
  fix.click();
  const [path, body] = g.__posts[0];
  assert.equal(path, "ui/act");
  assert.equal(body.action, "correct");
  assert.equal(JSON.stringify(body.choices), JSON.stringify(["나", "다"]));
  assert.equal(body.choice, undefined);
  b.D("say")("「나\u0007\u200b다」 로 정정했다.", false);
  assert.equal(b.$("detail-notice").textContent, "「나 다」 로 정정했다.");
});

test("세션 줄의 대화 표지: 질문 대기 · 미연결 · 소유자 지시 · 사람 손이 글로 붙고 원문 제어 문자는 걷힌다", () => {
  const b = boot(LANG);
  const f = { found: true, state: "active", session_id: "s1", machine_name: "m1", signals: {},
    conversation: { ask_mark: { shape: "yesno", head: "배포<b>할까</b>?\n", at: NOW }, unlinked: { count: 2, more: false, head: "", at: NOW },
      heads: [{ head: "B 로\u0000 가", at: NOW }], human: { verdict: "yes", via: "wrapper", at: NOW } } };
  const out = b.D("sessLine")(f, NOW);
  const ts = Array.from(out).slice(1).map((e) => String(e.textContent));
  assert.deepEqual(ts.slice(-4).map((t) => t.replace(/ · [^:·]*전/, "")), [
    "질문 대기(예/아니오): 「배포<b>할까</b>?」", "연결할 카드 미확인 2건", "최근 소유자 지시: 「B 로 가」", "사람 손 판정: 예 · via wrapper"]);
  out.forEach((e) => assert.equal(e.querySelectorAll("b").length, 0));
});

test("칸반 카드의 전달 미확인 칩", () => {
  const b = boot(LANG);
  const e = b.D("cardEl")(card({ id: "k9", title: "답한 카드", column: "owner", owner_state: "todo", delivery_unconfirmed: { id: "d", emit_count: 5 } }),
    { now: NOW, unk: false, viewer: null, sent: null });
  assert.ok(texts(e, ".chip").indexOf("전달 미확인 · 5회") >= 0);
});

(async () => {
  for (const [name, f] of tests) {
    try {
      await f();
    } catch (e) {
      console.error("FAIL " + name + "\n" + (e && e.stack || e));
      process.exit(1);
    }
  }
  console.log("OK " + tests.length);
})();
