"use strict";
// 보드 페이지(assets/board/index.html)의 순수 덩이(fd:pure:start ~ fd:pure:end) 시험이다. Go 시험(board_test.go 의 TestBoardPureJS)이
// 그 덩이를 떼어 파일로 쓰고 이 파일에 넘긴다: node board_pure_test.js <덩이 파일>. 끝에 「OK <수>」 한 줄을 찍는다.
const fs = require("node:fs");
const vm = require("node:vm");
const assert = require("node:assert/strict");

const ctx = vm.createContext({ URL });
vm.runInContext(fs.readFileSync(process.argv[2], "utf8"), ctx);
const P = ctx.FDPure;
const J = (x) => JSON.parse(JSON.stringify(x)); // 다른 realm 의 배열 · 객체를 이 realm 의 값으로

const tests = [];
const test = (name, f) => tests.push([name, f]);
const flush = () => new Promise((r) => setImmediate(r));

// ---- 마크다운 ----
test("safeHref 는 절대 http · https 만 건다", () => {
  assert.equal(P.safeHref("https://a.example/b?c=1"), "https://a.example/b?c=1");
  assert.equal(P.safeHref("http://a.example/"), "http://a.example/");
  for (const bad of ["javascript:alert(1)", "JAVASCRIPT:alert(1)", "data:text/html,x", "/rel", "rel", "//a.example/x", "vbscript:x"]) {
    assert.equal(P.safeHref(bad), "", bad);
  }
});

test("mdInline 은 코드 · 굵게 · 기울임 · 링크 · 맨 주소를 마디로 가른다", () => {
  assert.deepEqual(J(P.mdInline("a `<b>` c")), [{ t: "text", v: "a " }, { t: "code", v: "<b>" }, { t: "text", v: " c" }]);
  assert.deepEqual(J(P.mdInline("**굵게** 와 *기울임*")),
    [{ t: "b", kids: [{ t: "text", v: "굵게" }] }, { t: "text", v: " 와 " }, { t: "i", kids: [{ t: "text", v: "기울임" }] }]);
  assert.deepEqual(J(P.mdInline("[문서](https://a.example/d)")),
    [{ t: "a", href: "https://a.example/d", kids: [{ t: "text", v: "문서" }] }]);
  // 걸면 안 되는 주소는 글로만 남는다.
  assert.deepEqual(J(P.mdInline("[눌러](javascript:alert(1))")), [{ t: "text", v: "눌러 (javascript:alert(1)" }, { t: "text", v: ")" }]);
  assert.deepEqual(J(P.mdInline("보라 https://a.example/x.")),
    [{ t: "text", v: "보라 " }, { t: "a", href: "https://a.example/x", kids: [{ t: "text", v: "https://a.example/x" }] }, { t: "text", v: "." }]);
});

test("mdTree 는 블록을 가르고 코드 덩이는 글 그대로 둔다", () => {
  const tree = J(P.mdTree("# 제목\n\n첫 줄\n둘째 줄\n\n- 가\n- 나\n\n1. 하나\n2. 둘\n\n```\n<script>x</script>\n```\n\n> 인용\n\n---\n\n| a | b |\n|---|---|\n| 1 | 2 |"));
  assert.deepEqual(tree.map((b) => b.t), ["h", "p", "ul", "ol", "pre", "quote", "hr", "table"]);
  assert.deepEqual(tree[0], { t: "h", n: 1, kids: [{ t: "text", v: "제목" }] });
  assert.deepEqual(tree[1].kids, [{ t: "text", v: "첫 줄" }, { t: "br" }, { t: "text", v: "둘째 줄" }]);
  assert.equal(tree[2].items.length, 2);
  assert.equal(tree[3].items.length, 2);
  assert.equal(tree[4].v, "<script>x</script>");
  assert.deepEqual(tree[5].kids.map((b) => b.t), ["p"]);
  assert.deepEqual(tree[7].head.length, 2);
  assert.deepEqual(tree[7].rows, [[[{ t: "text", v: "1" }], [{ t: "text", v: "2" }]]]);
  assert.deepEqual(J(P.mdTree("")), []);
  assert.deepEqual(J(P.mdTree(null)), []);
});

// ---- 사람 축 · 거르기 ----
test("personLabel 은 이름 · 로그인 · id 순이고 꺼진 계정을 말한다", () => {
  assert.equal(P.personLabel({ id: "a", login: "al", name: "앨리스" }), "앨리스");
  assert.equal(P.personLabel({ id: "a", login: "al", name: "" }), "al");
  assert.equal(P.personLabel({ id: "a", login: "", name: "" }), "a");
  assert.equal(P.personLabel({ id: "a", login: "al", name: "앨리스", disabled: true }), "앨리스 (꺼진 계정)");
  assert.equal(P.personLabel(null), "");
});

test("ago 는 서버 시각 기준이다", () => {
  const now = "2026-01-02T00:00:00Z";
  assert.equal(P.ago("2026-01-01T23:59:30Z", now), "30초 전");
  assert.equal(P.ago("2026-01-01T23:50:00Z", now), "10분 전");
  assert.equal(P.ago("2026-01-01T21:00:00Z", now), "3시간 전");
  assert.equal(P.ago("2025-12-30T00:00:00Z", now), "3일 전");
  assert.equal(P.ago("2026-01-03T00:00:00Z", now), "0초 전");
});

const cards = [
  { id: "w1", title: "대기 하나", summary: "s", column: "waiting", owner_state: "", my_turn: "", labels: ["ui"], status_labels: [], owner: [], commits: [] },
  { id: "h1", title: "내 할 일", summary: "", column: "owner", owner_state: "todo", my_turn: "todo", labels: [], status_labels: ["status:human"], owner: ["화면 봐 줘"], commits: [] },
  { id: "h2", title: "남의 할 일", summary: "", column: "owner", owner_state: "todo", my_turn: "", labels: [], status_labels: ["status:human"], owner: [], commits: [] },
  { id: "h3", title: "돌아온 것", summary: "", column: "owner", owner_state: "back", my_turn: "back", labels: [], status_labels: ["status:human-done"], owner: [], commits: [] },
  { id: "r1", title: "도는 것", summary: "", column: "running", owner_state: "", my_turn: "", labels: ["ui", "api"], status_labels: [], owner: [], commits: [] },
  { id: "d1", title: "끝난 것", summary: "", column: "done", owner_state: "", my_turn: "", labels: [], status_labels: [], owner: [], commits: [{ sha: "abc1234" }] },
];
const ids = (g) => J(Object.fromEntries(Object.entries(g).map(([k, v]) => [k, v.map((c) => c.id)])));

test("groupCards 전체 보기는 열 · 사람 차례 묶음으로 가른다", () => {
  assert.deepEqual(ids(P.groupCards(cards, false, "", "")),
    { waiting: ["w1"], todo: ["h1", "h2"], back: ["h3"], running: ["r1"], done: ["d1"] });
});

test("groupCards 내 차례는 서버가 정한 my_turn 만 남긴다", () => {
  assert.deepEqual(ids(P.groupCards(cards, true, "", "")), { waiting: [], todo: ["h1"], back: ["h3"], running: [], done: [] });
});

test("검색은 제목 · id · 요약 · 커밋 · 꼬리표 · 할 일을 본다, 꼬리표 거르기는 칩만 본다", () => {
  const hit = (q, label) => cards.filter((c) => P.matchCard(c, q, label)).map((c) => c.id);
  assert.deepEqual(hit("ABC12", ""), ["d1"]);
  assert.deepEqual(hit("화면 봐", ""), ["h1"]);
  assert.deepEqual(hit("status:human-done", ""), ["h3"]);
  assert.deepEqual(hit("W1", ""), ["w1"]);
  assert.deepEqual(hit("", "ui"), ["w1", "r1"]);
  assert.deepEqual(hit("도는", "api"), ["r1"]);
  assert.deepEqual(J(P.labelsOf(cards)), ["api", "ui"]);
});

// ---- 갱신(SSE · 폴링 · 물러남) ----
function harness(opts) {
  opts = opts || {};
  let seq = 0;
  const timers = new Map();
  const loads = [];
  const states = [];
  const sources = [];
  let hidden = false;
  class FakeES {
    constructor(path) { this.path = path; this.closed = false; sources.push(this); }
    close() { this.closed = true; }
  }
  const env = {
    setTimeout: (f, ms) => { const id = ++seq; timers.set(id, { f, ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    EventSource: opts.noSSE ? null : FakeES,
    ssePath: (p) => "events?project=" + encodeURIComponent(p),
    load: () => new Promise((resolve) => loads.push(resolve)),
    hidden: () => hidden,
    onState: (s) => states.push(J(s)),
  };
  const h = {
    r: P.makeRefresher(env), timers, loads, states, sources,
    pending: () => [...timers.values()].map((t) => t.ms).sort((a, b) => a - b),
    fire: (ms) => {
      const hit = [...timers.entries()].find(([, t]) => t.ms === ms);
      assert.ok(hit, ms + " ms 타이머가 없다 - 있는 것: " + h.pending());
      timers.delete(hit[0]);
      hit[1].f();
    },
    answer: async (status) => { loads.shift()({ status }); await flush(); },
    hide: (v) => { hidden = v; },
    last: () => states[states.length - 1],
  };
  return h;
}

test("시작하면 곧바로 읽고 그 프로젝트의 SSE 에 붙는다", async () => {
  const h = harness();
  h.r.start("a/b");
  await flush();
  assert.equal(h.loads.length, 1);
  assert.equal(h.sources.length, 1);
  assert.equal(h.sources[0].path, "events?project=a%2Fb");
  await h.answer(200);
  assert.deepEqual(h.pending(), [30000]); // 아직 안 열렸다 - 30 초 폴링
});

test("SSE 가 열리면 안전 폴링 60 초, 오류면 30 초", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(200);
  h.sources[0].onopen();
  assert.deepEqual(h.pending(), [60000]);
  assert.equal(h.last().sse, "open");
  h.sources[0].onerror();
  assert.deepEqual(h.pending(), [30000]);
  assert.equal(h.last().sse, "closed");
});

test("SSE 사건은 300 ms 묶어 한 번만 다시 읽는다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(200);
  h.sources[0].onopen();
  h.sources[0].onmessage();
  h.sources[0].onmessage();
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [300, 60000]);
  h.fire(300);
  await flush();
  assert.equal(h.loads.length, 1);
  await h.answer(200);
  assert.deepEqual(h.pending(), [60000]);
});

test("읽기 중 온 사건은 끝나자마자 한 번 더 읽는다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  h.sources[0].onmessage();
  h.fire(300);
  await flush();
  assert.equal(h.loads.length, 1); // 앞의 읽기가 아직 안 끝났다
  await h.answer(200);
  assert.equal(h.loads.length, 1); // 끝나자마자 다시 읽는다
  await h.answer(200);
  assert.deepEqual(h.pending(), [30000]);
});

test("읽기 실패는 30 → 60 → 120 → 240 → 300 초로 물러나고 성공하면 되돌린다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  const seen = [];
  for (let i = 0; i < 6; i++) {
    await h.answer(i % 2 ? 0 : 500); // 서버 오류도, 닿지 못함(0)도 실패다
    seen.push(h.pending()[0]);
    h.fire(h.pending()[0]);
    await flush();
  }
  assert.deepEqual(seen, [30000, 60000, 120000, 240000, 300000, 300000]);
  assert.equal(h.last().fails, 6);
  await h.answer(200);
  assert.deepEqual(h.pending(), [30000]);
  assert.equal(h.last().fails, 0);
});

test("401 이면 멈추고 SSE 를 닫고 로그인을 알린다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(401);
  assert.deepEqual(h.pending(), []);
  assert.equal(h.sources[0].closed, true);
  assert.equal(h.last().login, true);
  h.r.reload();
  await flush();
  assert.equal(h.loads.length, 0); // 멈춘 뒤에는 읽지 않는다
});

test("숨은 탭은 폴링 · 사건 읽기를 건너뛰고 보이면 곧바로 읽는다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(200);
  h.hide(true);
  h.fire(30000);
  await flush();
  assert.equal(h.loads.length, 0);
  assert.deepEqual(h.pending(), [30000]);
  h.sources[0].onmessage();
  h.fire(300);
  await flush();
  assert.equal(h.loads.length, 0);
  h.hide(false);
  h.r.visible();
  await flush();
  assert.equal(h.loads.length, 1);
});

test("SSE 가 없는 브라우저는 30 초 폴링만으로 선다", async () => {
  const h = harness({ noSSE: true });
  h.r.start("p");
  await flush();
  await h.answer(200);
  assert.equal(h.sources.length, 0);
  assert.deepEqual(h.pending(), [30000]);
  assert.equal(h.last().sse, "none");
});

test("프로젝트를 바꾸면 앞 SSE 를 닫고 새로 붙는다", async () => {
  const h = harness();
  h.r.start("a");
  await flush();
  await h.answer(200);
  h.r.start("b");
  assert.equal(h.sources[0].closed, true);
  assert.equal(h.sources[1].path, "events?project=b");
  await flush();
  assert.equal(h.loads.length, 1);
});

test("backoff 표", () => {
  assert.deepEqual([0, 1, 2, 3, 4, 5, 9].map(P.backoff), [0, 30000, 60000, 120000, 240000, 300000, 300000]);
});

// ---- 2차: 화면 쓰기의 순수 몫 ----

test("옮길 열: 끝남은 없고 지금 열은 빠진다", () => {
  assert.deepEqual([...P.moveTargets("waiting")], ["owner", "running"]);
  assert.deepEqual([...P.moveTargets("owner")], ["waiting", "running"]);
  assert.deepEqual([...P.moveTargets("done")], ["waiting", "owner", "running"]);
  assert.equal(P.moveTargets("").indexOf("done"), -1);
});

test("고르기 · 했어 단추는 사람 차례(todo)이고 이 차례에 아직 안 남았을 때만", () => {
  assert.equal(P.canAct({ human_state: "todo", acted: false }), true);
  assert.equal(P.canAct({ human_state: "todo", acted: true }), false);
  assert.equal(P.canAct({ human_state: "done", acted: false }), false);
  assert.equal(P.canAct({ human_state: "", acted: false }), false);
  assert.equal(P.canAct(null), false);
  assert.equal(P.canAct(undefined), false);
});

test("멱등 키는 ui- 와 32 hex 이고 바이트를 그대로 옮긴다", () => {
  const k = P.newKey((b) => { for (let i = 0; i < b.length; i++) b[i] = i * 17; });
  assert.match(k, /^ui-[0-9a-f]{32}$/);
  assert.equal(k, "ui-00112233445566778899aabbccddeeff");
  assert.equal(P.newKey((b) => b.fill(0)), "ui-" + "0".repeat(32));
});

test("키 장부: 결과 모름의 키는 같은 요청에 다시 쓰고, 확정되면 버리고, 다른 요청은 새 키다", () => {
  let n = 0;
  const book = P.makeKeyBook(() => "k" + (++n));
  assert.equal(book.take("a"), "k1");
  assert.equal(book.held("a"), true);
  assert.equal(book.take("a"), "k1"); // 결과 모름 뒤 같은 요청 - 같은 키
  assert.equal(book.take("b"), "k2"); // 본문이 다르면 다른 요청
  book.settle("a");
  assert.equal(book.held("a"), false);
  assert.equal(book.take("a"), "k3"); // 확정 뒤 같은 단추는 새 요청
  assert.equal(book.held("constructor"), false);
  assert.equal(book.take("constructor"), "k4"); // 원형의 이름도 그냥 서명이다
});

test("쓰기 응답의 갈래: 성공 · 지금 표지 거절 · 확정 거절 · 결과 모름", () => {
  const err = (code, current) => ({ error: current ? { code, message: "m", current } : { code, message: "m" } });
  assert.equal(P.outcome({ status: 200, body: { view: {} } }), "ok");
  assert.equal(P.outcome({ status: 201, body: { item: {} } }), "ok");
  assert.equal(P.outcome({ status: 409, body: err("rev_mismatch", { rev: 2 }) }), "conflict");
  assert.equal(P.outcome({ status: 409, body: err("idempotency_key_reused") }), "refused"); // current 없는 409 는 그냥 거절
  assert.equal(P.outcome({ status: 403, body: err("account_screen_only") }), "refused");
  assert.equal(P.outcome({ status: 0, body: null }), "unknown"); // 닿지 못함
  assert.equal(P.outcome({ status: 502, body: null }), "unknown"); // 상태는 왔는데 본문을 못 읽음
  assert.equal(P.outcome({ status: 500, body: { nope: 1 } }), "unknown");
  assert.equal(P.outcome(null), "unknown");
});

test("409 의 지금 표지는 개정 번호가 같을 때만 그대로 쓴다", () => {
  assert.equal(P.adoptCurrent({ rev: 3, column: "owner" }, { rev: 3, column: "running", turn: 2 }), true);
  assert.equal(P.adoptCurrent({ rev: 3, column: "owner" }, { rev: 4, column: "owner" }), false);
  assert.equal(P.adoptCurrent(null, { rev: 3 }), false);
  assert.equal(P.adoptCurrent({ rev: 3 }, undefined), false);
});

test("댓글 보내기 키는 ⌘/Ctrl+Enter 이고 한글 조합 중에는 아니다", () => {
  assert.equal(P.isSubmitKey({ key: "Enter", metaKey: true }), true);
  assert.equal(P.isSubmitKey({ key: "Enter", ctrlKey: true }), true);
  assert.equal(P.isSubmitKey({ key: "Enter" }), false);
  assert.equal(P.isSubmitKey({ key: "Enter", metaKey: true, isComposing: true }), false);
  assert.equal(P.isSubmitKey({ key: "a", ctrlKey: true }), false);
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
