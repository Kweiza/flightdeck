"use strict";
// 보드 페이지(assets/board/index.html)의 순수 덩이(fd:pure:start ~ fd:pure:end) 시험이다. Go 시험(board_test.go 의 TestBoardPureJS)이
// 그 덩이와 스크립트 전체를 떼어 파일로 쓰고 이 파일에 넘긴다: node board_pure_test.js <덩이 파일> <스크립트 전체 파일> <보기 질의 표>
// <영어 화면의 덩이 파일>. 스크립트 전체는
// 돌리지 않고 구문만 잰다(문서 없이 못 돈다 - 순수 덩이 밖의 구문 오류가 페이지를 통째로 세우는 것을 막는다). 끝에 「OK <수>」 한 줄을 찍는다.
const fs = require("node:fs");
const vm = require("node:vm");
const assert = require("node:assert/strict");

new vm.Script(fs.readFileSync(process.argv[3], "utf8"), { filename: "board-script.js" }); // 구문 오류면 여기서 던진다

const ctx = vm.createContext({ URL });
vm.runInContext(fs.readFileSync(process.argv[2], "utf8"), ctx);
const P = ctx.FDPure;
// 영어 화면(FD_LANG=en - 언어 표가 리터럴을 옮긴 문서)의 같은 덩이다: 최종 표시값(함수가 돌려준 글)을 잰다.
const enCtx = vm.createContext({ URL });
vm.runInContext(fs.readFileSync(process.argv[5], "utf8"), enCtx);
const E = enCtx.FDPure;
const J = (x) => JSON.parse(JSON.stringify(x)); // 다른 realm 의 배열 · 객체를 이 realm 의 값으로

const tests = [];
const test = (name, f) => tests.push([name, f]);
const flush = () => new Promise((r) => setImmediate(r));

// ---- 작업자 run 표시 ----
test("runChips 는 끝 소식 없는 run 수를 「작업자 N」, 오래된 열린 run 만이면 점선 칩, 요약이 없으면 빈 줄이다", () => {
  assert.deepEqual(J(P.runChips(null)), []);
  assert.deepEqual(J(P.runChips({ item: "a", open: 0, stale: 0, last_end: "2026-01-01T00:00:00Z" })), []);
  assert.deepEqual(J(P.runChips({ item: "a", open: 2, stale: 1 })), [{ t: "작업자 2", cls: "turn" }]);
  assert.deepEqual(J(P.runChips({ item: "a", open: 0, stale: 1 })), [{ t: "작업자 끝 소식 없음", cls: "span" }]);
  assert.deepEqual(J(E.runChips({ item: "a", open: 1, stale: 0 })), [{ t: "Workers 1", cls: "turn" }]);
});

// ---- 마크다운 ----
test("safeHref 는 절대 http · https 만, 사용자 정보 없는 주소만 건다", () => {
  assert.equal(P.safeHref("https://a.example/b?c=1"), "https://a.example/b?c=1");
  assert.equal(P.safeHref("http://a.example/"), "http://a.example/");
  for (const bad of ["javascript:alert(1)", "JAVASCRIPT:alert(1)", "data:text/html,x", "/rel", "rel", "//a.example/x", "vbscript:x", "", null,
    "https://u:p@a.example/", "https://u@a.example/", "https://:p@a.example/", "https://docs.example@b.example/"]) {
    assert.equal(P.safeHref(bad), "", String(bad));
  }
  // 본문의 맨 주소 · 마크다운 링크도 같은 판정이다 - 사용자 정보가 든 주소는 글로만 남는다(누를 링크가 아니다).
  assert.deepEqual(J(P.mdInline("보기 https://u:p@a.example/x")), [{ t: "text", v: "보기 " }, { t: "text", v: "https://u:p@a.example/x" }]);
  assert.deepEqual(J(P.mdInline("[문서](https://u:p@a.example/)")), [{ t: "text", v: "문서 (https://u:p@a.example/)" }]);
});

test("mdInline 은 코드 · 굵게 · 기울임 · 링크 · 맨 주소를 마디로 가른다", () => {
  assert.deepEqual(J(P.mdInline("a `<b>` c")), [{ t: "text", v: "a " }, { t: "code", v: "<b>" }, { t: "text", v: " c" }]);
  assert.deepEqual(J(P.mdInline("**굵게** 와 *기울임*")),
    [{ t: "b", kids: [{ t: "text", v: "굵게" }] }, { t: "text", v: " 와 " }, { t: "i", kids: [{ t: "text", v: "기울임" }] }]);
  assert.deepEqual(J(P.mdInline("[문서](https://a.example/d)")),
    [{ t: "a", href: "https://a.example/d", kids: [{ t: "text", v: "문서" }] }]);
  // 걸면 안 되는 주소는 글로만 남는다.
  assert.deepEqual(J(P.mdInline("[눌러](javascript:alert)")), [{ t: "text", v: "눌러 (javascript:alert)" }]);
  // 주소 칸은 `(` 를 받지 않아(제곱 시간 막기) 괄호 든 주소는 링크로 안 읽고 글 그대로다.
  assert.deepEqual(J(P.mdInline("[눌러](javascript:alert(1))")), [{ t: "text", v: "[눌러](javascript:alert(1))" }]);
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

test("마크다운은 선형 시간이고 예산(줄 · 마디 · 인용 깊이)을 넘으면 평문 한 덩이다", () => {
  const timed = (name, src, ms) => {
    const t0 = Date.now();
    const tree = P.mdTree(src);
    const took = Date.now() - t0;
    assert.ok(took < ms, name + " 가 " + took + "ms 걸렸다");
    return tree;
  };
  // 링크 갈래가 `[` 를 다시 받으면 8만 자에 10초(제곱)였다.
  timed("[ 8만", "[".repeat(80000), 1000);
  timed("[a]( 2만", "[a](".repeat(20000), 1000);
  timed("[a 2만", "[a".repeat(40000) + "](x)", 1000);
  // 줄이 많은 한 문단(줄마다 이어 붙인 사본이면 제곱)과 깊은 인용.
  const para = timed("한 문단 4천 줄", Array.from({ length: 4000 }, (_, i) => "줄 *" + i + "*").join("\n"), 1000);
  assert.equal(para.length, 1);
  const deep = timed("인용 2천 겹", ">".repeat(2000) + " 깊다", 1000);
  assert.deepEqual(J(deep), [{ t: "pre", v: ">".repeat(2000) + " 깊다", plain: true }]);
  // 예산 안의 인용 깊이는 그대로 나무다.
  assert.equal(J(P.mdTree(">".repeat(P.MD_MAX_DEPTH) + " 됨"))[0].t, "quote");
  // 줄 예산 · 마디 예산을 넘으면 평문.
  const many = Array.from({ length: P.MD_MAX_LINES + 1 }, () => "a").join("\n");
  assert.deepEqual(J(P.mdTree(many)), [{ t: "pre", v: many, plain: true }]);
  const nodes = "*a* ".repeat(P.MD_MAX_NODES);
  assert.deepEqual(J(P.mdTree(nodes)), [{ t: "pre", v: nodes, plain: true }]);
  // 1 MiB 짜리 md(첨부 상한)도 멎지 않는다.
  timed("1 MiB", ("# 제목\n\n[링크](https://a.example/x) **굵게** `코드` 그리고 *기울임*\n\n").repeat(16000).slice(0, 1 << 20), 2000);
  // 예산은 그 부름 하나의 것이다 - 넘은 뒤에도 다음 부름은 새 예산이고, mdTree 밖의 mdInline 은 예산이 없다.
  assert.equal(J(P.mdTree("보통 글"))[0].t, "p");
  assert.equal(P.mdInline("*a* ".repeat(P.MD_MAX_NODES)).length > P.MD_MAX_NODES, true);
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
  // 선점돼 진행 중 열에 간 내 담당 사람 차례 카드 - 서버 my_turn 은 열과 무관하게 todo 다(board.MyTurn)
  { id: "r2", title: "선점된 내 할 일", summary: "", column: "running", owner_state: "todo", my_turn: "todo", labels: [], status_labels: ["status:human"], owner: [], commits: [] },
  { id: "d1", title: "끝난 것", summary: "", column: "done", owner_state: "", my_turn: "", labels: [], status_labels: [], owner: [], commits: [{ sha: "abc1234" }] },
];
const ids = (g) => J(Object.fromEntries(Object.entries(g).map(([k, v]) => [k, v.map((c) => c.id)])));

test("groupCards 전체 보기는 열 · 사람 차례 묶음으로 가른다", () => {
  assert.deepEqual(ids(P.groupCards(cards, false)),
    { waiting: ["w1"], todo: ["h1", "h2"], back: ["h3"], running: ["r1", "r2"], done: ["d1"] });
});

test("groupCards 내 차례는 열보다 서버가 정한 my_turn 을 먼저 본다 - 선점된 내 담당 카드도 보인다", () => {
  assert.deepEqual(ids(P.groupCards(cards, true)), { waiting: [], todo: ["h1", "r2"], back: ["h3"], running: [], done: [] });
});

test("거르기는 서버가 한다 - 화면에 거르기 판정 함수가 없다(두 벌 금지)", () => {
  for (const name of ["matchCard", "labelsOf", "matchBranch", "cardText"]) assert.equal(P[name], undefined, name);
});

test("boardQuery 는 머리 칸 · 주소 거르기를 칸반 질의로 옮겨 적는다", () => {
  const base = { project: "p/1", done: 30, mine: false, q: "", label: "", branch: "", assignee: "", extra: [] };
  assert.equal(P.boardQuery(base), "project=p%2F1&done=30");
  assert.equal(P.boardQuery({ ...base, mine: true }), "project=p%2F1&done=30&turn=mine");
  assert.equal(P.boardQuery({ ...base, q: "  화면 & 봐 " }), "project=p%2F1&done=30&q=" + encodeURIComponent("화면 & 봐"));
  assert.equal(P.boardQuery({ ...base, q: "   " }), "project=p%2F1&done=30"); // 공백뿐인 검색은 안 싣는다(서버는 400 이다)
  assert.equal(P.boardQuery({ ...base, mine: true, label: "ui", branch: "subproject:web", assignee: "@me", extra: [["parent", "par"], ["column", "done"]] }),
    "project=p%2F1&done=30&turn=mine&label=ui&branch=subproject%3Aweb&assignee=%40me&parent=par&column=done");
  assert.equal(P.boardQuery({ ...base, extra: null }), "project=p%2F1&done=30"); // 키 표를 아직 안 읽었다
  // 머리 칸 키라도 값이 둘이면 주소 거르기(extra)로 실려 둘 다 간다(같은 키 여러 값은 OR).
  assert.equal(P.boardQuery({ ...base, extra: [["label", "bug"], ["label", "urgent"]] }), "project=p%2F1&done=30&label=bug&label=urgent");
});

const FKEYS = ["project", "branch", "column", "assignee", "author", "worker", "machine", "label", "parent", "from", "to", "q", "turn"];
const st0 = { mine: true, q: "", label: "", branch: "", assignee: "", extra: [] };

test("filterState: 머리 칸 · 주소 거르기 · 내 차례를 주소에서 읽는다 - 내 차례 기본값은 거르기 없는 주소(첫 방문)에만", () => {
  // 첫 방문(거르기 키 없음 - 화면 칸 · 프로젝트만)은 내 차례가 켜진다.
  assert.deepEqual(J(P.filterState([["project", "p"], ["item", "c1"], ["group", "branch"]], FKEYS, "kanban")), st0);
  assert.deepEqual(J(P.filterState([], FKEYS, "kanban")), st0);
  // 명시한 turn=mine · view=all.
  assert.equal(P.filterState([["turn", "mine"], ["label", "x"]], FKEYS, "kanban").mine, true);
  assert.equal(P.filterState([["view", "all"]], FKEYS, "kanban").mine, false);
  // 거르기 키가 있으면(저장된 보기 · 공유한 링크) turn 이 없을 때 전체다 - 첫 방문 기본값을 덮어 씌우지 않는다.
  assert.equal(P.filterState([["project", "p"], ["column", "done"], ["author", "bob"]], FKEYS, "kanban").mine, false);
  assert.equal(P.filterState([["q", "x"]], FKEYS, "kanban").mine, false);
  // 머리 칸 키 값 하나는 머리 칸, 둘 이상은 주소 거르기로 순서 그대로. 빈 값 · 키 표 밖 키는 버린다.
  const pairs = [["project", "p"], ["q", "x"], ["parent", "par"], ["label", "bug"], ["label", "urgent"], ["author", "a1"], ["item", "c1"],
                 ["machine", ""], ["column", "done"], ["column", "owner"], ["assignee", "@me"], ["colour", "red"]];
  assert.deepEqual(J(P.filterState(pairs, FKEYS, "kanban")), { mine: false, q: "x", label: "", branch: "", assignee: "@me",
    extra: [["parent", "par"], ["author", "a1"], ["column", "done"], ["column", "owner"], ["label", "bug"], ["label", "urgent"]] });
  // 칸반 화면 주소가 아니면 주소 거르기를 읽지 않는다(그 화면 몫), 키 표가 없으면 머리 칸 밖 키는 모른다.
  assert.deepEqual(J(P.filterState(pairs, FKEYS, "decisions").extra), []);
  assert.deepEqual(J(P.filterState([["column", "done"]], [], "kanban")), st0);
  // turn 의 꼴 밖 값 · 되풀이는 내 차례가 아니고, 주소 거르기로 서버에 넘겨 거절 글을 본다.
  assert.deepEqual(J(P.filterState([["turn", "all"]], FKEYS, "kanban")), { ...st0, mine: false, extra: [["turn", "all"]] });
  assert.deepEqual(J(P.filterState([["turn", "mine"], ["turn", "mine"]], FKEYS, "kanban").extra), [["turn", "mine"], ["turn", "mine"]]);
});

test("filterParams 는 filterState 의 역이다 - 화면 주소를 다시 열면 같은 거르기(내 차례는 늘 명시)", () => {
  for (const s of [st0, { ...st0, mine: false }, { mine: true, q: " 화면 ", label: "@ops", branch: "share", assignee: "a1", extra: [["column", "done"]] },
                   { mine: false, q: "", label: "", branch: "", assignee: "", extra: [["parent", "@none"], ["label", "a"], ["label", "b"]] }]) { // 주소 거르기의 꼴: 머리 칸 밖 키가 먼저, 되풀이한 머리 칸 키가 뒤
    assert.deepEqual(J(P.filterState(J(P.filterParams(s, "kanban")), FKEYS, "kanban")), J(s));
  }
  assert.deepEqual(J(P.filterParams({ ...st0, mine: false }, "kanban")), [["view", "all"]]);
  assert.deepEqual(J(P.filterParams({ ...st0, extra: [["column", "done"]] }, "progress")), [["turn", "mine"]]); // 다른 화면 주소에는 안 적는다
});

// viewFixture 는 Go 시험(TestBoardPureJS)이 준 서버 거르기 키 표(board.FilterKeys)와 board.Filter.Query() 로 지은 저장된 보기의 query 표다
// (서버가 내는 그 글 그대로).
const viewFixture = process.argv[4] ? JSON.parse(fs.readFileSync(process.argv[4], "utf8")) : { keys: [], views: [] };
const viewQueries = viewFixture.views;

test("저장된 보기 → 화면 주소 → board.json 질의가 같은 거르기다(반복 값 · 내 차례 없는 전체 보기 포함)", () => {
  assert.ok(viewQueries.length >= 6, "Go 가 지은 보기 질의 표가 없다 - 시험이 서버 글에 묶이지 않는다");
  const SKEYS = viewFixture.keys;
  assert.ok(SKEYS.includes("q") && SKEYS.includes("label"), "서버 거르기 키 표가 없다");
  const byKey = (pairs) => {
    const out = {};
    for (const [k, v] of pairs) if (k !== "project" && k !== "done") (out[k] = out[k] || []).push(v);
    return out;
  };
  for (const vq of viewQueries) {
    const st = { ...J(P.filterState(J(P.viewAddress({ query: vq.query })), SKEYS, "kanban")), project: "p", done: 30 };
    const sent = J(P.queryPairs(P.boardQuery(st)));
    assert.deepEqual(byKey(sent), byKey(J(P.queryPairs(vq.query))), vq.name + ": " + vq.query + " → " + P.boardQuery(st));
    // 주소를 다시 적어 열어도(syncURL) 같은 거르기다.
    assert.deepEqual(J(P.filterState(J(P.filterParams(st, "kanban")), SKEYS, "kanban")), J(P.filterState(J(P.viewAddress({ query: vq.query })), SKEYS, "kanban")));
  }
});

test("boardFresh 는 보낸 질의가 지금 질의일 때만 참이다(차례 · 프로젝트 · 거르기 · 끝남 장 수)", () => {
  const s = { project: "p", done: 30, seqB: 3, ...st0 };
  const sent = P.boardSent(s);
  assert.equal(P.boardFresh(sent, s), true);
  for (const change of [{ mine: false }, { q: "x" }, { label: "ui" }, { branch: "share" }, { assignee: "@me" }, { extra: [["column", "done"]] },
                        { done: 60 }, { project: "q" }, { seqB: 4 }]) {
    assert.equal(P.boardFresh(sent, { ...s, ...change }), false, JSON.stringify(change));
  }
  assert.equal(P.boardFresh(sent, { ...s, q: "   " }), true); // 질의에 안 실리는 공백 검색은 같은 질의다
});

test("주소 거르기 칩: 키=값 글, [끄기]는 그 칩만, 머리 칸을 고르면 그 키 칩을 걷고, [거르기 지우기]는 머리 칸 · 칩 모두", () => {
  const extra = [["column", "done"], ["label", "a"], ["label", "b"]];
  assert.deepEqual(J(P.extraChips(extra)), ["column=done", "label=a", "label=b"]);
  assert.deepEqual(J(P.withoutExtra(extra, 1)), [["column", "done"], ["label", "b"]]);
  assert.deepEqual(J(P.dropKey(extra, "label")), [["column", "done"]]);
  assert.deepEqual(J(P.extraChips(null)), []);
  assert.deepEqual(J(P.clearedFilters()), { q: "", label: "", branch: "", assignee: "", extra: [] });
  assert.deepEqual(extra, [["column", "done"], ["label", "a"], ["label", "b"]]); // 새 목록이다(고치지 않는다)
});

test("filterCount 는 거르기 메뉴에 접힌 켜진 거르기 수다 - 꼬리표 · 갈래 · 담당자 칸과 주소 칩만, 찾기 · 내 차례 · 묶기는 안 센다", () => {
  const off = { q: "", label: "", branch: "", assignee: "", extra: [], mine: false, group: "" };
  assert.equal(P.filterCount(off), 0);
  assert.equal(P.filterCount({ ...off, extra: null }), 0);
  assert.equal(P.filterCount({ ...off, label: "ui" }), 1);
  assert.equal(P.filterCount({ ...off, branch: "b1", assignee: "kim" }), 2);
  assert.equal(P.filterCount({ ...off, label: "ui", extra: [["column", "done"], ["label", "a"]] }), 3);
  assert.equal(P.filterCount({ ...off, q: "찾기", mine: true, group: "parent" }), 0);
  assert.equal(P.filterCount(P.clearedFilters()), 0);
});

test("statusLine 은 잘 돌면 빈 글, 읽기 실패 · 실시간 끊김일 때만 한 줄이다", () => {
  for (const sse of ["open", "none", "connecting"]) assert.equal(P.statusLine({ sse, fails: 0, next: 30000 }), "", sse);
  assert.equal(P.statusLine({ sse: "closed", fails: 0, next: 30000 }), "실시간 끊김 - 30초마다 다시 읽는다");
  assert.equal(P.statusLine({ sse: "open", fails: 2, next: 60000 }), "읽기 실패 2번 - 60초 뒤 다시");
  assert.equal(P.statusLine({ sse: "closed", fails: 1, next: 4500 }), "읽기 실패 1번 - 5초 뒤 다시"); // 실패가 끊김보다 앞이다
  // 영어 화면: 틀 리터럴(N) + 단위 표(UNIT)라 수 · 단위가 한 꼴이다
  assert.equal(E.statusLine({ sse: "closed", fails: 0, next: 30000 }), "Live updates lost - polling every 30s");
  assert.equal(E.statusLine({ sse: "open", fails: 2, next: 60000 }), "Read failed 2x - retrying in 60s");
});

test("filterRefused 는 칸반 읽기의 거르기 400 만 고른다", () => {
  for (const code of ["bad_filter", "filter_unknown_key", "filter_needs_account", "bad_query"]) {
    assert.equal(P.filterRefused({ status: 400, body: { error: { code } } }), true, code);
  }
  assert.equal(P.filterRefused({ status: 400, body: { error: { code: "missing_project" } } }), false);
  assert.equal(P.filterRefused({ status: 404, body: { error: { code: "bad_filter" } } }), false);
  assert.equal(P.filterRefused({ status: 400, body: null }), false);
  assert.equal(P.filterRefused({ status: 0, body: null }), false);
});

test("unfiltered 는 서버가 돌려준 거르기에 project 말고 키가 없을 때만 참이다", () => {
  assert.equal(P.unfiltered({ filter: { project: "p" } }), true);
  assert.equal(P.unfiltered({ filter: { project: "p", turn: "mine" } }), false);
  assert.equal(P.unfiltered({ filter: { project: "p", label: ["ui"] } }), false);
  assert.equal(P.unfiltered(null), false);
});

test("assigneeOptions: 나(계정 있을 때만) · 없음 · 계정마다(「전부」는 문서의 첫 줄), 고른 값이 사라져도 남는다", () => {
  const acc = [{ id: "a1", login: "al", name: "앨리스" }];
  assert.deepEqual(J(P.assigneeOptions(acc, true, "")).map((o) => o.value), ["@me", "@none", "a1"]);
  assert.deepEqual(J(P.assigneeOptions(acc, false, "")).map((o) => o.value), ["@none", "a1"]); // 계정 없는 주체의 @me 는 서버가 거절한다
  assert.equal(P.assigneeOptions(acc, true, "")[2].label, "담당자: 앨리스");
  assert.deepEqual(J(P.assigneeOptions(acc, true, "gone")).map((o) => o.value), ["@me", "@none", "a1", "gone"]);
});

test("labelOptions · optionsSig: 꼬리표 보기는 서버 순서, 고른 값이 사라져도 남고, 같은 보기면 서명이 같다(다시 안 짓는다)", () => {
  assert.deepEqual(J(P.labelOptions(["@ops", "ui"], "")), [{ value: "@ops", label: "@ops" }, { value: "ui", label: "ui" }]);
  assert.deepEqual(J(P.labelOptions(["ui"], "gone")).map((o) => o.value), ["ui", "gone"]);
  assert.equal(P.optionsSig(P.labelOptions(["a", "b"], "")), P.optionsSig(P.labelOptions(["a", "b"], "a")));
  assert.notEqual(P.optionsSig(P.labelOptions(["a", "b"], "")), P.optionsSig(P.labelOptions(["a", "c"], "")));
  assert.notEqual(P.optionsSig([{ value: "a", label: "x" }]), P.optionsSig([{ value: "a", label: "y" }])); // 글이 바뀌어도 다시 짓는다
});

// ---- 갱신(SSE · 폴링 · 물러남) ----
function harness(opts) {
  opts = opts || {};
  let seq = 0;
  const timers = new Map();
  const loads = [];
  const states = [];
  const sources = [];
  let hidden = false, quiet = false;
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
    quiet: () => quiet,
    onState: (s) => states.push(J(s)),
  };
  const h = {
    r: P.makeRefresher(env), env, timers, loads, states, sources,
    pending: () => [...timers.values()].map((t) => t.ms).sort((a, b) => a - b),
    fire: (ms) => {
      const hit = [...timers.entries()].find(([, t]) => t.ms === ms);
      assert.ok(hit, ms + " ms 타이머가 없다 - 있는 것: " + h.pending());
      timers.delete(hit[0]);
      hit[1].f();
    },
    answer: async (status) => { loads.shift()({ status }); await flush(); },
    hide: (v) => { hidden = v; },
    quiet: (v) => { quiet = v; },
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

test("끝을 준 지난 타임라인 창(quiet)은 SSE 사건 · 다시 열림으로 읽지 않고 폴링만 돈다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(200);
  h.sources[0].onopen();
  h.quiet(true);
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [60000]); // 사건이 묶음 타이머를 걸지 않는다
  h.sources[0].onerror();
  h.sources[0].onopen(); // 끊겼다 다시 열려도 읽지 않는다(못 받은 사건은 창 끝 뒤의 일이다)
  await flush();
  assert.equal(h.loads.length, 0);
  h.fire(60000); // 폴링은 돈다(카드 집합 · 제목은 바뀐다)
  await flush();
  assert.equal(h.loads.length, 1);
  await h.answer(200);
  h.quiet(false); // 실시간 창으로 돌아오면 사건이 다시 읽는다
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [300, 60000]);
  assert.equal(P.pastWindow({ page: "timeline", tperiod: [["span", "1d"], ["end", "2026-11-01T00:00:00Z"]] }), true);
  assert.equal(P.pastWindow({ page: "timeline", tperiod: [["span", "1d"]] }), false);
  assert.equal(P.pastWindow({ page: "table", tperiod: [["end", "2026-11-01T00:00:00Z"]] }), false); // 표 · 칸반은 기간이 없다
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

test("실패 중 온 SSE 사건은 읽지 않는다 - 읽기는 물러남 타이머가 한다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(500);
  h.sources[0].onopen();
  for (let i = 0; i < 5; i++) h.sources[0].onmessage();
  await flush();
  assert.equal(h.loads.length, 0);
  assert.deepEqual(h.pending(), [30000]); // 300 ms 묶기 타이머도 없다
  h.fire(30000);
  await flush();
  assert.equal(h.loads.length, 1);
  await h.answer(500);
  assert.equal(h.last().fails, 2);
  assert.deepEqual(h.pending(), [60000]);
});

test("실패한 읽기 중 온 사건은 끝나자마자 다시 읽지 않는다 - 물러남을 건너뛰지 않는다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  h.sources[0].onmessage();
  h.fire(300);
  await flush();
  assert.equal(h.loads.length, 1); // 앞 읽기가 아직 안 끝났다 - 사건은 again 표지만
  await h.answer(500);
  assert.equal(h.loads.length, 0);
  assert.deepEqual(h.pending(), [30000]);
});

test("requery: 질의를 바꾸면 옛 읽기를 기다리지 않고 바로 읽고, 옛 읽기의 실패는 물러남을 늘리지 않는다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  assert.equal(h.loads.length, 1); // 옛 질의 A 가 나가 있다
  h.r.requery();
  await flush();
  assert.equal(h.loads.length, 2); // 새 질의 B 가 A 의 끝을 기다리지 않고 바로 간다(reload 면 again 표지만 섰다)
  await h.answer(500); // A 가 실패한다 - 앞 세대의 답이라 실패 셈 · 물러남 타이머에 안 든다
  assert.ok(h.states.every((x) => x.fails === 0), JSON.stringify(h.states));
  assert.deepEqual(h.pending(), []);
  await h.answer(200); // B 가 그린다 - 평소 폴링으로 돌아간다
  assert.deepEqual(h.pending(), [30000]);
  assert.equal(h.last().fails, 0);
});

test("requery: 물러남 중에도 새 질의는 물러남 타이머를 걷고 바로 간다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(500);
  await flush();
  assert.deepEqual(h.pending(), [30000]); // 첫 실패의 물러남
  h.r.requery();
  await flush();
  assert.equal(h.loads.length, 1); // 타이머를 기다리지 않고 바로 읽는다
  assert.deepEqual(h.pending(), []); // 물러남 타이머는 걷혔다
  await h.answer(200);
  assert.deepEqual(h.pending(), [30000]);
  assert.equal(h.last().fails, 0);
  h.r.stop();
  h.r.requery(); // 멈춘 갱신(로그인 필요)은 다시 읽지 않는다
  await flush();
  assert.equal(h.loads.length, 0);
});

test("300 ms 묶기는 첫 사건 기준이다 - 뒤 사건이 타이머를 되감지 않는다", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(200);
  h.sources[0].onopen();
  h.sources[0].onmessage();
  const first = [...h.timers.entries()].find(([, t]) => t.ms === 300)[0];
  h.sources[0].onmessage();
  h.sources[0].onmessage();
  const now = [...h.timers.entries()].filter(([, t]) => t.ms === 300).map(([id]) => id);
  assert.deepEqual(now, [first]);
});

test("SSE 가 끊겼다 다시 열리면 한 번 다시 읽는다(처음 열림은 아니다)", async () => {
  const h = harness();
  h.r.start("p");
  await flush();
  await h.answer(200);
  h.sources[0].onopen();
  await flush();
  assert.equal(h.loads.length, 0);
  h.sources[0].onerror();
  h.sources[0].onopen();
  await flush();
  assert.equal(h.loads.length, 1);
  await h.answer(200);
  assert.deepEqual(h.pending(), [60000]);
});

test("프로젝트를 바꾼 뒤(load 안에서 불러도) 옛 세대의 답은 새 세대의 실패 수 · 다시 읽기를 건드리지 않는다", async () => {
  const h = harness();
  h.r.start("a");
  await flush();
  assert.equal(h.loads.length, 1);
  h.r.start("b"); // 앞 읽기가 나가 있는 동안 - 새 세대는 기다리지 않고 곧바로 읽는다
  await flush();
  assert.equal(h.loads.length, 2);
  await h.answer(500); // 옛 세대의 실패
  assert.equal(h.loads.length, 1);
  assert.deepEqual(h.pending(), []); // 옛 답이 물러남 타이머를 걸지 않았다(새 세대의 읽기가 아직 나가 있다)
  await h.answer(200);
  assert.deepEqual(h.pending(), [30000]);
  assert.equal(h.last().fails, 0);
  assert.equal(h.loads.length, 0);
});

test("고를 프로젝트가 없으면 SSE 없이 폴링하고, 실패하면 물러난다", async () => {
  const h = harness();
  h.r.start("");
  await flush();
  assert.equal(h.sources.length, 0);
  assert.equal(h.loads.length, 1);
  await h.answer(0);
  assert.deepEqual(h.pending(), [30000]);
  h.fire(30000);
  await flush();
  await h.answer(500);
  assert.deepEqual(h.pending(), [60000]);
  h.fire(60000);
  await flush();
  await h.answer(200); // 빈 목록도 200 이다 - 폴링을 이어 간다
  assert.deepEqual(h.pending(), [30000]);
});

// ---- 요청 한 번(P.requestJSON) ----
function net(opts) {
  opts = opts || {};
  const timers = new Map();
  let seq = 0;
  class FakeAbort {
    constructor() { const sig = { aborted: false, on: [] }; this.signal = sig; }
    abort() { this.signal.aborted = true; this.signal.on.forEach((f) => f()); }
  }
  return {
    timers,
    env: {
      send: opts.send,
      AbortController: opts.noAbort ? null : FakeAbort,
      setTimeout: (f, ms) => { const id = ++seq; timers.set(id, { f, ms }); return id; },
      clearTimeout: (id) => { timers.delete(id); },
      timeout: 20000,
    },
  };
}
const res = (status, json) => ({ status, json: () => json });

test("requestJSON: JSON 객체 · 2xx 인데 JSON 아님 · 4xx · 5xx 본문 없음 · 닿지 못함", async () => {
  const one = async (send) => { const n = net({ send }); const r = J(await P.requestJSON(n.env, "u", {})); return [r, n.timers.size]; };
  assert.deepEqual(await one(async () => res(200, Promise.resolve({ a: 1 }))), [{ status: 200, body: { a: 1 } }, 0]); // 끝나면 기한 타이머를 걷는다
  assert.deepEqual(await one(async () => res(200, Promise.reject(new Error("html")))), [{ status: 0, body: null }, 0]);
  assert.deepEqual(await one(async () => res(200, Promise.resolve("글"))), [{ status: 0, body: null }, 0]); // JSON 이어도 객체가 아니다
  assert.deepEqual(await one(async () => res(200, Promise.resolve(null))), [{ status: 0, body: null }, 0]);
  assert.deepEqual(await one(async () => res(404, Promise.resolve({ error: { code: "x" } }))), [{ status: 404, body: { error: { code: "x" } } }, 0]);
  assert.deepEqual(await one(async () => res(502, Promise.reject(new Error("html")))), [{ status: 502, body: null }, 0]);
  assert.deepEqual(await one(async () => { throw new Error("net"); }), [{ status: 0, body: null }, 0]);
});

test("requestJSON: 기한을 넘기면 끊고 닿지 못함(0)이다 - 머리만 오고 본문이 멈춰도", async () => {
  let init = null;
  const n = net({ send: (u, i) => { init = i; return new Promise((_, reject) => i.signal.on.push(() => reject(new Error("abort")))); } });
  const p = P.requestJSON(n.env, "u", {});
  await flush();
  assert.equal([...n.timers.values()][0].ms, 20000);
  assert.ok(init.signal); // 요청에 끊는 신호를 실었다
  [...n.timers.values()][0].f();
  assert.deepEqual(J(await p), { status: 0, body: null });
  let bodyAbort = null;
  const n2 = net({ send: async (u, i) => ({ status: 200, json: () => new Promise((_, reject) => { bodyAbort = reject; i.signal.on.push(() => reject(new Error("abort"))); }) }) });
  const p2 = P.requestJSON(n2.env, "u", {});
  await flush();
  assert.ok(bodyAbort);
  [...n2.timers.values()][0].f();
  assert.deepEqual(J(await p2), { status: 0, body: null });
  const n3 = net({ noAbort: true, send: async () => res(200, Promise.resolve({ ok: 1 })) });
  assert.deepEqual(J(await P.requestJSON(n3.env, "u", {})), { status: 200, body: { ok: 1 } }); // 끊는 길이 없는 브라우저도 선다
  assert.equal(n3.timers.size, 0);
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
  // 키를 주면 장부가 그 키를 쥐고 있을 때만 지운다 - 다시 편 칸이 새로 잡은 키를 옛 키의 확정 응답이 지우지 않는다.
  book.settle("constructor", "k3");
  assert.equal(book.take("constructor"), "k4");
  book.settle("constructor", "k4");
  assert.equal(book.held("constructor"), false);
});

test("키 장부 왕복: 결과 모름 → [결과 확인] 성공 → 떼기 → 같은 부모로 다시 묶기는 새 키로 실제로 쓴다(옛 성공을 재생받지 않는다)", () => {
  let n = 0;
  const book = P.makeKeyBook(() => "k" + (++n));
  const v = { project: "p", card: { id: "me" }, item: { Parent: null }, view: { rev: 7 } }; // 부모 바꾸기는 개정 번호를 안 올린다
  const bind = P.writeSig("ui/parent", P.parentBody(v, "par"));
  const send = (sig, held, kind) => { const key = P.keyFor(book, sig, held); P.settleSent(book, { kind, sig, key }); return key; };
  const k1 = send(bind, undefined, "unknown"); // 응답을 잃었다 - 머리 줄에 k1 보관
  assert.equal(book.held(bind), true);
  assert.equal(send(bind, k1, "ok"), k1); // [결과 확인]: 같은 키 - 서버가 첫 응답을 재생했다
  assert.equal(book.held(bind), false); // 확정 응답이 장부의 같은 키를 지웠다
  const detach = P.writeSig("ui/parent", P.parentBody({ ...v, item: { Parent: { project: "p", item: "par" } } }, ""));
  assert.notEqual(send(detach, undefined, "ok"), k1);
  const again = send(bind, undefined, "ok"); // 같은 본문 · 같은 서명이지만 새 키다 - 서버가 새로 처리한다
  assert.notEqual(again, k1);
  // 결과 확인을 기다리는 사이 칸을 다시 펴 같은 서명에 새 키를 잡았으면, 옛 키의 확정 응답은 새 키를 지우지 않는다.
  const k5 = send(bind, undefined, "unknown");
  book.settle(bind); // 칸을 다시 폈다(forgetSent - 무조건)
  const k6 = P.keyFor(book, bind);
  assert.notEqual(k6, k5);
  P.settleSent(book, { kind: "ok", sig: bind, key: k5 });
  assert.equal(P.keyFor(book, bind), k6);
  P.settleSent(book, { kind: "refused", sig: bind, key: k6 }); // 확정 거절도 확정이다
  assert.equal(book.held(bind), false);
});

test("쓰기 응답의 갈래: 성공 · 지금 표지 거절 · 확정 거절 · 결과 모름", () => {
  const err = (code, current) => ({ error: current ? { code, message: "m", current } : { code, message: "m" } });
  assert.equal(P.outcome({ status: 200, body: { view: {} } }), "ok");
  assert.equal(P.outcome({ status: 201, body: { item: {} } }), "ok");
  assert.equal(P.outcome({ status: 409, body: err("rev_mismatch", { rev: 2 }) }), "conflict");
  assert.equal(P.outcome({ status: 409, body: err("idempotency_key_reused") }), "refused"); // current 없는 409 는 그냥 거절
  assert.equal(P.outcome({ status: 403, body: err("account_screen_only") }), "refused");
  assert.equal(P.outcome({ status: 404, body: err("not_found") }), "refused");
  assert.equal(P.outcome({ status: 0, body: null }), "unknown"); // 닿지 못함
  assert.equal(P.outcome({ status: 502, body: null }), "unknown"); // 상태는 왔는데 본문을 못 읽음
  assert.equal(P.outcome({ status: 500, body: { nope: 1 } }), "unknown");
  // 5xx 는 오류 본문을 실어도 결과 모름이다 - 앞단의 502 · 504 는 원장 커밋 뒤에도 난다(키를 붙들어 같은 요청으로 다시 보낸다)
  for (const st of [500, 502, 503, 504]) assert.equal(P.outcome({ status: st, body: err("store_unavailable") }), "unknown", st);
  assert.equal(P.outcome({ status: 302, body: err("x") }), "unknown"); // 4xx 가 아닌 것은 확정 거절이 아니다
  assert.equal(P.outcome(null), "unknown");
});

test("고르기의 200 엇갈림은 성공으로 알리지 않는다 - 확정 값 · 출처를 경고로, 같음은 쓰기 없음으로", () => {
  const ok = "「B」 로 골랐다 - 조정자 차례로 돌아갔다.";
  const conflict = J(P.chooseSay({ outcome: "conflict", chosen_via: "chat", view: { chosen: "A" } }, "B", ok));
  assert.equal(conflict.bad, true);
  assert.ok(conflict.text.includes("「A」(채팅으로 고름)") && conflict.text.includes("엇갈림") && conflict.text.includes("「B」 는 적지 않았다"), conflict.text);
  assert.ok(!conflict.text.includes("골랐다"), conflict.text);
  const fromBoard = J(P.chooseSay({ outcome: "conflict", chosen_via: "board", view: { chosen: "A" } }, "B", ok));
  assert.ok(fromBoard.bad && fromBoard.text.includes("「A」(보드에서 고름)"), fromBoard.text);
  const same = J(P.chooseSay({ outcome: "same", chosen_via: "chat", view: { chosen: "B" } }, "B", ok));
  assert.equal(same.bad, false);
  assert.ok(same.text.includes("이미 「B」(채팅으로 고름)") && same.text.includes("다시 적지 않았다"), same.text);
  assert.deepEqual(J(P.chooseSay({ outcome: "chosen", view: { chosen: "B" } }, "B", ok)), { text: ok, bad: false });
  assert.deepEqual(J(P.chooseSay({ view: { chosen: "B" } }, "B", ok)), { text: ok, bad: false }); // outcome 없는 옛 서버
  assert.deepEqual(J(P.chooseSay(null, "B", ok)), { text: ok, bad: false });
  // 영어 화면은 같은 판정의 영어 글이다.
  const en = J(E.chooseSay({ outcome: "conflict", chosen_via: "chat", view: { chosen: "A" } }, "B", "ok"));
  assert.equal(en.text, "Already settled as 「A」(chosen in chat) - only the mismatch was recorded. 「B」 was not written.");
  assert.equal(J(E.chooseSay({ outcome: "same", chosen_via: "board", view: { chosen: "B" } }, "B", "ok")).text,
    "Already settled as 「B」(chosen on the board) - nothing written again.");
});

test("409 의 지금 표지는 개정 번호가 같을 때만 그대로 쓴다", () => {
  assert.equal(P.adoptCurrent({ rev: 3, column: "owner" }, { rev: 3, column: "running", turn: 2 }), true);
  assert.equal(P.adoptCurrent({ rev: 3, column: "owner" }, { rev: 4, column: "owner" }), false);
  assert.equal(P.adoptCurrent(null, { rev: 3 }), false);
  assert.equal(P.adoptCurrent({ rev: 3 }, undefined), false);
});

test("쓰기 답의 표지: 개정이 같고 열려 있을 때만 표지를 갈아 끼우고, 아니면 다시 읽는다(성공 · 409 같은 규칙)", () => {
  const seen = { rev: 3, column: "owner", turn: 1 };
  assert.equal(P.nextView(seen, { rev: 3, column: "owner", turn: 2 }, ""), "adopt"); // 성공 - 본문 그대로
  assert.equal(P.nextView(seen, { rev: 4, column: "owner", turn: 1 }, ""), "reload"); // 성공인데 그사이 본문이 고쳐졌다
  assert.equal(P.nextView(seen, { rev: 3, column: "running" }, "column_mismatch"), "adopt");
  assert.equal(P.nextView(seen, { rev: 4, column: "owner" }, "rev_mismatch"), "reload");
  assert.equal(P.nextView(seen, { rev: 3, column: "owner" }, "item_closed"), "reload"); // 닫힘은 표지만으로 못 그린다
  assert.equal(P.nextView(seen, { rev: 3, column: "done" }, "not_human_turn"), "reload");
  assert.equal(P.nextView(null, { rev: 3, column: "owner" }, ""), "reload");
});

test("상세의 쓰기 자리: 다시 읽는 중이면 표지를 싣는 단추를 막고, 닫힌 카드는 댓글만", () => {
  const d = (state, view, stale) => ({ card: { state }, view, stale });
  const todo = { rev: 1, column: "owner", human_state: "todo", acted: false };
  const w = (o) => ({ move: false, assignee: false, act: false, choose: false, comment: true, stale: false, drop: false, parent: false, handoff: false,
                      candidate: false, correct: false, ...o });
  assert.deepEqual(J(P.slotsOf(d("open", todo, false))), w({ move: true, assignee: true, act: true, choose: true, drop: true, parent: true }));
  // 다시 읽는 중에는 폐기도 막는다 - 폐기는 그린 상세의 상태 · 점유자를 본 상태로 싣는다.
  assert.deepEqual(J(P.slotsOf(d("claimed", todo, true))), w({ assignee: true, stale: true }));
  // 닫힌 카드도 부모 묶기 · 떼기는 단다 - 서버가 상태로 관계를 막지 않는다(끝난 카드의 후속도 자식이다). 다시 읽는 중이면 막는다.
  assert.deepEqual(J(P.slotsOf(d("done", todo, false))), w({ parent: true }));
  assert.deepEqual(J(P.slotsOf(d("dropped", todo, true))), w({}));
  assert.deepEqual(J(P.slotsOf(d("done", null, false))), w({})); // 표지(개정 번호)를 못 읽었으면 기대값이 없다
  // 표지 스냅숏을 못 읽었으면 폐기도 막는다 - 폐기의 본 점유자 · 선점 시각은 그 스냅숏에서 온다(안 보임을 「선점 없음」으로 싣지 않는다).
  assert.deepEqual(J(P.slotsOf(d("open", null, false))), w({ assignee: true }));
  assert.deepEqual(J(P.slotsOf(d("open", { ...todo, acted: true }, false))), w({ move: true, assignee: true, drop: true, parent: true }));
  // 넘기기는 열린 물은 차례 카드(card.receiver 의 state)에만, 다시 읽는 중이 아닐 때 - 기대값은 표지가 아니라 후보 읽기의 receiver 다(표지 없어도 단다).
  const asked = (state, stale, receiver, view) => ({ card: { state, receiver }, view, stale });
  assert.equal(P.slotsOf(asked("open", false, { state: "none", turn: 3, mark: 3 }, null)).handoff, true);
  assert.equal(P.slotsOf(asked("claimed", false, { state: "alive", turn: 3, mark: 5 }, todo)).handoff, true);
  assert.equal(P.slotsOf(asked("open", true, { state: "none", turn: 3, mark: 3 }, todo)).handoff, false);
  assert.equal(P.slotsOf(asked("done", false, { state: "none", turn: 3, mark: 3 }, todo)).handoff, false);
  assert.equal(P.slotsOf(asked("open", false, { state: "", turn: 0, mark: 0 }, todo)).handoff, false);
  assert.equal(P.slotsOf(asked("open", false, null, todo)).handoff, false);
});

test("고르기 단추: 결정 묶음은 선택: 짝이 있는 보기만, 묶음이 없으면 선택: 줄의 보기 그대로", () => {
  const dec = { decision: { options: [{ name: "가 안", choice: "A" }, { name: "짝 없음", choice: "" }, { name: "나 안", choice: "B" }] }, choices: ["A", "B", "C"] };
  assert.deepEqual(J(P.choicesOf(dec)), ["A", "B"]);
  assert.deepEqual(J(P.choicesOf({ decision: null, choices: ["예", "아니오"] })), ["예", "아니오"]);
  assert.deepEqual(J(P.choicesOf({ decision: null, choices: null })), []);
  assert.deepEqual(J(P.choicesOf({ decision: { options: [{ name: "x" }] }, choices: ["x"] })), []);
});

test("숫자 키: 1~9 가 고를 값의 그 번째, 범위 밖 · 조합 중 · 바꿈 키 · 입력칸은 null", () => {
  const picks = ["A", "B", "C"];
  const k = (key, more) => P.keyChoice({ key, target: { tagName: "BUTTON" }, ...more }, picks);
  assert.equal(k("1"), "A");
  assert.equal(k("3"), "C");
  for (const key of ["4", "9", "0", "a", "Enter", "", "12"]) assert.equal(k(key), null, key);
  assert.equal(k("2", { isComposing: true }), null, "한글 조합 중");
  for (const m of ["metaKey", "ctrlKey", "altKey"]) assert.equal(k("2", { [m]: true }), null, m);
  for (const tag of ["INPUT", "TEXTAREA", "SELECT"]) assert.equal(k("2", { target: { tagName: tag } }), null, tag);
  assert.equal(k("2", { target: { tagName: "DIV", isContentEditable: true } }), null, "편집 영역");
  assert.equal(k("2", { target: null }), "B");
  assert.equal(P.keyChoice({ key: "1" }, []), null, "고를 것이 없다");
  assert.equal(P.keyChoice(null, picks), null);
});

test("열린 카드 대조: 상세는 주소의 (프로젝트, 카드)와 같을 때만 키 · 쓰기를 받는다", () => {
  const v = { project: "p", card: { id: "shop-price-ab" } };
  assert.equal(P.isOpenCard(v, { project: "p", item: "shop-price-ab" }), true);
  assert.equal(P.isOpenCard(v, { project: "p", item: "tutorial-skip" }), false, "다른 카드를 읽는 중 · 읽기 404 뒤 남은 옛 상세");
  assert.equal(P.isOpenCard(v, { project: "q", item: "shop-price-ab" }), false, "다른 프로젝트의 같은 id");
  assert.equal(P.isOpenCard(v, { project: "p", item: "" }), false, "닫았다");
  assert.equal(P.isOpenCard(null, { project: "p", item: "shop-price-ab" }), false, "그린 상세가 없다");
  assert.equal(P.isOpenCard(v, null), false);
});

test("서랍 키 대상: Esc · Tab · 숫자 키는 서랍이 떠 있고 그림 상자가 없을 때, 숫자 키는 열린 카드에서 고를 수 있을 때만", () => {
  const v = { project: "p", card: { id: "a", state: "open", decision: null, choices: ["예", "아니오"] }, view: { human_state: "todo", acted: false } };
  const s = { project: "p", item: "a" };
  const key = (k, more) => ({ key: k, target: { tagName: "BUTTON" }, ...more });
  assert.equal(P.detailKey(key("Escape"), true, false, v, s), "close");
  assert.equal(P.detailKey(key("Tab"), true, false, v, s), "tab");
  assert.deepEqual(J(P.detailKey(key("2"), true, false, v, s)), { choice: "아니오" });
  for (const k of ["Escape", "Tab", "1"]) {
    assert.equal(P.detailKey(key(k), false, false, v, s), null, k + " - 서랍이 닫혔다");
    assert.equal(P.detailKey(key(k), true, true, v, s), null, k + " - 첨부 그림 상자(dialog[open])의 키다");
  }
  assert.equal(P.detailKey(key("1"), true, false, v, { project: "p", item: "b" }), null, "다른 카드를 읽는 중이면 옛 상세에 고르지 않는다");
  assert.equal(P.detailKey(key("1"), true, false, null, s), null, "읽기 404 뒤 - 그린 상세가 없다");
  assert.equal(P.detailKey(key("Escape"), true, false, null, s), "close", "그린 상세가 없어도 Esc 는 닫는다");
  assert.equal(P.detailKey(key("1"), true, false, { ...v, view: { human_state: "done", acted: false } }, s), null, "고를 수 없는 카드");
  assert.equal(P.detailKey(key("1"), true, false, { ...v, stale: true }, s), null, "다시 읽는 중");
  assert.equal(P.detailKey(key("3"), true, false, v, s), null, "범위 밖");
  assert.equal(P.detailKey(key("1", { target: { tagName: "TEXTAREA" } }), true, false, v, s), null, "댓글 칸의 글자");
  assert.equal(P.detailKey(null, true, false, v, s), null);
});

test("되풀이 누름: 누른 채 되풀이된 Enter · Space 만 막는다", () => {
  assert.equal(P.repeatPress({ key: "Enter", repeat: true }), true);
  assert.equal(P.repeatPress({ key: " ", repeat: true }), true);
  assert.equal(P.repeatPress({ key: "Enter", repeat: false }), false, "새로 누른 Enter 는 확정이다");
  assert.equal(P.repeatPress({ key: "Enter" }), false);
  assert.equal(P.repeatPress({ key: "Tab", repeat: true }), false);
  assert.equal(P.repeatPress(null), false);
});

test("폰 띠 꼴: 띠 보기가 없으면 숨고, 확정 줄이 서 있으면 확정 줄, 아니면 왜 골라졌나 · 단추 글", () => {
  assert.equal(P.pickBarView(null, false), null, "고를 수 없는 카드 - 띠가 숨는다");
  assert.equal(P.pickBarView(null, true), null);
  assert.deepEqual(J(P.pickBarView({ choice: "B", name: "나", rec: true, picked: false }, true)), { confirm: true });
  assert.deepEqual(J(P.pickBarView({ choice: "B", name: "나", rec: true, picked: false }, false)),
    { sel: "추천이 골라져 있다", label: "「나」 로 고르기", choice: "B" });
  assert.deepEqual(J(P.pickBarView({ choice: "A", name: "가", rec: false, picked: true }, false)),
    { sel: "고른 보기", label: "「가」 로 고르기", choice: "A" });
  assert.deepEqual(J(P.pickBarView({ choice: "예", name: "예", rec: false, picked: false }, false)),
    { sel: "첫 보기가 골라져 있다", label: "「예」 로 고르기", choice: "예" });
});

test("판정자 말: 고른 보기 이름으로 시작하면 이름 · 붙임표를 뗀다", () => {
  assert.equal(P.judgeSay({ pick: "2,500원", text: "2,500원 - 객단가 유지" }), "객단가 유지");
  assert.equal(P.judgeSay({ pick: "2,500원", text: "2,500원: 객단가 유지" }), "객단가 유지");
  assert.equal(P.judgeSay({ pick: "2,500원", text: "2,500원" }), "");
  assert.equal(P.judgeSay({ pick: "", text: "아직 모르겠다" }), "아직 모르겠다");
  assert.equal(P.judgeSay({ pick: "B", text: "A 보다 B 가 낫다" }), "A 보다 B 가 낫다", "이름으로 시작하지 않으면 그대로");
  assert.equal(P.judgeSay({ pick: "A" }), "");
});

test("폰 띠 보기: 사람이 고른 것 → 추천 → 첫 보기, 짝 없는 보기는 오르지 않는다", () => {
  const d = { options: [{ name: "가", choice: "A" }, { name: "나", choice: "B", recommended: true }, { name: "다", choice: "" }] };
  const picks = ["A", "B"];
  assert.deepEqual(J(P.barChoice(d, picks, "")), { choice: "B", name: "나", rec: true, picked: false });
  assert.deepEqual(J(P.barChoice(d, picks, "A")), { choice: "A", name: "가", rec: false, picked: true });
  assert.deepEqual(J(P.barChoice(d, picks, "Z")), { choice: "B", name: "나", rec: true, picked: false }, "지금 보기에 없는 고른 값은 버린다");
  // 추천 보기가 선택: 짝이 없으면 띠에 못 오른다 - 첫 짝 있는 보기다.
  const unmatchedRec = { options: [{ name: "가", choice: "" , recommended: true }, { name: "나", choice: "B" }] };
  assert.deepEqual(J(P.barChoice(unmatchedRec, ["B"], "")), { choice: "B", name: "나", rec: false, picked: false });
  assert.deepEqual(J(P.barChoice({ options: [{ name: "가", choice: "" }] }, [], "")), null, "고를 것이 없으면 띠가 없다");
  // 결정 묶음 없이 선택: 줄만 있는 카드 - 값이 곧 이름, 첫 값이 미리 골라진다.
  assert.deepEqual(J(P.barChoice(null, ["예", "아니오"], "")), { choice: "예", name: "예", rec: false, picked: false });
  assert.deepEqual(J(P.barChoice(null, ["예", "아니오"], "아니오")), { choice: "아니오", name: "아니오", rec: false, picked: true });
  assert.equal(P.barChoice(null, [], ""), null);
});

test("행 안 고르기: 보기는 짝 있는 것만(띠와 같은 목록), 칸 꼴은 읽는 중 · 못 읽음 · 못 고름 · 고름(확정 줄은 그때 본 표지일 때만), 칸반 표지가 바뀌면 다시 읽는다", () => {
  const d = { options: [{ name: "가", choice: "A" }, { name: "나", choice: "B", recommended: true }, { name: "다", choice: "", recommended: true }] };
  assert.deepEqual(J(P.pickOpts(d, ["A", "B"])), [{ name: "가", choice: "A", recommended: false }, { name: "나", choice: "B", recommended: true }]);
  assert.deepEqual(J(P.pickOpts(null, ["예", "아니오"])), [{ name: "예", choice: "예", recommended: false }, { name: "아니오", choice: "아니오", recommended: false }]);
  assert.deepEqual(J(P.pickOpts(d, ["A"])).map((o) => o.choice), ["A"], "picks 밖 보기는 빠진다");

  const det = (view, card) => ({ project: "p", view: Object.assign({ human_state: "todo", acted: false, column: "owner", rev: 3, turn: 7, chosen: "" }, view),
    card: Object.assign({ id: "k", state: "open", choices: ["예", "아니오"] }, card) });
  assert.deepEqual(J(P.rowPickView(null)), { state: "loading" });
  assert.deepEqual(J(P.rowPickView({ loading: true, d: det() })), { state: "loading" }, "다시 읽는 중에는 옛 보기를 누를 수 없다");
  assert.deepEqual(J(P.rowPickView({ loading: false, d: null, failed: "읽기 실패 (HTTP 500)" })), { state: "failed", why: "읽기 실패 (HTTP 500)" });
  assert.deepEqual(J(P.rowPickView({ d: det({ acted: true }) })), { state: "shut" }, "이 차례에 이미 골랐다");
  assert.deepEqual(J(P.rowPickView({ d: det({ human_state: "" }) })), { state: "shut" }, "사람 차례가 아니다");
  assert.deepEqual(J(P.rowPickView({ d: det({}, { state: "done" }) })), { state: "shut" }, "닫힌 카드");
  assert.deepEqual(J(P.rowPickView({ d: det({}, { choices: [], decision: { options: [{ name: "다", choice: "" }] } }) })), { state: "shut" }, "짝 있는 보기가 없다");
  const rp = { key: "p\nk", d: det(), confirm: null };
  assert.deepEqual(J(P.rowPickView(rp)), { state: "pick", opts: J(P.pickOpts(null, ["예", "아니오"])), confirm: "" });
  rp.key = P.cardKey("p", "k");
  rp.confirm = { key: rp.key, choice: "아니오", rev: 3, turn: 7 };
  assert.equal(P.rowPickView(rp).confirm, "아니오");
  rp.d = det({ turn: 8 });
  assert.equal(P.rowPickView(rp).confirm, "", "다시 읽어 차례가 바뀌면 확정 줄이 사라진다");
  rp.d = det({ rev: 4 });
  assert.equal(P.rowPickView(rp).confirm, "", "다시 읽어 개정이 바뀌면 확정 줄이 사라진다");

  const seen = { loading: false, d: det() };
  assert.equal(P.rowPickStale(seen, { mark: { rev: 3, column: "owner" } }), false);
  assert.equal(P.rowPickStale(seen, { mark: { rev: 4, column: "owner" } }), true, "본문이 고쳐졌다");
  assert.equal(P.rowPickStale(seen, { mark: { rev: 3, column: "running" } }), true, "선점돼 열이 바뀌었다");
  assert.equal(P.rowPickStale({ loading: true, d: det() }, { mark: { rev: 4, column: "owner" } }), false, "이미 읽는 중");
  assert.equal(P.rowPickStale({ loading: false, d: null }, { mark: { rev: 4, column: "owner" } }), false);
  assert.equal(P.rowPickStale(seen, {}), false, "칸반 표지가 없으면 대지 않는다");
});

test("actBody: 댓글은 표지 없이, 옮기기는 개정 · 열, 고르기 · 했어 · 정정은 차례 · 사람 상태까지 싣고 덧붙일 칸을 더한다", () => {
  const view = { rev: 3, column: "owner", turn: 7, human_state: "todo" };
  assert.deepEqual(J(P.actBody("p", "k", view, "note", { text: "글" })), { project: "p", id: "k", action: "note", text: "글" });
  assert.deepEqual(J(P.actBody("p", "k", view, "move", { to: "waiting" })),
    { project: "p", id: "k", action: "move", expected_rev: 3, expected_column: "owner", to: "waiting" });
  for (const a of ["choose", "done", "correct"]) {
    assert.deepEqual(J(P.actBody("p", "k", view, a, {})),
      { project: "p", id: "k", action: a, expected_rev: 3, expected_column: "owner", expected_turn: 7, expected_human_state: "todo" });
  }
  assert.equal(P.actBody("p", "k", view, "choose", { choice: "아니오" }).choice, "아니오");
  assert.equal(P.choseText("아니오"), "「아니오」 로 골랐다 - 조정자 차례로 돌아갔다.");
  assert.equal(E.choseText("No"), "「No」 chosen - back to the coordinator.");
});

test("프로젝트 전환: 끌기는 카드를 그린 프로젝트를 싣고, 다른 프로젝트에는 못 놓고, 화면 상태를 비운다", () => {
  const c = { project: "a", id: "x", mark: { rev: 2, column: "waiting" } };
  const drag = J(P.dragOf(c));
  assert.deepEqual(drag, { project: "a", id: "x", mark: { rev: 2, column: "waiting" } });
  c.mark.rev = 9; // 묶은 뒤 칸반이 다시 그려져도 끈 때의 표지 그대로
  assert.equal(drag.mark.rev, 2);
  assert.equal(P.dragOf({ project: "a", id: "x", mark: null }), null); // 표지 없는 카드는 끌지 않는다
  assert.equal(P.canDrop(drag, "a", "running"), true);
  assert.equal(P.canDrop(drag, "b", "running"), false); // 전환 틈: 앞 프로젝트 카드를 새 프로젝트로 놓지 않는다
  assert.equal(P.canDrop(drag, "a", "waiting"), false); // 제자리
  assert.equal(P.canDrop(drag, "a", "done"), false); // 끝남은 놓는 자리가 아니다
  assert.equal(P.canDrop(null, "a", "running"), false);
  const S = { project: "a", board: {}, done: 90, drag, boardStale: true, item: "x", detail: {}, confirm: {}, commentBox: {},
              drafts: { k: "초안" }, picks: { k: { move: "owner" } }, seqB: 4, seqI: 7, progress: {}, judgments: {}, recover: {}, seqP: 2,
              page: "progress", jq: "검색", decisions: {}, seqD: 6, branch: "subproject:web", group: "parent", assignee: "a1", extra: [["parent", "x"]],
              dec: { q: "찾기", card: "c1", author: "a:al", from: "2026-01-01", to: "2026-01-31", offset: 60 }, cands: { project: "a", cards: [] },
              subs: { project: "a" }, subForm: { t: {} }, seqS: 3, views: { project: "a" }, tab: "v0123456789abcdef",
              tabPanel: { kind: "manage" }, seqV: 2, tgroup: ["assignee"], cols: ["title"], sort: { key: "title", desc: true },
              tlPick: { project: "a", points: [] }, trows: "session", tperiod: [["span", "30d"], ["end", "2026-01-01T00:00:00Z"]] };
  P.resetForProject(S, "b");
  // 결정 거르기: 카드 · 쓴 사람 · 쪽은 그 프로젝트의 것이라 비우고(남의 프로젝트의 카드 id · 계정으로 거르지 않게), 검색어 · 기간은 둔다.
  assert.deepEqual(J(S), { project: "b", board: null, done: P.DONE_STEP, drag: null, boardStale: false, item: "", detail: null, confirm: null,
                           commentBox: null, drafts: { k: "초안" }, picks: { k: { move: "owner" } }, seqB: 5, seqI: 8,
                           progress: null, judgments: null, recover: null, seqP: 3, page: "progress", jq: "검색", decisions: null, seqD: 7,
                           branch: "", group: "parent", // 갈래 이름은 그 프로젝트의 것이라 비우고, 열 안 묶기는 둔다
                           assignee: "", extra: [], // 담당자 · 주소의 그 밖 거르기도 그 프로젝트의 칸반을 거른 것이다
                           refused: "", boardQ: "", // 거르기 거절 글 · 받은 답의 거르기 열쇠는 그 프로젝트 질의의 것이다
                           cands: null, // 부모 묶기 후보는 그 프로젝트의 칸반 카드다
                           handoff: null, queue: null, seqH: 1, // 넘기기 칸은 그 프로젝트 카드의 후보 읽기다(늦은 읽기 · 답은 seqH 로 버린다)
                           subs: null, subForm: null, seqS: 4, // 갈래 관리 한 장 · 열린 칸은 그 프로젝트 · 개정에 묶였다(초안은 drafts 에 남는다)
                           views: null, viewsErr: "", tab: "", tabBase: null, tabPanel: null, seqV: 3, // 보기 id · 탭 자리 · 편집 기준 · 편 탭 칸은 그 프로젝트의 것이다(늦은 목록 답은 seqV 로 버린다)
                           tgroup: ["assignee"], cols: ["title"], sort: { key: "title", desc: true }, // 표 묶기 · 열 · 정렬은 화면 칸이라 둔다
                           tlPick: null, trows: "session", tperiod: [["span", "30d"], ["end", "2026-01-01T00:00:00Z"]], // 편 점 목록은 그 프로젝트의 점, 줄 · 기간은 화면 칸
                           dec: { q: "찾기", card: "", author: "", from: "2026-01-01", to: "2026-01-31", offset: 0 } });
});

test("카드마다 붙드는 것(초안 · 고른 값)은 프로젝트와 id 로 갈리고, 다시 그린 칸은 사람이 고른 값을 되살린다", () => {
  assert.notEqual(P.cardKey("a", "x"), P.cardKey("b", "x"));
  assert.notEqual(P.cardKey("a", "x"), P.cardKey("a", "y"));
  assert.equal(P.cardKey("a", "x"), P.cardKey("a", "x"));
  assert.equal(P.pickValue("running", ["owner", "running"], "owner"), "running");
  assert.equal(P.pickValue(undefined, ["owner", "running"], "owner"), "owner");
  assert.equal(P.pickValue("waiting", ["owner", "running"], "owner"), "owner"); // 그사이 그 열로 갔다 - 보기에 없다
  assert.equal(P.pickValue("", ["al", "bo"], ""), ""); // 빈 보기(바꿀 사람 고르기)는 그대로 빈 값
});

test("댓글이 선 뒤에는 보낸 부분만 지우고 보내는 동안 더 친 글은 남긴다", () => {
  assert.equal(P.draftAfterSend("첫 댓글", "첫 댓글"), "");
  assert.equal(P.draftAfterSend("  첫 댓글  ", "첫 댓글"), "");
  assert.equal(P.draftAfterSend("첫 댓글\n다음 댓글", "첫 댓글"), "다음 댓글");
  assert.equal(P.draftAfterSend("첫 댓글 더", "첫 댓글"), "더");
  assert.equal(P.draftAfterSend("고친 댓글", "첫 댓글"), "고친 댓글"); // 보내는 사이 앞을 고쳤다 - 하나도 안 지운다
  assert.equal(P.draftAfterSend("", "첫 댓글"), "");
});

test("댓글 보내기 키는 ⌘/Ctrl+Enter 이고 한글 조합 중에는 아니다", () => {
  assert.equal(P.isSubmitKey({ key: "Enter", metaKey: true }), true);
  assert.equal(P.isSubmitKey({ key: "Enter", ctrlKey: true }), true);
  assert.equal(P.isSubmitKey({ key: "Enter" }), false);
  assert.equal(P.isSubmitKey({ key: "Enter", metaKey: true, isComposing: true }), false);
  assert.equal(P.isSubmitKey({ key: "a", ctrlKey: true }), false);
});

// ---- 진행 화면 ----
test("화면 이름은 아는 이름(표 · 타임라인 · 대시보드 · 진행 · 결정 · 갈래)만 그 화면이고 나머지는 칸반이다", () => {
  for (const v of ["table", "timeline", "dashboard", "progress", "decisions", "subprojects"]) assert.equal(P.pageOf(v), v);
  for (const v of [null, "", "kanban", "Progress", "Decisions", "Subprojects", "subproject", "Dashboard", "stats"]) assert.equal(P.pageOf(v), "kanban", String(v));
});

// ---- 카드 상세의 미리보기 · 바로 가기 ----
test("previewPlan: 스킴 · 빈 값 · 상대 경로 · userinfo 는 열지 않고, 혼합 콘텐츠 · 같은 출처는 링크만, 그 밖은 틀(누르면)과 링크다", () => {
  // 보드 문서는 서버의 화면 탑재 경로(/fd-<포트>-<설치 꼬리>/) 아래에 뜬다(여기 픽스처는 꼬리를 줄였다 - cookieScopeOf 는 문서 경로의 default-path 를 그대로 쿠키 범위로 본다) - 로그인 쿠키의 범위가 그 경로다.
  const https = "https://board.example/fd-443/?page=kanban", http = "http://10.0.0.5:37430/fd-37430/";
  const plan = (raw, page) => J(P.previewPlan(raw, page));
  const none = (why) => ({ url: "", host: "", frame: false, link: false, sameHost: false, why });
  for (const raw of ["", "   ", null, undefined, "/game/", "?level=2", "#x", "//cdn.example/g", "game/index.html",
    "javascript:alert(1)", "JAVASCRIPT:alert(1)", "data:text/html,<b>x</b>", "file:///etc/passwd", "blob:https://a.example/1", "ftp://a.example/"]) {
    assert.deepEqual(plan(raw, https), none("bad"), String(raw));
  }
  for (const raw of ["https://user:pw@game.example/", "https://tok@game.example/", "http://u:@127.0.0.1:8080/"]) {
    assert.deepEqual(plan(raw, https), none("userinfo"), raw);
  }
  assert.deepEqual(plan("https://game.example/play?x=1", https),
    { url: "https://game.example/play?x=1", host: "game.example", frame: true, link: true, sameHost: false, why: "" });
  assert.deepEqual(plan("  HTTPS://Game.Example:8443/a  ", https), // 대소문자 스킴 · 공백 · 표지의 호스트는 포트까지
    { url: "https://game.example:8443/a", host: "game.example:8443", frame: true, link: true, sameHost: false, why: "" });
  assert.deepEqual(plan("http://game.example/", https), { url: "http://game.example/", host: "game.example", frame: false, link: true, sameHost: false, why: "mixed" });
  assert.deepEqual(plan("http://game.example/", http), { url: "http://game.example/", host: "game.example", frame: true, link: true, sameHost: false, why: "" }); // http 보드는 혼합 아님
  for (const lo of ["http://localhost:8060/", "http://127.0.0.1:8060/", "http://127.9.8.7/", "http://[::1]:8060/"]) {
    assert.equal(plan(lo, https).frame, true, lo); // 루프백은 믿을 만한 출처 - https 보드에서도 막히지 않는다
  }
  assert.equal(plan("http://localhost.example/", https).why, "mixed");
  assert.equal(plan("https://xn--bcher-kva.example/", https).host, "xn--bcher-kva.example"); // IDN 은 punycode 로 보인다
  assert.equal(plan("https://bücher.example/", https).host, "xn--bcher-kva.example");
  // 같은 출처는 링크만(같은 호스트 경고는 그 갈래의 까닭 글이 대신한다).
  assert.deepEqual(plan("https://board.example/other", https),
    { url: "https://board.example/other", host: "board.example", frame: false, link: true, sameHost: false, why: "same-origin" });
  // 같은 호스트의 다른 포트 · 다른 스킴은 다른 출처라 틀로 열 수 있다 - 로그인 쿠키는 탑재 경로 밖이라 안 실리고, 그 서버가 쿠키를 심을
  // 수 있다는 안내만 단다(sameHost).
  assert.deepEqual(plan("https://board.example:8443/", https),
    { url: "https://board.example:8443/", host: "board.example:8443", frame: true, link: true, sameHost: true, why: "" });
  assert.deepEqual(plan("http://board.example:5173/", https), // 혼합이라 링크만이어도 새 탭에 쿠키가 갈 수 있다
    { url: "http://board.example:5173/", host: "board.example:5173", frame: false, link: true, sameHost: true, why: "mixed" });
  assert.equal(plan("http://10.0.0.5:5173/", http).sameHost, true);
  assert.equal(plan("http://localhost:5173/", "https://localhost:37430/fd-37430/").sameHost, true); // 루프백도 같은 호스트면 같다
  assert.equal(plan("http://127.0.0.1:5173/", "https://localhost:37430/fd-37430/").sameHost, false); // 쿠키는 호스트 글자로 갈린다
  assert.equal(plan("https://sub.board.example/", https).sameHost, false); // 하위 이름은 다른 호스트(호스트 전용 쿠키)
  assert.equal(plan("https://BOARD.example:9/", https).sameHost, true); // 호스트 이름은 소문자로 맞댄다
  // 같은 호스트에서 쿠키 범위(탑재 경로) 아래를 가리키면 열면 쿠키가 실린다 - 틀도 링크도 없다. 포트 · 스킴이 달라도 같다(쿠키는 포트를
  // 가리지 않는다). 마디 경계까지 맞대므로 /fd-4430 은 /fd-443 아래가 아니다.
  const cookiePath = { url: "", host: "", frame: false, link: false, sameHost: true, why: "cookie-path" };
  for (const raw of ["https://board.example:8443/fd-443", "https://board.example:8443/fd-443/", "https://board.example:8443/fd-443/ui/x?a=1",
    "http://board.example:5173/fd-443/x", "https://BOARD.example:9/fd-443/"]) {
    assert.deepEqual(plan(raw, https), cookiePath, raw);
  }
  assert.equal(plan("https://board.example:8443/fd-4430/", https).why, "");
  assert.equal(plan("https://board.example:8443/x/fd-443/", https).why, "");
  assert.equal(plan("https://other.example:8443/fd-443/", https).why, ""); // 다른 호스트에는 이 쿠키가 없다
  assert.equal(plan("https://board.example/fd-443/x", https).why, "same-origin"); // 보드 자신은 같은 출처 갈래
  // 보드 문서가 탑재 밖(뿌리)이면 쿠키 범위가 / 다 - 같은 호스트 미리보기는 모두 막는다(닫힌 쪽).
  assert.equal(plan("https://board.example:8443/", "https://board.example/").why, "cookie-path");
  for (const why of ["bad", "userinfo", "mixed", "same-origin", "cookie-path"]) assert.ok(P.PREVIEW_WHY[why], why);
});

test("mountOfPath: 보드 문서 경로에서 탑재 이름(fd-<포트>-<32자 16진>)만 고른다", () => {
  const k = "0123456789abcdef0123456789abcdef";
  assert.equal(P.mountOfPath("/fd-37430-" + k + "/"), "fd-37430-" + k);
  assert.equal(P.mountOfPath("/pre/fd-443-" + k + "/admin"), "fd-443-" + k); // 경로 접두 프록시 뒤
  assert.equal(P.mountOfPath("/fd-37430/"), "");                           // 꼬리 없는 이름은 아니다
  assert.equal(P.mountOfPath("/fd-37430-" + k.toUpperCase() + "/"), "");
  assert.equal(P.mountOfPath("/fd-37430-" + k + "0/"), "");
  assert.equal(P.mountOfPath("/"), "");
  assert.equal(P.mountOfPath(undefined), "");
});

test("cookieScopeOf · cookiePathMatch: 브라우저의 default-path · path-match 그대로다", () => {
  assert.equal(P.cookieScopeOf("https://h:37430/fd-37430/"), "/fd-37430");
  assert.equal(P.cookieScopeOf("https://h:37430/fd-37430/?card=1#x"), "/fd-37430");
  assert.equal(P.cookieScopeOf("https://h/pre/fd-443/"), "/pre/fd-443"); // 경로 접두 프록시 뒤
  assert.equal(P.cookieScopeOf("https://h/fd-443/admin"), "/fd-443");
  assert.equal(P.cookieScopeOf("https://h/"), "/");
  assert.equal(P.cookieScopeOf("https://h/x"), "/");
  assert.equal(P.cookieScopeOf("not a url"), "/");
  assert.equal(P.cookiePathMatch("/fd-443", "/fd-443"), true);
  assert.equal(P.cookiePathMatch("/fd-443/x", "/fd-443"), true);
  assert.equal(P.cookiePathMatch("/fd-4430", "/fd-443"), false);
  assert.equal(P.cookiePathMatch("/fd-44", "/fd-443"), false);
  assert.equal(P.cookiePathMatch("/anything", "/"), true);
  assert.equal(P.cookiePathMatch("/", "/fd-443"), false);
});

test("previewNotes · previewHint · previewMissingText: 바깥 내용 표지 · 같은 호스트 경고 · 실패 안내 · 못 지은 주소의 까닭", () => {
  const https = "https://board.example/fd-443/";
  const far = P.previewNotes(P.previewPlan("https://game.example:8443/x", https));
  assert.equal(far.label, "바깥 내용 · game.example:8443");
  assert.match(far.banner, /^바깥 내용 · game\.example:8443 - 보드 화면이 아니다\. 여기에 보드 암호를 넣지 마라\.$/);
  assert.equal(far.sameHost, "");
  const near = P.previewNotes(P.previewPlan("https://board.example:8443/", https));
  assert.match(near.sameHost, /^보드와 같은 호스트다 - 보드 로그인 쿠키는 이 설치만의 보드 경로에 묶여 지나가며 그 서버로 실리지 않지만, 그 서버는 이 브라우저에 쿠키를 심어/);
  // 남는 노출을 감추지 않는다: 보드 주소를 아는 사람이 만든 서버는 일부러 그 경로를 불러 쿠키를 받는다.
  assert.match(near.sameHost, /보드 주소를 아는 사람이 만든 서버면 일부러 그 경로를 불러 쿠키를 받는다/);
  // 실패 안내: 새 탭이 기본, 원인은 「가능한 원인」. COEP · CORP 누락은 격리 문서일 때만 원인이다.
  const iso = P.previewHint(true), plain = P.previewHint(false);
  for (const h of [iso, plain]) {
    assert.match(h, /^열리지 않으면\(빈 화면 · 막힘 표시\) 새 탭에서 여세요\./);
    assert.match(h, /가능한 원인: /);
    assert.match(h, /X-Frame-Options · frame-ancestors/);
    assert.match(h, /닿지 않는다/);
  }
  assert.match(iso, /COEP\(require-corp · credentialless\)와 Cross-Origin-Resource-Policy: cross-origin 을 안 보낸다/);
  assert.doesNotMatch(iso, /격리가 아니다/);
  assert.doesNotMatch(plain, /COEP|Cross-Origin-Resource-Policy/); // 격리가 아닌 보드(평문)에서는 그 머리가 원인이 아니다
  assert.match(plain, /교차 출처 격리가 아니다\(평문 보드 등\) - 스레드\(SharedArrayBuffer\)/);
  // 안 읽은 주소: ? / # 머리는 주소 뒤만 적은 줄(규약이 아니다), 나머지는 스킴이 없다.
  for (const raw of ["?level=2", "/game/", "#start", "//cdn.example/g"]) assert.match(P.previewMissingText(raw), /^주소 뒤만 적은 미리보기다\. .* 전체 주소를 적는다/, raw);
  for (const raw of ["localhost:5173", "game.example/x", "127.0.0.1:8080/", "ftp://a.example/", "", null]) {
    assert.match(P.previewMissingText(raw), /^주소에 http:\/\/ · https:\/\/ 가 없다/, String(raw));
  }
});

test("quickLinks: 열 수 있는 미리보기 · 링크: · 주소가 지어진 커밋만, 칸반과 상세가 같은 목록을 쓴다", () => {
  const page = "https://board.example/fd-443/"; // 보드 문서는 화면 탑재 경로 아래에 뜬다
  const c = {
    previews: ["https://g.example/a", "javascript:alert(1)", "http://g.example/b", "https://u:p@g.example/c"],
    links: [{ name: "문서", url: "https://docs.example/x" }, { name: "나쁜", url: "javascript:alert(1)" }, { name: "", url: "https://y.example/" }],
    commits: [{ sha: "0123456789abcdef", url: "https://github.com/o/r/commit/0123456789abcdef" }, { sha: "abc1234", url: "" },
      { sha: "def5678", url: "javascript:alert(1)" }]
  };
  assert.deepEqual(J(P.quickLinks(c, page)), [
    { kind: "preview", label: "미리보기 1", href: "https://g.example/a", warn: "" },
    { kind: "preview", label: "미리보기 3", href: "http://g.example/b", warn: "" }, // 혼합이라 틀은 아니지만 새 탭 링크는 된다
    { kind: "link", label: "문서", href: "https://docs.example/x" },
    { kind: "link", label: "https://y.example/", href: "https://y.example/" },
    { kind: "commit", label: "커밋 0123456", href: "https://github.com/o/r/commit/0123456789abcdef" }
  ]);
  assert.deepEqual(J(P.quickLinks({ previews: ["https://g.example/"] }, page)), [{ kind: "preview", label: "미리보기", href: "https://g.example/", warn: "" }]);
  // 같은 호스트 다른 포트의 미리보기는 바로 가기에도 경고 글이 실린다(링크의 title).
  assert.match(P.quickLinks({ previews: ["https://board.example:9000/"] }, page)[0].warn, /^보드와 같은 호스트다/);
  // 쿠키 범위 아래를 가리키는 같은 호스트 미리보기는 바로 가기에도 안 실린다(열면 쿠키가 간다).
  assert.deepEqual(J(P.quickLinks({ previews: ["https://board.example:9000/fd-443/x"] }, page)), []);
  assert.deepEqual(J(P.quickLinks({}, page)), []);
});

test("shortSha: 커밋은 앞 7자(git 짧은 sha), 빈 값은 빈 글", () => {
  assert.equal(P.shortSha("0123456789abcdef0123456789abcdef01234567"), "0123456");
  assert.equal(P.shortSha("abc12"), "abc12");
  assert.equal(P.shortSha(null), "");
});

// ---- 카드 상세의 작업 중 한 줄 · 판단 머리 ----
test("workLine 은 작업 중 카드의 한 줄이다 - 신호가 문턱을 넘게 끊기면 「신호 끊김 · 길이」", () => {
  const now = "2026-01-02T00:00:00Z";
  assert.equal(P.workLine(null, now), null);
  assert.deepEqual(J(P.workLine({ signal_at: "2026-01-01T23:57:00Z" }, now)), { t: "작업 중 · 신호 3분 전", stale: false, unk: false });
  assert.deepEqual(J(P.workLine({ dispatched: true, signal_at: "2026-01-01T23:59:50Z" }, now)), { t: "작업자에게 맡김 · 신호 10초 전", stale: false, unk: false });
  // 신호 시각이 없거나 못 읽으면 「신호 미확인」(unk) - 맨 「작업 중」(정상)으로 그리지 않는다
  assert.deepEqual(J(P.workLine({}, now)), { t: "작업 중 · 신호 " + P.UNKNOWN, stale: false, unk: true });
  assert.deepEqual(J(P.workLine({ signal_at: "모름" }, now)), { t: "작업 중 · 신호 미확인", stale: false, unk: true });
  assert.deepEqual(J(P.workLine({ dispatched: true }, now)), { t: "작업자에게 맡김 · 신호 미확인", stale: false, unk: true });
  // 문턱(P.STALE_SIGNAL 초) 그 자리는 아직 작업 중, 넘으면 끊김
  const at = (s) => new Date(Date.parse(now) - s * 1000).toISOString();
  assert.equal(J(P.workLine({ signal_at: at(P.STALE_SIGNAL) }, now)).stale, false);
  assert.deepEqual(J(P.workLine({ signal_at: at(P.STALE_SIGNAL + 1) }, now)), { t: "신호 끊김 · 30분", stale: true, unk: false });
  assert.deepEqual(J(P.workLine({ dispatched: true, signal_at: "2026-01-01T21:20:00Z" }, now)), { t: "신호 끊김 · 2시간", stale: true, unk: false });
  assert.equal(P.since("2026-01-01T23:20:00Z", now), "40분");
  assert.equal(P.since("x", now), "");
});

test("slotOf 는 상태 칸 표(계획 1.4) 그대로다 - 사람 차례 상태가 열보다 먼저(끝남 · 버림은 그 앞), 막힘은 서버 blocked 가 참일 때만", () => {
  const S = (c) => J(P.slotOf(c));
  assert.deepEqual(S({ column: "owner", owner_state: "todo", decision: { options: [] } }), { t: "고를 것", cls: "" });
  assert.deepEqual(S({ column: "owner", owner_state: "todo", choices: ["A", "B"] }), { t: "고를 것", cls: "" });
  assert.deepEqual(S({ column: "owner", owner_state: "todo", owner: ["키 갱신"] }), { t: "할 일", cls: "" });
  assert.deepEqual(S({ column: "owner", owner_state: "todo", choices: [], owner: [] }), { t: "읽을 것", cls: "read" });
  assert.deepEqual(S({ column: "owner", owner_state: "back", decision: {} }), { t: "반영됨", cls: "read" });
  assert.deepEqual(S({ column: "running", blocked: false }), { t: "작업 중", cls: "run" });
  assert.deepEqual(S({ column: "running", blocked: null }), { t: "작업 중", cls: "run" }); // 모름은 막힘이 아니다
  assert.deepEqual(S({ column: "running", blocked: true }), { t: "막힘", cls: "stop" });
  assert.deepEqual(S({ column: "waiting", blocked: true }), { t: "막힘", cls: "stop" });
  assert.deepEqual(S({ column: "waiting" }), { t: "대기", cls: "dim" });
  assert.deepEqual(S({ column: "done", state: "done" }), { t: "끝남", cls: "dim" });
  assert.deepEqual(S({ column: "done", state: "dropped", blocked: true }), { t: "버림", cls: "stop" });
  assert.deepEqual(S({ column: "owner", owner_state: "todo", owner: ["x"], blocked: true }), { t: "할 일", cls: "" }); // 내 차례가 먼저 말한다
  // 선점돼 진행 중 열에 있는 사람 차례 카드: 열이 아니라 사람 차례 상태가 말한다(작업 중이 아니다). 끝난 카드는 꼬리표가 남아도 끝남이다.
  assert.deepEqual(S({ column: "running", owner_state: "todo", choices: ["A"] }), { t: "고를 것", cls: "" });
  assert.deepEqual(S({ column: "running", owner_state: "todo", owner: ["키"], blocked: true }), { t: "할 일", cls: "" });
  assert.deepEqual(S({ column: "running", owner_state: "todo" }), { t: "읽을 것", cls: "read" });
  assert.deepEqual(S({ column: "running", owner_state: "back" }), { t: "반영됨", cls: "read" });
  assert.deepEqual(S({ column: "done", state: "done", owner_state: "todo", owner: ["x"] }), { t: "끝남", cls: "dim" });
  assert.deepEqual(S({ column: "done", state: "dropped", owner_state: "back" }), { t: "버림", cls: "stop" });
});

test("ownerFirst 는 사람 줄의 첫 줄과 외 N줄이다 - 칸반 카드 · 내 차례 행이 같이 쓴다", () => {
  assert.equal(P.ownerFirst(["키 갱신"]), "키 갱신");
  assert.equal(P.ownerFirst(["키 갱신", "둘째", "셋째"]), "키 갱신 외 2줄");
  assert.equal(P.ownerFirst([]), "");
  assert.equal(P.ownerFirst(null), "");
});

test("waitCell 은 기다림 칸이다 - 1분 미만 방금, 분 · 시간 · 일 경계, 없으면 빈 칸, 축 실패면 미확인(0 이 아니다)", () => {
  const now = "2026-01-02T00:00:00Z", at = (s) => new Date(Date.parse(now) - s * 1000).toISOString();
  const W = (a, unk) => J(P.waitCell({ turn_at: a }, now, unk));
  assert.deepEqual(W(at(0)), { n: "", unit: "방금", cls: "" });
  assert.deepEqual(W(at(59)), { n: "", unit: "방금", cls: "" });
  assert.deepEqual(W(at(60)), { n: "1", unit: "분", cls: "" });
  assert.deepEqual(W(at(59 * 60 + 59)), { n: "59", unit: "분", cls: "" });
  assert.deepEqual(W(at(3600)), { n: "1", unit: "시간", cls: "" });
  assert.deepEqual(W(at(86399)), { n: "23", unit: "시간", cls: "" });
  assert.deepEqual(W(at(86400 * 3)), { n: "3", unit: "일", cls: "" });
  assert.deepEqual(W(at(-30)), { n: "", unit: "방금", cls: "" }); // 시계 차로 미래면 방금(음수 길이를 그리지 않는다)
  for (const a of [null, undefined, "", "x"]) {
    assert.deepEqual(W(a, false), { n: "", unit: "", cls: "" }, String(a));
    assert.deepEqual(W(a, true), { n: "", unit: P.UNKNOWN, cls: "unk" }, String(a));
  }
  assert.deepEqual(W(at(120), true), { n: "2", unit: "분", cls: "" }); // 잰 것은 잰 대로(축 실패는 못 잰 칸만 말한다)
});

test("waitCell 은 카드의 at_unknown 을 읽는다 - 진입 시각을 못 읽은 카드는 축이 성해도 미확인, 표지가 없거나 false 면 진입 없음(빈 칸)", () => {
  const now = "2026-01-02T00:00:00Z", W = (c, unk) => J(P.waitCell(c, now, unk));
  const none = { n: "", unit: "", cls: "" }, unk = { n: "", unit: P.UNKNOWN, cls: "unk" };
  assert.deepEqual(W({ turn_at: null, at_unknown: true }, false), unk); // 기록은 있는데 시각이 망가졌다 - 「진입 없음」이 아니다
  assert.deepEqual(W({ turn_at: null, at_unknown: false }, false), none);
  assert.deepEqual(W({ turn_at: null }, false), none); // 서버는 false 를 빼고 싣는다(omitempty)
  assert.deepEqual(W({ turn_at: null, at_unknown: "true" }, false), none); // 불리언 true 만 표지다
  assert.deepEqual(W({ turn_at: null, at_unknown: false }, true), unk); // 축 실패는 표지와 무관하게 미확인
  assert.deepEqual(W({ turn_at: "2026-01-01T22:00:00Z", at_unknown: true }, false), { n: "2", unit: "시간", cls: "" }); // 잰 것은 잰 대로
  // 같은 규칙이 행(rowView)과 칸반 카드(cardWhen)에 그대로 선다.
  const c = { id: "a", title: "t", column: "owner", owner_state: "todo", turn_at: null };
  assert.deepEqual(J(P.rowView({ ...c, at_unknown: true }, now, false, "https://b.example/")).wait, unk);
  assert.deepEqual(J(P.rowView(c, now, false, "https://b.example/")).wait, none);
  assert.deepEqual(J(P.cardWhen({ ...c, at_unknown: true }, now, false)), { t: P.UNKNOWN, sr: "", cls: "unk" });
  assert.deepEqual(J(P.cardWhen({ ...c, at_unknown: false }, now, false)), { t: "", sr: "", cls: "" });
  assert.deepEqual(J(P.cardWhen(c, now, false)), { t: "", sr: "", cls: "" });
});

test("liveNow 는 받은 서버 시각에 받은 뒤 흐른 시간을 더한다 - 그래서 기다림이 다음 갱신까지 받은 때에 멈추지 않는다", () => {
  const at = "2026-01-02T00:00:00.000Z", recv = 1000000;
  assert.equal(P.liveNow(at, recv, recv), at);
  assert.equal(P.liveNow(at, recv, recv + 90 * 1000), "2026-01-02T00:01:30.000Z");
  assert.equal(P.liveNow(at, recv, recv - 5000), at); // 브라우저 시계가 뒤로 가도 앞 시각보다 이르지 않다
  assert.equal(P.liveNow(at, NaN, recv), at);
  assert.equal(P.liveNow("x", recv, recv + 1), "x");
  // 받은 때 3초였던 행이 4분 뒤에는 4분이다(응답 시각 그대로면 3초에 멈춘다).
  const turn = "2026-01-01T23:59:57.000Z";
  assert.deepEqual(J(P.waitCell({ turn_at: turn }, P.liveNow(at, recv, recv), false)), { n: "", unit: "방금", cls: "" });
  assert.deepEqual(J(P.waitCell({ turn_at: turn }, P.liveNow(at, recv, recv + 4 * 60000), false)), { n: "4", unit: "분", cls: "" });
});

test("nextAction 은 행의 다음 행동이다 - 결정(추천 · 갈림 · 추천 없음) · 선택 · 사람 첫 줄(외 N줄) · 요약 · 빈 것", () => {
  const A = (c) => J(P.nextAction(c));
  assert.deepEqual(A({ decision: { recommended: "2,500원", split: true, options: [{}, {}] } }), { em: "추천 2,500원", t: "의견 갈림" });
  assert.deepEqual(A({ decision: { recommended: "둔다", split: false, options: [{}] } }), { em: "추천 둔다", t: "" });
  assert.deepEqual(A({ decision: { recommended: "", options: [{}, {}, {}] } }), { em: "3개 보기 중 하나", t: "추천 없음" });
  assert.deepEqual(A({ decision: { recommended: "", options: [] } }), { em: "", t: "추천 없음" });
  assert.deepEqual(A({ choices: ["A", "B"], owner: ["x"] }), { em: "2개 보기 중 하나", t: "" });
  assert.deepEqual(A({ choices: [], owner: ["첫 줄"], summary: "요약" }), { em: "", t: "첫 줄" });
  assert.deepEqual(A({ choices: [], owner: ["첫 줄", "둘째", "셋째"], summary: "요약" }), { em: "", t: "첫 줄 외 2줄" });
  assert.deepEqual(A({ summary: "요약" }), { em: "", t: "요약" });
  assert.deepEqual(A({}), { em: "", t: "" });
});

test("mineRows 는 내 할 일만(열과 무관), 오래 기다린 것부터 - 진입 시각 없는 카드는 뒤, 같으면 서버 순서", () => {
  const cards = [
    { id: "a", my_turn: "todo", turn_at: "2026-01-01T10:00:00Z" },
    { id: "b", my_turn: "back", turn_at: null },
    { id: "c", my_turn: "todo", turn_at: null },
    { id: "d", my_turn: "todo", column: "running", turn_at: "2026-01-01T08:00:00Z" }, // 선점된 내 할 일도 행이고 제 기다림 순서에 선다
    { id: "e", my_turn: "", turn_at: "2026-01-01T01:00:00Z" },
    { id: "f", my_turn: "todo", turn_at: "2026-01-01T10:00:00Z" },
    { id: "g", my_turn: "todo" },
  ];
  assert.deepEqual(J(P.mineRows(cards).map((c) => c.id)), ["d", "a", "f", "c", "g"]);
  assert.deepEqual(J(P.mineRows(null)), []);
});

test("rowView 는 행 하나의 그림이다 - 기다림 · 상태 칸 · 다음 행동 · 바로 가기 · 열기 단추 이름에 제목", () => {
  const now = "2026-01-02T00:00:00Z", page = "https://board.example/";
  const c = { id: "x", project: "p", title: "키 갱신", column: "running", owner_state: "todo", my_turn: "todo", owner: ["갱신", "확인"],
    turn_at: "2026-01-01T22:00:00Z", previews: ["https://g.example/"] };
  const r = J(P.rowView(c, now, false, page));
  assert.deepEqual(r.wait, { n: "2", unit: "시간", cls: "" });
  assert.deepEqual(r.slot, { t: "할 일", cls: "" });
  assert.equal(r.title, "키 갱신");
  assert.deepEqual(r.act, { em: "", t: "갱신 외 1줄" });
  assert.deepEqual(r.links, J(P.quickLinks(c, page)));
  assert.equal(r.links.length, 1);
  assert.equal(r.open, "열기: 키 갱신");
  assert.deepEqual(J(P.rowView({ ...c, turn_at: null }, now, true, page)).wait, { n: "", unit: P.UNKNOWN, cls: "unk" });
});

test("stripCounts · stripView 는 띠다 - 모두 거르기 전 수(counts), 키가 없으면 미확인(0 이 아니다), 0 은 흐림, 눌림은 하나의 상태", () => {
  const counts = { waiting: 13, owner: 6, running: 4, done: 6, blocked: 0, mine: 2 };
  assert.deepEqual(J(P.stripCounts({ cards: [], counts })), { mine: 2, owner: 6, blocked: 0, running: 4, waiting: 13, done: 6 });
  assert.deepEqual(J(P.stripCounts({ cards: [{ my_turn: "todo" }], counts: { waiting: 1, owner: 0, running: 0, done: 0 } })),
    { mine: null, owner: 0, blocked: null, running: 0, waiting: 1, done: 0 }); // 받은 카드에서 세지 않는다(거른 뒤 수가 아니다)
  assert.deepEqual(J(P.STRIP_KEYS), ["mine", "owner", "blocked", "running", "waiting", "done"]);
  const V = (v, s, phone) => J(P.stripView(v, s, !!phone));
  assert.deepEqual(V({ counts }, { mine: true, stripCol: "" }), {
    mine: { b: "2", zero: false, pressed: true }, owner: { b: "6", zero: false, pressed: false }, blocked: { b: "0", zero: true, pressed: null },
    running: { b: "4", zero: false, pressed: false }, waiting: { b: "13", zero: false, pressed: false }, done: { b: "6", zero: false, pressed: false } });
  // 데스크톱: 띠로 고른 열(stripCol)만 눌린다. 폰: 보이는 열(colOn - 열 탭 phoneCol, 없으면 사람 차례)이 눌린다 - 두 상태는 따로다.
  // 내 차례 화면이면 열 띠는 눌리지 않는다.
  const all = V({ counts }, { mine: false, stripCol: "running", phoneCol: "waiting" });
  assert.deepEqual([all.mine.pressed, all.owner.pressed, all.running.pressed, all.waiting.pressed, all.done.pressed], [false, false, true, false, false]);
  const ph = V({ counts }, { mine: false, stripCol: "running", phoneCol: "waiting" }, true);
  assert.deepEqual([ph.owner.pressed, ph.running.pressed, ph.waiting.pressed], [false, false, true]);
  const first = V({ counts }, { mine: false, stripCol: "", phoneCol: "" }, true);
  assert.deepEqual([first.mine.pressed, first.owner.pressed, first.running.pressed], [false, true, false]); // 폰 첫 열은 사람 차례
  assert.equal(V({ counts }, { mine: false, stripCol: "", phoneCol: "" }).owner.pressed, false); // 데스크톱은 고른 열이 없다
  assert.equal(V({ counts }, { mine: true, stripCol: "running" }).running.pressed, false);
  assert.equal(V({ counts }, { mine: true, stripCol: "", phoneCol: "running" }, true).running.pressed, false);
  assert.equal(V({ counts }, { mine: true, stripCol: "" }, true).owner.pressed, false);
  // 축을 못 읽은 수(키 없음)는 미확인 - 0 · 흐림이 아니다.
  const unk = V({ counts: { waiting: 0, owner: 0, running: 0, done: 0 } }, { mine: true, stripCol: "" });
  assert.deepEqual(unk.blocked, { b: P.UNKNOWN, zero: false, pressed: null });
  assert.deepEqual(unk.mine, { b: P.UNKNOWN, zero: false, pressed: true });
  assert.deepEqual(unk.waiting, { b: "0", zero: true, pressed: false });
  // 응답이 없으면(프로젝트를 바꾼 즉시) 빈 글.
  assert.deepEqual(V(null, { mine: false, stripCol: "" }).running, { b: "", zero: false, pressed: false });
});

test("colOn 은 폰 칸반에 보이는 열이다 - 열 탭이 고른 열(phoneCol), 없으면 사람 차례, 내 차례 화면이면 열이 없다, 데스크톱 띠 열과 무관", () => {
  assert.equal(P.colOn({ mine: false, phoneCol: "", stripCol: "" }), "owner");
  assert.equal(P.colOn({ mine: false, phoneCol: "done", stripCol: "" }), "done");
  assert.equal(P.colOn({ mine: false, phoneCol: "", stripCol: "running" }), "owner");
  assert.equal(P.colOn({ mine: true, phoneCol: "done" }), "");
  assert.equal(P.colOn({ mine: true, phoneCol: "" }), "");
});

test("themeOf 는 그릴 판이다 - 고른 판(저장 값 light · dark)이 먼저, 그 밖(없음 · 빈 값 · 모르는 값)은 시스템 설정 · themeChoice 는 눌린 밝기 단추", () => {
  const cases = [[null, true, "light"], [null, false, "dark"], ["light", false, "light"], ["dark", true, "dark"], ["x", true, "light"], ["", false, "dark"],
    [undefined, true, "light"], ["Light", false, "dark"], ["system", true, "light"]];
  for (const [stored, sys, want] of cases) assert.equal(P.themeOf(stored, sys), want, JSON.stringify([stored, sys]));
  assert.deepEqual([null, undefined, "", "x", "system", "LIGHT", "light", "dark"].map((v) => P.themeChoice(v)),
    ["system", "system", "system", "system", "system", "system", "light", "dark"]);
});

test("stripPress · stripReset: 폰 열 탭은 열만 바꾸고 거르기를 두며, 거르기가 바뀌어도 고른 열을 지킨다", () => {
  const P2 = (k, s, phone) => J(P.stripPress(k, s, phone));
  // 폰 · 전체 보기(거르기 · 저장된 보기를 켠 채): 열 탭은 탭을 안 바꾸고(tab null - 거르기를 안 지운다) 보이는 열만.
  const filtered = { mine: false, phoneCol: "", stripCol: "", q: "배포", tab: "v1" };
  for (const k of ["owner", "running", "waiting", "done"]) {
    assert.deepEqual(P2(k, filtered, true), { tab: null, stripCol: "", phoneCol: k, go: "" }, k);
  }
  assert.equal(filtered.q, "배포"); // 상태를 고치지 않는다(부르는 쪽이 받은 값만 둔다)
  // 그 열이 colOn 이다 - 거르기가 열을 정해도(column=running) 고른 열이 보인다.
  const s1 = { ...filtered, ...P2("running", filtered, true) };
  assert.equal(P.colOn(s1), "running");
  // 거르기를 바꾸면(stripReset - refilter · 주소 삼기) 데스크톱 띠 열은 비고 폰 열은 남는다.
  assert.deepEqual(J(P.stripReset({ ...s1, stripCol: "done" })), { stripCol: "", phoneCol: "running" });
  assert.equal(P.colOn({ ...s1, ...J(P.stripReset(s1)), q: "다른 검색" }), "running");
  // 폰이라도 내 차례 화면(열이 없다)의 열 띠 · 내 차례 · 막힘 띠는 고정 탭으로 간다(stripTarget) - 열 띠면 폰 열도 그 열.
  assert.deepEqual(P2("waiting", { mine: true, phoneCol: "done", stripCol: "" }, true), { tab: 1, stripCol: "waiting", phoneCol: "waiting", go: "waiting" });
  assert.deepEqual(P2("mine", s1, true), { tab: 0, stripCol: "", phoneCol: "running", go: "" });
  assert.deepEqual(P2("blocked", s1, true), { tab: 0, stripCol: "", phoneCol: "running", go: "blocked" });
  // 데스크톱은 열 띠도 고정 탭(전체 - 띠의 수가 거르기 전 수다)이고 그 열이 띠 열 · 폰 열이다.
  assert.deepEqual(P2("done", filtered, false), { tab: 1, stripCol: "done", phoneCol: "done", go: "done" });
});

test("labelChip 은 fires 날만 「M/D 다시 봄」이고 tickler · 그 밖 꼬리표 · 꼴이 틀린 날은 카드에 안 보인다", () => {
  assert.deepEqual(J(P.labelChip("fires:2026-12-14")), { t: "12/14 다시 봄", cls: "" });
  assert.deepEqual(J(P.labelChip("fires:2027-01-05")), { t: "1/5 다시 봄", cls: "" });
  for (const l of ["tickler", "status:human", "bug", "fires:", "fires:2026-12", "fires:2026-12-14x", "xfires:2026-12-14", "", null, undefined]) {
    assert.equal(P.labelChip(l), null, String(l));
  }
});

test("cardChips 는 칩 둘까지다 - 차례 막힘 · 종료 선언 · 다시 봄 · 보낸 알림, 상태 칸이 이미 막힘이면 막힘 칩은 없다", () => {
  const C = (c, sent) => J(P.cardChips({ id: "a", column: "waiting", ...c }, sent || null));
  assert.equal(P.CARD_CHIPS, 2);
  assert.deepEqual(C({}), []);
  assert.deepEqual(C({ labels: ["tickler", "fires:2026-12-14", "bug"] }), [{ t: "12/14 다시 봄", cls: "" }]);
  assert.deepEqual(C({ blocked: true }), []); // 대기 열의 막힌 카드는 상태 칸이 막힘이다 - 칩으로 두 번 말하지 않는다
  assert.deepEqual(C({ column: "owner", owner_state: "todo", owner: ["키"], blocked: true }), [{ t: "막힘", cls: "bad" }]);
  assert.deepEqual(C({ blocked: null, close_declared: { Done: 1, Dropped: 1 } }), [{ t: "종료 선언 2", cls: "bad" }]);
  const sent = { cards: { a: "unread" } };
  assert.deepEqual(C({ labels: ["fires:2026-12-14"] }, sent), [{ t: "12/14 다시 봄", cls: "" }, { t: "안 읽힘", cls: "turn" }]);
  // 넷이 다 있으면 앞 둘(차례 그대로) - 막힘 · 종료 선언.
  assert.deepEqual(C({ column: "owner", owner_state: "todo", blocked: true, close_declared: { Done: 1 }, labels: ["fires:2026-12-14"] }, sent),
    [{ t: "막힘", cls: "bad" }, { t: "종료 선언 1", cls: "bad" }]);
  assert.deepEqual(C({ close_declared: { Done: 1 }, labels: ["fires:2026-12-14", "fires:2026-12-20"] }, sent),
    [{ t: "종료 선언 1", cls: "bad" }, { t: "12/14 다시 봄", cls: "" }]);
});

test("cardWhen 은 카드 위 줄 오른쪽의 때다 - 할 일은 기다림(화면 읽기 글 「기다림 」이 앞선다), 돌아간 것 · 끝남 · 대기는 나이, 진행 중은 빈칸", () => {
  const now = "2026-01-02T00:00:00Z", W = (c, unk) => J(P.cardWhen(c, now, unk));
  assert.deepEqual(W({ column: "owner", owner_state: "todo", turn_at: "2026-01-01T22:00:00Z" }), { t: "2시간", sr: "기다림 ", cls: "" });
  assert.deepEqual(W({ column: "running", owner_state: "todo", turn_at: "2026-01-01T23:20:00Z" }), { t: "40분", sr: "기다림 ", cls: "" }); // 선점된 할 일도 기다림
  assert.deepEqual(W({ column: "owner", owner_state: "todo", turn_at: "2026-01-01T23:59:30Z" }), { t: "방금", sr: "", cls: "" });
  assert.deepEqual(W({ column: "owner", owner_state: "todo", turn_at: null }, true), { t: P.UNKNOWN, sr: "", cls: "unk" });
  assert.deepEqual(W({ column: "owner", owner_state: "todo", turn_at: null }, false), { t: "", sr: "", cls: "" });
  assert.deepEqual(W({ column: "owner", owner_state: "back", back_at: "2026-01-01T23:57:00Z", turn_at: "2025-12-01T00:00:00Z" }), { t: "3분 전", sr: "", cls: "" });
  assert.deepEqual(W({ column: "done", state: "done", closed_at: "2025-12-30T00:00:00Z", created_at: "2025-01-01T00:00:00Z" }), { t: "3일 전", sr: "", cls: "" });
  assert.deepEqual(W({ column: "done", state: "dropped", owner_state: "todo", turn_at: "2026-01-01T22:00:00Z", closed_at: "2026-01-01T23:00:00Z" }),
    { t: "1시간 전", sr: "", cls: "" }); // 끝남이 먼저
  assert.deepEqual(W({ column: "waiting", created_at: "2025-12-25T00:00:00Z" }), { t: "8일 전", sr: "", cls: "" });
  assert.deepEqual(W({ column: "running", created_at: "2025-12-25T00:00:00Z" }), { t: "", sr: "", cls: "" });
});

test("cardView 는 전체 칸반 카드 한 장이다 - 상태 칸 · 때 · 다음 행동 · 작업 줄 · 남의 담당 · 칩, 끝남은 제목 · 때 · 버림만", () => {
  const now = "2026-01-02T00:00:00Z", me = { account: { id: "u1", login: "me", name: "나" } };
  const V = (c, viewer, sent) => J(P.cardView({ id: "a", title: "제목", people: {}, ...c }, now, false, viewer === undefined ? me : viewer, sent || null));
  // 사람 차례 결정 카드: 추천이 다음 행동, 내 담당이면 담당 줄 없음.
  const dec = V({ column: "owner", owner_state: "todo", turn_at: "2026-01-01T23:00:00Z", decision: { recommended: "B", split: true, options: [{}, {}] },
    people: { assignee: { id: "u1", login: "me", name: "나" } }, labels: ["status:human"] });
  assert.deepEqual(dec, { done: false, title: "제목", when: { t: "1시간", sr: "기다림 ", cls: "" }, slot: { t: "고를 것", cls: "" },
    act: { em: "추천 B", t: "의견 갈림" }, work: null, who: "", chips: [] });
  // 사람: 줄 카드 - 첫 줄이 제목 바로 아래(다음 행동), 남이 맡았으면 「담당 OO」.
  const hum = V({ column: "owner", owner_state: "todo", owner: ["키 갱신", "둘째"], summary: "요약", people: { assignee: { id: "u2", login: "kim", name: "김" } } });
  assert.deepEqual([hum.slot.t, hum.act, hum.who], ["할 일", { em: "", t: "키 갱신 외 1줄" }, "담당 김"]);
  // 계정 없는 로그인은 누가 나인지 모른다 - 담당자가 있으면 늘 말한다. 사람 차례가 아닌 카드에 담당이 없으면 빈 글.
  assert.equal(V({ column: "waiting", people: { assignee: { id: "u1", login: "me" } } }, null).who, "담당 me");
  assert.equal(V({ column: "waiting", people: { assignee: { id: "u1", login: "me" } } }, { account: null }).who, "담당 me");
  assert.equal(V({ column: "waiting", people: { assignee: null } }).who, "");
  // 사람 차례 할 일의 담당: 없음 ≠ 모름 - 담당이 없으면 「담당 없음」, 원장에서 못 읽었으면(unfilled assignee) 「담당 미확인」, 내 담당이면 빈 글.
  // 선점돼 진행 중 열에 있는 할 일도 같다. 돌아간 것은 조정자 몫이라 말하지 않는다.
  assert.equal(V({ column: "owner", owner_state: "todo", people: { assignee: null, unfilled: [] } }).who, "담당 없음");
  assert.equal(V({ column: "owner", owner_state: "todo", people: { assignee: null, unfilled: ["author", "assignee"] } }).who, "담당 " + P.UNKNOWN);
  assert.equal(V({ column: "running", owner_state: "todo", people: { assignee: null } }).who, "담당 없음");
  assert.equal(V({ column: "owner", owner_state: "todo", people: { assignee: { id: "u1", login: "me" } } }).who, "");
  assert.equal(V({ column: "owner", owner_state: "back", people: { assignee: null } }).who, "");
  assert.equal(V({ column: "waiting", people: { assignee: null, unfilled: ["assignee"] } }).who, "");
  // 진행 중: 작업 줄(workLine 그대로), 때는 빈칸, 다음 행동은 요약.
  const run = V({ column: "running", summary: "타일 고치기", people: { worker: { signal_at: "2026-01-01T23:57:00Z" } } });
  assert.deepEqual([run.slot, run.when.t, run.act, run.work], [{ t: "작업 중", cls: "run" }, "", { em: "", t: "타일 고치기" },
    { t: "작업 중 · 신호 3분 전", stale: false, unk: false }]);
  assert.equal(V({ column: "running", people: { worker: { signal_at: "2026-01-01T22:00:00Z" } } }).work.stale, true);
  // 돌아간 것: 반영됨 · 마지막 판단 줄(옛 추천이 아니라 한 일).
  const back = V({ column: "owner", owner_state: "back", decision: { recommended: "B", options: [{}] }, last_judgment: { line: "고름: B" } });
  assert.deepEqual([back.slot.t, back.act], ["반영됨", { em: "", t: "고름: B" }]);
  assert.deepEqual(V({ column: "owner", owner_state: "back" }).act, { em: "", t: "" });
  // 끝남: 제목 · 때 · 버림 · 가족 칩만(다음 행동 · 작업 줄 · 담당 · 칩 없음). 닫힌 부모의 「후속 N개 열림」은 끝남 카드에도 남는다(닫힌 일 뒤에 남은 일).
  assert.deepEqual(V({ column: "done", state: "dropped", closed_at: "2025-12-30T00:00:00Z", summary: "x", people: { assignee: { id: "u2", login: "kim" } } }),
    { done: true, title: "제목", when: { t: "3일 전", sr: "", cls: "" }, dropped: true, family: [] });
  assert.deepEqual(V({ column: "done", state: "done", closed_at: "2025-12-30T00:00:00Z", family: { children: { open: 2, total: 3 } } }).family,
    [{ t: "후속 2개 열림", cls: "" }]);
  assert.equal(V({ column: "done", state: "done", closed_at: "2025-12-30T00:00:00Z" }).dropped, false);
  // 칩은 cardChips 그대로(보낸 알림 집계를 넘긴다).
  assert.deepEqual(V({ column: "waiting", labels: ["fires:2026-12-14"] }, me, { cards: { a: "waiting" } }).chips,
    [{ t: "12/14 다시 봄", cls: "" }, { t: "전달 대기", cls: "bad" }]);
});

test("stripTarget 은 띠를 누른 뒤 갈 곳이다 - 한 규칙: 거르기 없는 고정 탭(내 차례 · 막힘은 첫 탭, 열은 전체)과 그 자리", () => {
  assert.deepEqual(J(P.stripTarget("mine")), { tab: 0, go: "", col: "" });
  assert.deepEqual(J(P.stripTarget("blocked")), { tab: 0, go: "blocked", col: "" });
  for (const k of ["running", "waiting", "done", "owner"]) assert.deepEqual(J(P.stripTarget(k)), { tab: 1, go: k, col: k }, k);
  assert.equal(J(P.FIXED_TABS)[0].name, "내 차례");
  assert.equal(J(P.FIXED_TABS)[1].name, "전체");
});

test("blockedAddress 는 막힘 「외 N장」의 길이다 - 대시보드 막힘 타일과 같은 열린 카드 표(마지막 판단 늦은 차례)", () => {
  assert.deepEqual(J(P.blockedAddress("p 1")), [["project", "p 1"], ["column", "waiting"], ["column", "running"], ["column", "owner"], ["view", "all"],
    ["sort", "-last_judgment"], ["page", "table"]]);
});

test("glancePanels 는 아래 판 둘이다 - 시각 · 모름 줄 · 잘린 목록의 외 N장 · 판 머리 수 · 내 돌아간 카드는 거르기 전 glance.my_answered 에서", () => {
  const now = "2026-01-02T00:00:00Z", at = (m) => new Date(Date.parse(now) - m * 60000).toISOString();
  const line = (id, m, l) => ({ id, title: "제목 " + id, column: "x", at: at(m), line: l || "" });
  const v = {
    at: now, counts: { running: 7, blocked: 2, answered: 9 },
    glance: { running: [line("r1", 3, "요약")], blocked: [line("b1", 120, "막힘 줄"), line("b2", 5)], answered: [line("o1", 1, "남의 것"), line("m1", 9, "내 노트")],
      my_answered: [line("m1", 9, "내 노트"), line("m2", 600)] }, // m2 는 프로젝트 최근 5장 밖의 내 카드
    cards: [],
  };
  const p = J(P.glancePanels(v));
  // 판은 받은(거른) 카드와 무관하다 - 검색어가 내 카드를 거른 답(cards 에 다른 카드 · 빈 목록)에서도 줄 id 가 같다.
  const ids = (x) => x.stop.rows.concat(x.run.rows).map((r) => r.id || r.t);
  for (const cards of [[{ id: "zz", title: "딴 카드", my_turn: "back", back_at: at(1) }], [{ id: "m1", my_turn: "back", back_at: at(9) }]]) {
    assert.deepEqual(ids(J(P.glancePanels({ ...v, cards }))), ids(p));
  }
  // 이미 본 id 는 Set 으로 거른다 - Object 원형의 이름(constructor · toString)인 id 도 남의 카드로 한 번 보인다.
  const proto = J(P.glancePanels({ at: now, counts: { running: 0, blocked: 0, answered: 2 }, glance: { running: [], blocked: [], answered: [line("constructor", 1), line("toString", 2)], my_answered: [] } }));
  assert.deepEqual(proto.stop.rows.map((r) => r.id), ["constructor", "toString"]);
  assert.equal(proto.stop.head, "2");
  assert.deepEqual(p.run, { head: "1 / 7", rows: [
    { id: "r1", title: "제목 r1", line: "요약", slot: { t: "작업 중", cls: "run" }, when: "3분 전" },
    { more: true, t: "외 6장 보기", go: "running" }] });
  assert.equal(p.stop.head, "5 / 11"); // 막힘 2/2 + 반영됨 3/9
  assert.deepEqual(p.stop.rows, [
    { id: "b1", title: "제목 b1", line: "막힘 줄", slot: { t: "막힘", cls: "stop" }, when: "2시간" }, // 막힌 지 얼마(since - 「전」이 없다)
    { id: "b2", title: "제목 b2", line: "", slot: { t: "막힘", cls: "stop" }, when: "5분" },
    { id: "m1", title: "제목 m1", line: "내 노트", slot: { t: "반영됨", cls: "read" }, when: "9분 전" }, // 내 것 먼저, 늦은 것부터
    { id: "m2", title: "제목 m2", line: "", slot: { t: "반영됨", cls: "read" }, when: "10시간 전" },
    { id: "o1", title: "제목 o1", line: "남의 것", slot: { t: "반영됨", cls: "read" }, when: "1분 전" }, // 남의 것(m1 은 겹쳐 한 번만)
    { more: true, t: "외 6장 보기", go: "owner" }]);
  // 다 보이면 머리는 전체 수, 외 N장 줄이 없다. 비면 줄이 없다(판째 안 그린다 - 부르는 쪽).
  const full = J(P.glancePanels({ at: now, counts: { running: 1, blocked: 0, answered: 0 }, glance: { running: [line("r1", 3)], blocked: [], answered: [] }, cards: [] }));
  assert.equal(full.run.head, "1");
  assert.equal(full.run.rows.length, 1);
  assert.deepEqual(full.stop, { head: "0", rows: [] });
  // 목록을 못 읽었으면(null) 모름 줄 - 빈 목록으로 접지 않는다. 전체를 모르면 머리가 빈 글이다. 돌아간 때를 모르면 내 것도 모름이다(서버가
  // my_answered 도 null - 순서를 지어 내지 않는다).
  const unk = J(P.glancePanels({ at: now, counts: { running: 0 }, glance: { running: [], blocked: null, answered: null, my_answered: null } }));
  assert.deepEqual(unk.stop.rows.map((r) => r.unk ? r.t : r.id), [P.GLANCE_UNK.blocked, P.GLANCE_UNK.answered]);
  assert.equal(unk.stop.head, "");
  assert.deepEqual(unk.run, { head: "0", rows: [] });
  // 한눈이 통째로 없으면 셋 다 모름이다.
  const none = J(P.glancePanels({ at: now, counts: {}, cards: [] }));
  assert.deepEqual(none.run.rows, [{ unk: true, t: P.GLANCE_UNK.run }]);
  assert.deepEqual(none.stop.rows.map((r) => r.t), [P.GLANCE_UNK.blocked, P.GLANCE_UNK.answered]);
});

test("focusSig · focusPick: 아래 판 줄 · 칸반 카드의 초점은 판 id + 카드 id 로 돌아온다 - 상대 시각 글이 바뀌어도", () => {
  const h = (o) => ({ id: "", write: null, choice: null, opt: null, card: null, cls: "", panel: "", ...o });
  const run = P.focusSig(h({ card: "a", cls: "mini", panel: "glance-run" })), stop = P.focusSig(h({ card: "a", cls: "mini", panel: "glance-stop" }));
  assert.notEqual(run, stop); // 같은 카드가 두 판에 있어도 누른 그 판으로
  assert.notEqual(P.focusSig(h({ card: "a", cls: "card" })), P.focusSig(h({ card: "b", cls: "card" })));
  assert.equal(P.focusSig(h({ id: "x", card: "a" })), "#x");
  assert.equal(P.focusSig(h({ write: "note", choice: "B" })), "w:note\nB");
  assert.equal(P.focusSig(h({ opt: "2" })), "o:2");
  // 집이 곧 단추(self)면 글을 대조하지 않는다 - 「막힘 · 제목 · 1분 전」이 「2분 전」이 되어도 그 단추다.
  assert.equal(P.focusPick(["반영됨제목2분 전"], 0, "반영됨제목1분 전", true), 0);
  assert.equal(P.focusPick([], 0, "x", true), -1);
  // 집 안의 단추(행의 「열기」 · 서랍 단추)는 같은 자리의 같은 글, 아니면 같은 글의 첫 것, 없으면 -1.
  assert.equal(P.focusPick(["링크", "열기"], 1, "열기", false), 1);
  assert.equal(P.focusPick(["열기", "링크"], 1, "열기", false), 0);
  assert.equal(P.focusPick(["링크"], 1, "열기", false), -1);
});

test("영어 화면의 최종 표시값 - 시간 글(since · ago · 기다림 · 아래 판 · 카드 때)이 영어 관례(2m · 2m ago)이고, 하나는 단수, 담당 없음 · 미확인", () => {
  const now = "2026-01-02T00:00:00Z", m2 = "2026-01-01T23:58:00Z";
  assert.equal(E.since(m2, now), "2m");
  assert.equal(E.ago(m2, now), "2m ago");
  assert.equal(E.ago("2026-01-01T21:00:00Z", now), "3h ago");
  assert.equal(E.ago("2025-12-30T00:00:00Z", now), "3d ago");
  assert.equal(E.since("2026-01-01T23:59:30Z", now), "30s");
  assert.deepEqual(J(E.waitCell({ turn_at: m2 }, now, false)), { n: "2", unit: "m", cls: "" });
  assert.deepEqual(J(E.waitCell({ turn_at: "2026-01-01T23:59:30Z" }, now, false)), { n: "", unit: "just now", cls: "" });
  assert.deepEqual(J(E.waitCell({ turn_at: null, at_unknown: true }, now, false)), { n: "", unit: "unknown", cls: "unk" });
  assert.deepEqual(J(E.cardWhen({ column: "owner", owner_state: "todo", turn_at: m2 }, now, false)), { t: "2m", sr: "Waiting ", cls: "" });
  assert.equal(E.cardWhen({ column: "owner", owner_state: "back", back_at: m2 }, now, false).t, "2m ago");
  const g = J(E.glancePanels({ at: now, counts: { running: 1, blocked: 1, answered: 1 },
    glance: { running: [{ id: "r", title: "r", at: m2 }], blocked: [{ id: "b", title: "b", at: m2 }], answered: [{ id: "a", title: "a", at: m2 }], my_answered: [] } }));
  assert.deepEqual([g.run.rows[0].when, g.stop.rows[0].when, g.stop.rows[1].when], ["2m ago", "2m", "2m ago"]);
  assert.equal(E.childText("open", { open: 1, total: 2 }), "1 subtask left");
  assert.equal(E.childText("open", { open: 3, total: 4 }), "3 subtasks left");
  assert.equal(E.childText("done", { open: 1, total: 2 }), "1 follow-up open");
  assert.equal(E.childText("done", { open: 2, total: 2 }), "2 follow-ups open");
  assert.equal(E.assigneeNote({ column: "owner", owner_state: "todo", people: { assignee: null, unfilled: [] } }, null), "No assignee");
  assert.equal(E.assigneeNote({ column: "owner", owner_state: "todo", people: { assignee: null, unfilled: ["assignee"] } }, null), "Assignee unknown");
});

test("영어 화면의 작업 줄 · 단위 표 · 대시보드 글 - 틀 리터럴 통째로 옮겨 한글이 안 남는다", () => {
  const now = "2026-01-02T00:00:00Z";
  // 작업 줄(workLine): 신호 때 · 끊김 · 미확인 · 맡김
  assert.equal(E.workLine({ signal_at: "2026-01-01T23:57:00Z" }, now).t, "Working · signal 3m ago");
  assert.equal(E.workLine({ dispatched: true, signal_at: "2026-01-01T23:59:50Z" }, now).t, "Handed to a worker · signal 10s ago");
  assert.equal(E.workLine({ signal_at: "2026-01-01T21:20:00Z" }, now).t, "Signal lost · 2h");
  assert.equal(E.workLine({}, now).t, "Working · signal unknown");
  // 단위 표(UNIT) 하나가 since · durText · 축 단위 · 기간 칸을 다 옮긴다
  assert.deepEqual(J(E.UNIT), { s: "s", m: "m", h: "h", d: "d", ago: " ago" });
  assert.deepEqual([E.durText(30), E.durText(600), E.durText(7260), E.durText(null)], ["30s", "10m", "2h 1m", "no answer"]);
  assert.deepEqual([E.durUnit(60).name, E.durUnit(600).name, E.durUnit(9000).name], ["s", "m", "h"]);
  assert.deepEqual(J(E.dashDayOptions(14)).map((o) => o.label), ["7d", "14d", "30d", "90d"]);
  assert.deepEqual([E.spanText("6h"), E.spanText("7d")], ["6h", "7d"]);
  // 대시보드 응답 시간 · 끝낸 일 (수는 틀의 N - 하나 · 여럿이 같은 꼴)
  assert.equal(E.turnLine({ entries: 1, answered: 1, waiting: 0, unanswered: 0, p50: 600, p90: 600 }),
    "1 entered · 1 answered · 0 waiting now · 0 ended unanswered · Typical 10m · Slow 10m");
  assert.equal(E.turnLine({ entries: 3, answered: 2, unanswered: 1, p50: 600, p90: 3000 }), "3 entered · 2 answered · 1 unanswered · Typical 10m · Slow 50m");
  assert.equal(E.TURN_NONE, "No answers yet");
  assert.equal(E.landingLine(3, 1), "3 finished · 1 outside the filter");
  const v = dashView();
  assert.deepEqual(J(E.chartTip("turns", v, 1)), ["1/1", "2 answered", "Typical 10m", "Slow 50m"]);
  assert.deepEqual(J(E.chartTip("turns", v, 0)), ["12/31", "No answered turns"]);
  assert.deepEqual(J(E.chartTip("landings", v, 2)), ["1/2", "1 finished"]);
  assert.deepEqual(J(E.chartTable("turns", v)).head, ["Day", "Answered", "Typical", "Slow"]);
  assert.deepEqual(J(E.chartTable("landings", v)).head, ["Day", "Finished"]);
});

test("kindText 는 판단 종류의 한국어 이름이다 - 모르는 종류는 그대로, 비면 「판단」", () => {
  assert.equal(P.kindText("decision"), "결정");
  assert.equal(P.kindText("handoff"), "넘김");
  assert.equal(P.kindText("blocked"), "막힘");
  assert.equal(P.kindText("새종류"), "새종류");
  assert.equal(P.kindText(""), "판단");
  assert.equal(P.kindText(undefined), "판단");
  assert.equal(P.pointLabel({ kind: "judgment", judgment_kind: "rejected" }), P.kindText("rejected"));
});

// ---- 결정 화면 ----
test("결정 거르기: 주소 줄 쌍과 오가고, 계정 없음은 약속 계정 id 가 아니라 따로 싣는다", () => {
  const f = { q: "배포 창", card: "x-1", author: "a:al", from: "2026-01-05", to: "2026-01-09", offset: 60 };
  const pairs = P.decisionParams(f);
  assert.deepEqual(J(pairs), [["dq", "배포 창"], ["dcard", "x-1"], ["dauthor", "al"], ["dfrom", "2026-01-05"], ["dto", "2026-01-09"]]); // 쪽은 안 싣는다
  const m = new Map(pairs);
  assert.deepEqual(J(P.decisionFilter((k) => m.get(k))), Object.assign({}, f, { offset: 0 }));
  assert.deepEqual(J(P.decisionParams({ q: "", card: "", author: "n", from: "", to: "", offset: 0 })), [["dnone", "1"]]);
  assert.equal(P.decisionFilter((k) => ({ dnone: "1", dauthor: "al" })[k]).author, "n");
  assert.equal(P.decisionFilter((k) => ({ dauthor: "n" })[k]).author, "a:n"); // 이름이 n 인 계정도 계정이다
  const junk = P.decisionFilter((k) => ({ dfrom: "어제", dto: "2026-02-31" })[k]);
  assert.equal(junk.from, "");
  assert.equal(junk.to, ""); // 없는 날
  assert.deepEqual(J(P.decisionFilter(() => null)), { q: "", card: "", author: "", from: "", to: "", offset: 0 });
});

test("결정 읽기 주소: 빈 거르기는 안 싣고, 날짜는 지역 자정의 순간(끝은 다음 날 자정 미만)이다", () => {
  const none = { q: "", card: "", author: "", from: "", to: "", offset: 0 };
  assert.equal(P.decisionURL("p q", none), "ui/decisions.json?project=p%20q");
  const f = { q: "a&b=c", card: "x/1", author: "a:a b", from: "2026-01-05", to: "2026-01-31", offset: 30 };
  assert.equal(P.decisionURL("p", f), "ui/decisions.json?project=p&q=a%26b%3Dc&item=x%2F1&author=a%20b" +
    "&from=" + encodeURIComponent(new Date(2026, 0, 5).toISOString()) + "&to=" + encodeURIComponent(new Date(2026, 1, 1).toISOString()) + "&offset=30");
  assert.equal(P.decisionURL("p", Object.assign({}, none, { author: "n" })), "ui/decisions.json?project=p&no_author=1");
  assert.equal(P.dayAt("2026-12-31", true).getTime(), new Date(2027, 0, 1).getTime()); // 해 넘김
  assert.equal(P.dayAt("2026-02-29"), null);
  assert.equal(P.dayAt(""), null);
});

test("decisionPager: 쪽 크기 · 상한은 응답의 것이고, 상한 너머는 [다음] 대신 좁히라는 안내, 못 읽은 쪽에서도 [앞]이 간다", () => {
  const page = (offset, n, total, extra) => Object.assign({ offset, limit: 30, offset_max: 100000, total, results: new Array(n).fill({}) }, extra);
  const pg = (d, offset, step) => J(P.decisionPager(d, offset, step));
  assert.deepEqual(pg(page(0, 30, 75), 0, 0), { step: 30, prev: -1, next: 30, capped: false });
  assert.deepEqual(pg(page(30, 30, 75), 30, 30), { step: 30, prev: 0, next: 60, capped: false });
  assert.deepEqual(pg(page(60, 15, 75), 60, 30), { step: 30, prev: 30, next: -1, capped: false }); // 끝 쪽
  assert.deepEqual(pg(page(0, 0, 0), 0, 0), { step: 30, prev: -1, next: -1, capped: false });
  assert.deepEqual(pg(page(0, 20, 20, { limit: 20 }), 0, 30), { step: 20, prev: -1, next: -1, capped: false }); // 쪽 크기는 응답의 limit
  assert.deepEqual(pg(page(20, 20, 45, { limit: 20 }), 20, 30), { step: 20, prev: 0, next: 40, capped: false });
  // 상한: 총 100,021건이면 99,990 쪽 뒤의 100,020 은 서버가 안 받는다 - 다음 대신 안내.
  assert.deepEqual(pg(page(99990, 30, 100021), 99990, 30), { step: 30, prev: 99960, next: -1, capped: true });
  assert.deepEqual(pg(page(99960, 30, 100021), 99960, 30), { step: 30, prev: 99930, next: 99990, capped: false });
  assert.deepEqual(pg(page(99970, 30, 100021), 99970, 30), { step: 30, prev: 99940, next: 100000, capped: false }); // 상한 그대로는 받는다
  assert.deepEqual(pg(page(100000, 21, 100021), 100000, 30), { step: 30, prev: 99970, next: -1, capped: false }); // 끝이라 상한과 무관
  assert.deepEqual(pg(page(10, 30, 100, { offset_max: 30 }), 10, 30), { step: 30, prev: 0, next: -1, capped: true }); // 상한은 응답의 것
  // 응답 offset 이 앞선다(주소 · 상태의 offset 이 아니라 서버가 읽은 쪽).
  assert.deepEqual(pg(page(60, 30, 200), 0, 30), { step: 30, prev: 30, next: 90, capped: false });
  // 못 읽은 쪽 · 읽는 중: 지금 offset 과 마지막으로 읽은 쪽 크기로 [앞]만.
  assert.deepEqual(pg({ error: "x" }, 90, 30), { step: 30, prev: 60, next: -1, capped: false });
  assert.deepEqual(pg({ error: "x" }, 10, 30), { step: 30, prev: 0, next: -1, capped: false });
  assert.deepEqual(pg({ error: "x" }, 0, 30), { step: 30, prev: -1, next: -1, capped: false });
  assert.deepEqual(pg(null, 90, 30), { step: 30, prev: 60, next: -1, capped: false });
  assert.deepEqual(pg({ error: "x" }, 90, 0), { step: 0, prev: -1, next: -1, capped: false }); // 쪽 크기를 모르면 움직이지 않는다
  assert.deepEqual(pg(page(0, 30, 75, { limit: 0 }), 0, 30), { step: 0, prev: -1, next: -1, capped: false });
  assert.match(P.DECISION_CAPPED, /좁혀라/);
  assert.equal(P.DECISION_STEP, undefined); // 쪽 크기를 화면이 따로 들지 않는다
});

test("결정 거르기 검사 · 쪽 줄 · 쓴 사람 보기 · 카드의 결정 수", () => {
  const none = { q: "", card: "", author: "", from: "", to: "", offset: 0 };
  assert.equal(P.decisionCheck(none), "");
  assert.equal(P.decisionCheck(Object.assign({}, none, { from: "2026-01-05", to: "2026-01-05" })), ""); // 하루
  assert.match(P.decisionCheck(Object.assign({}, none, { from: "2026-01-06", to: "2026-01-05" })), /앞이다/);
  assert.match(P.decisionCheck(Object.assign({}, none, { from: "2026-13-01" })), /시작/);
  assert.equal(P.decisionPageText(0, 0, 0), "0건");
  assert.equal(P.decisionPageText(75, 30, 30), "31-60 / 총 75건");
  assert.equal(P.decisionPageText(75, 60, 15), "61-75 / 총 75건");
  assert.match(P.decisionPageText(75, 90, 0), /91번째부터는 없다/);
  const authors = [{ id: "al", person: { id: "al", login: "al", name: "앨리스" }, count: 3 }, { id: "gone", person: null, count: 2 }, { id: "", person: null, count: 1 }];
  assert.deepEqual(J(P.authorChoices(authors, "")), [{ value: "a:al", label: "앨리스 (3)" }, { value: "a:gone", label: "gone (2)" }, { value: "n", label: "계정 없음 (1)" }]);
  assert.deepEqual(J(P.authorChoices([], "a:bo")), [{ value: "a:bo", label: "bo (0)" }]); // 고른 값은 보기에 없어도 남는다
  assert.deepEqual(J(P.authorChoices(null, "n")), [{ value: "n", label: "계정 없음 (0)" }]);
  assert.equal(P.decisionCount({ project: "p", judgments: [{ Kind: "decision", Project: "p" }, { Kind: "handoff", Project: "p" },
    { Kind: "decision", Project: "q" }] }), 1); // 남의 프로젝트 결정은 이 프로젝트의 결정 화면에 안 나온다
  assert.equal(P.decisionCount({ project: "p", judgments: [] }), 0);
});

test("회수 사유는 앞뒤 공백을 걷은 룬으로 4~2000 이다(서버와 같은 수)", () => {
  assert.equal(P.REASON_MIN, 4);
  assert.equal(P.REASON_MAX, 2000);
  assert.match(P.reasonCheck(""), /비었다/);
  assert.match(P.reasonCheck("   "), /비었다/);
  assert.match(P.reasonCheck("짧다"), /짧다/);
  assert.equal(P.reasonCheck(" 세 글자 "), "");
  assert.equal(P.reasonCheck("😀😀😀😀"), ""); // 서로게이트 쌍은 룬 하나다 - UTF-16 길이로 세면 8
  assert.equal(P.reasonCheck("가".repeat(2000)), "");
  assert.match(P.reasonCheck("가".repeat(2001)), /길다/);
});

test("회수 대상은 그린 줄의 본 상태를 묶고, 본문은 묶은 그대로 싣는다", () => {
  const claim = { item: "x-1", holder: "ses-a", since: "2026-12-04T01:02:03.456789Z" };
  const t = P.claimTarget("p", claim);
  claim.holder = "ses-b"; // 묶은 뒤 다시 그려져도 묶은 값 그대로
  assert.deepEqual(J(P.recoverBody(t, "무신호 20시간")),
    { project: "p", reason: "무신호 20시간", id: "x-1", expected_holder: "ses-a", expected_since: "2026-12-04T01:02:03.456789Z" });
  assert.equal(t.path, "ui/reclaim");
  const lt = P.laneTarget("p", { row_id: 7, session_id: "ses-c", held: true });
  assert.deepEqual(J(P.recoverBody(lt, "레인이 안 풀린다")),
    { project: "p", reason: "레인이 안 풀린다", row: 7, expected_session: "ses-c", expected_held: true });
  assert.equal(lt.path, "ui/lane-release");
  const v = { project: "p", card: { id: "x-2" }, item: { State: "claimed" }, claim: { holder: "ses-d", since: "t" } };
  // 폐기는 본 점유자와 그 선점 시각을 짝으로 싣는다 - 같은 세션이 놓았다 다시 잡은 선점을 가른다.
  assert.deepEqual(J(P.recoverBody(P.dropTarget(v), "필요 없어졌다")),
    { project: "p", reason: "필요 없어졌다", id: "x-2", expected_state: "claimed", expected_holder: "ses-d", expected_since: "t" });
  // 선점 없는 카드는 「선점 없음을 봤다」(빈 글)를 싣고 시각은 안 싣는다 - 칸을 빼지 않는다.
  assert.deepEqual(J(P.dropTarget({ ...v, item: { State: "open" }, claim: null }).expected), { expected_state: "open", expected_holder: "" });
  // 대상 키는 프로젝트 · 대상으로 갈린다(초안 좌표) - 본 상태가 바뀌어도 같은 대상이면 같은 키다.
  assert.notEqual(P.claimTarget("p", { item: "x" }).key, P.claimTarget("q", { item: "x" }).key);
  assert.equal(P.claimTarget("p", { item: "x", holder: "a" }).key, P.claimTarget("p", { item: "x", holder: "b" }).key);
  assert.notEqual(P.claimTarget("p", { item: "x" }).key, P.dropTarget({ project: "p", card: { id: "x" }, item: {}, claim: null }).key);
});

test("레인 줄 행: 점유는 줄 행 단위(자원 하나라도)이고, 점유자가 줄에 없으면 어긋남이다", () => {
  assert.equal(P.laneRows(null), null);
  assert.deepEqual(J(P.laneRows({ resources: [] })), []);
  const lane = { resources: [
    { resource: "main", holder: { session_id: "a", acquired_at: "t0" },
      entries: [{ row_id: 1, session_id: "a", enqueued_at: "t0" }, { row_id: 2, session_id: "b", enqueued_at: "t1", last_signal_at: "t2" }] },
    // 줄 행 1 은 env:db 에서는 기다리지만 main 을 쥐었다 - 서버의 본 상태(held)는 행 단위다.
    { resource: "env:db", holder: { session_id: "c", acquired_at: "t0" }, entries: [{ row_id: 1, session_id: "a", enqueued_at: "t0" }] }
  ] };
  const rows = J(P.laneRows(lane));
  assert.deepEqual(rows[0].rows, [
    { row_id: 1, session_id: "a", pos: 1, enqueued_at: "t0", last_signal_at: null, held: true, holding: true },
    { row_id: 2, session_id: "b", pos: 2, enqueued_at: "t1", last_signal_at: "t2", held: false, holding: false }]);
  assert.equal(rows[0].astray, false);
  assert.deepEqual(rows[1].rows, [{ row_id: 1, session_id: "a", pos: 1, enqueued_at: "t0", last_signal_at: null, held: true, holding: false }]);
  assert.equal(rows[1].astray, true); // c 가 쥐었는데 줄에 없다
});

test("원격 랜딩 못 봄: 줄 행 · 세션 · 보고한 끝 · sha · 보고 나이와 상태 까닭을 말하고, 관측 끝이 있으면 붙인다(영어는 한글 없이)", () => {
  const now = "2026-12-01T09:05:00Z";
  const u = { row_id: 7, session_id: "s1", tip: "origin/main", sha: "a".repeat(40), reported_at: "2026-12-01T09:00:00Z", state: "pending",
    observed: "origin/main", observed_sha: "b".repeat(40) };
  const t = J(P.landUnseenText(u, now));
  assert.equal(t.head, "랜딩 보고했으나 원격에서 아직 못 봄 - 줄 행 7 · s1 · origin/main ← aaaaaaaaaaaa · 보고 5분 전");
  assert.equal(t.why, "보고 뒤 원격 끝의 조상인지 답이 아직 없다 (관측 끝 origin/main=bbbbbbbbbbbb)");
  assert.equal(P.landUnseenText({ ...u, state: "no-observation", observed: "" }, now).why, "원격 끝 관측이 없다");
  assert.equal(P.landUnseenText({ ...u, state: "새 상태", observed: "" }, now).why, "새 상태"); // 모르는 상태는 그대로
  for (const st of ["no-observation", "other-tip", "before-report", "absent", "pending"]) {
    const e = E.landUnseenText({ ...u, state: st }, now);
    assert.ok(!/[\uAC00-\uD7A3]/.test(e.head + e.why), st + ": " + e.head + " / " + e.why);
  }
});

test("원격 랜딩 못 봄 접기: 같은 까닭은 한 줄(가장 늦은 보고 + 외 N건), 까닭이 둘을 넘으면 나머지 건수를 접는다(영어는 한글 없이)", () => {
  const now = "2026-12-01T09:05:00Z";
  const mk = (i, state) => ({ row_id: i, session_id: "s" + i, tip: "origin/main", sha: "a".repeat(40), reported_at: "2026-12-01T09:00:00Z", state: state });
  const states = ["other-tip", "no-observation", "pending"];
  const list = [];
  for (let i = 0; i < 32; i++) list.push(mk(i + 1, states[i % 3]));
  const r = P.landUnseenRows(list);
  assert.equal(r.rows.length, 1);
  assert.equal(r.rows[0].u.row_id, 1);
  assert.equal(r.rows[0].more, 10);
  assert.equal(r.folded, 21);
  const two = P.landUnseenRows(list.filter((u) => u.state !== "pending").slice(0, 4));
  assert.equal(two.rows.length, 2);
  assert.equal(two.folded, 0);
  assert.equal(two.rows[0].more, 1);
  assert.equal(P.landUnseenRows(null).rows.length, 0);
  assert.ok(P.landUnseenText(r.rows[0].u, now, 10).head.endsWith(" · 같은 까닭 외 10건 묶음"));
  assert.ok(!P.landUnseenText(r.rows[0].u, now, 0).head.includes("같은 까닭"));
  const e = E.landUnseenText(r.rows[0].u, now, 10);
  assert.ok(!/[\uAC00-\uD7A3]/.test(e.head + e.why), e.head + " / " + e.why);
  assert.ok(e.head.endsWith(" · same reason, 10 more grouped"), e.head);
});

test("조정 세션 줄: 받는 계정마다 칸 번호대로 말하고, 못 읽음 · 받는 계정 없음 · 그 계정 전달 대기 · 갈래 미확인을 가른다", () => {
  assert.equal(P.coordLines(null, 3, ""), null); // 못 읽음
  const none = P.coordLines({ rule: "", degraded: false, accounts: [] }, 3, "");
  assert.equal(none.accounts.length, 0);
  assert.match(none.head, /받는 계정 없음 - .*만든 사람에게 간다/);
  assert.match(P.coordLines({ rule: "", degraded: false, accounts: [] }, 1, "").head, /받는 계정 없음 - 이 카드의 사람 동작 알림/);
  const two = P.coordLines({ rule: "coordinators", degraded: false, accounts: [
    { account_id: "a1", account: { id: "a1", login: "al", name: "앨" }, rung: 3, name: "project", sessions: [{ id: "s1" }] },
    { account_id: "b2", rung: 0, name: "", sessions: [] }] }, 3, "");
  assert.match(two.head, /받는 계정: 24시간 안에 이 프로젝트에서 조정 세션을 띄운 계정/);
  assert.deepEqual(J(two.accounts.map((a) => [a.who, a.text, a.sessions.length])), [
    ["앨", "프로젝트 조정 세션", 1],
    ["b2", "프로젝트 조정 세션 없음 · 올릴 칸도 없음 - 프로젝트 몫 알림은 전달 대기다", 0]]); // 계정마다 따로 - 합치지 않는다
  assert.match(P.coordLines({ rule: "claimer", degraded: true, accounts: [{ account_id: "a1", rung: 5, name: "project_all", sessions: [] }] }, 1, "")
    .accounts[0].text, /갈래 미확인/);
  assert.match(P.coordLines({ rule: "creator", accounts: [{ account_id: "a1", rung: 9, name: "new" }] }, 1, "").accounts[0].text, /받는 칸 9\(new\)/);
  assert.equal(P.coordSummary(null, 3, ""), null);
  assert.equal(P.coordSummary({ rule: "coordinators", accounts: [{ account_id: "a1", rung: 3, name: "project" }, { account_id: "b2", rung: 4, name: "workspace_root" }] }, 3, ""),
    "a1: 프로젝트 조정 세션 · b2: 프로젝트 조정 세션 없음 → 워크스페이스 뿌리의 조정 세션으로 올림");
  assert.match(P.coordSummary({ rule: "", accounts: [] }, 2, "web"), /받는 계정 없음/);
  // 계정별 줄을 모르는 다른 판 서버의 답(accounts 칸 없음 - 한 줄 칸)은 「받는 계정 없음」이 아니라 판이 다르다는 안내다.
  const old = P.coordLines({ rule: "coordinators", degraded: false, rung: 3, name: "project", sessions: [{ id: "s1" }] }, 3, "");
  assert.equal(old.accounts.length, 0);
  assert.match(old.head, /서버의 판이 다르다 .*새로 고친다/);
  assert.doesNotMatch(old.head, /받는 계정 없음/);
  assert.match(P.coordSummary({ rule: "coordinators", rung: 3, name: "project" }, 3, ""), /서버의 판이 다르다/);
});

test("세션 관측: 창 밖은 안 읽음, 첫 읽기는 관측 중, 못 읽은 브랜치는 미확인이다", () => {
  const T = (f) => J(P.observeText(f)).map((o) => (o.bad ? "!" : "") + o.t);
  assert.deepEqual(T({ found: false }), ["!세션 행 없음(지워졌다)"]);
  assert.deepEqual(T({ found: true, in_span: false }), ["안 읽음(창 밖)"]);
  // 창을 판정하지 않은 줄(칸반 · 상세의 조정 세션 - in_span null)은 「관측 안 함」이다(창 밖으로 단언하지 않는다).
  assert.deepEqual(T({ found: true, in_span: null }), ["관측 안 함"]);
  assert.deepEqual(T({ found: false, in_span: null }), ["!세션 행 없음(지워졌다)"]);
  assert.deepEqual(T({ found: true, in_span: true, derive: null }), ["!못 읽음"]);
  assert.deepEqual(T({ found: true, in_span: true, derive: { error: "git 실패" } }), ["!못 읽음: git 실패"]);
  assert.deepEqual(T({ found: true, in_span: true, derive: { observing: true } }), ["관측 중"]);
  assert.deepEqual(T({ found: true, in_span: true, derive: { branch: "feat", ahead: 2, paths: 3, has_footprint: true } }), ["feat", "앞섬 2", "발자국 3"]);
  assert.deepEqual(T({ found: true, in_span: true, derive: { branch: null, ahead: null, paths: 0, has_footprint: false } }), ["!브랜치 " + P.UNKNOWN, "!발자국 없음"]);
  assert.deepEqual(T({ found: true, in_span: true, derive: { branch: "", ahead: 0, paths: 0, has_footprint: false } }), ["(브랜치 없음)", "앞섬 0", "!발자국 없음"]);
});

test("세션 관측: 관측 리더가 답한 세션은 신선 · 조용함 · 미확인을 그 나이와 함께 말한다", () => {
  const T = (obs) => J(P.observeText({ found: true, in_span: true, derive: { branch: "feat", paths: 1, has_footprint: true, obs: obs } }))
    .map((o) => (o.bad ? "!" : "") + o.t);
  assert.deepEqual(T(undefined), ["feat", "발자국 1"]); // 마운트가 답했다 - 칸 없음
  assert.deepEqual(T({ machine: "m", state: "fresh", age_s: 12 }), ["feat", "발자국 1", "관측 12초 전"]);
  assert.deepEqual(T({ machine: "m", state: "quiet", age_s: 6 * 3600 }), ["feat", "발자국 1", "조용함: 관측 6시간 전 기준, 그 뒤 기기 활동 없음"]);
  assert.deepEqual(T({ machine: "m", state: "unknown", why: "stale", age_s: 360 }), ["feat", "발자국 1", "!미확인: 관측 6분 전"]);
  assert.deepEqual(T({ machine: "m", state: "unknown", why: "none", age_s: null }), ["feat", "발자국 1", "!미확인: 관측 없음"]);
  assert.deepEqual(T({ machine: "m", state: "unknown", why: "truncated", age_s: 3 }), ["feat", "발자국 1", "!미확인: 경로가 잘림"]);
});

test("세션 신호: 종류를 접지 않고, 활동은 prompt · tool · commit 만이다(mcp · push 는 활동이 아니다)", () => {
  const now = "2026-12-04T01:10:00Z";
  // 읽기 전용 MCP 호출 · push 만 한 세션은 방금 신호가 있어도 활동 없음이다.
  assert.deepEqual(J(P.signalText({ mcp: "2026-12-04T01:09:59Z", push: "2026-12-04T01:09:00Z" }, now)),
    { active: false, activity: "활동 없음", kinds: "mcp 1초 전 · push 1분 전" });
  // 활동은 셋 가운데 가장 늦은 것, 종류는 고정 순서(prompt · tool · mcp · commit · push)로 나란히.
  assert.deepEqual(J(P.signalText({ commit: "2026-12-04T01:00:00Z", mcp: "2026-12-04T01:09:59Z", prompt: "2026-12-04T01:07:00Z", tool: "2026-12-04T00:10:00Z" }, now)),
    { active: true, activity: "활동 3분 전", kinds: "prompt 3분 전 · tool 1시간 전 · mcp 1초 전 · commit 10분 전" });
  assert.deepEqual(J(P.signalText({}, now)), { active: false, activity: "활동 없음", kinds: "신호 없음" });
  assert.deepEqual(J(P.signalText(undefined, now)), { active: false, activity: "활동 없음", kinds: "신호 없음" });
});

test("처음 들어갈 프로젝트: 주소가 명시한 프로젝트가 없으면 대체하지 않는다", () => {
  const list = [{ id: "a", archived: true }, { id: "b" }, { id: "c" }];
  assert.deepEqual(J(P.pickProject(list, "c", "b")), { id: "c", missing: "" });
  assert.deepEqual(J(P.pickProject(list, "gone", "b")), { id: "", missing: "gone" }); // 지난 방문 · 첫 프로젝트로 넘어가지 않는다
  assert.deepEqual(J(P.pickProject(list, " gone ", "b")), { id: "", missing: "gone" });
  assert.deepEqual(J(P.pickProject(list, null, "b")), { id: "b", missing: "" });
  assert.deepEqual(J(P.pickProject(list, "", "gone")), { id: "b", missing: "" }); // 지난 방문은 명시가 아니다 - 없으면 보관 안 된 첫 프로젝트
  assert.deepEqual(J(P.pickProject([{ id: "a", archived: true }], null, null)), { id: "a", missing: "" });
  assert.deepEqual(J(P.pickProject([], null, null)), { id: "", missing: "" });
});

test("카드 줄은 그릴 때의 (project, id)로만 연다", () => {
  assert.equal(P.openFor({ project: "a" }, "a", "x"), "x");
  assert.equal(P.openFor({ project: "b" }, "a", "x"), ""); // 프로젝트를 바꾼 뒤 남은 옛 줄 - b 의 같은 id 를 열지 않는다
  assert.equal(P.openFor({ project: "" }, "", "x"), "");
  assert.equal(P.openFor({ project: "a" }, undefined, "x"), "");
});

test("결과 모름 보관분: 서명마다 하나, 제 키의 확정 응답 · 버리기로만 지운다", () => {
  const body = { project: "p", id: "x", reason: "무신호 20시간", expected_holder: "s" };
  const e1 = P.pendingOf("ui/reclaim", body, "ui-k1");
  assert.equal(e1.sig, P.writeSig("ui/reclaim", body));
  assert.equal(e1.sig, "ui/reclaim\n" + JSON.stringify(body)); // 장부(makeKeyBook)와 같은 서명
  let list = P.pendingPut([], e1);
  const other = P.pendingOf("ui/drop", { project: "p", id: "y" }, "ui-k9");
  list = P.pendingPut(list, other);
  // 같은 서명을 다른 키로 다시 보관하면 갈아 끼운다(하나만).
  const e2 = P.pendingOf("ui/reclaim", J(body), "ui-k2");
  list = P.pendingPut(list, e2);
  assert.deepEqual(J(list).map((e) => e.key), ["ui-k9", "ui-k2"]);
  // 다른 키의 확정 응답(칸을 다시 펴 새 키로 보냈다)은 옛 키의 보관분을 안 지운다 - 옛 키가 섰는지는 모른다.
  assert.equal(P.pendingDrop(list, e2.sig, "ui-k1").length, 2);
  assert.deepEqual(J(P.pendingDrop(list, e2.sig, "ui-k2")).map((e) => e.key), ["ui-k9"]);
  assert.deepEqual(J(P.pendingDrop(list, e2.sig)).map((e) => e.key), ["ui-k9"]); // 버리기 - 키 없이 서명째
  assert.equal(list.length, 2); // 원본은 그대로(새 배열)
  assert.equal(P.pendingLabel(e1), "선점 회수 · x · p");
  assert.equal(P.pendingLabel(P.pendingOf("ui/lane-release", { project: "p", row: 7 }, "k")), "줄 회수 · 줄 행 7 · p");
  assert.equal(P.pendingLabel(P.pendingOf("ui/act", { project: "p", id: "z", action: "move" }, "k")), "사람 동작(move) · z · p");
  assert.equal(P.pendingLabel(P.pendingOf("ui/parent", { project: "p", id: "z", parent: { item: "q" } }, "k")), "부모 묶기 · z · p");
  assert.equal(P.pendingLabel(P.pendingOf("ui/subprojects", { project: "p", op: "set", name: "web", expected_rev: 3 }, "k")), "갈래 정의(set) · web · p");
  assert.equal(P.pendingLabel(P.pendingOf("ui/subprojects", { project: "p", op: "revert", revert: 4, expected_rev: 5 }, "k")), "갈래 정의(revert) · 개정 4 · p");
  assert.equal(P.pendingLabel(P.pendingOf("ui/subprojects", { project: "p", op: "ack", expected_rev: 5 }, "k")), "갈래 정의(ack) · p");
});

test("키 장부: 결과 모름의 키는 다시 누를 때 그대로, 비우면(칸을 다시 폈다) 새 키다", () => {
  let n = 0;
  const book = P.makeKeyBook(() => "k" + ++n);
  const sig = P.writeSig("ui/reclaim", { id: "x" });
  assert.equal(book.take(sig), "k1");
  assert.equal(book.take(sig), "k1");
  book.settle(sig);
  assert.equal(book.held(sig), false);
  assert.equal(book.take(sig), "k2");
});

test("회수 칸을 다시 펴면 앞서 보낸 서명의 키만 장부에서 비우고, 보관분의 키는 그대로다", () => {
  let n = 0;
  const book = P.makeKeyBook(() => "k" + ++n);
  const body = { project: "p", id: "x", reason: "무신호 20시간" };
  const sig = P.writeSig("ui/reclaim", body);
  const sent = { "t-x": sig };
  const kept = P.pendingPut([], P.pendingOf("ui/reclaim", body, book.take(sig))); // 결과 모름 - k1 을 보관
  const other = P.writeSig("ui/drop", { id: "y" });
  book.take(other);
  P.forgetSent(sent, book, "t-x");
  assert.equal(book.held(sig), false);
  assert.equal(book.held(other), true); // 다른 대상의 키는 그대로
  assert.equal(sent["t-x"], undefined);
  assert.equal(book.take(sig), "k3"); // 새 판정은 새 키
  assert.equal(J(kept)[0].key, "k1"); // 보관분은 제 키로 결과를 확인한다
  P.forgetSent(sent, book, "t-none"); // 보낸 적 없는 대상은 아무것도 안 한다
  assert.equal(book.held(other), true);
});

test("한 렌더에 같은 대상의 사유 칸은 처음 자리 하나다", () => {
  const placed = {};
  assert.equal(P.placeOnce(placed, "lane\n7"), true);
  assert.equal(P.placeOnce(placed, "lane\n7"), false);
  assert.equal(P.placeOnce(placed, "lane\n8"), true);
});

test("종료 선언 수: 못 읽음 · 0건은 0 이다(칸반 칩을 안 단다)", () => {
  assert.equal(P.closeDeclCount(null), 0);
  assert.equal(P.closeDeclCount({ Done: 0, Dropped: 0 }), 0);
  assert.equal(P.closeDeclCount({ Done: 2, Dropped: 1 }), 3);
  assert.equal(P.closeDeclCount({ Done: 1 }), 1);
});

test("보낸 쪽 칩: 서버가 접은 상태 하나를 글 칩으로, 머리는 카드 장 수로 말한다(셀 것이 없거나 못 읽었으면 없다)", () => {
  const sent = { unread: 1, waiting: 2, cards: { a: "waiting", b: "unknown", c: "unread", d: "delivered" }, clipped: false };
  assert.deepEqual(J(P.sentChip(sent, "a")), { t: "전달 대기", cls: "bad" });
  assert.deepEqual(J(P.sentChip(sent, "b")), { t: "전달 불명", cls: "turn" });
  assert.deepEqual(J(P.sentChip(sent, "c")), { t: "안 읽힘", cls: "turn" });
  assert.equal(P.sentChip(sent, "d"), null);
  assert.equal(P.sentChip(sent, "z"), null);
  assert.equal(P.sentChip(null, "a"), null);
  assert.equal(P.sentHead(sent), "보낸 알림: 안 읽힘 1장 · 전달 대기 2장");
  assert.equal(P.sentHead({ ...sent, clipped: true }), "보낸 알림: 안 읽힘 1장 · 전달 대기 2장 (최근 것만 셈)");
  assert.equal(P.sentHead({ unread: 0, waiting: 0, cards: { b: "unknown" } }), "");
  // 0 인 갈래는 안 적는다
  assert.equal(P.sentHead({ unread: 0, waiting: 1, cards: {} }), "보낸 알림: 전달 대기 1장");
  assert.equal(P.sentHead({ unread: 3, waiting: 0, cards: {} }), "보낸 알림: 안 읽힘 3장");
  assert.equal(P.sentHead(null), "");
});

test("쥔 대화 끝 관측: 갈래마다 한 줄, 칸 없음 · 모르는 갈래는 줄 없음, 끝이어도 선점은 그대로라고 말한다", () => {
  const now = "2026-12-04T01:10:00Z", at = "2026-12-04T01:07:00Z";
  assert.equal(P.holderEndText(null, now), null);
  assert.equal(P.holderEndText(undefined, now), null);
  assert.equal(P.holderEndText({ how: "zzz" }, now), null);
  assert.deepEqual(J(P.holderEndText({ how: "session_end", at }, now)), { t: "쥔 대화는 3분 전에 끝났다고 보고됐다(SessionEnd) · 선점은 그대로다", bad: false });
  assert.deepEqual(J(P.holderEndText({ how: "process_gone", at }, now)), { t: "쥔 대화는 3분 전에 끝났다고 보고됐다(프로세스 사라짐) · 선점은 그대로다", bad: false });
  assert.deepEqual(J(P.holderEndText({ how: "session_end" }, now)), { t: "쥔 대화는 끝났다고 보고됐다(SessionEnd) · 선점은 그대로다", bad: false });
  const left = ["win", "dow_left"].join("");
  assert.deepEqual(J(P.holderEndText({ how: left, at }, now)), { t: "쥔 대화는 3분 전에 그 창을 떠났다(같은 창에 다음 대화) · 선점은 그대로다", bad: false });
  assert.deepEqual(J(P.holderEndText({ how: left }, now)), { t: "쥔 대화는 그 창을 떠났다(같은 창에 다음 대화) · 선점은 그대로다", bad: false });
  assert.deepEqual(J(P.holderEndText({ how: "none" }, now)), { t: "쥔 대화의 끝 보고 없음", bad: false });
  assert.deepEqual(J(P.holderEndText({ how: "no_record" }, now)), { t: "쥔 대화의 창 기록이 없거나 창을 증명 못 해 끝을 알 수 없다", bad: false });
  assert.deepEqual(J(P.holderEndText({ how: "unread" }, now)), { t: "쥔 대화의 끝 관측을 못 읽었다", bad: true });
  // 영어 화면은 같은 갈래의 영어 글이다(한글이 남지 않는다).
  assert.equal(J(E.holderEndText({ how: "session_end", at }, now)).t, "The holding conversation was reported ended 3m ago (SessionEnd) · the claim stays");
  assert.equal(J(E.holderEndText({ how: "process_gone" }, now)).t, "The holding conversation was reported ended (process gone) · the claim stays");
  assert.equal(J(E.holderEndText({ how: left, at }, now)).t, "The holding conversation left its window 3m ago (a next conversation in the same window) · the claim stays");
  assert.equal(J(E.holderEndText({ how: "none" }, now)).t, "No end report for the holding conversation");
  assert.equal(J(E.holderEndText({ how: "no_record" }, now)).t, "The holding conversation has no window record or could not prove its window, so its end cannot be known");
  assert.equal(J(E.holderEndText({ how: "unread" }, now)).t, "Could not read the holding conversation's end observation");
});

test("종료 선언: 못 읽음과 0건을 가르고, 수는 하한으로 말한다", () => {
  const now = "2026-12-04T01:10:00Z";
  assert.match(P.closeDeclText(null, now), /못 읽음/);
  assert.equal(P.closeDeclText({ Done: 0, Dropped: 0 }, now), "");
  const t = P.closeDeclText({ Done: 2, Dropped: 1, Last: "2026-12-04T01:07:00Z", LastSession: "ses-a", LastMode: "done" }, now);
  assert.match(t, /3번 이상/);
  assert.match(t, /3분 전/);
  assert.match(t, /ses-a/);
});

// ---- 칸반의 갈래 · 가족 ----
const att = (o) => ({ why: "inside", text: "", pin_lost_text: "", ...o });
const sub = (name) => ({ kind: "subproject", name });
const kc = (id, o) => ({ project: "p", id, title: id + " 제목", state: "open", column: "waiting", subproject: att({ why: "none" }), family: null, ...o });

test("갈래 열쇠: 갈래는 kind:name, 프로젝트 몫은 share, 못 읽은 카드는 null 이다", () => {
  assert.equal(P.branchKey(att({ branch: sub("web") })), "subproject:web");
  assert.equal(P.branchKey(att({ branch: { kind: "member", name: "m1" } })), "member:m1");
  assert.equal(P.branchKey(att({ why: "span" })), "share");
  assert.equal(P.branchKey(null), null);
  // 갈래로 거르기는 서버가 한다(board.Filter 의 branch - 못 읽은 카드는 어느 갈래에도 안 든다). 열쇠는 열 안 묶기가 쓴다.
});

test("갈래 거르기 보기: 서버 순서 · 서버 글 · 열린 수, 고른 값이 사라져도 남고, 갈래 없는 프로젝트는 보기가 없다", () => {
  const b = { branches: [{ kind: "subproject", name: "web", text: "서브 프로젝트 web", open: 2 }, { kind: "member", name: "m1", text: "멤버 m1", open: 0 }],
              project_share_open: 3 };
  assert.deepEqual(J(P.branchOptions(b, "")), [{ value: "share", label: "프로젝트 몫 (열린 3)" },
    { value: "subproject:web", label: "서브 프로젝트 web (열린 2)" }, { value: "member:m1", label: "멤버 m1 (열린 0)" }]);
  assert.deepEqual(J(P.branchOptions(b, "subproject:old")).pop(), { value: "subproject:old", label: "old (지금 없음)" });
  assert.equal(P.branchOptions(b, "member:m1").length, 3);
  assert.deepEqual(J(P.branchOptions({ branches: [], project_share_open: 4 }, "")), []);
  assert.deepEqual(J(P.branchOptions(null, "subproject:web")), []); // 못 읽은 축 - 보기를 지어 내지 않는다
  assert.deepEqual(J(P.branchNames(b)), { share: "프로젝트 몫", "subproject:web": "서브 프로젝트 web", "member:m1": "멤버 m1" });
});

test("갈래 칩: 글은 서버 것 그대로, 고정 · 걸침 · 잃은 고정만 생김을 고르고, 갈래 없는 프로젝트(빈 글)는 칩이 없다", () => {
  const chips = (a) => J(P.branchChips(kc("x", { subproject: a })));
  assert.deepEqual(chips(att({ branch: sub("web"), text: "서브 프로젝트 web" })), [{ t: "서브 프로젝트 web", cls: "" }]);
  assert.deepEqual(chips(att({ branch: sub("web"), pinned: true, why: "pinned", text: "서브 프로젝트 web (사람이 고정)" })),
    [{ t: "서브 프로젝트 web (사람이 고정)", cls: "pin" }]);
  for (const why of ["span", "wider"]) assert.equal(chips(att({ why, text: "프로젝트 몫 - " + why }))[0].cls, "span", why);
  // 범위 밖 경로가 있는 몫은 닿은 갈래가 있을 때만 걸침 생김이다(갈래와 무관한 경로뿐이면 보통 몫).
  assert.equal(chips(att({ why: "outside", span: [sub("web")], text: "프로젝트 몫 - 범위 밖 경로가 있다(닿은 갈래: web)" }))[0].cls, "span");
  assert.equal(chips(att({ why: "outside", text: "프로젝트 몫 - 범위 밖 경로가 있다" }))[0].cls, "");
  assert.deepEqual(chips(att({ why: "no_paths", text: "프로젝트 몫 - 경로 0" })), [{ t: "프로젝트 몫 - 경로 0", cls: "" }]);
  assert.deepEqual(chips(att({ why: "none" })), []);
  assert.deepEqual(chips(att({ why: "none", pin_lost_text: "고정한 서브 프로젝트 old 가 정의에 없다(지웠다) - 자동으로 읽는다" })),
    [{ t: "고정한 서브 프로젝트 old 가 정의에 없다(지웠다) - 자동으로 읽는다", cls: "bad" }]);
  assert.deepEqual(chips(null), []);
});

test("가족 칩: 부모 · 열린 부모의 자식 닫힘 · 닫힌 부모의 후속 열림 · 닫을 차례(서버 판정), 범위 밖 · 원장에 없음은 글로", () => {
  const fc = (state, f) => J(P.familyChips(kc("x", { state, family: { parent: null, parent_missing: false, parent_out_of_scope: false, children: null,
    close_turn: false, ...f } })));
  assert.deepEqual(fc("open", { parent: { project: "p", item: "par", title: "부모 제목", state: "open" } }), [{ t: "↑ 부모 제목", cls: "up" }]);
  assert.deepEqual(fc("open", { parent: { project: "p", item: "gone" }, parent_missing: true }), [{ t: "↑ gone (원장에 없음)", cls: "up bad" }]);
  assert.deepEqual(fc("open", { parent_out_of_scope: true }), [{ t: "↑ 읽기 범위 밖 부모", cls: "up" }]);
  assert.deepEqual(fc("open", { children: { open: 1, total: 3 } }), [{ t: "하위 1개 남음", cls: "" }]);
  assert.deepEqual(fc("claimed", { children: { open: 0, total: 2 }, close_turn: true }), [{ t: "하위 모두 닫힘", cls: "" }, { t: "닫을 차례", cls: "turn" }]);
  assert.deepEqual(fc("done", { children: { open: 1, total: 2 } }), [{ t: "후속 1개 열림", cls: "" }]);
  assert.deepEqual(fc("dropped", { children: { open: 0, total: 1 } }), [{ t: "후속 모두 닫힘", cls: "" }]);
  assert.deepEqual(fc("open", {}), []);
  assert.deepEqual(J(P.familyChips(kc("x", { family: null }))), []); // 못 읽음 - 칩을 지어 내지 않는다(실패 한 줄)
  assert.equal(P.childText("open", { open: 0, total: 0 }), "");
  assert.equal(P.childText("open", null), "");
  // 남은 일을 말한다(진단 K10 - 「자식 0/1 닫힘」 대신 「하위 1개 남음」): 열린 · 선점된 부모는 하위, 닫힌 · 버린 부모는 후속.
  assert.equal(P.childText("open", { open: 1, total: 1 }), "하위 1개 남음");
  assert.equal(P.childText("claimed", { open: 3, total: 5 }), "하위 3개 남음");
  assert.equal(P.childText("open", { open: 0, total: 4 }), "하위 모두 닫힘");
  assert.equal(P.childText("dropped", { open: 2, total: 2 }), "후속 2개 열림");
  assert.equal(P.childText("done", { open: 0, total: 3 }), "후속 모두 닫힘");
});

test("열 안 묶기: 묶지 않음은 그대로, 갈래는 서버 이름 머리로, 부모는 머리 카드 뒤 자식 · 열 밖 부모는 글 머리, 순서는 서버 순서", () => {
  const names = { share: "프로젝트 몫", "subproject:web": "서브 프로젝트 web" };
  const a = kc("a", { subproject: att({ branch: sub("web") }) }), b = kc("b", { subproject: att({ why: "span" }) }),
        c = kc("c", { subproject: att({ branch: sub("web") }) }), u = kc("u", { subproject: null });
  const ids = (gs) => J(gs).map((g) => [g.head, g.lead && g.lead.id, g.cards.map((x) => x.id)]);
  assert.deepEqual(ids(P.groupInColumn([a, b, c], "", names)), [[null, null, ["a", "b", "c"]]]);
  assert.deepEqual(ids(P.groupInColumn([], "", names)), []);
  assert.deepEqual(ids(P.groupInColumn([a, b, c, u], "branch", names)),
    [["서브 프로젝트 web", null, ["a", "c"]], ["프로젝트 몫", null, ["b"]], ["갈래 미확인", null, ["u"]]]);
  assert.deepEqual(ids(P.groupInColumn([a, b], "branch", null)), [[null, null, ["a", "b"]]]); // 갈래 없는 프로젝트 - 묶지 않는다
  const fam = (parent) => ({ parent, parent_missing: false, parent_out_of_scope: false, children: null, close_turn: false });
  const par = kc("par", { family: fam(null) }), k1 = kc("k1", { family: fam({ project: "p", item: "par", title: "par 제목" }) }),
        x = kc("x", { family: fam(null) }), k2 = kc("k2", { family: fam({ project: "p", item: "par", title: "par 제목" }) }),
        far = kc("far", { family: fam({ project: "p", item: "elsewhere", title: "먼 부모" }) }), nf = kc("nf", { family: null });
  assert.deepEqual(ids(P.groupInColumn([k1, x, par, k2, far, nf], "parent", names)),
    [[null, "par", ["k1", "k2"]], [null, null, ["x"]], ["↑ 먼 부모 (이 열 밖)", null, ["far"]], [null, null, ["nf"]]]);
  // 다른 프로젝트의 같은 id 부모는 이 카드의 부모가 아니다(좌표는 프로젝트와 id 둘 다).
  const other = kc("k3", { family: fam({ project: "q", item: "par", title: "남의 par" }) });
  assert.deepEqual(ids(P.groupInColumn([par, other], "parent", names)), [[null, null, ["par"]], ["↑ 남의 par (이 열 밖)", null, ["k3"]]]);
  // 손으로 고친 원장의 2단 사슬: 가운데 카드는 한 번만 그린다(제 부모 묶음 안), 그 자식은 글 머리 묶음이다.
  const top = kc("top", { family: fam(null) }), mid = kc("mid", { family: fam({ project: "p", item: "top", title: "top 제목" }) }),
        low = kc("low", { family: fam({ project: "p", item: "mid", title: "mid 제목" }) });
  const g = ids(P.groupInColumn([top, mid, low], "parent", names));
  assert.deepEqual(g, [[null, "top", ["mid"]], ["↑ mid 제목", null, ["low"]]]);
  assert.equal(g.flatMap((r) => [r[1]].concat(r[2])).filter((id) => id === "mid").length, 1);
  assert.equal(P.groupOf("branch"), "branch");
  assert.equal(P.groupOf("parent"), "parent");
  assert.equal(P.groupOf("evil"), "");
});

test("사다리 글: 읽기 시작한 칸이 첫 칸이면 그 이름, 아니면 올림, 0 이면 전달 대기, 진행 화면 글은 그대로", () => {
  assert.equal(P.ladderText(null, 2, "web"), null);
  assert.equal(P.ladderText({ rung: 2, name: "subproject", subproject: "web" }, 2, "web"), "서브 프로젝트 web 조정 세션");
  assert.equal(P.ladderText({ rung: 3, name: "project" }, 2, "web"), "서브 프로젝트 web 조정 세션 없음 → 프로젝트 조정 세션으로 올림");
  assert.equal(P.ladderText({ rung: 5, name: "project_all" }, 2, "web"), "서브 프로젝트 web 조정 세션 없음 → 이 프로젝트의 세션 전부로 올림");
  assert.equal(P.ladderText({ rung: 0, name: "" }, 2, "web"), "서브 프로젝트 web 조정 세션 없음 · 올릴 칸도 없음 - 이 갈래의 알림은 전달 대기다");
  assert.equal(P.ladderText({ rung: 1, name: "card" }, 1, ""), "카드의 세션");
  assert.equal(P.ladderText({ rung: 2, name: "subproject", subproject: "web" }, 1, ""), "카드의 세션 없음 → 서브 프로젝트 web 조정 세션으로 올림");
  assert.match(P.ladderText({ rung: 0, name: "" }, 1, ""), /이 카드의 알림은 전달 대기다/);
  assert.equal(P.ladderText({ rung: 3, name: "project" }, 3, ""), "프로젝트 조정 세션");
  assert.equal(P.ladderText({ rung: 4, name: "workspace_root" }, 3, ""), "프로젝트 조정 세션 없음 → 워크스페이스 뿌리의 조정 세션으로 올림");
  assert.equal(P.ladderText({ rung: 0, name: "" }, 3, ""), "프로젝트 조정 세션 없음 · 올릴 칸도 없음 - 프로젝트 몫 알림은 전달 대기다");
  assert.match(P.ladderText({ rung: 7, name: "future" }, 1, ""), /받는 칸 7\(future\)/);
  assert.match(P.ladderText({ rung: 3, name: "project" }, 1, "", true), /갈래 미확인/); // 표지는 줄의 것이다(계정 칸이 아니라)
  assert.doesNotMatch(P.ladderText({ rung: 3, name: "project", degraded: true }, 1, ""), /갈래 미확인/);
  // 띄운 자리 줄: null 은 미확인, 빈 글은 뿌리, 다른 프로젝트면 그 이름(계정은 계정 줄이 말한다).
  assert.equal(P.launchText({ project: "p", launch_rel: "web" }, "p"), "띄운 자리: web");
  assert.equal(P.launchText({ project: "p", launch_rel: null }, "p"), "띄운 자리: 미확인");
  assert.equal(P.launchText({ project: "root", launch_rel: "" }, "p"), "띄운 자리: 저장소 뿌리 · 프로젝트 root");
});

test("부모 후보 · 본문: 화면 거름은 자기 · 지금 부모뿐이고, 안 읽음 · 읽는 중 · 못 읽음 · 실제 0 을 가르며, 본 부모 · 본 개정을 싣는다", () => {
  const fam = (parent) => ({ parent, parent_missing: false, parent_out_of_scope: false, children: null, close_turn: false });
  const cards = [kc("me", { family: fam(null) }), kc("r1", { family: fam(null) }), kc("kid", { family: fam({ project: "p", item: "r1" }) }),
    kc("shut", { state: "done", column: "done", family: fam(null) }), kc("unk", { family: null }), kc("cur", { family: fam(null) }),
    { ...kc("r1", { family: fam(null) }), project: "q" }, kc("oos", { family: { ...fam(null), parent_out_of_scope: true } })];
  const v = (parent, family) => ({ project: "p", card: { id: "me" }, item: { Parent: parent }, family, view: { rev: 7 } });
  const src = { project: "p", cards };
  const ch = (s, vv) => J(P.parentChoices(s, vv));
  // 자식 카드(펴기) · 닫힌 카드 · 가족을 못 읽은 카드 · 범위 밖 부모를 단 카드도 후보다 - 판정은 서버가 한다(그 거절 글을 알린다).
  assert.deepEqual(ch(src, v(null, { open: 0, total: 0 })).list.map((c) => c.id), ["r1", "kid", "shut", "unk", "cur", "oos"]);
  assert.deepEqual(ch(src, v({ project: "p", item: "cur" }, null)).list.map((c) => c.id), ["r1", "kid", "shut", "unk", "oos"]);
  // 이 카드에 자식이 있어도(서버가 child_has_children 으로 거절) · 가족을 못 읽어도 후보를 지우지 않는다 - 「묶을 카드가 없다」가 아니다.
  assert.equal(ch(src, v(null, { open: 0, total: 1 })).state, "ok");
  assert.equal(ch(src, v(null, null)).state, "ok");
  assert.deepEqual(ch(src, v(null, null)).list[2], { id: "shut", title: "shut 제목", column: "done" });
  assert.deepEqual(ch(null, v(null, null)), { state: "unread", list: [] }); // 진행 · 결정 화면에서 바로 연 상세
  assert.deepEqual(ch({ project: "q", cards }, v(null, null)), { state: "unread", list: [] }); // 다른 프로젝트의 늦은 답
  assert.deepEqual(ch({ project: "p", loading: true }, v(null, null)), { state: "loading", list: [] });
  assert.deepEqual(ch({ project: "p", failed: "HTTP 500" }, v(null, null)), { state: "failed", why: "HTTP 500", list: [] });
  assert.deepEqual(ch({ project: "p", cards: [kc("me"), kc("cur")] }, v({ project: "p", item: "cur" }, null)), { state: "none", list: [] });
  assert.deepEqual(J(P.parentBody(v(null, null), "r1")), { project: "p", id: "me", parent: { item: "r1" }, expected_parent: null, expected_rev: 7 });
  assert.deepEqual(J(P.parentBody(v({ project: "p", item: "cur" }, null), "")),
    { project: "p", id: "me", parent: null, expected_parent: { project: "p", item: "cur" }, expected_rev: 7 });
  // 알림 글: 떼기의 unchanged 는 「이미 부모가 없다」.
  assert.equal(P.parentDoneText({ unchanged: true, after: null }, true), "바뀐 것 없음 - 이미 부모가 없다.");
  assert.equal(P.parentDoneText({ unchanged: true, after: { item: "par" } }, false), "바뀐 것 없음 - 이미 그렇게 묶여 있다.");
  assert.equal(P.parentDoneText({ unchanged: false, after: null }, true), "부모에서 뗐다.");
  assert.equal(P.parentDoneText({ after: { item: "root" }, flattened_from: { item: "kid" } }, false), "kid 가 root 의 자식이라 뿌리 root 아래로 묶었다.");
  assert.equal(P.parentDoneText({ after: { item: "par" } }, false), "par 아래로 묶었다.");
});

test("가족 링크: 출발 프로젝트가 지금 것일 때만, 다른 프로젝트 카드면 그 프로젝트로 옮겨 연다", () => {
  const S = { project: "a" };
  assert.deepEqual(J(P.familyOpen(S, "a", "a", "x")), { move: false, project: "a", id: "x" });
  assert.deepEqual(J(P.familyOpen(S, "a", "b", "y")), { move: true, project: "b", id: "y" }); // 버리지 않는다
  assert.equal(P.familyOpen(S, "z", "b", "y"), null); // 출발 프로젝트를 바꾼 뒤 남은 줄
  assert.equal(P.familyOpen(S, "a", "", "y"), null);
  assert.equal(P.familyOpen(S, "a", "b", ""), null);
});

test("갈래 거르기 꺼짐 한 줄 · 조정 세션 표의 자리 · 묶음", () => {
  const off = (v, want) => P.branchFilterOff(v, want);
  const on = { branches: { branches: [{ kind: "subproject", name: "web" }] }, failures: [] };
  assert.equal(off(on, "subproject:web"), "");
  assert.equal(off({ branches: null, failures: [] }, ""), ""); // 거르기를 안 했다
  assert.match(off({ branches: null, failures: [{ axis: "subproject" }] }, "subproject:web"), /갈래 거르기 꺼짐\(갈래 미확인.*「web」/);
  assert.match(off({ branches: { branches: [] }, failures: [] }, "share"), /이 프로젝트에 갈래가 없다.*「프로젝트 몫」/);
  const b = { coordinators: [{ rule: "coordinators", accounts: [{ account_id: "a1", rung: 3, name: "project", sessions: [] }] },
    { rule: "coordinators_sub", accounts: [{ account_id: "a1", rung: 2, name: "subproject", subproject: "api", sessions: [] }] }],
    branches: [{ kind: "subproject", name: "web", text: "서브 프로젝트 web", open: 1, coordinator: 0 },
      { kind: "subproject", name: "api", text: "서브 프로젝트 api", open: 2, coordinator: 1 },
      { kind: "member", name: "m", text: "멤버 m", open: 3, coordinator: 0 }],
    project_share_open: 4, project_coordinator: 0 };
  assert.equal(P.coordAt(b, 1).accounts[0].subproject, "api");
  assert.equal(P.coordAt(b, null), null);
  assert.equal(P.coordAt({ coordinators: null }, 0), null);
  const g = J(P.coordGroups(b));
  assert.equal(g.length, 2); // 같은 줄은 한 묶음 - 세션 목록을 한 번만 그린다
  assert.deepEqual(g[0].members.map((m) => [m.text, m.from, m.sub]), [["서브 프로젝트 web", 2, "web"], ["멤버 m", 3, ""], ["프로젝트 몫", 3, ""]]);
  assert.deepEqual(g[1].members.map((m) => m.text), ["서브 프로젝트 api"]);
  // 묶음 자세히(세션 목록)는 구성원 하나의 관점(from · sub)을 쓰지 않는다 - 첫 칸 글은 구성원마다의 요약 줄 몫이고, 자세히는 계정 · 세션만.
  const shared = J(P.coordShared(g[0].line));
  assert.deepEqual(shared.accounts.map((a) => [a.who, a.text, a.sessions.length]), [["a1", "", 0]]);
  assert.deepEqual(g[0].members.map((m) => P.coordSummary(g[0].line, m.from, m.sub)),
    ["a1: 서브 프로젝트 web 조정 세션 없음 → 프로젝트 조정 세션으로 올림", "a1: 프로젝트 조정 세션", "a1: 프로젝트 조정 세션"]);
  assert.equal(P.coordShared(null), null);
  assert.deepEqual(J(P.coordShared({ rule: "", accounts: [] })).accounts, []);
  const lost = J(P.coordGroups({ ...b, coordinators: null, project_coordinator: null, branches: b.branches.map((x) => ({ ...x, coordinator: null })) }));
  assert.deepEqual(lost.map((x) => [x.line, x.members.length]), [[null, 4]]); // 못 읽은 줄은 미확인 묶음 하나
});

// ---- 갈래 관리 화면 ----
test("범위 칸은 줄마다 경로 하나 - 줄을 나누고 빈 줄만 뺀다, 줄은 원문 그대로(공백 · 그 밖의 검증은 서버 한 곳)", () => {
  // 공백 줄 · 앞뒤 공백도 그대로 보낸다 - REST 가 거절하는 경로를 화면만 다듬어 다른 값으로 남기지 않는다(서버 CanonicalScope 가 판정).
  assert.deepEqual(J(P.scopeLines("web/board\n  api \r\n\n   \nweb/board")), ["web/board", "  api ", "   ", "web/board"]);
  assert.deepEqual(J(P.scopeLines("web\r\nsite\n")), ["web", "site"]); // 줄 끝 \r 은 줄 나누기다
  assert.deepEqual(J(P.scopeLines("")), []);
  assert.deepEqual(J(P.scopeLines(null)), []);
  assert.deepEqual(J(P.scopeLines("/abs\n../up")), ["/abs", "../up"]); // 화면은 거르지 않는다 - 거절 글은 서버 것
});

test("편집 대상은 그린 한 장의 프로젝트 · 개정을 묶고, 키는 개정이 바뀌어도 같은 대상이면 같다", () => {
  const v = { project: "p", rev: 3, subprojects: [{ name: "web", paths: ["web"] }] };
  const add = J(P.subTarget("add", v)), edit = J(P.subTarget("edit", v, "web")), rm = J(P.subTarget("rm", v, "web"));
  const ack = J(P.subTarget("ack", v)), rv = J(P.subTarget("revert", v, "web", 2));
  assert.deepEqual([add.op, edit.op, rm.op, ack.op, rv.op], ["set", "set", "rm", "ack", "revert"]);
  assert.deepEqual([add.rev, edit.rev, rv.revert, rv.name], [3, 3, 2, "web"]);
  assert.equal(new Set([add.key, edit.key, rm.key, ack.key, rv.key]).size, 5); // 칸마다 초안이 갈린다
  assert.equal(P.subTarget("edit", { ...v, rev: 9 }, "web").key, edit.key); // 개정이 바뀌어도 쓰던 글은 남는다
  assert.notEqual(P.subTarget("edit", { ...v, project: "q" }, "web").key, edit.key); // 프로젝트가 다르면 다른 칸이다
  assert.notEqual(P.subTarget("revert", v, "web", 1).key, rv.key); // 되돌리기는 개정마다
  assert.deepEqual(add.taken, [{ name: "web", paths: ["web"] }]); // 더하기는 그 한 장의 정의를 묶는다
  assert.deepEqual([edit.taken, rm.taken, ack.taken, rv.taken], [[], [], [], []]);
});

test("더하기는 묶은 한 장에 없는 이름만 보낸다 - 있는 이름이면 [범위 고치기]로 안내(서버 set 은 upsert 그대로)", () => {
  const v = { project: "p", rev: 3, subprojects: [{ name: "web", paths: ["web", "site"] }] };
  const t = P.subTarget("add", v);
  assert.equal(P.subAddRefusal(t, "web"), "「web」 은 이미 있다(범위 web, site) - 더하기는 없는 이름만 만든다. 그 줄의 [범위 고치기]로 고쳐라.");
  assert.equal(P.subAddRefusal(t, "api"), "");
  assert.equal(P.subAddRefusal(t, " web"), ""); // 원문 그대로 잰다 - 꼴(공백)은 서버가 거절한다(보내는 값과 재는 값이 같다)
  assert.equal(P.subAddRefusal(t, "constructor"), ""); // 원형의 이름을 있는 정의로 읽지 않는다
  assert.equal(P.subAddRefusal(P.subTarget("add", { project: "p", rev: 4, subprojects: [{ name: "constructor", paths: ["c"] }] }), "constructor") !== "", true);
  // 묶은 한 장 기준이다 - 칸을 연 뒤 남이 같은 이름을 만들었으면 화면은 모르고 보내고, 본 개정 번호가 409 로 막는다.
  assert.equal(P.subAddRefusal(P.subTarget("add", { project: "p", rev: 2, subprojects: [] }), "web"), "");
});

test("범위 고치기 초안: 사람이 고친 것만 남고 기준(개정 · 범위)을 든다 - 남이 그 범위를 바꿨으면 기준 개정 그대로(409), 고른 뒤에만 새 개정", () => {
  const v3 = { project: "p", rev: 3, subprojects: [{ name: "web", paths: ["web"] }] };
  const t3 = P.subTarget("edit", v3, "web");
  // 새로 연다 - 채울 글 · 기준은 지금.
  const fresh = J(P.subDraftOpen(null, t3, { paths: "web" }, "web"));
  assert.deepEqual(fresh, { name: "", paths: "web", reason: "", base: { rev: 3, paths: "web" }, ver: 0 });
  assert.equal(P.subBound(t3, fresh).rev, 3);
  // 남이 web 을 web, site 로 바꿨다(개정 4).
  const t4 = P.subTarget("edit", { project: "p", rev: 4, subprojects: [{ name: "web", paths: ["site", "web"] }] }, "web");
  const now4 = "site\nweb";
  // 범위를 안 고친 초안(사유만 썼다) - 지금 범위로 다시 채워 지금 개정에 묶는다(낡은 범위가 새 개정 번호를 달고 나가지 않는다).
  const reasonOnly = J(P.subDraftOpen({ name: "", paths: "web", reason: "넓힌다", base: { rev: 3, paths: "web" }, ver: 5 }, t4, { paths: now4 }, now4));
  assert.deepEqual(reasonOnly, { name: "", paths: now4, reason: "넓힌다", base: { rev: 4, paths: now4 }, ver: 5 });
  // 범위를 고친 초안 + 남이 그 범위를 바꿨다 → 초안을 두고 기준 개정 3 그대로(보내면 409).
  const mine = { name: "", paths: "web\ndocs", reason: "docs 도", base: { rev: 3, paths: "web" }, ver: 6 };
  const held = J(P.subDraftOpen(mine, t4, { paths: now4 }, now4));
  assert.deepEqual(held, mine);
  assert.equal(P.subBound(t4, held).rev, 3);
  assert.equal(P.subFormStale(P.subBound(t4, held), { project: "p", rev: 4 }), true);
  assert.deepEqual(J(P.subStale(P.subBound(t4, held), held, { project: "p", rev: 4, subprojects: [{ name: "web", paths: ["site", "web"] }] })),
    { from: 3, to: 4, edit: true, now: now4, mine: "web\ndocs" });
  // 사람이 고른다: 지금 범위로 다시 채우기 · 내 초안 그대로 - 둘 다 기준이 지금(개정 4)으로 옮는다.
  assert.deepEqual(J(P.subRebase(held, 4, now4, false)), { name: "", paths: now4, reason: "docs 도", base: { rev: 4, paths: now4 }, ver: 6 });
  assert.deepEqual(J(P.subRebase(held, 4, now4, true)), { name: "", paths: "web\ndocs", reason: "docs 도", base: { rev: 4, paths: now4 }, ver: 6 });
  // 남이 다른 이름만 바꿨다(이 범위는 그대로) → 내 초안 그대로 지금에 묶는다.
  const t5 = P.subTarget("edit", { project: "p", rev: 5, subprojects: [{ name: "web", paths: ["web"] }, { name: "api", paths: ["api"] }] }, "web");
  assert.deepEqual(J(P.subDraftOpen(mine, t5, { paths: "web" }, "web")).base, { rev: 5, paths: "web" });
  // 지금 범위가 내 초안과 같다(앞서 보낸 것이 섰다 등) → 충돌이 아니다.
  assert.deepEqual(J(P.subDraftOpen(mine, P.subTarget("edit", { project: "p", rev: 6 }, "web"), {}, "web\ndocs")).base.rev, 6);
  // 같은 개정이면 그대로.
  assert.deepEqual(J(P.subDraftOpen(mine, t3, { paths: "web" }, "web")), mine);
  // 범위를 안 든 칸(더하기 · 지우기 · 확인 · 되돌리기)은 쓰던 글 그대로 지금에 묶는다 - 더하기 이름은 그 한 장의 taken 으로 다시 잰다.
  for (const kind of ["add", "rm", "ack", "revert"]) {
    const t = P.subTarget(kind, { project: "p", rev: 9, subprojects: [] }, kind === "add" || kind === "ack" ? "" : "web", 2);
    const d = J(P.subDraftOpen({ name: "x", paths: "y", reason: "r", base: { rev: 3, paths: "" }, ver: 2 }, t, {}, ""));
    assert.deepEqual([d.name, d.paths, d.reason, d.base.rev, d.ver], ["x", "y", "r", 9, 2], kind);
  }
  // 열린 칸이 지금과 같으면 보일 것이 없다 · 고치기 밖 칸은 범위 대조가 없다.
  assert.equal(P.subStale(t3, fresh, v3), null);
  assert.deepEqual(J(P.subStale(P.subTarget("rm", v3, "web"), fresh, { project: "p", rev: 4 })), { from: 3, to: 4, edit: false });
  // 지금 한 장에 그 이름이 없다(지워졌다) → now null.
  assert.equal(P.subStale(t3, fresh, { project: "p", rev: 4, subprojects: [] }).now, null);
  assert.equal(P.subScopeNow(v3, "web"), "web");
  assert.equal(P.subScopeNow(v3, "api"), null);
  assert.equal(P.subScopeNow(null, "web"), null);
});

test("결과 확인의 옛 성공은 보낼 때 쥔 초안 판이 그대로일 때만 닫고 지운다", () => {
  const d = { name: "", paths: "web", reason: "r", base: { rev: 3, paths: "web" }, ver: 7 };
  assert.equal(P.subDraftStill(d, 7), true);
  assert.equal(P.subDraftStill({ ...d, ver: 8 }, 7), false); // 그사이 고쳐 썼다
  assert.equal(P.subDraftStill(undefined, 7), false);       // 초안이 없다(이미 지웠다)
  // 다시 열어도(재기준) 판은 그대로 - 사람이 안 고친 초안은 옛 성공이 지운다.
  const t = P.subTarget("edit", { project: "p", rev: 4 }, "web");
  assert.equal(P.subDraftStill(P.subDraftOpen(d, t, {}, "web"), 7), true);
});

test("쓰기 본문은 묶은 대상 그대로 - set 은 이름 · 경로 전체, rm 은 이름, ack 는 사유만, revert 는 개정 번호", () => {
  const v = { project: "p", rev: 3 };
  assert.deepEqual(J(P.subBody(P.subTarget("add", v), "api", ["api"], "새 갈래")),
    { project: "p", op: "set", reason: "새 갈래", expected_rev: 3, name: "api", paths: ["api"] });
  assert.deepEqual(J(P.subBody(P.subTarget("edit", v, "web"), "무시", ["web", "docs"], "넓힌다")),
    { project: "p", op: "set", reason: "넓힌다", expected_rev: 3, name: "web", paths: ["web", "docs"] }); // 고치기는 칸의 이름을 안 받는다
  assert.deepEqual(J(P.subBody(P.subTarget("rm", v, "web"), "", [], "끝났다")), { project: "p", op: "rm", reason: "끝났다", expected_rev: 3, name: "web" });
  assert.deepEqual(J(P.subBody(P.subTarget("ack", v), "", [], "봤다")), { project: "p", op: "ack", reason: "봤다", expected_rev: 3 });
  assert.deepEqual(J(P.subBody(P.subTarget("revert", v, "web", 2), "", [], "잘못 넓혔다")),
    { project: "p", op: "revert", reason: "잘못 넓혔다", expected_rev: 3, revert: 2 });
  assert.deepEqual(J(P.subBody(P.subTarget("edit", v, "web"), "", [], "비운다")).paths, []); // 빈 범위도 보낸다(판정은 서버)
});

test("열린 칸의 낡음 표시는 같은 프로젝트에서 개정이 다를 때만", () => {
  const t = P.subTarget("edit", { project: "p", rev: 3 }, "web");
  assert.equal(P.subFormStale(t, { project: "p", rev: 3 }), false);
  assert.equal(P.subFormStale(t, { project: "p", rev: 4 }), true);
  assert.equal(P.subFormStale(t, { project: "q", rev: 4 }), false); // 다른 프로젝트 한 장이면 그 칸은 이미 닫혔다
  assert.equal(P.subFormStale(t, null), false);
  assert.equal(P.subFormStale(null, { project: "p", rev: 4 }), false);
});

test("낡음 제안 채우기: 있는 이름의 set 은 고치기, 없는 이름은 더하기, rm · ack 는 그대로, 모르는 op · 칠 명령 없음은 null", () => {
  const v = { project: "p", rev: 3, subprojects: [{ name: "web", paths: ["web"] }] };
  const e = J(P.subFill(v, { op: "set", name: "web", paths: ["web", "docs"], reason: "새 최상위 docs" }));
  assert.deepEqual([e.target.kind, e.target.name, e.target.rev, e.fill.paths, e.fill.reason, e.now], ["edit", "web", 3, "web\ndocs", "새 최상위 docs", "web"]);
  const a = J(P.subFill(v, { op: "set", name: "<이름>", paths: ["tools"], reason: "" }));
  assert.deepEqual([a.target.kind, a.target.name, a.fill.name, a.fill.paths], ["add", "", "<이름>", "tools"]); // 틀은 그대로 채운다 - 거절은 서버
  assert.equal(a.target.key, P.subTarget("add", v).key); // [더하기] 단추와 같은 칸이다 - 그 자리에 그려진다
  assert.deepEqual(J(P.subFill(v, { op: "rm", name: "web", reason: "없어졌다" })).target.kind, "rm");
  const k = J(P.subFill(v, { op: "ack", reason: "봤다" }));
  assert.deepEqual([k.target.kind, k.target.name, k.fill.paths], ["ack", "", ""]);
  assert.equal(P.subFill(v, { op: "pin", name: "web" }), null);
  assert.equal(P.subFill(v, null), null);
});

test("줄 재료는 서버 줄을 이름으로 맞댈 뿐 - 열린 수 · 가려짐 · 낡음 글은 서버 것, 이름 없는 낡음은 따로", () => {
  const v = { project: "p", rev: 3, subprojects: [{ name: "web", paths: ["web"] }, { name: "dup", paths: ["web/x"] }, { name: "api", paths: [] }],
    members: [{ id: "m1", path: "libs/m1" }, { id: "m2", path: "libs/m2" }],
    branches: { branches: [{ kind: "subproject", name: "web", open: 2, pinned: 1, coordinator: 0 }, { kind: "member", name: "m1", open: 4, coordinator: 1 },
      { kind: "subproject", name: "m1", open: 9 }] },
    shadowed: [{ name: "dup", by: "web" }],
    health: { items: [{ kind: "scope_gone", subproject: "web", level: "warn" }, { kind: "new_top", level: "warn" }, { kind: "unacked", level: "info" }],
      texts: ["web 범위가 없다", "새 최상위 docs", "확인 없음"] } };
  const rows = J(P.subRows(v));
  assert.deepEqual(rows.map((r) => [r.name, r.branch && r.branch.open, !!r.shadow, r.drift.map((d) => d.text)]),
    [["web", 2, false, ["web 범위가 없다"]], ["dup", null, true, []], ["api", null, false, []]]);
  assert.deepEqual(J(P.memberRows(v)).map((m) => [m.id, m.path, m.branch && m.branch.open]), [["m1", "libs/m1", 4], ["m2", "libs/m2", null]]); // 같은 이름의 서브 프로젝트 줄과 안 섞인다
  assert.deepEqual(J(P.looseDrift(v)).map((d) => d.text), ["새 최상위 docs", "확인 없음"]);
  assert.deepEqual(J(P.looseDrift({ health: { items: [{ kind: "x" }], texts: [] } })).map((d) => d.text), ["x"]); // 글이 모자라면 kind
  assert.deepEqual(J(P.subRows({ subprojects: [{ name: "a" }] }))[0].paths, []); // 갈래 축 · 낡음을 못 읽은 한 장
});

test("갈래 머리 · 개정 이력 판: 수는 판 머리에만, 개정 0 이면 머리 조각도 이력 판도 없다(사슬이 어긋났으면 판이 선다)", () => {
  // 서브 프로젝트 · 멤버 수는 판 머리(panelEl)의 수라 머리 줄에 되풀이하지 않는다
  assert.deepEqual(J(P.subsHead({ rev: 3, subprojects: [{}, {}], members: [{}], root: "ws" })), ["개정 3", "워크스페이스 루트 ws"]);
  assert.deepEqual(J(P.subsHead({ rev: 0, subprojects: [], members: [], root: "" })), []); // 고친 적 없는 프로젝트 - 머리 줄을 안 그린다
  assert.deepEqual(J(P.subsHead({ rev: 1 })), ["개정 1"]);
  assert.deepEqual(J(E.subsHead({ rev: 2, root: "ws" })), ["Revision 2", "Workspace root ws"]);
  assert.equal(P.subHistoryShown({ history: [] }), false); // 개정 0 - 「개정이 없다」 판을 그리지 않는다
  assert.equal(P.subHistoryShown({ history: [{ rev: 1 }] }), true);
  assert.equal(P.subHistoryShown({ history: [], history_open: "rev 3 앞이 없다" }), true); // 어긋난 사슬은 비어도 말한다
  assert.equal(P.subHistoryShown({ history: [], history_more: true }), true);
  assert.equal(P.subHistoryCount({ history: [{}, {}] }), "2");
  assert.equal(P.subHistoryCount({ history: [{}, {}], history_more: true }), "2+");
});

test("개정 이력 글: 앞 → 뒤 · 어디서, 없던 이름 · 빈 범위를 가르고, ack 는 범위를 안 바꿨다", () => {
  assert.equal(P.scopeText(null), "(없음)");
  assert.equal(P.scopeText([]), "(빈 범위)");
  assert.equal(P.scopeText(["web", "docs"]), "web, docs");
  assert.equal(P.historyText({ op: "set", name: "web", before: null, after: ["web"] }), "범위 정함 web: (없음) → web");
  assert.equal(P.historyText({ op: "set", name: "web", before: ["web"], after: ["web", "docs"] }), "범위 정함 web: web → web, docs");
  assert.equal(P.historyText({ op: "rm", name: "web", before: ["web"], after: null }), "지움 web: web → (없음)");
  assert.equal(P.historyText({ op: "ack", before: null, after: null }), "확인(ack)"); // 이름 하나 - 해명은 달지 않는다
  assert.equal(P.viaText({ via: "web" }), "웹");
  assert.equal(P.viaText({ via: "session", session_id: "s1", machine: "mac" }), "세션 s1 · 기기 mac");
  assert.equal(P.viaText({ via: "cli", machine: "mac" }), "CLI · 기기 mac");
  assert.equal(P.viaText({ via: "batch" }), "batch"); // 모르는 값은 그대로
  assert.equal(P.viaText({}), P.UNKNOWN);
});

test("되돌리기 확인 칸: 지금 → 되돌린 뒤, 그 뒤 같은 이름을 고친 개정(덮인다), 다시 만든 이름 - ack 는 되돌릴 것이 없다", () => {
  // 만들고(1) 지우고(2) 다시 만든(3) 뒤 개정 1 을 되돌린다 → 지금 판 z 를 지운다, 2 · 3 의 변경도 사라진다, 3 에서 다시 만들었다.
  const hist = [{ rev: 4, op: "ack", name: "", before: null, after: null }, { rev: 3, op: "set", name: "web", before: null, after: ["z"] },
    { rev: 2, op: "rm", name: "web", before: ["web"], after: null }, { rev: 1, op: "set", name: "web", before: null, after: ["web"] }];
  const v = { project: "p", rev: 4, subprojects: [{ name: "web", paths: ["z"] }], history: hist };
  const p1 = J(P.revertPlan(v, hist[3]));
  assert.deepEqual(p1, { name: "web", rev: 1, now: ["z"], after: null, later: [2, 3], recreated: 3 });
  assert.deepEqual(J(P.revertLines(p1)), ["「web」 개정 1 앞으로 되돌리기: 지금 z → 되돌린 뒤 (없음 - 이름을 지운다)",
    "그 뒤 같은 이름을 고친 개정 2, 3 의 변경도 함께 사라진다.", "이 이름은 개정 3 에서 다시 만들어졌다 - 지금 범위는 그때 새로 만든 판이다."]);
  // 지운 개정 2 를 되돌린다 → 지금 z 가 옛 범위 web 으로 덮인다(개정 3 도 사라진다).
  assert.deepEqual(J(P.revertLines(P.revertPlan(v, hist[2]))), ["「web」 개정 2 앞으로 되돌리기: 지금 z → 되돌린 뒤 web",
    "그 뒤 같은 이름을 고친 개정 3 의 변경도 함께 사라진다.", "이 이름은 개정 3 에서 다시 만들어졌다 - 지금 범위는 그때 새로 만든 판이다."]);
  // 마지막 개정이면 덮일 것이 없다.
  assert.deepEqual(J(P.revertLines(P.revertPlan(v, hist[1]))), ["「web」 개정 3 앞으로 되돌리기: 지금 z → 되돌린 뒤 (없음 - 이름을 지운다)"]);
  // 다른 이름 · ack 는 덮일 개정이 아니다. 지금 없는 이름을 되살린다.
  const w = { project: "p", rev: 3, subprojects: [{ name: "api", paths: ["api"] }],
    history: [{ rev: 3, op: "set", name: "api", before: null, after: ["api"] }, { rev: 2, op: "rm", name: "web", before: ["web", "docs"], after: null }] };
  assert.deepEqual(J(P.revertLines(P.revertPlan(w, w.history[1]))), ["「web」 개정 2 앞으로 되돌리기: 지금 (없음) → 되돌린 뒤 web, docs"]);
  // 지금이 이미 그 값이다.
  const same = { project: "p", rev: 2, subprojects: [{ name: "web", paths: ["web"] }], history: [{ rev: 2, op: "set", name: "web", before: ["web"], after: ["web"] }] };
  assert.equal(P.revertLines(P.revertPlan(same, same.history[0]))[1], "지금이 이미 그 값이다 - 되돌려도 범위는 그대로다.");
  assert.equal(P.revertPlan(v, hist[0]), null);
  assert.deepEqual(J(P.revertPlan({ project: "p", rev: 1 }, { op: "set", rev: 1, name: "web", before: [] })).after, []); // 빈 범위는 지우기가 아니다
});

test("쓰기 결과 한 줄은 실제 변화분 그대로 - 만듦 · 넓힘 · 지움(고정 수) · 그대로 · ack", () => {
  assert.equal(P.subDoneText({ rev: 4, change: { name: "api", before: null, after: ["api"] } }), "개정 4: api 을 만들었다: api.");
  assert.equal(P.subDoneText({ rev: 5, change: { name: "web", before: ["web"], after: ["web", "docs"] } }), "개정 5: web 범위 web → web, docs.");
  assert.equal(P.subDoneText({ rev: 6, change: { name: "web", before: ["web"], after: null }, pinned: { open: 2, closed: 1 } }),
    "개정 6: web 을 지웠다 (고정돼 있던 열린 카드 2장은 이제 자동으로 읽힌다).");
  assert.equal(P.subDoneText({ rev: 6, change: { name: "web", before: ["web"], after: null }, pinned: { open: 0, closed: 3 } }), "개정 6: web 을 지웠다.");
  assert.equal(P.subDoneText({ rev: 7, unchanged: true, change: { name: "web", before: ["web"], after: ["web"] } }),
    "개정 7: web 범위가 그대로다(개정은 사유와 함께 남았다).");
  assert.equal(P.subDoneText({ rev: 8, change: null, base: { sha: "abc", top: ["a", "b"] } }), "개정 8: 확인(ack) - 지금 기본 브랜치 최상위 2개를 기준으로 남겼다.");
  // 되돌리기는 어느 개정을 되돌렸는지가 앞에 온다(개정 행의 op 는 set · rm 이다).
  const rv = P.subTarget("revert", { project: "p", rev: 8 }, "web", 3);
  assert.equal(P.subDoneText({ rev: 9, change: { name: "web", before: ["web", "site"], after: ["web"] } }, rv), "개정 9: 개정 3 되돌렸다 - web 범위 web, site → web.");
  assert.equal(P.subDoneText({ rev: 9, change: { name: "web", before: ["web"], after: null } }, rv), "개정 9: 개정 3 되돌렸다 - web 을 지웠다.");
  assert.equal(P.subDoneText({ rev: 9, change: { name: "web", before: null, after: ["web"] } }, P.subTarget("edit", { project: "p", rev: 8 }, "web")),
    "개정 9: web 을 만들었다: web.");
});

// ---- 표 보기(?page=table) · 보기 탭 줄 ----
const LISTS = { keys: viewFixture.keys, cols: viewFixture.columns || [], groups: viewFixture.groups || [] };
const NOW = "2026-01-02T00:00:00Z";
// tc 는 표 시험의 카드 하나다(서버 칸반 카드 꼴 - 칸은 바꿔 끼운다).
const tc = (id, o = {}) => ({ project: "p", id, title: "제목 " + id, column: "waiting", owner_state: "", state: "open", labels: [],
  people: { author: { id: "au", login: "au", name: "작성" }, assignee: null, worker: null, unfilled: [] },
  subproject: { branch: null, text: "", why: "outside" }, family: { parent: null }, after: [], blocks: { items: [], total: 0, hidden: 0 },
  last_judgment: null, updated_at: "2026-01-01T00:00:00Z", ...o });
const X = (failures = []) => J(P.tableCtx({ at: NOW, failures: failures.map((axis) => ({ axis })), branches: null }));
const idsOf = (cards) => cards.map((c) => c.id);

test("표 키 표: 값 읽는 법(VALS)의 키는 서버 열 · 묶기 키(view_columns · view_groups)와 같고, 꼬리표만 여러 값(묶기 전용)이다", () => {
  assert.ok(LISTS.cols.length >= 10 && LISTS.groups.length >= 5, "Go 가 준 열 · 묶기 키 표가 없다");
  const server = [...new Set([...LISTS.cols, ...LISTS.groups])].sort();
  assert.deepEqual(Object.keys(P.VALS).sort(), server);
  for (const k of LISTS.cols) assert.ok(!P.VALS[k].many, k + " 는 열인데 여러 값이다");
  assert.ok(P.VALS.label.many && !LISTS.cols.includes("label"));
  for (const k of P.DEFAULT_COLS) assert.ok(LISTS.cols.includes(k), "기본 열 " + k + " 가 서버 열에 없다");
  assert.equal(P.colName("assignee"), "담당자");
  assert.equal(P.colName("모름"), "모름");
});

test("칸 값: 없음(사실)과 미확인(못 읽음)을 가른다 - 담당자 · 가족 · 선행 · 마지막 판단 · 작업자 칸", () => {
  const v = (c, k, x = X()) => J(P.valuesOf(c, k, x)[0]);
  const r = (c, k, x) => v(c, k, x).r;
  // 담당자: 비었으면 없음, 사람 칸을 못 채웠으면(unfilled) 미확인
  assert.equal(r(tc("a"), "assignee"), 1);
  assert.equal(r(tc("a", { people: { ...tc("a").people, unfilled: ["assignee"] } }), "assignee"), 2);
  assert.deepEqual(v(tc("a", { people: { ...tc("a").people, assignee: { id: "u1", login: "lee", name: "" } } }), "assignee"), { r: 0, v: "lee", t: "lee", id: "u1" });
  // 가족: 부모 · 자식 없으면 없음, 가족 축을 못 읽었으면(null) 미확인, 부모 없고 자식 있으면 자기가 묶음 머리
  assert.equal(r(tc("a"), "parent"), 1);
  assert.equal(r(tc("a", { family: null }), "parent"), 2);
  assert.equal(v(tc("a", { family: { parent: null, children: { open: 1, total: 2 } } }), "parent").self, true);
  assert.equal(v(tc("k", { family: { parent: { project: "p", item: "a", title: "부모" } } }), "parent").id, P.cardKey("p", "a"));
  assert.equal(v(tc("k", { family: { parent: null, parent_out_of_scope: true } }), "parent").id, "@out");
  // 선행: 선행 · 막히는 것 둘 다 0 이면 없음, 막히는 것을 못 읽었으면(null) 미확인
  assert.equal(r(tc("a"), "after"), 1);
  assert.equal(r(tc("a", { blocks: null }), "after"), 2);
  assert.deepEqual(v(tc("a", { after: [{ project: "p", item: "b", state: "open" }, { project: "p", item: "c", state: "done" }] }), "after").v, [1, 0]);
  // 선행이 있어도 선행 축이 실패했거나 막히는 수를 모르면 미확인이다(수를 0 으로 지어 내지 않는다)
  assert.equal(r(tc("a", { after: [{ project: "p", item: "b" }, { project: "p", item: "c" }], blocks: null }), "after", X(["after"])), 2);
  assert.equal(r(tc("a", { after: [{ project: "p", item: "b", state: "open" }] }), "after", X(["after"])), 2);
  assert.equal(r(tc("a", { after: [{ project: "p", item: "b", state: "open" }], blocks: null }), "after"), 2);
  assert.equal(r(tc("a", { after: null, blocks: null }), "after", X(["after"])), 2);
  // 마지막 판단: 판단 없음(null) = 없음, 그 축 실패 줄이 있으면 미확인, 칸이 아예 없는 옛 답도 미확인
  assert.equal(r(tc("a"), "last_judgment"), 1);
  assert.equal(r(tc("a"), "last_judgment", X(["last_judgment"])), 2);
  const old = tc("a");
  delete old.last_judgment;
  assert.equal(r(old, "last_judgment"), 2);
  assert.equal(v(tc("a", { last_judgment: { id: "j", kind: "handoff", line: "넘김", at: "2026-01-01T10:00:00Z" } }), "last_judgment").t, "넘김 · 넘김"); // 원장 철자 [handoff] 가 아니라 화면 이름
  assert.equal(v(tc("a", { last_judgment: { id: "j", kind: "decision", line: "가격 셋", at: "2026-01-01T10:00:00Z" } }), "last_judgment").t, "결정 · 가격 셋");
  // 작업자 칸: 작업 중 세션이 없으면 없음, 세션은 있는데 기기 칸이 비었으면 미확인
  assert.equal(r(tc("a"), "machine"), 1);
  assert.equal(r(tc("a", { people: { ...tc("a").people, worker: { machine: "", branch: "b", signal_at: NOW } } }), "machine"), 2);
  assert.equal(r(tc("a", { people: { ...tc("a").people, worker: { machine: "m1", branch: "b" } } }), "age"), 2); // 신호 시각을 모른다
  // 갈래: 갈래 축을 못 읽었으면(null) 미확인, 프로젝트 몫은 값이다
  assert.equal(r(tc("a", { subproject: null }), "branch"), 2);
  assert.equal(r(tc("a"), "branch"), 0);
});

test("정렬: 앎(오름 · 내림) → 없음 → 미확인(방향과 무관), 같은 값 · 정렬 없음은 서버 순서", () => {
  const who = (id, name, unfilled) => tc(id, { people: { ...tc(id).people, assignee: name ? { id: name, login: name, name: "" } : null, unfilled: unfilled ? ["assignee"] : [] } });
  const cards = [who("u1", "", true), who("n1", ""), who("b1", "bo"), who("a1", "al"), who("b2", "bo"), who("n2", "")];
  const x = X();
  assert.deepEqual(idsOf(P.sortCards(cards, null, x)), ["u1", "n1", "b1", "a1", "b2", "n2"]);
  assert.deepEqual(idsOf(P.sortCards(cards, { key: "assignee", desc: false }, x)), ["a1", "b1", "b2", "n1", "n2", "u1"]);
  assert.deepEqual(idsOf(P.sortCards(cards, { key: "assignee", desc: true }, x)), ["b1", "b2", "a1", "n1", "n2", "u1"]); // 뒤집어도 모름이 앞에 안 온다
  const cols = ["done", "owner", "waiting", "running"].map((col, i) => tc("c" + i, { column: col }));
  assert.deepEqual(idsOf(P.sortCards(cols, { key: "column", desc: false }, x)), ["c2", "c1", "c3", "c0"]); // 대기 < 사람 차례 < 진행 중 < 끝남
  const t = (id, at) => tc(id, { updated_at: at });
  assert.deepEqual(idsOf(P.sortCards([t("o", "2026-01-01T00:00:00Z"), t("bad", "x"), t("n", "2026-01-03T00:00:00Z")], { key: "updated_at", desc: true }, x)),
    ["n", "o", "bad"]);
  // 관측 나이: 최근 신호가 작은 나이다(오름 = 최근 먼저)
  const w = (id, at) => tc(id, { people: { ...tc(id).people, worker: { machine: "m", branch: "b", signal_at: at } } });
  assert.deepEqual(idsOf(P.sortCards([w("old", "2026-01-01T00:00:00Z"), tc("none"), w("new", "2026-01-01T12:00:00Z")], { key: "age", desc: false }, x)),
    ["new", "old", "none"]);
  // 선행: 막히는 수를 모르는 카드는 선행이 있어도 미확인이라 뒤다(내림으로 뒤집어도) - 앎(c) → 없음(b) → 미확인(a). 축 실패면 모두 미확인(서버 순서).
  const a = tc("a", { after: [{ project: "p", item: "x", state: "open" }, { project: "p", item: "y", state: "open" }], blocks: null });
  const b = tc("b");
  const c = tc("c", { after: [{ project: "p", item: "d", state: "done" }], blocks: { items: [], total: 3, hidden: 0 } });
  assert.deepEqual(idsOf(P.sortCards([a, b, c], { key: "after", desc: true }, x)), ["c", "b", "a"]);
  assert.deepEqual(idsOf(P.sortCards([a, b, c], { key: "after", desc: false }, x)), ["c", "b", "a"]);
  assert.deepEqual(idsOf(P.sortCards([c, a, b], { key: "after", desc: true }, X(["after"]))), ["c", "a", "b"]);
});

test("두 단계 묶기: 묶음 머리 줄과 카드 줄, 묶음 차례는 앎 → 없음 → 미확인, 꼬리표는 카드가 꼬리표마다 든다, 안은 정렬", () => {
  const P1 = { ...tc("x").people };
  const c = (id, who, labels, unfilled) => tc(id, { labels, people: { ...P1, assignee: who ? { id: who, login: who, name: "" } : null, unfilled: unfilled ? ["assignee"] : [] } });
  const cards = [c("k1", "bo", ["ui", "bug"]), c("k2", "", ["ui"]), c("k3", "al", []), c("k4", "", [], true), c("k5", "bo", ["ui"])];
  const rows = J(P.tableRows(cards, { tgroup: ["assignee", "label"], sort: { key: "title", desc: true } }, X()));
  const flat = rows.map((r) => (r.kind === "group" ? r.level + ":" + r.text + "(" + r.n + ")" : "  " + r.level + ":" + r.card.id));
  assert.deepEqual(flat, [
    "0:담당자: al(1)", "1:꼬리표: 없음(1)", "  2:k3",
    "0:담당자: bo(2)", "1:꼬리표: bug(1)", "  2:k1", "1:꼬리표: ui(2)", "  2:k5", "  2:k1",
    "0:담당자: 없음(1)", "1:꼬리표: ui(1)", "  2:k2",
    "0:담당자: 미확인(1)", "1:꼬리표: 없음(1)", "  2:k4"]);
  // 묶기 없음은 정렬만, 셋째 묶기 · 모르는 키는 버린다
  assert.deepEqual(J(P.tableRows(cards, { tgroup: [], sort: null }, X())).map((r) => r.card.id), ["k1", "k2", "k3", "k4", "k5"]);
  assert.equal(J(P.tableRows(cards, { tgroup: ["모름", "assignee", "label", "column"], sort: null }, X())).filter((r) => r.kind === "group" && r.level === 2).length, 0);
});

test("부모로 묶기: 부모 카드가 자식과 한 묶음의 머리이고 그 묶음 머리에 진행 막대(자식 n/m 닫힘), 가족 못 읽음은 미확인 묶음", () => {
  const par = tc("par", { family: { parent: null, children: { open: 1, total: 3 } } });
  const kid = (id) => tc(id, { family: { parent: { project: "p", item: "par", title: "제목 par", state: "open" } } });
  const rows = J(P.tableRows([kid("k1"), tc("solo"), par, tc("lost", { family: null }), kid("k2")], { tgroup: ["parent"], sort: null }, X()));
  const g = rows.filter((r) => r.kind === "group");
  assert.deepEqual(g.map((r) => r.text), ["부모 · 자식: 제목 par", "부모 · 자식: 없음", "부모 · 자식: 미확인"]);
  assert.deepEqual(g[0].prog, { value: 2, max: 3, text: "하위 1개 남음" });
  assert.equal(g[1].prog, null);
  assert.deepEqual(rows.filter((r) => r.kind === "card").map((r) => r.card.id), ["k1", "par", "k2", "solo", "lost"]);
  // 막대는 닫힌 몫(닫힌 부모는 열린 후속), 글은 남은 몫이다
  assert.deepEqual(J(P.progressOf("done", { open: 1, total: 4 })), { value: 1, max: 4, text: "후속 1개 열림" });
  assert.equal(P.progressOf("open", { open: 0, total: 0 }), null);
  assert.equal(P.progressOf("open", null), null);
});

test("열 고르기: 서버 목록 안의 것만, 비면 기본 열, 켜면 끝에 붙고 끄면 빠지며 마지막 한 열은 못 끈다", () => {
  const C = LISTS.cols;
  assert.deepEqual(J(P.tableCols([], C, true)), J(P.DEFAULT_COLS).filter((k) => C.includes(k)));
  assert.deepEqual(J(P.tableCols(["모름", "label", "title"], C, true)), ["title"]);
  assert.deepEqual(J(P.toggleCol(["title"], "after", C, true)), ["title", "after"]);
  assert.deepEqual(J(P.toggleCol(["title", "after"], "title", C, true)), ["after"]);
  assert.deepEqual(J(P.toggleCol(["after"], "after", C, true)), ["after"]);
  assert.deepEqual(J(P.toggleCol([], "machine", C, true)), [...J(P.DEFAULT_COLS), "machine"]);
  assert.deepEqual(J(P.tableCols(["title"], [], true)), []); // 서버 목록을 아직 못 읽었다 - 아는 체하지 않는다
  // 기본 차례는 출발표 행과 같다: 상태 칸(열) → 제목 → … → 바뀐 시각
  assert.deepEqual(J(P.DEFAULT_COLS).slice(0, 2), ["column", "title"]);
  assert.equal(J(P.DEFAULT_COLS).at(-1), "updated_at");
});

test("열 고르기: 갈래 정의가 없는 프로젝트는 기본 열에 갈래가 없다(모든 줄이 「프로젝트 몫」) - 고른 갈래 열은 그대로, 켜고 끄기도 같은 기본에서", () => {
  const C = LISTS.cols;
  const plain = J(P.tableCols([], C, false));
  assert.ok(!plain.includes("branch"), "갈래 정의 없는 기본 열에 갈래가 있다");
  assert.deepEqual(plain, J(P.DEFAULT_COLS).filter((k) => C.includes(k) && k !== "branch"));
  assert.ok(J(P.tableCols([], C, true)).includes("branch"), "갈래 정의가 있는데 기본 열에 갈래가 없다");
  assert.deepEqual(J(P.tableCols([], C)), plain); // 모르면(답 전) 정의가 없는 쪽이다
  assert.deepEqual(J(P.tableCols(["title", "branch"], C, false)), ["title", "branch"]); // 사람이 고른 열은 지운다고 하지 않는다
  assert.deepEqual(J(P.toggleCol([], "branch", C, false)), [...plain, "branch"]); // 기본에서 켜면 끝에 붙는다
  assert.deepEqual(J(P.toggleCol([], "assignee", C, false)), plain.filter((k) => k !== "assignee"));
  // 갈래 정의는 답의 갈래 목록(tableCtx 의 names)이다
  assert.equal(P.tableCtx({ at: NOW, failures: [], branches: null }).names, null);
  assert.equal(P.tableCtx({ at: NOW, failures: [], branches: { branches: [] } }).names, null);
});

test("표 칸의 없음: 가족 · 선행 · 마지막 판단은 빈칸, 그 밖 칸(담당자 · 작업자 · 기기)은 「없음」 - 미확인은 이 규칙 밖이다(늘 미확인)", () => {
  for (const k of ["parent", "after", "last_judgment"]) assert.equal(P.noneText(k), "", k + " 의 없음이 빈칸이 아니다");
  for (const k of ["assignee", "worker", "machine", "git_branch", "age", "branch", "author"]) assert.equal(P.noneText(k), "없음", k);
  assert.equal(E.noneText("assignee"), "none");
  assert.equal(E.noneText("parent"), "");
});

test("표 칸의 숫자 열: 바뀐 시각 · 관측 나이만 오른쪽 맞춤(num) - 글 칸은 왼쪽", () => {
  const nums = Object.keys(P.VALS).filter((k) => P.VALS[k].num).sort();
  assert.deepEqual(nums, ["age", "updated_at"]);
});

test("정렬 머리 단추: 다른 열 → 오름, 오름 → 내림, 내림 → 끔(서버 순서)", () => {
  assert.deepEqual(J(P.nextSort(null, "title")), { key: "title", desc: false });
  assert.deepEqual(J(P.nextSort({ key: "title", desc: false }, "title")), { key: "title", desc: true });
  assert.equal(P.nextSort({ key: "title", desc: true }, "title"), null);
  assert.deepEqual(J(P.nextSort({ key: "title", desc: true }, "age")), { key: "age", desc: false });
});

test("선행 칩: 막는 것(제목 · 상태)과 막히는 것(서버 상한 · 외 N장 · 범위 밖은 수만), 못 읽음은 미확인 - 범위 밖 선행은 제목을 안 싣는다", () => {
  const x = X();
  const c = tc("a", {
    after: [{ project: "p", item: "b", title: "앞 일", state: "open" }, { project: "q", item: "z", out_of_scope: true },
      { project: "p", item: "gone", missing: true }, { project: "q", item: "y", title: "남의 끝난 일", state: "done" }, { sha: "0123456789abcdef0" }, { job: "j1" }],
    blocks: { items: [{ project: "p", item: "n1", title: "뒤 일", state: "open" }, { project: "r", item: "n2", title: "다른 쪽", state: "claimed" }], total: 5, hidden: 2 }
  });
  // 범위 안 다른 프로젝트의 선행도 프로젝트 접두를 붙인다(두 프로젝트에 같은 제목이 있어도 칩으로 가른다)
  assert.deepEqual(J(P.afterChips(c, x)).map((h) => h.t), ["← 앞 일 · 열림", "← 읽기 범위 밖 q/z", "← gone (원장에 없음)", "← q/남의 끝난 일 · 끝남",
    "← 커밋 0123456789ab", "← 잡 j1", "→ 뒤 일", "→ r/다른 쪽", "→ 외 1장", "→ 읽기 범위 밖 2장"]);
  // 열린 선행은 안 끝났다고 아는 것만(읽은 상태가 끝남 아님 · 원장에 없음), 상태를 모르는 것(범위 밖 · 커밋 · 잡)은 열림으로 세지 않는다
  assert.deepEqual(J(P.afterCounts(c)), { open: 2, unknown: 3, all: 6, blocks: 5 });
  // 선행 축을 못 읽었다(blocks null · 요약 없음): 막히는 것 미확인, 제목 미확인 - 좌표 칩은 남는다
  const f = tc("a", { after: [{ project: "p", item: "b" }], blocks: null });
  assert.deepEqual(J(P.afterChips(f, X(["after"]))), [{ t: "← b (제목 미확인)", cls: "bad" }, { t: "막히는 것 미확인", cls: "bad" }]);
  assert.deepEqual(J(P.afterChips(tc("a"), x)), []);
  // 원래 좌표까지 못 읽었다(after null): 「선행 미확인」 - 「선행 없음」으로 지어 내지 않는다
  assert.deepEqual(J(P.afterChips(tc("a", { after: null, blocks: null }), X(["after"]))), [{ t: "선행 미확인", cls: "bad" }, { t: "막히는 것 미확인", cls: "bad" }]);
});

test("주소 왕복: readAddress(addressPairs(상태)) 가 같은 상태다(칸반 열 안 묶기 · 표 묶기 둘 · 열 · 정렬 · 거르기 · 타임라인 줄 · 기간 · 대시보드 날 수 · 결정 화면)", () => {
  const pick = (st) => Object.fromEntries(P.ADDRESS_FIELDS.filter((k) => k !== "tab").map((k) => [k, st[k]]));
  const base = { project: "p/1", mine: true, q: "", label: "", branch: "", assignee: "", extra: [], group: "", tgroup: [], cols: [], sort: null, tab: "",
    trows: "card", tperiod: [], dperiod: [], dec: { q: "", card: "", author: "", from: "", to: "", offset: 0 } };
  for (const s of [
    { ...base, page: "kanban" },
    { ...base, page: "kanban", mine: false, group: "parent", label: "ui", extra: [["column", "done"]] },
    { ...base, page: "table", tgroup: ["assignee", "label"], cols: ["title", "after"], sort: { key: "updated_at", desc: true }, q: "찾기", branch: "share" },
    { ...base, page: "table", mine: false, extra: [["worker", "@none"], ["label", "a"], ["label", "b"]], sort: { key: "age", desc: false } },
    { ...base, page: "timeline" },
    { ...base, page: "timeline", mine: false, label: "ui", extra: [["column", "done"]], trows: "person", tperiod: [["span", "36h"], ["end", "2026-11-01T00:00:00Z"]] },
    // 기간 쌍은 원문 그대로 왕복한다(되풀이 · 빈 값 · 꼴 밖 · 차례 - 화면이 접지 않고 서버가 400 으로 판정한다)
    { ...base, page: "timeline", tperiod: [["end", ""], ["span", "1w"], ["span", "7d"], ["end", "어제"]] },
    { ...base, page: "dashboard" },
    { ...base, page: "dashboard", mine: false, label: "ui", extra: [["column", "done"]], dperiod: [["days", "30"]] },
    { ...base, page: "dashboard", dperiod: [["days", "0"], ["days", "열흘"]] },
  ]) {
    const back = J(P.readAddress(J(P.addressPairs(s)), LISTS));
    assert.deepEqual(pick(back), pick(J(s)), JSON.stringify(s));
  }
  // 화면이 같은 group 키를 가른다: 칸반이면 열 안 묶기(갈래 · 부모만), 표면 두 단계 묶기
  const pairs = [["group", "assignee"], ["group", "parent"], ["group", "label"], ["col", "title"], ["col", "모름"], ["sort", "-title"], ["tab", "@all"]];
  const tl0 = { trows: "card", tperiod: [], dperiod: [] };
  assert.deepEqual(J(P.viewState(pairs, "table", LISTS.cols, LISTS.groups)),
    { group: "", tgroup: ["assignee", "parent"], cols: ["title"], sort: { key: "title", desc: true }, tab: "@all", ...tl0 });
  assert.deepEqual(J(P.viewState(pairs, "kanban", LISTS.cols, LISTS.groups)), { group: "", tgroup: [], cols: ["title"], sort: { key: "title", desc: true }, tab: "@all", ...tl0 });
  // 타임라인은 group 을 안 읽는다(칸반 열 안 묶기가 타임라인 주소에 남지 않게). 줄 묶기는 꼴 밖이면 기본값, 기간 쌍은 원문 그대로(판정은 서버)
  assert.equal(P.viewState([["group", "parent"]], "timeline", [], []).group, "");
  assert.deepEqual(J(P.viewState([["rows", "machine"], ["span", "1w"], ["end", "어제"]], "timeline", [], [])), { group: "", tgroup: [], cols: [], sort: null, tab: "",
    trows: "card", tperiod: [["span", "1w"], ["end", "어제"]], dperiod: [] });
  assert.deepEqual(J(P.viewState([["rows", "session"], ["span", "91d"]], "timeline", [], [])).tperiod, [["span", "91d"]]);
  assert.deepEqual(J(P.viewState([["span", "7d"], ["span", "1d"], ["end", ""]], "timeline", [], [])).tperiod, [["span", "7d"], ["span", "1d"], ["end", ""]]);
  // 타임라인 주소에는 기본값이 아닌 줄과 기간 쌍(받은 그대로)만 적고, 칸반 열 안 묶기 · 표 칸은 안 적는다
  assert.deepEqual(J(P.viewParams({ group: "branch", tgroup: ["assignee"], trows: "card", tperiod: [] }, "timeline")), []);
  assert.deepEqual(J(P.viewParams({ trows: "session", tperiod: [["span", "1d"], ["end", "2026-11-01T00:00:00Z"]] }, "timeline")),
    [["rows", "session"], ["span", "1d"], ["end", "2026-11-01T00:00:00Z"]]);
  assert.deepEqual(J(P.viewParams({ trows: "card", tperiod: [["span", "1w"], ["span", ""]] }, "timeline")), [["span", "1w"], ["span", ""]]);
  assert.ok(P.cardsPage("timeline") && P.pageOf("timeline") === "timeline" && P.pageOf("bogus") === "kanban" && P.pageOf("constructor") === "kanban");
  assert.deepEqual(["kanban", "table", "timeline", "progress", "decisions", "subprojects", "x"].map(P.pageName), ["칸반", "표", "타임라인", "진행", "결정 기록", "갈래 정의", "칸반"]);
  assert.equal(P.viewState([["group", "parent"]], "kanban", [], []).group, "parent");
  // 칸반의 열 안 묶기는 첫 group 값 하나다(주소의 둘째 값이 첫 값을 덮지 않는다 - 칸반 주소는 group 을 하나만 적는다)
  assert.equal(P.viewState([["group", "branch"], ["group", "parent"]], "kanban", [], []).group, "branch");
  assert.equal(P.viewState([["sort", "모름"]], "table", LISTS.cols, LISTS.groups).sort, null);
  // 칸반 주소에는 표 칸을 안 적는다(상태에는 남는다)
  assert.deepEqual(J(P.viewParams({ group: "branch", tgroup: ["assignee"], cols: ["title"], sort: { key: "title", desc: false } }, "kanban")), [["group", "branch"]]);
  assert.equal(P.readAddress([["page", "table"]], LISTS).page, "table");
  assert.equal(P.pageOf("table"), "table");
  assert.ok(P.cardsPage("table") && P.cardsPage("kanban") && !P.cardsPage("progress"));
  // 표 화면 주소의 거르기도 주소 거르기(extra)로 읽는다 - 칸반과 같은 질의
  assert.deepEqual(J(P.filterState([["column", "done"]], LISTS.keys, "table").extra), [["column", "done"]]);
});

test("sameAddress 는 tab · item · done 과 무관하게 같은 화면인가다 - 묶기 · 열은 차례가 뜻이고, 키 · 값 경계를 지키며, 검색은 서버 정규형", () => {
  assert.ok(P.sameAddress([["project", "p"], ["turn", "mine"], ["tab", "@mine"], ["item", "x"]], [["turn", "mine"], ["project", "p"]]));
  assert.ok(!P.sameAddress([["project", "p"], ["turn", "mine"]], [["project", "p"], ["view", "all"]]));
  assert.ok(!P.sameAddress([["label", "a"], ["label", "b"]], [["label", "a"]]));
  // 거르기 값은 차례 무관(OR), 묶기 · 열은 차례가 다르면 다른 화면(「바뀜」 · 저장 단추가 사라지지 않게)
  assert.ok(P.sameAddress([["label", "a"], ["label", "b"]], [["label", "b"], ["label", "a"]]));
  assert.ok(!P.sameAddress([["group", "parent"], ["group", "label"]], [["group", "label"], ["group", "parent"]]));
  assert.ok(!P.sameAddress([["col", "title"], ["col", "after"]], [["col", "after"], ["col", "title"]]));
  // 값 하나 「a&label=b」는 값 둘 a · b 가 아니다(키 · 값 경계)
  assert.ok(!P.sameAddress([["label", "a&label=b"]], [["label", "a"], ["label", "b"]]));
  assert.ok(!P.sameAddress([["label", "a=b"]], [["label=a", "b"]]));
  // 검색어는 서버 정규형으로 맞댄다 - 앞뒤 공백만 다른 검색 · 공백뿐인 검색은 같은 화면
  assert.ok(P.sameAddress([["q", " 찾기\t"]], [["q", "찾기"]]));
  assert.ok(P.sameAddress([["q", "   "]], []));
  assert.ok(!P.sameAddress([["q", "찾 기"]], [["q", "찾기"]]));
});

test("검색 정규형(normalQ)은 서버 board.normalQ 와 같다(Go ParseFilterQuery 가 지은 값) - 질의 · 저장 · 맞대기가 이 하나", () => {
  assert.ok((viewFixture.q || []).length >= 8, "Go 가 준 검색 정규형 표가 없다");
  for (const [raw, norm] of viewFixture.q) assert.equal(P.normalQ(raw), norm, JSON.stringify(raw));
  // 질의(filterPairs)와 저장(viewSpecOf)이 같은 정규형을 싣는다 - 저장한 바로 뒤 「바뀜」이 뜨지 않는다
  const s = { project: "p", page: "kanban", ...st0, q: "\u00a0찾기 ", group: "", tgroup: [], cols: [], sort: null };
  assert.deepEqual(J(P.viewSpecOf(s, viewFixture.single)).spec.filter.q, ["찾기"]);
  const t = { id: "v0000000000000001", kind: "kanban", spec: { filter: { turn: "mine", q: ["찾기"] }, group: [], columns: [], sort: null },
    query: "project=p&q=%EC%B0%BE%EA%B8%B0&turn=mine" };
  assert.equal(P.currentTab({ ...s, tab: t.id }, { views: [t] }).changed, false);
  assert.equal(P.normalQ(null), "");
});

test("boardFresh: 화면(칸반 ↔ 표)을 바꾸면 경로가 달라 옛 답을 버리고, 표는 질의 한 장(ui/query.json)을 읽는다", () => {
  const s = { project: "p", done: 30, seqB: 3, ...st0, page: "kanban" };
  const sent = P.boardSent(s);
  assert.ok(sent.query.startsWith("ui/board.json?"));
  assert.equal(P.boardFresh(sent, { ...s, page: "table" }), false);
  assert.ok(P.boardPath({ ...s, page: "table" }).startsWith("ui/query.json?project=p&done=30"));
  const t = P.boardSent({ ...s, page: "table" });
  assert.equal(P.boardFresh(t, { ...s, page: "table" }), true);
  assert.equal(P.boardFresh(t, { ...s, page: "kanban" }), false);
  // 표의 묶기 · 열 · 정렬은 화면 칸이라 질의가 아니다(바꿔도 같은 답을 쓴다 - 다시 읽지 않는다)
  assert.equal(P.boardFresh(t, { ...s, page: "table", tgroup: ["assignee"], sort: { key: "title", desc: true }, cols: ["title"] }), true);
});

test("보기 목록 늦은 답: 프로젝트를 바꿨거나 더 새 읽기가 나갔으면 버린다", () => {
  const s = { project: "p", seqV: 2 };
  const sent = J(P.viewsSent(s));
  assert.equal(P.viewsFresh(sent, s), true);
  assert.equal(P.viewsFresh(sent, { ...s, seqV: 3 }), false);
  assert.equal(P.viewsFresh(sent, { ...s, project: "q" }), false);
});

// views 는 views.json 꼴의 표본이다(공용 · 개인 · 숨김 · 못 읽음).
const vrow = (id, o = {}) => ({ id, project: "p/1", name: "보기 " + id, kind: "table", personal: false, rev: 1, hidden: false, can_delete: true,
  spec: { filter: {}, group: [], columns: [], sort: null }, query: "project=p%2F1", ...o });
const VIEWS = { project: "p/1", prefs_rev: "abc", can_write: true, views: [
  vrow("v1", { kind: "kanban", spec: { filter: { label: ["ui"] }, group: ["parent"], columns: [], sort: null }, query: "project=p%2F1&label=ui" }),
  vrow("v2", { personal: true, hidden: true, spec: { filter: { turn: "mine" }, group: ["assignee", "label"], columns: ["title", "after"], sort: { key: "age", desc: true } },
    query: "project=p%2F1&turn=mine" }),
  vrow("v3", { unreadable: true, query: "" })] };

test("탭 줄: 고정 탭(내 차례 · 전체) 다음 숨기지 않은 보기(서버 차례), 탭 주소 → 상태 → 「바뀜」", () => {
  assert.deepEqual(J(P.tabsOf(VIEWS)).map((t) => t.id), [P.TAB_MINE, P.TAB_ALL, "v1", "v3"]);
  assert.deepEqual(J(P.tabsOf(null)).map((t) => t.id), [P.TAB_MINE, P.TAB_ALL]);
  // 고정 탭: 칸반 · 내 차례 / 칸반 · 거르기 없음
  assert.deepEqual(J(P.tabAddress(P.FIXED_TABS[0], "p/1")), [["project", "p/1"], ["turn", "mine"]]);
  assert.deepEqual(J(P.tabAddress(P.FIXED_TABS[1], "p/1")), [["project", "p/1"], ["view", "all"]]);
  // 저장된 표 보기: 서버 query + 화면 + spec 의 묶기 · 열 · 정렬
  const v2 = VIEWS.views[1];
  const st = { ...J(P.readAddress(J(P.tabAddress(v2, "p/1")), LISTS)), project: "p/1", tab: "v2" };
  assert.equal(st.page, "table");
  assert.equal(st.mine, true);
  assert.deepEqual([st.tgroup, st.cols, st.sort], [["assignee", "label"], ["title", "after"], { key: "age", desc: true }]);
  let cur = J(P.currentTab(st, VIEWS));
  assert.deepEqual([cur.id, cur.changed], ["v2", false]); // 숨긴 보기라도 지금 탭이면 찾는다
  cur = J(P.currentTab({ ...st, sort: null }, VIEWS));
  assert.deepEqual([cur.id, cur.changed], ["v2", true]);
  // 칸반 보기(부모로 묶기)
  const k = { ...J(P.readAddress(J(P.tabAddress(VIEWS.views[0], "p/1")), LISTS)), project: "p/1" };
  assert.deepEqual([k.page, k.group, k.mine, k.label], ["kanban", "parent", false, "ui"]);
  // tab 없는 주소: 같은 고정 탭이 있으면 그것, 없으면 없음
  const home = { project: "p/1", page: "kanban", ...st0, group: "", tgroup: [], cols: [], sort: null, tab: "" };
  assert.equal(P.currentTab(home, VIEWS).id, P.TAB_MINE);
  assert.equal(P.currentTab({ ...home, mine: false }, VIEWS).id, P.TAB_ALL);
  assert.equal(P.currentTab({ ...home, label: "x" }, VIEWS).id, "");
  assert.deepEqual(J(P.currentTab({ ...home, tab: P.TAB_MINE, label: "x" }, VIEWS)).changed, true);
  // 목록에 없는 보기 id(지워짐 · 남의 개인 보기)는 주소로 고정 탭을 찾는다
  assert.equal(P.currentTab({ ...home, tab: "v9" }, VIEWS).id, P.TAB_MINE);
  // 화면 kind 가 칸반 · 타임라인이면 그 화면, 그 밖은 표로 연다
  assert.deepEqual(["kanban", "table", "timeline", "모름"].map((kind) => P.tabPage({ kind })), ["kanban", "table", "timeline", "table"]);
});

test("보기 spec 왕복: Go 가 정규화한 저장된 보기 → 탭 주소 → 상태 → viewSpecOf 가 같은 spec 이다(거르기 · 묶기 · 열 · 정렬 · 화면)", () => {
  assert.ok(viewQueries.some((vq) => vq.kind === "table"), "Go 가 지은 표 보기가 없다");
  assert.ok(viewQueries.some((vq) => vq.kind === "timeline"), "Go 가 지은 타임라인 보기가 없다");
  for (const vq of viewQueries) {
    const t = { id: "v0000000000000001", kind: vq.kind, spec: vq.spec, query: vq.query };
    const st = { ...J(P.readAddress(J(P.tabAddress(t, "p/1")), LISTS)), project: "p/1" };
    const got = J(P.viewSpecOf(st, viewFixture.single));
    assert.equal(got.kind, vq.kind, vq.name);
    assert.deepEqual(got.spec, J(vq.spec), vq.name);
    assert.equal(P.currentTab({ ...st, tab: t.id }, { views: [t] }).changed, false, vq.name + " - 연 바로 뒤 「바뀜」");
  }
  // 저장 꼴: 칸반은 열 안 묶기 하나 · 열 · 정렬 없음, 표는 고른 열(비면 기본 열 - 빈 목록)
  const s = { project: "p", page: "kanban", ...st0, q: "  찾기 ", group: "branch", tgroup: ["assignee"], cols: ["title"], sort: { key: "title", desc: false } };
  assert.deepEqual(J(P.viewSpecOf(s, viewFixture.single)), { kind: "kanban", spec: { filter: { turn: "mine", q: ["찾기"] }, group: ["branch"], columns: [], sort: null } });
  assert.deepEqual(J(P.viewSpecOf({ ...s, page: "table", mine: false, q: "", cols: [] }, viewFixture.single)),
    { kind: "table", spec: { filter: {}, group: ["assignee"], columns: [], sort: { key: "title", desc: false } } });
  // 타임라인은 거르기만(칸반 열 안 묶기 · 표 칸 · 줄 · 기간은 안 싣는다)
  assert.deepEqual(J(P.viewSpecOf({ ...s, page: "timeline", trows: "session", tperiod: [["span", "1d"], ["end", "2026-11-01T00:00:00Z"]] }, viewFixture.single)),
    { kind: "timeline", spec: { filter: { turn: "mine", q: ["찾기"] }, group: [], columns: [], sort: null } });
});

test("탭 관리: 볼 수 있는 보기 전부의 차례 · 숨김 초안, 옮기기는 끝에서 멈추고, 본문은 본 prefs_rev 와 차례 안의 숨김만", () => {
  const d = J(P.prefsDraft(VIEWS));
  assert.deepEqual(d, { project: "p/1", rev: "abc", order: ["v1", "v2", "v3"], hidden: ["v2"] });
  assert.deepEqual(J(P.moveTab(d.order, 0, -1)), ["v1", "v2", "v3"]);
  assert.deepEqual(J(P.moveTab(d.order, 2, 1)), ["v1", "v2", "v3"]);
  assert.deepEqual(J(P.moveTab(d.order, 2, -1)), ["v1", "v3", "v2"]);
  assert.deepEqual(J(P.moveTab(d.order, 0, 1)), ["v2", "v1", "v3"]);
  assert.deepEqual(J(P.prefsBody({ ...d, order: ["v3", "v1"], hidden: ["v2", "v1"] })), { project: "p/1", order: ["v3", "v1"], hidden: ["v1"], expected_prefs: "abc" });
  assert.deepEqual(J(P.prefsDraft(null)), { project: "", rev: "", order: [], hidden: [] });
});

test("편집 기준: 연 때의 판(rev)이 저장의 expected_rev 다 - 목록을 다시 읽어 더 높은 rev 를 보아도 기준은 그대로이고 「그사이 바뀜」이다", () => {
  const v1 = vrow("v1", { rev: 1, spec: { filter: { label: ["ui"] }, group: [], columns: [], sort: null }, query: "project=p%2F1&label=ui" });
  const list1 = { ...VIEWS, views: [v1] };
  // 창 A 가 v1 을 연다(applyTab - 기준 = 연 판) → 정렬을 바꾼다
  let st = { ...J(P.readAddress(J(P.tabAddress(v1, "p/1")), LISTS)), project: "p/1", tab: "v1", tabBase: v1 };
  st = { ...st, sort: { key: "title", desc: false } };
  let cur = J(P.currentTab(st, list1));
  assert.deepEqual([cur.id, cur.changed, cur.stale], ["v1", true, false]);
  // 창 B 가 v1 을 고쳐 rev 2 가 됐다 - 창 A 가 목록을 다시 읽는다(탭이 다시 보임 · 다른 쓰기 뒤)
  const v1b = { ...v1, rev: 2, spec: { filter: { label: ["bug"] }, group: [], columns: [], sort: null }, query: "project=p%2F1&label=bug" };
  const list2 = { ...VIEWS, views: [v1b] };
  st = { ...st, tabBase: J(P.baseAfterList(st.tabBase, st.tab, list2)) };
  assert.equal(st.tabBase.rev, 1, "목록의 새 판으로 기준을 올렸다");
  cur = J(P.currentTab(st, list2));
  assert.deepEqual([cur.id, cur.changed, cur.stale, cur.tab.rev, cur.base.rev], ["v1", true, true, 2, 1]);
  // [이 보기에 저장]은 연 때의 rev 1 을 싣는다 - 서버가 409 로 막는다(창 B 의 거르기를 말없이 덮지 않는다)
  const body = J(P.updateBody(st, st.tabBase, viewFixture.single, LISTS));
  assert.deepEqual([body.op, body.id, body.expected_rev, body.spec.filter], ["update", "v1", 1, { label: ["ui"] }]);
  // [새 판 열기](applyTab(목록의 판))만 기준을 올린다
  assert.equal(P.baseAfterList(v1b, "v1", list2).rev, 2);
  // 주소의 tab= 을 처음 찾으면(기준 없음 · 다른 보기의 기준) 목록의 그 보기가 기준이다. 고정 탭 · 목록에 없으면 기준이 없다.
  assert.equal(P.baseAfterList(null, "v1", list2).rev, 2);
  assert.equal(P.baseAfterList(vrow("v9"), "v1", list2).rev, 2);
  assert.equal(P.baseAfterList(v1, "v9", list2), null);
  assert.equal(P.baseAfterList(v1, P.TAB_MINE, list2), null);
  // 목록이 기준과 같은 판이면 「그사이 바뀜」이 아니다
  assert.equal(P.currentTab({ ...st, tabBase: v1b }, list2).stale, false);
});

test("보기 갱신은 사람이 바꾼 칸만 지금 값이다 - 화면이 못 그린 묶기 · 열 · 정렬 · 종류(timeline)는 원래 spec 그대로", () => {
  // 칸반 보기인데 서버가 받은 두 번째 묶기 · 열 · 정렬이 있다(칸반 화면은 열 때 버린다)
  const kv = vrow("vk", { kind: "kanban", rev: 3, spec: { filter: { label: ["ui"] }, group: ["assignee", "label"], columns: ["title", "after"],
    sort: { key: "age", desc: true } }, query: "project=p%2F1&label=ui" });
  const st = { ...J(P.readAddress(J(P.tabAddress(kv, "p/1")), LISTS)), project: "p/1", tab: "vk" };
  assert.deepEqual(J(P.updateBody(st, kv, viewFixture.single, LISTS)).spec, J(kv.spec)); // 아무것도 안 바꾸면 원래 spec 그대로
  const b = J(P.updateBody({ ...st, label: "bug" }, kv, viewFixture.single, LISTS));
  assert.deepEqual([b.kind, b.spec.filter, b.spec.group, b.spec.columns, b.spec.sort],
    ["kanban", { label: ["bug"] }, ["assignee", "label"], ["title", "after"], { key: "age", desc: true }]);
  // 열 안 묶기를 고르면 그 칸만 바뀐다
  assert.deepEqual(J(P.updateBody({ ...st, group: "parent" }, kv, viewFixture.single, LISTS)).spec.group, ["parent"]);
  // 화면을 표로 바꾸면 종류 · 묶기 · 열 · 정렬이 표 화면 값이다(사람이 화면을 골랐다)
  assert.equal(J(P.updateBody({ ...st, page: "table" }, kv, viewFixture.single, LISTS)).kind, "table");
  // timeline 보기는 타임라인으로 열린다 - 거르기만 바꿔 저장하면 종류 · 화면이 못 그리는 묶기는 원래 그대로, 줄 · 기간은 저장하지 않는다
  const tv = vrow("vt", { kind: "timeline", rev: 1, spec: { filter: {}, group: ["parent"], columns: [], sort: null }, query: "project=p%2F1" });
  const ts = { ...J(P.readAddress(J(P.tabAddress(tv, "p/1")), LISTS)), project: "p/1", tab: "vt" };
  assert.deepEqual([ts.page, ts.trows, ts.tperiod], ["timeline", "card", []]);
  assert.deepEqual(J(P.updateBody(ts, tv, viewFixture.single, LISTS)).spec, J(tv.spec));
  const tb = J(P.updateBody({ ...ts, label: "ui", trows: "person", tperiod: [["span", "30d"], ["end", "2026-11-01T00:00:00Z"]] }, tv, viewFixture.single, LISTS));
  assert.deepEqual([tb.kind, tb.spec.filter, tb.spec.group, tb.spec.sort], ["timeline", { label: ["ui"] }, ["parent"], null]);
  // 줄 · 기간만 바꾼 타임라인은 「바뀜」이 아니다(저장된 보기에 안 싣는 칸)
  assert.equal(P.currentTab({ ...ts, trows: "session", tperiod: [["span", "1d"], ["end", "2026-11-01T00:00:00Z"]] }, { views: [tv] }).changed, false);
  assert.equal(P.currentTab({ ...ts, label: "ui" }, { views: [tv] }).changed, true);
  // 타임라인 화면에서 표로 바꾸면 사람이 화면을 골랐다 - 종류는 표
  assert.equal(J(P.updateBody({ ...ts, page: "table" }, tv, viewFixture.single, LISTS)).kind, "table");
  // 거르기 값의 차례만 바뀐 것은 바꾼 것이 아니다(원문 그대로)
  const lv = vrow("vl", { kind: "table", spec: { filter: { label: ["b", "a"] }, group: [], columns: [], sort: null }, query: "project=p%2F1&label=b&label=a" });
  const ls = { ...J(P.readAddress(J(P.tabAddress(lv, "p/1")), LISTS)), project: "p/1", tab: "vl" };
  assert.deepEqual(J(P.updateBody({ ...ls, extra: [["label", "a"], ["label", "b"]] }, lv, viewFixture.single, LISTS)).spec.filter, { label: ["b", "a"] });
  assert.equal(P.specPart("filter", { label: ["b", "a"], q: ["x"] }), P.specPart("filter", { q: ["x"], label: ["a", "b"] }));
  assert.notEqual(P.specPart("group", ["a", "b"]), P.specPart("group", ["b", "a"]));
});

test("저장 관문: 받은 답의 거르기만, 서버가 거절한 거르기 · 한 값 키 되풀이는 만들기 · 이 보기에 저장을 보내지 않는다", () => {
  const s = { project: "p", page: "table", ...st0, mine: false, group: "", tgroup: [], cols: [], sort: null, refused: "" };
  const ok = { ...s, boardQ: P.filterKey(s) };
  assert.equal(P.saveRefusal(ok, viewFixture.single), "");
  assert.match(P.saveRefusal({ ...ok, label: "새" }, viewFixture.single), /답을 아직/); // 거르기를 바꾼 뒤 답이 오기 전
  assert.match(P.saveRefusal({ ...s, boardQ: P.filterKey(s), refused: "같은 키를 되풀이했다" }, viewFixture.single), /거절/);
  // from 이 두 번인 주소: 서버 질의가 거절한다 - 저장도 거절(마지막 값만 남긴 다른 보기를 만들지 않는다)
  const dup = { ...s, extra: [["from", "2026-01-01T00:00:00Z"], ["from", "2026-02-01T00:00:00Z"]] };
  assert.match(P.viewSpecOf(dup, viewFixture.single).error, /from/);
  assert.match(P.saveRefusal({ ...dup, boardQ: P.filterKey(dup) }, viewFixture.single), /from/);
  assert.equal(J(P.updateBody({ ...dup, tab: "v1" }, vrow("v1"), viewFixture.single, LISTS)).error !== undefined, true);
  assert.equal(P.specFilter([["label", "a"], ["label", "b"], ["to", "x"]], viewFixture.single).dup, "");
});

test("쓰기 답 자리: 결과는 늘 알리지만 칸 접기 · 다시 펴기는 보낸 때의 칸이 그대로일 때, 탭 · 기준 바꾸기는 프로젝트 · 탭이 그대로일 때만", () => {
  const panel = { kind: "manage", project: "p", d: null };
  const s = { project: "p", tab: "v1", tabPanel: panel };
  const at = J(P.writeAt(s));
  at.panel = panel; // 같은 칸(정체)
  assert.deepEqual(J(P.writeSpot(at, s)), { tab: true, panel: true });
  assert.deepEqual(J(P.writeSpot(at, { ...s, tabPanel: { ...panel } })), { tab: true, panel: false }); // 그사이 다른 칸을 폈다
  assert.deepEqual(J(P.writeSpot(at, { ...s, tab: "v2" })), { tab: false, panel: false }); // 같은 프로젝트에서 다른 탭을 눌렀다
  assert.deepEqual(J(P.writeSpot(at, { ...s, project: "q" })), { tab: false, panel: false }); // 프로젝트를 바꿨다
});

test("꼬리표 묶기: 원장에 같은 꼬리표가 둘인 카드도 그 묶음에 한 번", () => {
  const rows = J(P.tableRows([tc("k1", { labels: ["긴급", "긴급", "ui"] })], { tgroup: ["label"], sort: null }, X()));
  assert.deepEqual(rows.map((r) => (r.kind === "group" ? r.text + "(" + r.n + ")" : r.card.id)), ["꼬리표: ui(1)", "k1", "꼬리표: 긴급(1)", "k1"]);
});

test("실패 줄: 칸반은 표 전용 축(선행 · 마지막 판단)을 안 보이고, 표는 보이는 열 · 정렬 키의 축만 보인다", () => {
  const fs = ["family", "after", "last_judgment", "subproject"].map((axis) => ({ axis }));
  const axes = (xs) => J(xs).map((f) => f.axis);
  assert.deepEqual(axes(P.screenFailures(fs, "kanban")), ["family", "subproject"]);
  assert.deepEqual(axes(P.screenFailures(fs, "table", ["title", "after"], null)), ["family", "after", "subproject"]);
  assert.deepEqual(axes(P.screenFailures(fs, "table", ["title"], { key: "last_judgment", desc: true })), ["family", "last_judgment", "subproject"]);
  assert.deepEqual(axes(P.screenFailures(null, "table", [], null)), []);
});

test("고정 탭은 주소로 정해진다 - 「내 차례」에서 내 차례를 끄면 주소가 같은 「전체」가 지금 탭이다", () => {
  const home = { project: "p/1", page: "kanban", ...st0, group: "", tgroup: [], cols: [], sort: null, tab: P.TAB_MINE };
  assert.deepEqual(J(P.currentTab({ ...home, mine: false }, VIEWS)).id, P.TAB_ALL);
  assert.deepEqual([P.currentTab({ ...home, mine: false }, VIEWS).changed], [false]);
  const c = J(P.currentTab({ ...home, label: "x" }, VIEWS)); // 다른 고정 탭과도 다르면 붙은 탭이 「바뀜」
  assert.deepEqual([c.id, c.changed], [P.TAB_MINE, true]);
  assert.ok(P.isFixedTab(P.TAB_ALL) && !P.isFixedTab("v1") && !P.isFixedTab(""));
});

// ---- 타임라인(?page=timeline) ----
test("타임라인 질의: 거르기 쌍(칸반과 같은 filterPairs) · 기간 쌍(원문 그대로)만 싣고 done · 줄 묶기는 안 싣는다", () => {
  const s = { project: "p/1", done: 90, seqB: 1, ...st0, mine: false, label: "ui", extra: [["column", "done"]], page: "timeline", trows: "person", tperiod: [["span", "1d"]] };
  assert.equal(P.boardPath(s), "ui/timeline.json?project=p%2F1&label=ui&column=done&span=1d");
  // 기간 쌍이 없으면 안 싣는다(서버 기본 7일 · 실시간), 끝만 있으면 끝만
  assert.equal(P.boardPath({ ...s, tperiod: [] }), "ui/timeline.json?project=p%2F1&label=ui&column=done");
  assert.equal(P.boardPath({ ...s, tperiod: [["end", "2026-11-01T00:00:00Z"]] }), "ui/timeline.json?project=p%2F1&label=ui&column=done&end=2026-11-01T00%3A00%3A00Z");
  // 주소의 원문은 접지 않고 싣는다 - 되풀이 · 빈 값 · 꼴 밖 · 차례 그대로(서버가 400 bad_period → [기본 기간으로])
  const raw = [["end", ""], ["span", "1w"], ["span", "7d"], ["end", "어제"]];
  assert.deepEqual(J(P.queryPairs(P.timelineQuery({ ...s, tperiod: raw }))).slice(3), raw);
  // 주소 → 상태 → 질의 왕복: 처음 주소의 기간 원문이 질의에 그대로 닿는다
  const addr = P.readAddress([["page", "timeline"], ["span", "1w"], ["end", ""]], LISTS);
  assert.deepEqual(J(P.queryPairs(P.timelineQuery({ ...s, ...addr, mine: false, label: "", extra: [] }))), [["project", "p/1"], ["span", "1w"], ["end", ""]]);
  // 같은 거르기면 칸반 질의와 같은 거르기 쌍이다(서버가 같은 buildBoardQuery 로 같은 카드 집합을 읽는다)
  const kq = P.queryPairs(P.boardQuery(s)).filter((kv) => kv[0] !== "done");
  const tq = P.queryPairs(P.timelineQuery(s)).filter((kv) => kv[0] !== "span" && kv[0] !== "end");
  assert.deepEqual(J(tq), J(kq));
  assert.equal(P.timelineQuery({ ...s, mine: true }).indexOf("turn=mine") >= 0, true);
});

test("타임라인 늦은 답: 기간(길이 · 끝) · 거르기 · 화면을 바꾼 뒤 온 옛 창의 답은 버리고, 줄 묶기만 바꾼 것은 같은 답이다", () => {
  const s = { project: "p", done: 30, seqB: 3, ...st0, page: "timeline", trows: "card", tperiod: [] };
  const sent = J(P.boardSent(s));
  assert.equal(P.boardFresh(sent, s), true);
  assert.equal(P.boardFresh(sent, { ...s, trows: "session" }), true);
  for (const d of [{ tperiod: [["span", "1d"]] }, { tperiod: [["end", "2026-11-01T00:00:00Z"]] }, { label: "x" }, { page: "table" }, { project: "q" }, { seqB: 4 }]) {
    assert.equal(P.boardFresh(sent, { ...s, ...d }), false, JSON.stringify(d));
  }
  // 표의 답을 타임라인으로 그리지 않는다(경로가 다르다)
  assert.equal(P.boardFresh(J(P.boardSent({ ...s, page: "table" })), s), false);
});

test("확대 · 축소는 정해진 칸을 한 칸씩(칸 사이 값은 그 방향 가장 가까운 칸, 끝이면 그대로), 이동은 반 칸씩 - 지금에 닿으면 실시간", () => {
  assert.deepEqual(J(P.TL_ZOOM), ["6h", "1d", "3d", "7d", "14d", "30d", "90d"]);
  assert.equal(P.zoomSpan("7d", -1), "3d");
  assert.equal(P.zoomSpan("7d", 1), "14d");
  assert.equal(P.zoomSpan("6h", -1), "6h");
  assert.equal(P.zoomSpan("90d", 1), "90d");
  assert.equal(P.zoomSpan("36h", -1), "1d");
  assert.equal(P.zoomSpan("36h", 1), "3d");
  assert.equal(P.zoomSpan("1h", -1), "1h");
  assert.equal(P.zoomSpan("1h", 1), "6h");
  assert.equal(P.zoomSpan("이상", 1), "14d"); // 꼴 밖이면 기본 기간에서 간다
  assert.equal(P.zoomSpan("이상", -1), "3d");
  assert.deepEqual([P.spanMs("6h"), P.spanMs("2d"), P.spanMs("1w"), P.spanMs("-1d"), P.spanMs("")], [6 * 3600000, 2 * 86400000, 0, 0, 0]);
  assert.deepEqual([P.spanText("6h"), P.spanText("07d"), P.spanText("36h")], ["6시간", "7일", "36시간"]);
  assert.deepEqual(J(P.spanOptions("36h")).map((o) => o.value), ["6h", "1d", "36h", "3d", "7d", "14d", "30d", "90d"]);
  assert.deepEqual(J(P.spanOptions("7d")).map((o) => o.label), ["6시간", "1일", "3일", "7일", "14일", "30일", "90일"]);
  const now = "2026-12-05T12:00:00.123456Z";
  assert.equal(P.shiftEnd("", "1d", -1, now), "2026-12-05T00:00:00Z"); // 실시간에서 이전 = 서버 지금 - 반 칸(초 단위로 자른다)
  assert.equal(P.shiftEnd("2026-12-05T00:00:00Z", "1d", -1, now), "2026-12-04T12:00:00Z");
  assert.equal(P.shiftEnd("2026-12-04T12:00:00Z", "1d", 1, now), "2026-12-05T00:00:00Z");
  assert.equal(P.shiftEnd("2026-12-05T00:00:00Z", "1d", 1, now), ""); // 지금에 닿으면 실시간
  assert.equal(P.shiftEnd("", "1d", 1, now), "");
  assert.equal(P.shiftEnd("어제", "6h", -1, now), "2026-12-05T09:00:00Z"); // 못 읽는 끝은 지금에서
  assert.equal(P.periodRefused({ status: 400, body: { error: { code: "bad_period" } } }), true);
  assert.equal(P.periodRefused({ status: 400, body: { error: { code: "bad_filter" } } }), false);
  assert.equal(P.periodRefused({ status: 0, body: null }), false);
});

test("기간 쌍: 칸 · 단추는 첫 span(꼴 밖이면 기본) · 첫 end 로 그리고, 단추가 고른 기간은 정규형 쌍(기본 길이 · 실시간은 안 적는다)으로 쓴다", () => {
  assert.deepEqual(J(P.periodOf([])), { span: "7d", end: "" });
  assert.deepEqual(J(P.periodOf([["span", "36h"], ["end", "2026-11-01T00:00:00Z"]])), { span: "36h", end: "2026-11-01T00:00:00Z" });
  assert.deepEqual(J(P.periodOf([["span", "1w"], ["span", "1d"], ["end", ""], ["end", "어제"]])), { span: "7d", end: "" }); // 첫 값만 본다 - 판정은 서버
  assert.deepEqual(J(P.periodPairs("7d", "")), []);
  assert.deepEqual(J(P.periodPairs("1d", "")), [["span", "1d"]]);
  assert.deepEqual(J(P.periodPairs("7d", "2026-11-01T00:00:00Z")), [["end", "2026-11-01T00:00:00Z"]]);
  assert.deepEqual(J(P.periodPairs("30d", "2026-11-01T00:00:00Z")), [["span", "30d"], ["end", "2026-11-01T00:00:00Z"]]);
  // 꼴 밖 원문에서 단추를 누르면 그린 기간(기본 · 지금)에서 옮긴 정규형이다 - 원문의 되풀이는 남지 않는다
  const pd = P.periodOf([["span", "1w"], ["span", "1d"]]);
  assert.deepEqual(J(P.periodPairs(P.zoomSpan(pd.span, -1), pd.end)), [["span", "3d"]]);
});

// tlv 는 타임라인 응답 꼴의 표본이다(막대 · 점은 서버처럼 때 순): 카드 셋(c3 은 기간 안에 일이 없다) · 세션 셋(s3 은 세션 행 없음, s2 는 계정 없음) · 사람 하나.
const tlv = () => ({
  start: "2026-12-01T00:00:00Z", end: "2026-12-02T00:00:00Z", at: "2026-12-02T00:00:00Z", live: true,
  cards: [{ id: "c1", title: "첫 카드" }, { id: "c2", title: "둘째" }, { id: "c3", title: "조용한 카드" }],
  spans: [
    { item: "c1", session: "s1", start: "2026-11-30T00:00:00Z", end: "2026-12-01T06:00:00Z", end_kind: "item.finish" },
    { item: "c2", session: "s1", start: "2026-12-01T03:00:00Z", end: null, end_kind: "" },
    { item: "c2", session: "s3", start: "2026-12-01T01:00:00Z", end: "2026-12-01T02:00:00Z", end_kind: "claim.leave" },
  ],
  points: [
    { kind: "judgment", key: "j1", at: "2026-12-01T05:00:00Z", items: ["c1", "c2"], judgment_kind: "decision", line: "결정 한 줄", session: "s1", author: "" },
    { kind: "landing", key: "landing:9", at: "2026-12-01T05:30:00Z", items: ["c1"], session: "s1", author: "" },
    { kind: "human", key: "j2", at: "2026-12-01T07:00:00Z", items: ["c2"], act: "note", line: "댓글", session: "", author: "acc1" },
    { kind: "judgment", key: "j3", at: "2026-12-01T08:00:00Z", items: ["c2"], judgment_kind: "handoff", line: "넘김", session: "s2", author: "" },
    { kind: "judgment", key: "j4", at: "2026-12-01T09:00:00Z", items: ["c2"], judgment_kind: "ask", line: "물음", session: "", author: "" },
  ],
  sessions: [{ id: "s1", found: true, label: "일꾼", machine: "기기1", account: "acc1" }, { id: "s2", found: true, label: "", machine: "", account: "" },
    { id: "s3", found: false, label: "", machine: "", account: "" }],
  people: [{ id: "acc1", login: "one", name: "하나" }],
  omitted: { spans: 0, points: 0, outside_read: 2, landings_unmatched: 1 },
});

test("줄 묶기: 카드 줄(서버 차례 · 일 없는 카드는 셈) · 세션 줄(세션 없는 점은 화면 줄) · 사람 줄(모름 ≠ 없음) - 다시 읽지 않는다", () => {
  const v = tlv();
  const shape = (g) => J(g.rows).map((r) => [r.name, r.bars.map((b) => b.label).join(","), r.points.map((p) => p.key).join(",")]);
  const card = P.timelineRows(v, "card");
  assert.deepEqual(shape(card), [["첫 카드", "일꾼", "j1,landing:9"], ["둘째", "일꾼,s3", "j1,j2,j3,j4"]]);
  assert.equal(card.idle, 1);
  assert.deepEqual(J(card.rows).map((r) => [r.item, r.sub]), [["c1", "c1"], ["c2", "c2"]]);
  assert.equal(J(card.rows)[1].bars[0].title, "둘째"); // 막대 title 은 카드 제목
  const sess = P.timelineRows(v, "session");
  assert.deepEqual(shape(sess), [["일꾼", "c1,c2", "j1,landing:9"], ["s3", "c2", ""], ["화면(세션 없음)", "", "j2,j4"], ["s2", "", "j3"]]);
  assert.equal(J(sess.rows)[1].sub, "세션 행 없음");
  const ppl = P.timelineRows(v, "person");
  // 세션 s1 의 계정 · 쓴 계정 acc1 은 한 줄, 세션 행을 못 찾은 s3 은 「계정 미확인」, 계정 없는 세션 s2 · 쓴 사람 없는 화면 점은 「계정 없음」
  assert.deepEqual(shape(ppl), [["하나", "c1,c2", "j1,landing:9,j2"], ["계정 미확인", "c2", ""], ["계정 없음", "", "j3,j4"]]);
  assert.equal(P.timelineRows({ ...v, people: [] }, "person").rows[0].name, "acc1"); // 계정 칸을 못 읽었으면 id
  assert.deepEqual(J(P.timelineRows(null, "card")), { rows: [], idle: 0 });
  // 안 그린 것 줄: 읽은 장 밖 · 안 걸린 랜딩 · 일 없는 카드(표시 상한 생략이 없으면 그 줄은 없다)
  // 다 그린 답의 일 없는 카드는 말하지 않는다(그리는 방식의 해명 - 줄이 없을 뿐이다)
  const notes = J(P.timelineNotes(v, card.idle));
  assert.deepEqual(notes, ["읽은 장 밖 카드 2장은 안 그렸다", "거른 카드에 안 걸린 랜딩 1건은 안 그렸다"]);
  assert.deepEqual(J(P.timelineNotes({ omitted: { spans: 3, points: 0 } }, 0)), ["표시 상한으로 뺌: 막대 3개 - 기간을 좁혀라"]); // 0 인 것은 안 단다
  assert.deepEqual(J(P.timelineNotes({ omitted: { spans: 1, points: 2, point_cards: 7 } }, 0)),
    ["표시 상한으로 뺌: 막대 1개 · 점 2개 · 점에 걸린 카드 7쌍 - 기간을 좁혀라"]);
  assert.deepEqual(J(P.timelineNotes({ omitted: { spans: 0, points: 2 } }, 0)), ["표시 상한으로 뺌: 점 2개 - 기간을 좁혀라"]); // 「막대 0개」를 안 단다
  assert.deepEqual(J(P.timelineNotes({ omitted: {} }, 0)), []);
  assert.deepEqual(J(E.timelineNotes({ omitted: { spans: 1, points: 2, outside_read: 1, landings_unmatched: 3 } }, 0)),
    ["Left out over the display cap: 1 bar · 2 points - narrow the period", "1 card outside the read page is not drawn",
      "3 landings not tied to a filtered card are not drawn"]);
  assert.deepEqual([P.pointLabel(v.points[0]), P.pointLabel(v.points[1]), P.pointLabel(v.points[2]), P.pointLabel({ kind: "judgment", judgment_kind: "새종류" })],
    ["결정", "랜딩", "댓글", "새종류"]);
  assert.equal(P.endKindText("claim.leave"), "놓음");
  assert.equal(P.endKindText("claim.take"), "넘겨받음"); // 같은 창의 다음 대화가 넘겨받은 끝 - 사람 회수와 가른다
  assert.equal(P.endKindText("claim.reclaim"), "회수");
  assert.equal(P.endKindText("item.claim"), "앞 반납 기록 없이 다음 선점"); // 정상 넘겨받기가 아니라 이상 신호
  assert.equal(P.openBarText(true), "지금도 쥐고 있다");
  assert.equal(P.openBarText(false), "기간 끝까지 쥐었다(그 뒤는 이 창 밖)");
});

test("안 보임 ≠ 없음: 표시 상한 · 쌍 상한으로 뺐거나 막대 · 점 축을 못 읽었으면 줄 없는 카드를 「표시된 활동이 없는 카드」로, 빈 화면은 단정하지 않는다", () => {
  const whole = { cards: [{ id: "c1" }], omitted: { spans: 0, points: 0, point_cards: 0 }, failures: [{ axis: "timeline_sessions" }] };
  assert.equal(P.timelinePartial(whole), false); // 세션 이름 축은 막대 · 점을 가리지 않는다
  assert.deepEqual(J(P.timelineNotes(whole, 1)), []); // 다 그렸으면 일 없는 카드는 줄이 없을 뿐이다 - 해명 줄을 안 단다
  assert.equal(P.timelineEmptyText(whole), "이 기간에 거른 카드의 선점 · 판단 · 랜딩이 없다.");
  for (const part of [{ omitted: { spans: 1 } }, { omitted: { points: 1 } }, { omitted: { point_cards: 1 } },
    { failures: [{ axis: "timeline_spans" }] }, { failures: [{ axis: "timeline_judgments" }] }]) {
    const v = { ...whole, ...part };
    assert.equal(P.timelinePartial(v), true, JSON.stringify(part));
    const notes = J(P.timelineNotes(v, 1));
    assert.equal(notes[notes.length - 1], "줄 없는 카드 1장 - 활동 미확인", JSON.stringify(part)); // 빼거나 못 읽었으면 없음이 아니라 모름
    assert.equal(J(P.timelineNotes(v, 2)).pop(), "줄 없는 카드 2장 - 활동 미확인");
    assert.equal(J(E.timelineNotes(v, 2)).pop(), "2 cards without a row - activity unknown");
    assert.match(P.timelineEmptyText(v), /활동이 없다는 뜻이 아니다/);
  }
  assert.equal(P.timelineEmptyText({ ...whole, cards: [] }), "거르기에 맞는 카드가 없다.");
  assert.equal(P.timelineEmptyText({ cards: [], failures: [{ axis: "timeline_spans" }] }), "거르기에 맞는 카드가 없다.");
});

test("「+n」 목록은 그린 답에 묶인다: 질의가 다른 새 답이면 닫고, 같은 질의의 갱신이면 점 열쇠로 새 답에서 다시 찾는다(다 사라지면 닫는다)", () => {
  const q = "ui/timeline.json?project=p", v = tlv();
  const pick = { project: "p", from: q, item: "c2", points: [{ key: "j3", line: "옛 넘김" }, { key: "j4", line: "옛 물음" }] };
  assert.equal(P.repickPoints(null, v, q), null);
  assert.equal(P.repickPoints(pick, v, q + "&span=1d"), null); // 기간 · 거르기를 바꾼 답
  const same = J(P.repickPoints(pick, v, q));
  assert.deepEqual(same.points.map((p) => [p.key, p.line]), [["j3", "넘김"], ["j4", "물음"]]); // 새 답의 점이다(옛 글이 아니다)
  assert.deepEqual([same.project, same.from, same.item], ["p", q, "c2"]);
  const fewer = { ...v, points: v.points.filter((p) => p.key !== "j3") };
  assert.deepEqual(J(P.repickPoints(pick, fewer, q)).points.map((p) => p.key), ["j4"]); // 사라진 점은 빠진다
  assert.equal(P.repickPoints(pick, { ...v, points: [] }, q), null); // 다 사라지면 닫힌다
});

test("칸 자리: 막대는 기간으로 잘린 칸(열림 · 앞에서 시작 표시), 겹치면 아래 줄, 점은 가까우면 아래 줄 · 셋 넘으면 「+n」, 줄의 칸 너비 합은 칸 수", () => {
  const v = tlv(), slots = 24;
  // 하루 기간 24칸 = 한 칸 한 시간
  assert.deepEqual([P.placeOf("2026-12-01T05:59:00Z", v.start, v.end, slots), P.placeOf("2026-11-01T00:00:00Z", v.start, v.end, slots),
    P.placeOf("2026-12-09T00:00:00Z", v.start, v.end, slots)], [5, 0, 23]);
  assert.deepEqual(J(P.barPlace(v.spans[0], v.start, v.end, slots)), { s: 0, e: 6, cutStart: true, cutEnd: false });
  assert.deepEqual(J(P.barPlace(v.spans[1], v.start, v.end, slots)), { s: 3, e: 24, cutStart: false, cutEnd: true });
  assert.deepEqual(J(P.barPlace({ start: "2026-12-01T03:10:00Z", end: "2026-12-01T03:20:00Z" }, v.start, v.end, slots)), { s: 3, e: 4, cutStart: false, cutEnd: false });
  assert.deepEqual(J(P.barPlace({ start: "2026-12-01T03:00:00Z", end: "2026-12-03T00:00:00Z" }, v.start, v.end, slots)).cutEnd, true);
  const lay = J(P.timelineLayout(P.timelineRows(v, "session").rows, v.start, v.end, slots));
  // 세션 「일꾼」: 막대 둘(c1 0~6, c2 3~) 이 겹쳐 두 줄, 점 둘(5시 · 5시 반)은 가까워 두 줄
  assert.deepEqual(lay[0].lanes.map((l) => l.kind), ["bar", "bar", "point", "point"]);
  for (const r of lay) for (const l of r.lanes) assert.equal(l.cells.reduce((n, c) => n + c.w, 0), slots, r.row.name);
  // 점 다섯이 한 자리에 몰리면 세 줄 + 마지막 줄의 점에 둘이 묶인다
  const at = "2026-12-01T10:00:00Z", pts = [1, 2, 3, 4, 5].map((i) => ({ kind: "judgment", key: "k" + i, at, items: ["c1"] }));
  const lanes = J(P.stackPoints(pts, v.start, v.end, slots));
  assert.equal(lanes.length, 3);
  assert.deepEqual(lanes.map((l) => l.map((x) => x.p.key + "+" + x.more.length)), [["k1+0"], ["k2+0"], ["k3+2"]]);
  assert.deepEqual(lanes[2][0].more.map((p) => p.key), ["k4", "k5"]);
  // 기간 끝의 점은 칩 너비만큼 왼쪽으로 당긴다(표 밖으로 안 나간다)
  assert.deepEqual(J(P.stackPoints([{ at: "2026-12-01T23:59:00Z" }], v.start, v.end, slots))[0].map((x) => [x.s, x.e]), [[20, 24]]);
  assert.deepEqual(J(P.laneCells([{ s: 2, e: 4 }, { s: 4, e: 5 }], 8)).map((c) => (c.gap ? "_" : "x") + c.w), ["_2", "x2", "x1", "_3"]);
});

test("눈금: 하루 이하는 시:분(날이 바뀌면 월/일), 7일 아래는 월/일(같은 간격 - 끝 토막이 남은 칸), 7일 이상은 지역 자정 경계의 월/일", () => {
  const start = "2026-12-01T00:00:00Z";
  const ticks = J(P.timeTicks(start, "2026-12-01T06:00:00Z", 96, 8));
  assert.equal(ticks.length, 8);
  assert.equal(ticks.reduce((n, k) => n + k.w, 0), 96);
  const local = (iso) => { const d = new Date(iso); return [d.getMonth() + 1 + "/" + d.getDate(), String(d.getHours()).padStart(2, "0") + ":" + String(d.getMinutes()).padStart(2, "0")]; };
  assert.equal(ticks[0].text, local(start).join(" "));
  assert.equal(ticks[1].text.endsWith(local("2026-12-01T00:45:00Z")[1]), true);
  const days3 = J(P.timeTicks(start, "2026-12-04T00:00:00Z", 48, 4));
  assert.equal(days3.reduce((n, k) => n + k.w, 0), 48);
  assert.equal(days3[0].text.startsWith(local(start)[0]), true);
  assert.deepEqual(J(P.timeTicks(start, "2026-12-04T00:00:00Z", 50, 4)).map((k) => k.w), [12, 12, 12, 14]);
  // 7일 이상은 날짜만 - 눈금 자리가 지역 자정이다(같은 간격 자리에 날짜만 달면 아무 시각에 선 「12/7」 아래에 12/8 의 일이 놓인다)
  const lt = (y, mo, d, h = 0, mi = 0) => new Date(y, mo - 1, d, h, mi).toISOString();
  const ws = lt(2026, 12, 1, 17, 15), we = lt(2026, 12, 8, 17, 15), wspan = Date.parse(we) - Date.parse(ws);
  const covers = (ks, slots) => { let at = 0; ks.forEach((k) => { assert.equal(k.s, at, "토막이 이어지지 않는다"); assert.ok(k.w > 0, "빈 토막"); at += k.w; }); assert.equal(at, slots); };
  const wide = J(P.timeTicks(ws, we, 96, 8));
  covers(wide, 96);
  assert.deepEqual(wide.map((k) => k.text), ["12/1", "12/2", "12/3", "12/4", "12/5", "12/6", "12/7", "12/8"]); // 첫 조각은 그 날 · 빈 글 없음
  wide.slice(1).forEach((k, i) => { // 경계가 그 날 지역 자정의 칸 자리다(반올림 반 칸 안)
    const m = new Date(2026, 11, 2 + i).getTime();
    assert.ok(Math.abs((m - Date.parse(ws)) / wspan * 96 - k.s) <= 0.5, k.text + " 눈금이 자정 자리가 아니다");
  });
  const today = (Date.parse(lt(2026, 12, 8, 10, 0)) - Date.parse(ws)) / wspan * 96; // 오늘(12/8 10:00)의 일은 「12/8」 아래다
  assert.equal(wide.find((k) => k.s <= today && today < k.s + k.w).text, "12/8");
  const phone = J(P.timeTicks(ws, we, 48, 4)); // 폰: 토막 상한 4 - 날을 건너뛰어도 경계는 자정, 글은 그 날
  covers(phone, 48);
  assert.ok(phone.length <= 4 && phone.every((k) => k.text && !k.text.includes(":")));
  assert.equal(new Set(phone.map((k) => k.text)).size, phone.length);
  const fromMid = J(P.timeTicks(lt(2026, 12, 1), lt(2026, 12, 8), 96, 8)); // 자정에 시작하면 앞 조각이 없다
  assert.deepEqual(fromMid.map((k) => k.text), ["12/1", "12/2", "12/3", "12/4", "12/5", "12/6", "12/7"]);
  covers(fromMid, 96);
  const month = J(P.timeTicks(lt(2026, 12, 1), lt(2026, 12, 31), 96, 32)); // 30일 - 날마다, 같은 날짜를 되풀이하지 않는다
  covers(month, 96);
  assert.equal(month.some((k) => k.text === ""), false);
  assert.equal(new Set(month.map((k) => k.text)).size, month.length);
  const odd = "2026-12-01T00:30:00Z";
  // 하루 넘고 7일 아래(3일)는 자정이 아니면 월/일 시:분 그대로
  const three = J(P.timeTicks(odd, "2026-12-04T00:30:00Z", 96, 8));
  assert.equal(three[0].text, local(odd).join(" "));
});

// ---- 대시보드(?page=dashboard) ----
const dashView = (o = {}) => ({
  project: "p", at: NOW, cards: [{ id: "a", column: "waiting" }],
  period: { days: 3, tz: "Asia/Seoul", start: "2025-12-30T15:00:00Z", end: NOW, day_starts: ["2025-12-31", "2026-01-01", "2026-01-02"] },
  tiles: [{ key: "open", count: 1, query: "project=p&column=waiting" }, { key: "blocked", count: null, query: null }],
  turns: { entries: 3, answered: 2, unanswered: 1, p50: 600, p90: 3000, days: [{ n: 0, p50: null, p90: null }, { n: 2, p50: 600, p90: 3000 }, { n: 0, p50: null, p90: null }] },
  landings: { days: [0, 2, 1], unmatched: 1 },
  judgments: { series: ["decision", "handoff", "blocked", "ask", "human", "other"], days: [[0, 0, 0, 0, 0, 0], [1, 0, 2, 0, 0, 1], [0, 3, 0, 0, 0, 0]] },
  machines: { threshold_s: 120, stale: 1, fresh: 2, unknown: 0, cards_unknown: 1, list: [{ machine: "m1", state: "stale" }, { machine: "m2", state: "fresh" }], more: 0 },
  subprojects: { defined: true, warn: 1, pending: 0, unknown: 2 },
  ...o,
});

test("대시보드 질의: 거르기 쌍(칸반과 같은 filterPairs - 차례 쌍 turn 만 뺀다) · 날 수 쌍(원문 그대로) · 시간대만 싣고 done · 묶기 · 기간(span · end)은 안 싣는다", () => {
  const s = { project: "p/1", done: 90, seqB: 1, ...st0, mine: false, label: "ui", extra: [["column", "done"]], page: "dashboard", group: "branch",
    tperiod: [["span", "1d"]], dperiod: [["days", "7"]], tz: "Asia/Seoul" };
  assert.equal(P.boardPath(s), "ui/stats.json?project=p%2F1&label=ui&column=done&days=7&tz=Asia%2FSeoul");
  assert.equal(P.boardPath({ ...s, dperiod: [], tz: "" }), "ui/stats.json?project=p%2F1&label=ui&column=done");
  // 주소의 날 수 원문은 접지 않고 싣는다(서버가 400 bad_period → [기본 기간으로])
  const raw = [["days", "0"], ["days", "7"], ["days", "열흘"]];
  assert.deepEqual(J(P.queryPairs(P.statsQuery({ ...s, dperiod: raw, tz: "" }))).slice(3), raw);
  // 같은 거르기면 칸반 질의와 같은 거르기 쌍이다(서버가 같은 buildBoardQuery 로 같은 카드 집합을 센다)
  const kq = P.queryPairs(P.boardQuery(s)).filter((kv) => kv[0] !== "done");
  const dq = P.queryPairs(P.statsQuery(s)).filter((kv) => kv[0] !== "days" && kv[0] !== "tz");
  assert.deepEqual(J(dq), J(kq));
  // 대시보드는 늘 프로젝트 전체다(G12): 내 차례를 켜도 · 주소 거르기에 차례 쌍이 있어도 질의는 같다(칸반 질의만 turn 을 싣는다)
  assert.equal(P.statsQuery({ ...s, mine: true }), P.statsQuery(s));
  assert.equal(P.statsQuery({ ...s, extra: [["turn", "human"], ["column", "done"]] }), P.statsQuery(s));
  assert.ok(P.boardQuery({ ...s, mine: true }).indexOf("turn=mine") >= 0);
  // 주소 → 상태: 묶기는 안 읽고 날 수 원문을 담으며, 상태 → 주소가 그대로 되돌린다(days 는 「바뀜」 맞대기에서 빠진다)
  const addr = J(P.readAddress([["page", "dashboard"], ["group", "branch"], ["days", "30"]], LISTS));
  assert.deepEqual([addr.page, addr.group, addr.dperiod], ["dashboard", "", [["days", "30"]]]);
  assert.deepEqual(J(P.viewParams({ dperiod: [["days", "30"]], group: "branch" }, "dashboard")), [["days", "30"]]);
  assert.equal(P.sameAddress([["page", "dashboard"], ["days", "7"]], [["page", "dashboard"]]), true);
  assert.equal(P.sameAddress([["page", "dashboard"]], [["page", "table"]]), false);
  assert.ok(P.cardsPage("dashboard") && P.pageOf("dashboard") === "dashboard" && P.pageName("dashboard") === "대시보드");
});

test("대시보드 늦은 답: 날 수 · 시간대 · 거르기 · 화면을 바꾼 뒤 온 옛 답은 버린다", () => {
  const s = { project: "p", done: 30, seqB: 3, ...st0, page: "dashboard", dperiod: [], tz: "UTC" };
  const sent = J(P.boardSent(s));
  assert.equal(P.boardFresh(sent, s), true);
  assert.equal(P.boardFresh(sent, { ...s, done: 60 }), true); // 끝남 장 수는 대시보드 질의에 없다
  for (const d of [{ dperiod: [["days", "7"]] }, { tz: "Asia/Seoul" }, { label: "x" }, { page: "table" }, { page: "timeline" }, { project: "q" }, { seqB: 4 }]) {
    assert.equal(P.boardFresh(sent, { ...s, ...d }), false, JSON.stringify(d));
  }
  assert.equal(P.boardFresh(sent, { ...s, mine: !s.mine }), true); // 내 차례는 대시보드 질의에 없다 - 켜고 꺼도 같은 답이다
  assert.equal(P.boardFresh(J(P.boardSent({ ...s, page: "kanban" })), s), false);
});

test("대시보드 날 수 칸: 주소 쌍 → 칸 값(꼴 밖은 0 - 서버가 거절한다) · 보기(지금 값이 보기 밖이면 덧붙인다) · 칸 값 → 주소 쌍(기본은 안 적는다)", () => {
  assert.equal(P.dashDaysOf([]), P.DASH_DAYS_DEFAULT);
  assert.equal(P.dashDaysOf([["days", "30"]]), 30);
  assert.equal(P.dashDaysOf([["days", "45"]]), 45);
  for (const bad of [[["days", "0"]], [["days", "91"]], [["days", "7"], ["days", "7"]], [["days", "+7"]], [["days", "7d"]], [["days", ""]], [["days", "0007"]]]) {
    assert.equal(P.dashDaysOf(bad), 0, JSON.stringify(bad));
  }
  assert.deepEqual(J(P.dashDayOptions(14)).map((o) => o.value), ["7", "14", "30", "90"]);
  assert.deepEqual(J(P.dashDayOptions(45)).map((o) => o.value), ["7", "14", "30", "45", "90"]);
  assert.deepEqual(J(P.dashDayOptions(0)).map((o) => o.label), ["7일", "14일", "30일", "90일"]);
  assert.deepEqual(J(P.dashPeriodPairs(P.DASH_DAYS_DEFAULT)), []);
  assert.deepEqual(J(P.dashPeriodPairs(30)), [["days", "30"]]);
  assert.equal(P.dashDaysOf(P.dashPeriodPairs(90)), 90);
  // 대시보드는 보기로 저장하지 않는다(저장된 보기에 대시보드 종류가 없다 - 칸반 보기로 접지 않는다)
  assert.equal(J(P.viewSpecOf({ ...st0, page: "dashboard", dperiod: [] }, viewFixture.single)).error, "대시보드는 보기로 저장하지 않는다.");
  assert.equal(J(P.viewSpecOf({ ...st0, page: "timeline", tperiod: [] }, viewFixture.single)).error, undefined);
});

test("타일 → 표 주소: Go 가 지은 거르기 글(board.Filter.Query)을 표 화면으로 열고, 그 표의 질의가 같은 거르기 쌍이다 - 막힘은 마지막 판단 늦은 차례", () => {
  assert.ok(LISTS.cols.indexOf("last_judgment") >= 0, "서버 열 목록에 last_judgment 가 없다");
  let n = 0;
  for (const vq of viewQueries) {
    if (!vq.query) continue;
    for (const key of ["open", "blocked"]) {
      const addr = J(P.tileAddress({ key, query: vq.query, count: 1 }));
      const st = J(P.readAddress(addr, LISTS));
      assert.equal(st.page, "table", vq.name);
      assert.deepEqual(st.sort, key === "blocked" ? { key: "last_judgment", desc: true } : null, vq.name);
      const project = P.queryPairs(vq.query).find((kv) => kv[0] === "project")[1];
      const tq = P.queryPairs(P.boardPath({ ...st, project, done: 30 }).replace(/^ui\/query\.json\?/, "")).filter((kv) => kv[0] !== "done");
      const sort = (ps) => J(ps).map((kv) => kv.join("=")).sort();
      assert.deepEqual(sort(tq), sort(P.queryPairs(vq.query)), vq.name + " " + key);
      assert.ok(P.boardPath({ ...st, project, done: 30 }).startsWith("ui/query.json?"), vq.name);
      n++;
    }
  }
  assert.ok(n >= 20, "잰 타일 주소가 " + n + "개뿐이다");
  // 내 차례 거르기는 그대로, 없으면 view=all(고정 탭 「내 차례」로 접히지 않는다)
  assert.deepEqual(J(P.tileAddress({ key: "human", query: "project=p&turn=mine&column=owner" })),
    [["project", "p"], ["turn", "mine"], ["column", "owner"], ["page", "table"]]);
  assert.deepEqual(J(P.tileAddress({ key: "open", query: "project=p&column=waiting" })), [["project", "p"], ["column", "waiting"], ["view", "all"], ["page", "table"]]);
  // 질의가 없는 타일(거르기의 열과 맞닿지 않는다)은 누르지 않는다, 수가 모름이면 「미확인」(0 이 아니다)
  assert.equal(P.tileAddress({ key: "running", query: null, count: 0 }), null);
  assert.equal(P.tileAddress(null), null);
  assert.deepEqual([P.tileCount({ count: null }), P.tileCount({}), P.tileCount({ count: 0 }), P.tileCount({ count: 12 })], [P.UNKNOWN, P.UNKNOWN, "0", "12"]);
});

test("대시보드 빈 상태 · 차트 표 · 툴팁 · 넷째 차트 덩이: 카드 0 장은 빈 상태, 모름(null)은 0 이 아니다", () => {
  assert.equal(P.statsEmpty(dashView({ cards: [] })), true);
  assert.equal(P.statsEmpty(dashView()), false);
  assert.equal(P.statsEmpty(null), false);
  assert.equal(P.statsEmpty(dashView({ cards: null })), false); // 카드를 못 읽은 답은 빈 것이 아니다
  // 빈 상태의 처방: 프로젝트 밖 거르기가 있으면 거르기 지우기, 거르지 않은 빈 프로젝트는 없음(내 차례로 거르지 않으니 전체 보기도 없다)
  assert.equal(P.emptyClears({ filter: { project: "p" } }), false);
  assert.equal(P.emptyClears({ filter: { project: "p", label: ["x"] } }), true);
  assert.equal(P.emptyClears({ filter: { project: "p", column: ["done"] } }), true);
  assert.equal(P.emptyClears({}), false);
  assert.equal(P.emptyClears(null), false);
  const v = dashView();
  assert.deepEqual(J(P.chartTable("turns", v)), { head: ["날", "답", "보통", "늦을 때"], rows: [["2025-12-31", "0", "답 없음", "답 없음"],
    ["2026-01-01", "2", "10분", "50분"], ["2026-01-02", "0", "답 없음", "답 없음"]] });
  assert.deepEqual(J(P.chartTable("landings", v)), { head: ["날", "끝낸 일"], rows: [["2025-12-31", "0"], ["2026-01-01", "2"], ["2026-01-02", "1"]] });
  assert.deepEqual(J(P.chartTable("judgments", v)).head, ["날", "결정", "넘김", "막힘", "물음", "사람 동작", "그 밖"]);
  assert.equal(P.chartTable("turns", dashView({ turns: null })), null);
  assert.equal(P.chartTable("landings", dashView({ landings: null })), null);
  assert.deepEqual(J(P.chartTip("turns", v, 0)), ["12/31", "답한 차례 없음"]);
  assert.deepEqual(J(P.chartTip("turns", v, 1)), ["1/1", "답 2", "보통 10분", "늦을 때 50분"]);
  assert.deepEqual(J(P.chartTip("judgments", v, 1)), ["1/1", "결정 1", "막힘 2", "그 밖 1", "합 4"]);
  assert.deepEqual(J(P.chartTip("landings", v, 2)), ["1/2", "끝낸 일 1"]);
  assert.equal(P.turnLine(v.turns), "진입 3 · 답 2 · 답 없음 1 · 보통 10분 · 늦을 때 50분");
  assert.equal(P.turnLine({ entries: 1, answered: 0, unanswered: 1, p50: null, p90: null }), "진입 1 · 답 0 · 답 없음 1 · 보통 답 없음 · 늦을 때 답 없음");
  assert.deepEqual(J(P.turnSeries(v.turns)).map((s) => [s.key, s.name, s.c, s.vals]), [["p50", "보통", 0, [null, 600, null]], ["p90", "늦을 때", 1, [null, 3000, null]]]);
  assert.deepEqual(v.judgments.series.map((k, i) => P.seriesClass(k, i)), ["c0", "c1", "c2", "c3", "c4", "co"]);
  assert.equal(P.seriesName("새종류"), "새종류");
  const [m, sp] = J(P.staleGroups(v));
  assert.deepEqual(m.rows, [{ name: "낡음", n: 1 }, { name: "신호 없음", n: 0 }, { name: "신선", n: 2 }]);
  assert.deepEqual(m.notes, ["낡은 기기: m1", "기기 이름을 모르는 진행 중 카드 1장"]);
  assert.deepEqual(sp.rows, [{ name: "경고", n: 1 }, { name: "아직 없음", n: 0 }, { name: "미확인", n: 2 }]);
  assert.ok(J(P.staleGroups(dashView({ subprojects: null })))[1].text.startsWith(P.UNKNOWN));
  assert.equal(J(P.staleGroups(dashView({ subprojects: { defined: false, warn: 0, pending: 0, unknown: 0 } })))[1].rows, null);
  const many = J(P.staleGroups(dashView({ machines: { threshold_s: 120, stale: 7, fresh: 0, unknown: 0, cards_unknown: 0, more: 3,
    list: ["a", "b", "c", "d", "e", "f", "g"].map((x) => ({ machine: x, state: "stale" })) } })))[0];
  assert.deepEqual(many.notes, ["낡은 기기: a, b, c, d, e 외 2대", "목록 밖 기기 3대"]);
  // 영어 화면: 문턱 · 수는 틀 리터럴(N)에 단위 표(UNIT)로 넣는다 - 한 · 영이 섞이지 않는다
  const enMany = J(E.staleGroups(dashView({ machines: { threshold_s: 120, stale: 7, fresh: 0, unknown: 0, cards_unknown: 2, more: 3,
    list: ["a", "b", "c", "d", "e", "f", "g"].map((x) => ({ machine: x, state: "stale" })) } })))[0];
  assert.equal(enMany.title, "Work machines (by signal, stale after 120s)");
  assert.deepEqual(enMany.notes, ["Stale machines: a, b, c, d, e +2 more", "2 running cards with an unknown machine", "3 machines outside the list"]);
});

test("대시보드 차트 축 · 막대 · 선: 끝 값 1·2·5×10^k, 눈금은 셈 축이면 정수만, 띠는 고루 · 막대 폭 상한, 쌓은 조각 사이 틈 · 맨 위만 둥근 끝, 빈 날은 끊긴 선", () => {
  assert.deepEqual([0, -1, 0.3, 1, 3, 5, 6, 10, 11, 99, 101, 2500].map(P.niceMax), [1, 1, 0.5, 1, 5, 5, 10, 10, 20, 100, 200, 5000]);
  assert.deepEqual(J(P.axisTicks(10, true)), [0, 5, 10]);
  assert.deepEqual(J(P.axisTicks(5, true)), [0, 5]);
  assert.deepEqual(J(P.axisTicks(1, true)), [0, 1]);
  assert.deepEqual(J(P.axisTicks(5, false)), [0, 2.5, 5]);
  const f = P.CHART.wide;
  const bands = J(P.dayBands(14, f));
  assert.equal(bands.length, 14);
  assert.ok(Math.abs(bands.reduce((n, b) => n + b.w, 0) - (f.w - f.l - f.r)) < 1e-9);
  assert.equal(bands[0].x0, f.l);
  assert.ok(bands.every((b) => b.bw <= P.CHART.barMax && b.bw < b.w && Math.abs(b.cx - (b.x0 + b.w / 2)) < 1e-9));
  assert.equal(J(P.dayBands(90, P.CHART.narrow))[0].bw >= 2, true);
  assert.equal(P.yOf(0, 10, f), f.h - f.b);
  assert.equal(P.yOf(10, 10, f), f.t);
  assert.equal(P.yOf(20, 10, f), f.t); // 축 밖 값은 끝에 붙는다
  assert.equal(P.yOf(-1, 10, f), f.h - f.b);
  // 막대: 아래(바닥)는 각지고 위(데이터 끝)만 둥글다 - 반지름은 높이 · 폭의 반을 넘지 않는다
  assert.equal(P.barPath(10, 50, 20, 100, 4), "M10,150V54Q10,50 14,50H26Q30,50 30,54V150Z");
  assert.equal(P.barPath(10, 148, 20, 2, 4), "M10,150V150Q10,148 12,148H28Q30,148 30,150V150Z");
  assert.equal(P.barPath(10, 50, 20, 100, 0), "M10,150V50Q10,50 10,50H30Q30,50 30,50V150Z");
  assert.equal(P.hbarPath(84, 2, 100, 14, 4), "M84,2H180Q184,2 184,6V12Q184,16 180,16H84Z");
  // 쌓기: 0 은 빠지고, 조각 사이 2 틈(아래 조각의 위를 깎는다 - 합의 높이와 바닥은 그대로), 맨 위만 top
  const ph = f.h - f.t - f.b, base = f.h - f.b;
  const segs = J(P.stackSegs([2, 0, 3], 5, f));
  assert.deepEqual(segs.map((x) => [x.i, x.top]), [[0, false], [2, true]]);
  assert.ok(Math.abs(segs[0].y + segs[0].h - base) < 1e-9, "아래 조각이 바닥에 안 붙었다");
  assert.ok(Math.abs(segs[1].y + segs[1].h + P.CHART.gap - segs[0].y) < 1e-9, "조각 사이 틈이 gap 이 아니다");
  assert.ok(Math.abs(segs[1].y - (base - ph)) < 1e-9, "합의 높이가 바뀌었다");
  assert.deepEqual(J(P.stackSegs([0, 0], 5, f)), []);
  assert.deepEqual(J(P.stackSegs([4], 5, f)).map((x) => x.top), [true]);
  // 선: 빈 날(null)은 끊긴다 - 0 으로 잇지 않는다
  assert.equal(P.linePath([{ x: 1, y: 2 }, null, { x: 3, y: 4 }, { x: 5.55, y: 6 }]), "M1,2M3,4L5.6,6");
  assert.equal(P.linePath([null, null]), "");
  // 날 글: 마지막 날(오늘)은 늘, 겹치지 않게 듬성(폰은 더)
  const shown = (n, narrow) => Array.from({ length: n }, (_, i) => i).filter((i) => P.dayLabeled(i, n, narrow));
  assert.deepEqual(shown(3, false), [0, 1, 2]);
  assert.deepEqual(shown(14, false), [1, 3, 5, 7, 9, 11, 13]);
  assert.ok(shown(90, true).length <= 7 && shown(90, true).includes(89));
  assert.deepEqual(["2026-01-02", "2026-12-31", "x"].map(P.dayTick), ["1/2", "12/31", "x"]);
  // 시간 글 · 축 단위
  assert.deepEqual([null, 0, 59, 600, 3600, 5400, 7170].map(P.durText), ["답 없음", "0초", "59초", "10분", "1시간", "1시간 30분", "2시간"]);
  assert.deepEqual([0, 119, 120, 7199, 7200].map((x) => P.durUnit(x).name), ["초", "초", "분", "분", "시간"]);
  assert.ok(P.tipWidth(["가나"]) > P.tipWidth(["ab"]));
});

// ---- 대시보드 리뷰 고침(P5 · P6 · P7 · P9 · P10 · P11 · P13 · P14 · P16) ----
test("P5 타일: 그린 질의가 지금 그린 답이고 지금 보낼 질의일 때만 연다 - 거르기 · 날 수를 바꾼 직후(새 답 읽는 중)는 막는다", () => {
  const s = { project: "p", seqB: 1, ...st0, page: "dashboard", dperiod: [], tz: "UTC" };
  const drawn = P.boardPath(s);
  assert.equal(P.tileLive(drawn, { ...s, boardFrom: drawn }), true);
  assert.equal(P.tileLive(drawn, { ...s, boardFrom: drawn, label: "x" }), false, "거르기를 바꾼 직후");
  assert.equal(P.tileLive(drawn, { ...s, boardFrom: drawn, dperiod: [["days", "7"]] }), false, "날 수를 바꾼 직후");
  const next = P.boardPath({ ...s, label: "x" });
  assert.equal(P.tileLive(drawn, { ...s, label: "x", boardFrom: next }), false, "새 답이 그려진 뒤 옛 타일");
  assert.equal(P.tileLive(next, { ...s, label: "x", boardFrom: next }), true);
  assert.equal(P.tileLive("", { ...s, boardFrom: "" }), false);
  assert.equal(P.tileLive(drawn, { ...s, page: "table", boardFrom: drawn }), false, "다른 화면");
});

test("P6 같은 질의의 갱신은 펼친 표 · 초점 열쇠를 옮기고, 다른 질의 · 첫 그림은 비운다", () => {
  const ui = { open: ["table:turns", "table:stale"], focus: "sum:turns" };
  assert.deepEqual(J(P.dashUiCarry("ui/stats.json?project=p", "ui/stats.json?project=p", ui)), ui);
  assert.deepEqual(J(P.dashUiCarry("ui/stats.json?project=p", "ui/stats.json?project=p&label=x", ui)), { open: [], focus: "" });
  assert.deepEqual(J(P.dashUiCarry(null, "ui/stats.json?project=p", ui)), { open: [], focus: "" });
  assert.deepEqual(J(P.dashUiCarry("q", "q", null)), { open: [], focus: "" });
  const kept = P.dashUiCarry("q", "q", ui);
  kept.open.push("x");
  assert.equal(ui.open.length, 2, "옮긴 목록이 원래 상태를 바꿨다");
});

test("P7 읽은 장 밖 줄: 0 · 옛 서버(칸 없음)는 줄 없음, n 은 세지 않은 카드 수, null 은 미확인", () => {
  assert.equal(P.outsideLine(dashView({ outside_read: 0 })), null);
  assert.equal(P.outsideLine(dashView()), null);
  assert.equal(P.outsideLine(null), null);
  assert.equal(P.outsideLine(dashView({ outside_read: 3 })), "읽은 장 밖 카드 3장(끝남 500장 밖 · 옮김 · 읽은 뒤 생김)의 활동(사람 차례 · 판단 · 랜딩)은 세지 않았다.");
  assert.ok(P.outsideLine(dashView({ outside_read: null })).startsWith("읽은 장 밖 카드 수 " + P.UNKNOWN));
});

test("P9 · P10 넷째 차트: 기기 칸이 없으면 그 덩이만 미확인(0 대 아님), 표로 보기는 덩이 · 항목 · 수", () => {
  for (const machines of [undefined, null, "x"]) {
    const [m, sp] = J(P.staleGroups(dashView({ machines })));
    assert.equal(m.rows, null, String(machines));
    assert.ok(m.text.startsWith(P.UNKNOWN), String(machines));
    assert.deepEqual(sp.rows, [{ name: "경고", n: 1 }, { name: "아직 없음", n: 0 }, { name: "미확인", n: 2 }], "서브 프로젝트는 그대로");
  }
  assert.deepEqual(J(P.chartTable("stale", dashView())), { head: ["묶음", "항목", "수"], rows: [["작업 기기", "낡음", "1"], ["작업 기기", "신호 없음", "0"],
    ["작업 기기", "신선", "2"], ["서브 프로젝트", "경고", "1"], ["서브 프로젝트", "아직 없음", "0"], ["서브 프로젝트", "미확인", "2"]] });
  const t = J(P.chartTable("stale", dashView({ machines: undefined, subprojects: null })));
  assert.deepEqual(t.rows.map((r) => [r[0], r[2]]), [["작업 기기", "-"], ["서브 프로젝트", "-"]]);
  assert.ok(t.rows.every((r) => r[1].startsWith(P.UNKNOWN)));
  assert.deepEqual(J(P.chartTable("stale", dashView({ subprojects: { defined: false, warn: 0, pending: 0, unknown: 0 } }))).rows[3],
    ["서브 프로젝트", "서브 프로젝트 정의가 없다 - 잴 것이 없다.", "-"]);
});

test("P11 쌓기: 1건 · 99건 같은 작은 조각도 틈에 먹혀 0 이 되지 않는다(틈은 조각 높이의 반까지) - 바닥 · 합의 높이 그대로", () => {
  const f = P.CHART.wide, base = f.h - f.b, ph = f.h - f.t - f.b;
  for (const counts of [[1, 99], [99, 1], [1, 1, 98], [1, 0, 99]]) {
    const segs = J(P.stackSegs(counts, 100, f));
    assert.equal(segs.length, counts.filter((n) => n > 0).length, JSON.stringify(counts));
    for (const sg of segs) {
      const full = counts[sg.i] / 100 * ph;
      assert.ok(sg.h > 0 && sg.h >= full / 2 - 1e-9, JSON.stringify(counts) + " 조각 " + sg.i + " 높이 " + sg.h);
    }
    assert.ok(Math.abs(segs[0].y + segs[0].h - base) < 1e-9, "바닥");
    assert.ok(Math.abs(segs[segs.length - 1].y - (base - ph)) < 1e-9, "합의 높이");
  }
  const big = J(P.stackSegs([50, 50], 100, f));
  assert.ok(Math.abs(big[1].y + big[1].h + P.CHART.gap - big[0].y) < 1e-9, "큰 조각 사이는 gap 그대로");
});

test("P13 V1 요약: 지금 기다림과 답 없이 끝남을 가른다(칸이 없는 옛 답은 「답 없음」 하나)", () => {
  assert.equal(P.turnLine({ entries: 5, answered: 2, waiting: 1, unanswered: 2, p50: 600, p90: 3000 }),
    "진입 5 · 답 2 · 지금 기다림 1 · 답 없이 끝남 2 · 보통 10분 · 늦을 때 50분");
  assert.equal(P.turnLine({ entries: 3, answered: 2, unanswered: 1, p50: 600, p90: 3000 }), "진입 3 · 답 2 · 답 없음 1 · 보통 10분 · 늦을 때 50분");
  assert.equal(P.turnLine({ entries: 3, answered: 2, waiting: 0, unanswered: 1, p50: 7260, p90: 30 }), "진입 3 · 답 2 · 지금 기다림 0 · 답 없이 끝남 1 · 보통 2시간 1분 · 늦을 때 30초");
});

test("B4 · B5 응답 시간이 빈 차트 대신 한 줄인 때 · 끝낸 일 요약", () => {
  // 답이 하나도 없으면(기다림만 있어도) 차트 대신 「아직 답한 것이 없다」 - 답이 하나라도 있으면 차트다
  assert.equal(P.turnNone({ entries: 4, answered: 0, waiting: 4, unanswered: 0 }), true);
  assert.equal(P.turnNone({ entries: 4, answered: 1, waiting: 3, unanswered: 0 }), false);
  assert.equal(P.turnNone({ entries: 0, answered: 0, unanswered: 0 }), true);
  assert.equal(P.turnNone(null), true);
  assert.equal(P.TURN_NONE, "아직 답한 것이 없다");
  // 그림만 빠지고 수는 남는다(turnLines): 다 기다리는 중인 차례 5건이 「아직 없음」 한 줄로 덮이지 않는다. 진입이 0 이면 수 줄이 없다.
  assert.deepEqual(J(P.turnLines({ entries: 5, answered: 0, waiting: 5, unanswered: 0, p50: null, p90: null })),
    ["아직 답한 것이 없다", "진입 5 · 답 0 · 지금 기다림 5 · 답 없이 끝남 0"]);
  assert.deepEqual(J(P.turnLines({ entries: 2, answered: 0, unanswered: 2 })), ["아직 답한 것이 없다", "진입 2 · 답 0 · 답 없음 2"]);
  assert.deepEqual(J(P.turnLines({ entries: 0, answered: 0, unanswered: 0 })), ["아직 답한 것이 없다"]);
  const answered = { entries: 3, answered: 2, waiting: 1, unanswered: 0, p50: 600, p90: 3000 };
  assert.deepEqual(J(P.turnLines(answered)), [P.turnLine(answered)]);
  assert.deepEqual(J(E.turnLines({ entries: 5, answered: 0, waiting: 5, unanswered: 0 })), ["No answers yet", "5 entered · 0 answered · 5 waiting now · 0 ended unanswered"]);
  // 길이 둘은 한 함수(turnPair) - 요약 줄과 툴팁이 같은 조각이다
  assert.deepEqual(J(P.turnPair(600, null)), ["보통 10분", "늦을 때 답 없음"]);
  assert.ok(P.turnLine(answered).endsWith(J(P.turnPair(600, 3000)).join(" · ")));
  // 끝낸 일 줄: 합 · 거른 카드에 안 걸린 수(0 이면 안 쓴다)
  assert.equal(P.landingLine(3, 1), "끝낸 일 3 · 거르기 밖 1");
  assert.equal(P.landingLine(0, 0), "끝낸 일 0");
  assert.equal(P.landingLine(2, undefined), "끝낸 일 2");
});

test("B6 넷째 판(낡은 기기 · 서브 프로젝트)은 낡음 · 경고 · 모름일 때만 - 다 신선 · 정의 없음 · 신호 없음 · 아직 없음이면 판째 안 그린다", () => {
  const fresh = { threshold_s: 120, stale: 0, fresh: 2, unknown: 0, cards_unknown: 0, list: [], more: 4 };
  const none = { defined: false, warn: 0, pending: 0, unknown: 0 }, clean = { defined: true, warn: 0, pending: 0, unknown: 0 };
  assert.equal(P.staleShown(dashView({ machines: fresh, subprojects: none })), false);
  assert.equal(P.staleShown(dashView({ machines: fresh, subprojects: clean })), false);
  assert.equal(P.staleShown(dashView({ machines: { ...fresh, fresh: 0 }, subprojects: none })), false); // 기기가 하나도 없다 - 볼 것이 없다
  // 기기 덩이: 낡음 · 기기 모를 카드 · 칸 없음(모름) 하나만으로도 그린다 - 신호 없음(아직 신호를 안 낸 기기)으로는 안 띄운다
  for (const m of [{ ...fresh, stale: 1 }, { ...fresh, cards_unknown: 1 }, undefined]) {
    assert.equal(P.staleShown(dashView({ machines: m, subprojects: none })), true, JSON.stringify(m));
  }
  assert.equal(P.staleShown(dashView({ machines: { ...fresh, unknown: 3 }, subprojects: none })), false, "신호 없음만으로 넷째 판을 띄웠다");
  // 서브 프로젝트 덩이: 경고 · 미확인 · 못 읽음(null) 하나만으로도 그린다 - 아직 없음(처음 잴 판)으로는 안 띄운다
  for (const sp of [{ ...clean, warn: 1 }, { ...clean, unknown: 1 }, null]) {
    assert.equal(P.staleShown(dashView({ machines: fresh, subprojects: sp })), true, JSON.stringify(sp));
  }
  assert.equal(P.staleShown(dashView({ machines: fresh, subprojects: { ...clean, pending: 2 } })), false, "아직 없음만으로 넷째 판을 띄웠다");
  assert.equal(P.staleShown(dashView()), true);
});

test("P14 못 읽은 차트의 까닭: 그 차트 재료 축의 실패 detail 만(다른 축 · 실패 없음은 빈 목록)", () => {
  const failures = [{ axis: "dashboard_turns", detail: "기간 안 사람 차례 진입이 상한(20000)을 넘었다 - 기간을 좁혀라" },
    { axis: "timeline_spans", detail: "창 앞 선점 이력이 상한을 넘었다" }, { axis: "worktrees", detail: "가짜 저장소" }, { axis: "timeline_judgments" }];
  const v = dashView({ failures });
  assert.deepEqual(J(P.chartWhy("turns", v)), ["dashboard_turns: 기간 안 사람 차례 진입이 상한(20000)을 넘었다 - 기간을 좁혀라",
    "timeline_judgments: 까닭이 안 왔다"]);
  assert.deepEqual(J(P.chartWhy("landings", v)), ["timeline_spans: 창 앞 선점 이력이 상한을 넘었다"]);
  assert.deepEqual(J(P.chartWhy("judgments", v)), ["timeline_judgments: 까닭이 안 왔다"]);
  assert.deepEqual(J(P.chartWhy("turns", dashView())), []);
  assert.deepEqual(J(P.chartWhy("stale", v)), []);
});

test("P16 대시보드 사건 읽기는 마지막 읽기에서 30 초 뒤(300 ms 보다 이르지 않게), 그 사이 시작한 읽기가 있으면 건너뛴다 - 폴링은 그대로", async () => {
  let clock = 1000000, gap = P.DASH_EVENT_GAP;
  const h = harness();
  const r = P.makeRefresher(Object.assign({}, h.env, { eventGap: () => gap, now: () => clock }));
  r.start("p");
  await flush();
  await h.answer(200); // 읽기 시작 = clock
  h.sources[0].onopen();
  clock += 1000;
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [29000, 60000], "마지막 읽기 1 초 뒤 사건 - 29 초 기다림");
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [29000, 60000], "뒤 사건이 타이머를 되감지 않는다");
  clock += 29000;
  h.fire(29000);
  await flush();
  assert.equal(h.loads.length, 1, "간격이 지나면 한 번 읽는다");
  await h.answer(200);
  clock += 40000;
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [300, 60000], "간격이 이미 지났으면 300 ms 묶음");
  h.fire(300);
  await flush();
  await h.answer(200);
  // 묶음을 기다리는 사이 폴링이 읽으면 그 읽기가 사건을 덮었다 - 묶음은 건너뛴다
  clock += 1000;
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [29000, 60000]);
  clock += 1000;
  h.fire(60000);
  await flush();
  assert.equal(h.loads.length, 1, "폴링은 그대로 돈다");
  await h.answer(200);
  h.fire(29000);
  await flush();
  assert.equal(h.loads.length, 0, "폴링이 덮은 사건 묶음이 또 읽었다");
  // 간격이 없는 화면(칸반 · 표 · 타임라인)은 300 ms 그대로
  gap = 0;
  h.sources[0].onmessage();
  assert.deepEqual(h.pending(), [300, 60000]);
});

// ---- 첨부 보기 ----
test("mediaPlan 은 서버가 참조를 확인한 att 줄만 바이트를 부르고, 형식마다 그림 · 영상 · md · 글(끝 줄) · 내려받기로 가른다", () => {
  const sha = "a".repeat(64), att = (o) => J(P.mediaPlan(Object.assign({ kind: "파일", state: "att", sha }, o)));
  assert.deepEqual(att({ kind: "그림", class: "image", mime: "image/png" }), { view: "image", href: "att/" + sha });
  assert.deepEqual(att({ kind: "영상", class: "video", mime: "video/mp4" }), { view: "video", href: "att/" + sha });
  assert.deepEqual(att({ class: "file", mime: "text/plain; charset=utf-8", name: "a.md", size: 10 }), { view: "md", href: "att/" + sha });
  assert.deepEqual(att({ class: "file", mime: "text/plain; charset=utf-8", name: "a.MARKDOWN", size: P.ATT_WHOLE_MAX }), { view: "md", href: "att/" + sha });
  // 1 MiB 를 넘는 md 는 렌더하지 않고 끝 줄만, .log 는 늘 끝 줄, 작은 글은 전체.
  assert.deepEqual(att({ class: "file", mime: "text/plain; charset=utf-8", name: "a.md", size: P.ATT_WHOLE_MAX + 1 }), { view: "text", href: "att/" + sha, tail: true });
  assert.deepEqual(att({ class: "file", mime: "text/plain; charset=utf-8", name: "run.log", size: 5 }), { view: "text", href: "att/" + sha, tail: true });
  assert.deepEqual(att({ class: "file", mime: "text/plain; charset=utf-8", name: "a.json", size: 5 }), { view: "text", href: "att/" + sha, tail: false });
  // SVG · HTML · PDF · 이진은 내려받기만(서버도 octet-stream + attachment 로 낸다).
  for (const mime of ["text/xml; charset=utf-8", "text/html; charset=utf-8", "application/pdf", "application/octet-stream", "image/svg+xml"]) {
    assert.deepEqual(att({ class: "file", mime, name: "x.bin", size: 5 }), { view: "download", href: "att/" + sha }, mime);
  }
  // 서버가 text/plain 으로 잰 svg · html 도 이름이 문서 꼴이면 펼치지 않고 내려받기다 - 이름의 어느 확장자 마디든, 대소문자 무시.
  for (const name of ["evil.svg", "page.HTML", "a.htm", "feed.xml", "report.html.md", "a.XHTML.txt", "b.svg .log", ".svg"]) {
    assert.deepEqual(att({ class: "file", mime: "text/plain; charset=utf-8", name, size: 5 }), { view: "download", href: "att/" + sha }, name);
  }
  // 그림 · 영상으로 잰 바이트도 문서 꼴 이름이면 내려받기다(칸반 썸네일도 이 판정을 지난다).
  assert.deepEqual(att({ kind: "그림", class: "image", mime: "image/png", name: "drawing.SvG" }), { view: "download", href: "att/" + sha });
  assert.deepEqual(att({ kind: "영상", class: "video", mime: "video/mp4", name: "clip.html.mp4" }), { view: "download", href: "att/" + sha });
  // 문서 꼴이 아닌 마디는 그대로(svg 가 밑이름이거나 확장자 일부).
  assert.deepEqual(att({ kind: "그림", class: "image", mime: "image/png", name: "svg.png" }), { view: "image", href: "att/" + sha });
  assert.deepEqual(att({ kind: "그림", class: "image", mime: "image/png", name: "a.svgx.png" }), { view: "image", href: "att/" + sha });
  // 참조 없음 · 깨진 sha · 모르는 갈래는 바이트를 안 부른다.
  assert.deepEqual(J(P.mediaPlan({ kind: "그림", state: "unreferenced", sha, name: "x.png" })), { view: "note", text: "참조할 수 없는 첨부: x.png", bad: true });
  // 이름이 숨김 · 비밀 꼴이라 서버가 참조로 안 이은 줄은 그 까닭(서버 고정 사유)을 붙인다
  assert.deepEqual(J(P.mediaPlan({ kind: "그림", state: "unreferenced", sha, name: "id_rsa.png", text: "비밀 꼴 이름" })),
    { view: "note", text: "참조할 수 없는 첨부: id_rsa.png (비밀 꼴 이름)", bad: true });
  // 참조 대조를 못 읽은 att 줄은 「확인 못 함」 - 바이트를 부르지 않고, 「참조할 수 없음」으로 단정하지도 않는다
  assert.deepEqual(J(P.mediaPlan({ kind: "그림", state: "unchecked", sha, name: "x.png" })), { view: "note", text: "확인 못 한 첨부: x.png", bad: true });
  assert.deepEqual(J(P.mediaPlan({ kind: "그림", state: "att", sha: "../x", class: "image" })), { view: "note", text: "참조할 수 없는 첨부", bad: true });
  // 못 올림 · 이관 전 줄은 서버가 지은 소유자 말 한 줄을 그대로 그린다(종류 머리를 또 안 붙인다 - whole).
  assert.deepEqual(J(P.mediaPlan({ kind: "영상", state: "failed", name: "녹화.mov", text: "영상을 못 가져왔다 · 녹화.mov" })),
    { view: "note", text: "영상을 못 가져왔다 · 녹화.mov", bad: true, whole: true });
  assert.deepEqual(J(P.mediaPlan({ kind: "그림", state: "legacy", name: "a.png", text: "그림이 서버에 없다 · a.png" })),
    { view: "note", text: "그림이 서버에 없다 · a.png", whole: true });
  assert.deepEqual(J(P.mediaPlan({ kind: "파일", state: "url", text: "https://a.example/x" })), { view: "link", href: "https://a.example/x", text: "https://a.example/x" });
  assert.deepEqual(J(P.mediaPlan({ kind: "파일", state: "url", text: "javascript:alert(1)" })), { view: "note", text: "javascript:alert(1)" });
  assert.equal(P.attHref("A".repeat(64)), "");
  assert.equal(P.mediaLabel({ kind: "그림", name: "a.png", size: 2048 }), "그림 a.png (2 KiB)");
});

test("tailLines 는 끝 Range 응답의 잘린 첫 줄을 버리고 끝 n 줄을 낸다", () => {
  const lines = Array.from({ length: 450 }, (_, i) => "줄" + i);
  const tail = P.tailLines("잘린조각\n" + lines.join("\n") + "\n", 200, true).split("\n");
  assert.equal(tail.length, 200);
  assert.equal(tail[0], "줄250");
  assert.equal(tail[199], "줄449");
  assert.equal(P.tailLines("a\r\nb\r\nc", 2, false), "b\nc");
  // 줄이 n 보다 적어도 잘린 응답의 첫 조각은 버리고, 안 잘린 응답은 첫 줄을 둔다.
  assert.equal(P.tailLines("조각\na\nb\n", 200, true), "a\nb");
  assert.equal(P.tailLines("첫\na\nb\n", 200, false), "첫\na\nb");
  assert.equal(P.tailLines("한 줄", 200, false), "한 줄");
});

test("rangeOf 는 끝 읽기 206 의 Content-Range 를 재고, 200(Range 무시)은 상한에서 끊어 읽을 전체로, 그 밖은 거절한다", () => {
  const cap = P.ATT_TAIL_BYTES;
  assert.deepEqual(J(P.rangeOf(206, "bytes 1000-2000/2001", cap)), { ok: true, cut: true, start: 1000, whole: false });
  assert.deepEqual(J(P.rangeOf(206, "bytes 0-99/100", cap)), { ok: true, cut: false, start: 0, whole: false });
  assert.deepEqual(J(P.rangeOf(206, "bytes 5-9/*", cap)), { ok: true, cut: true, start: 5, whole: false });
  for (const bad of [null, "", "bytes 1-", "items 0-9/10", "bytes 9-1/10", "bytes 0-" + cap + "/" + (cap + 1)]) {
    assert.equal(P.rangeOf(206, bad, cap).ok, false, String(bad));
  }
  assert.deepEqual(J(P.rangeOf(200, "bytes 5-9/10", cap)), { ok: true, cut: false, start: 0, whole: true });
  assert.equal(P.rangeOf(416, null, cap).ok, false);
  assert.equal(P.charsetOf("text/plain; charset=utf-8"), "utf-8");
  assert.equal(P.charsetOf("text/plain; charset=UTF-16LE"), "utf-16le");
  assert.equal(P.charsetOf("text/plain; charset=utf-16be"), "utf-16be");
  assert.equal(P.charsetOf("text/plain; charset=koi8-r"), "utf-8");
  assert.equal(P.charsetOf(null), "utf-8");
});

test("readCapped 는 상한까지 모아 돌려주고, 넘는 조각이 오면 읽기를 끊고(cancel) 거절한다", async () => {
  const reader = (sizes) => {
    const st = { reads: 0, cancelled: false };
    const chunks = sizes.map((n, i) => new Uint8Array(n).fill(i + 1));
    st.r = { body: { getReader: () => ({
      read: () => { st.reads++; return Promise.resolve(chunks.length ? { done: false, value: chunks.shift() } : { done: true }); },
      cancel: () => { st.cancelled = true; return Promise.resolve(); },
    }) } };
    return st;
  };
  const ok = reader([3, 4, 3]);
  const got = await P.readCapped(ok.r, 10);
  assert.deepEqual(Array.from(got), [1, 1, 1, 2, 2, 2, 2, 3, 3, 3]);
  assert.equal(ok.cancelled, false);
  const big = reader([6, 6, 6, 6]);
  await assert.rejects(P.readCapped(big.r, 10), /받는 상한\(10 B\)보다 커서 펼치지 않는다/);
  assert.equal(big.cancelled, true);
  assert.equal(big.reads, 2, "상한을 넘은 조각에서 멈춘다 - 나머지를 안 읽는다");
});

// ---- 운영 화면: 진행 · 결정 기록(board-rd-11) ----
test("judgmentSlot 은 판단 종류의 상태 칸이다 - 막힘 · 기각은 빨강, 그 밖(물음 포함)은 보조 글 - 호박(소유자 차례)은 판단 줄에 없다", () => {
  assert.deepEqual(J(P.judgmentSlot("blocked")), { t: "막힘", cls: "stop" });
  assert.deepEqual(J(P.judgmentSlot("rejected")), { t: "기각", cls: "stop" });
  assert.deepEqual(J(P.judgmentSlot("ask")), { t: "물음", cls: "read" }); // ask 는 「남이 건드리면 곤란한 것」 - 사람이 답할 물음이 아니다
  for (const k of ["decision", "handoff", "ask", "now", "draft", "모름"]) assert.notEqual(P.judgmentSlot(k).cls, "", k + " 가 호박(소유자 차례)이다");
  assert.deepEqual(J(P.judgmentSlot("handoff")), { t: "넘김", cls: "read" });
  assert.deepEqual(J(P.judgmentSlot("decision")), { t: "결정", cls: "read" });
  assert.deepEqual(J(E.judgmentSlot("blocked")), { t: "Blocked", cls: "stop" });
  assert.deepEqual(J(E.judgmentSlot("decision")), { t: "Decision", cls: "read" }); // 판단 한 줄의 종류 칩 - 단수(Handoff · Ask 와 같은 꼴)
});

test("judgmentView 는 줄에 제목 · 쓴 사람 · 정정됨만, 표면 · 세션 · id 는 「자세히」 안 - 쓴 사람 칸이 없으면 빈 글, null 이면 계정 없음", () => {
  const r = { ID: "J1", Title: "고름", author: null, via: "web", superseded_by: "J2", clipped: true };
  const x = J(P.judgmentView(r));
  assert.equal(x.title, "고름");
  assert.equal(x.who, "계정 없음");
  assert.equal(x.fixed, true);
  assert.equal(x.clipped, true);
  assert.deepEqual(x.more, ["표면 web", "판단 J1", "정정한 판단 J2"]);
  // 판단 원형(막힘 · 물음): 쓴 사람 · 표면 칸이 없다 - 「계정 없음」 · 「표면 미확인」으로 지어 내지 않는다. 세션은 자세히 안.
  const b = J(P.judgmentView({ ID: "J3", Title: "", SessionID: "S1" }));
  assert.equal(b.who, "");
  assert.equal(b.title, "(제목 없음)");
  assert.equal(b.fixed, false);
  assert.deepEqual(b.more, ["세션 S1", "판단 J3"]);
  // 표면 칸이 비면 모름이다(없음이 아니다).
  assert.deepEqual(J(P.judgmentView({ ID: "J4", via: "", author: { login: "kim" } })).more, ["표면 미확인", "판단 J4"]);
  assert.equal(P.judgmentView({ ID: "J4", via: "", author: { login: "kim" } }).who, P.personLabel({ login: "kim" }));
  const e = J(E.judgmentView({ ID: "J5", SessionID: "S", via: "", author: null, superseded_by: "J6" }));
  assert.deepEqual(e.more, ["Via unknown", "Session S", "Judgment J5", "Corrected by J6"]);
  assert.equal(e.who, "No account");
});

test("linkedCards 는 응답 cards 그대로(못 찾은 제목은 미확인), 링크는 보지 않는다 - cards 가 없으면 null(모름), [] 이면 빈 줄", () => {
  const cards = [{ id: "a", title: "A", project: "p", here: true }, { id: "b", title: "", project: "q", here: false }];
  assert.deepEqual(J(P.linkedCards({ cards: cards, Links: [{ TargetKind: "item", TargetID: "z" }] })),
    [{ id: "a", title: "A", project: "p", here: true }, { id: "b", title: "미확인", project: "q", here: false }]);
  assert.equal(P.linkedCards({ Links: [{ TargetKind: "item", TargetID: "a" }] }), null, "cards 없는 응답은 링크를 펴지 않고 모름이다");
  assert.equal(P.linkedCards({}), null);
  assert.deepEqual(J(P.linkedCards({ cards: [] })), []);
  assert.equal(P.progressTitles, undefined, "진행 한 장이 아는 제목으로 채우던 우회는 걷혔다");
});

test("stopRows 는 막힘 먼저 물음 뒤, 못 읽은 축(null)은 줄 0 이 아니라 unread 이름이다", () => {
  const s = J(P.stopRows({ blocked: [{ ID: "1" }], asks: [{ ID: "2" }, { ID: "3" }] }));
  assert.deepEqual(s.rows.map((r) => r.kind + r.j.ID), ["blocked1", "ask2", "ask3"]);
  assert.deepEqual(s.unread, []);
  const u = J(P.stopRows({ blocked: null, asks: [] }));
  assert.deepEqual(u, { rows: [], unread: ["막힘"], n: null });
  assert.deepEqual(J(P.stopRows({ blocked: [], asks: null })).unread, ["물음"]);
});

test("opsShown 은 곁 절을 못 읽음 · 안 그림 · 그림으로 가른다 - 0 · 빈 목록은 안 그린다", () => {
  assert.equal(P.opsShown(null), "unread");
  assert.equal(P.opsShown(undefined), "unread");
  assert.equal(P.opsShown([]), "skip");
  assert.equal(P.opsShown(0), "skip");
  assert.equal(P.opsShown(["s"]), "show");
  assert.equal(P.opsShown(3), "show");
});

test("healthParts 는 API · DB · 디스크 조각 - 못 잰 디스크는 해명 없이 「디스크 미확인」, 잰 값은 서버 글", () => {
  assert.deepEqual(J(P.healthParts({ api_version: "1", db_ok: true, disk: { level: "unknown", text: "디스크 여유를 못 쟀다 — 해명" } })),
    [{ t: "API 1", cls: "" }, { t: "DB 정상", cls: "" }, { t: "디스크 미확인", cls: "lvl-unknown" }]);
  assert.deepEqual(J(P.healthParts({ db_ok: false, db_error: "", disk: { level: "warn", text: "디스크 여유 9.0% — 주의(15%) 아래다" } })),
    [{ t: "API 미확인", cls: "" }, { t: "DB 실패: 미확인", cls: "bad-text" }, { t: "디스크 여유 9.0% — 주의(15%) 아래다", cls: "lvl-warn" }]);
  assert.deepEqual(J(E.healthParts({ api_version: "1", db_ok: true, disk: { level: "unknown", text: "" } })).map((p) => p.t), ["API 1", "DB ok", "Disk unknown"]);
});

test("outsideSessionsLine 은 창 밖 세션이 0 이면 빈 글(안 그림), 있으면 창 길이 · 수 · 가장 오래된 신호 - 해명 꼬리 없음", () => {
  const now = "2026-01-02T00:00:00Z";
  assert.equal(P.outsideSessionsLine(0, 7200, null, now), "");
  assert.equal(P.outsideSessionsLine(3, 7200, "2026-01-01T22:00:00Z", now), "창 120분 밖 세션 3개 · 가장 오래된 신호 2시간 전");
  assert.equal(P.outsideSessionsLine(1, 7200, null, now), "창 120분 밖 세션 1개");
  assert.equal(E.outsideSessionsLine(1, 7200, null, now), "1 session outside the 120m window");
  assert.equal(E.outsideSessionsLine(2, 7200, "2026-01-01T23:00:00Z", now), "2 sessions outside the 120m window · oldest signal 1h ago");
});

test("decisionFolded 는 메뉴에 접힌 켜진 거르기 수다 - 검색은 밖이라 안 센다", () => {
  assert.equal(P.decisionFolded({ q: "x", card: "", author: "", from: "", to: "", offset: 0 }), 0);
  assert.equal(P.decisionFolded({ q: "", card: "c", author: "n", from: "2026-01-01", to: "", offset: 3 }), 3);
  assert.equal(P.decisionFolded({ q: "x", card: "c", author: "a:kim", from: "2026-01-01", to: "2026-01-02", offset: 0 }), 4);
});

// ---- 09~13 리뷰 고침(board-rd-09~13 fix A) ----
test("branchState 는 갈래 판정 하나다 - 못 읽음(unk)과 없음(none)을 가르고, 표 기본 열 · 거르기 꺼짐 글 · tableCtx 가 같은 판정을 읽는다", () => {
  const def = { branches: [{ kind: "subproject", name: "web", text: "web", open: 1 }], project_share_open: 0 };
  const unread = { at: NOW, failures: [{ axis: "subproject" }], branches: null };
  const plain = { at: NOW, failures: [], branches: null };
  assert.equal(P.branchState({ at: NOW, failures: [], branches: def }), "on");
  assert.equal(P.branchState(unread), "unk");
  assert.equal(P.branchState({ ...unread, branches: { branches: [] } }), "unk");
  assert.equal(P.branchState(plain), "none");
  assert.equal(P.branchState(null), "none"); // 답 전
  // 못 읽었으면 갈래 열이 기본 열에 남는다(칸마다 미확인) - 정의가 없을 때만 빠진다
  const C = LISTS.cols;
  assert.equal(P.tableCtx(unread).branched, true);
  assert.equal(P.tableCtx(unread).names, null);
  assert.ok(J(P.tableCols([], C, P.tableCtx(unread).branched)).includes("branch"), "갈래를 못 읽었다고 갈래 열이 사라졌다");
  assert.equal(P.tableCtx(plain).branched, false);
  assert.ok(!J(P.tableCols([], C, P.tableCtx(plain).branched)).includes("branch"));
  assert.equal(P.tableCtx({ at: NOW, failures: [], branches: def }).branched, true);
  // 그 칸은 미확인이다(없음이 아니다)
  assert.equal(P.cellKind(tc("a", { subproject: null }), "branch", J(P.tableCtx(unread))), "unk");
  // 거르기 꺼짐 글도 같은 판정
  assert.ok(P.branchFilterOff(unread, "share").includes("갈래 미확인"));
  assert.ok(P.branchFilterOff(plain, "share").includes("이 프로젝트에 갈래가 없다"));
  assert.equal(P.branchFilterOff({ at: NOW, failures: [], branches: def }, "share"), "");
});

test("cellKind 는 표 칸의 꼴이다 - 가족 · 선행 · 마지막 판단의 미확인은 빈칸(none)이 아니다, 없음만 빈칸", () => {
  const x = X(), xf = (axis) => X([axis]);
  // 가족: 축을 못 읽음(family null) → 미확인, 부모 · 자식 없음 → 없음(빈칸), 부모 있음 → 칩
  assert.equal(P.cellKind(tc("a", { family: null }), "parent", x), "unk");
  assert.equal(P.cellKind(tc("a"), "parent", x), "none");
  assert.equal(P.cellKind(tc("a", { family: { parent: { project: "p", item: "b" } } }), "parent", x), "family");
  // 선행: 좌표를 못 읽음(after null) → 좌표 칩(「선행 미확인」 - 값도 미확인이다), 축 실패 + 칩 없음 → 미확인, 둘 다 없음 → 없음
  assert.equal(P.cellKind(tc("a", { after: null }), "after", x), "after");
  assert.equal(P.valuesOf(tc("a", { after: null }), "after", x)[0].r, 2); // 정렬 · 묶기에서도 없음이 아니라 미확인
  assert.ok(J(P.afterChips(tc("a", { after: null }), x)).some((c) => c.t.includes("미확인")));
  assert.equal(P.cellKind(tc("a", { blocks: null }), "after", x), "after"); // 막히는 수 모름 - 「막히는 것 미확인」 칩이 말한다
  assert.ok(J(P.afterChips(tc("a", { blocks: null }), x)).some((c) => c.t.includes("미확인")));
  assert.equal(P.cellKind(tc("a"), "after", xf("after")), "unk"); // 축 실패 줄 + 좌표 없음 - 빈칸이 아니다
  assert.equal(P.cellKind(tc("a"), "after", x), "none");
  assert.equal(P.cellKind(tc("a", { after: [{ project: "p", item: "b", state: "open", title: "b" }] }), "after", x), "after");
  // 마지막 판단: 축 실패 · 칸 없음(undefined) → 미확인, null → 없음
  assert.equal(P.cellKind(tc("a"), "last_judgment", xf("last_judgment")), "unk");
  assert.equal(P.cellKind(tc("a", { last_judgment: undefined }), "last_judgment", x), "unk");
  assert.equal(P.cellKind(tc("a"), "last_judgment", x), "none");
  assert.equal(P.cellKind(tc("a", { last_judgment: { at: NOW, kind: "handoff", line: "넘김" } }), "last_judgment", x), "judgment");
  // 그 밖
  assert.equal(P.cellKind(tc("a"), "title", x), "title");
  assert.equal(P.cellKind(tc("a"), "column", x), "slot");
  assert.equal(P.cellKind(tc("a"), "updated_at", x), "ago");
  assert.equal(P.cellKind(tc("a", { updated_at: "x" }), "updated_at", x), "unk");
  assert.equal(P.cellKind(tc("a"), "assignee", x), "none");
  assert.equal(P.cellKind(tc("a", { people: { ...tc("a").people, unfilled: ["assignee"] } }), "assignee", x), "unk");
  // 빈칸은 없음일 때만: noneText 가 빈 글인 열(가족 · 선행 · 마지막 판단)에서도 미확인은 「미확인」이다
  for (const k of P.NONE_BLANK) assert.equal(P.noneText(k), "");
});

test("표 상태 칸: title 은 실제 열 이름, 막힌 할 일은 막힘 칩, 열 정렬의 다음 기준은 상태 칸 차례(같은 글이 한데 모인다)", () => {
  assert.deepEqual(J(P.slotCell(tc("a", { column: "running", blocked: true }))), { slot: { t: "막힘", cls: "stop" }, title: "진행 중", chip: null });
  assert.deepEqual(J(P.slotCell(tc("a", { column: "owner", owner_state: "todo", owner: ["키"], blocked: true }))),
    { slot: { t: "할 일", cls: "" }, title: "사람 차례", chip: { t: "막힘", cls: "bad" } });
  assert.equal(P.slotCell(tc("a", { column: "running", owner_state: "back" })).title, "진행 중"); // 반영됨이어도 어느 열인지 말한다
  assert.deepEqual(J(P.blockedChip(tc("a", { column: "owner", owner_state: "todo", owner: ["x"], blocked: true }))), { t: "막힘", cls: "bad" });
  assert.equal(P.blockedChip(tc("a", { blocked: null })), null); // 모름은 막힘이 아니다
  // 상태 칸 글은 모두 차례 표에 있다
  for (const c of [{ state: "dropped" }, { column: "done" }, { owner_state: "back" }, { owner_state: "todo", choices: ["A"] }, { owner_state: "todo", owner: ["x"] },
    { column: "owner" }, { blocked: true }, { column: "running" }, {}]) assert.ok(P.slotRank(tc("a", c)) >= 0, JSON.stringify(c));
  const run = (id, o) => tc(id, { column: "running", ...o });
  const cards = [run("w1"), run("b1", { blocked: true }), run("w2"), run("r1", { owner_state: "back" }), run("b2", { blocked: true })];
  assert.deepEqual(idsOf(P.sortCards(cards, { key: "column", desc: false }, X())), ["r1", "b1", "b2", "w1", "w2"]); // 반영됨 → 막힘 → 작업 중
  assert.deepEqual(J(P.groupRows(cards, "column", X())).map((g) => g.id), ["=running"]); // 묶기 열쇠는 열 그대로
});

test("표 칸 메뉴: 정렬 방향 단추의 접근 이름은 보이는 글을 품고, 접힌 요약은 켜진 묶기 · 정렬 수를 말한다", () => {
  assert.deepEqual(J(P.tdirView(null)), { text: "오름", label: "정렬 방향: 오름", disabled: true });
  assert.deepEqual(J(P.tdirView({ key: "title", desc: true })), { text: "내림", label: "정렬 방향: 내림", disabled: false });
  const e = J(E.tdirView({ key: "title", desc: false }));
  assert.ok(e.label.includes(e.text) && e.label === "Sort direction: Asc", e.label);
  assert.equal(P.tableSet({ tgroup: [], sort: null }), 0);
  assert.equal(P.tableSet({ tgroup: ["assignee", "label"], sort: { key: "title" } }), 3);
  assert.equal(P.tableSet({ sort: { key: "title" } }), 1);
});

test("stopRows 의 판 머리 수는 한 축이라도 못 읽었으면 null - 「막힘 · 물음 0」 아래 「못 읽었다」가 서지 않는다", () => {
  const j = { ID: "J", Title: "t" };
  assert.equal(P.stopRows({ blocked: [j, j], asks: [j] }).n, 3);
  assert.equal(P.stopRows({ blocked: [], asks: [] }).n, 0);
  const half = J(P.stopRows({ blocked: null, asks: [j] }));
  assert.equal(half.n, null);
  assert.deepEqual(half.unread, ["막힘"]);
  assert.equal(half.rows.length, 1);
});

test("결정 기록 [거르기 지우기]는 접힌 넷만 비운다 - 메뉴 밖 검색어는 남는다(접힌 수와 지우는 것이 같다)", () => {
  const f = { q: "키 갱신", card: "c", author: "a:kim", from: "2026-01-01", to: "2026-01-02", offset: 30 };
  const after = J(P.decisionUnfolded(f));
  assert.deepEqual(after, { q: "키 갱신", card: "", author: "", from: "", to: "", offset: 0 });
  assert.equal(P.decisionFolded(after), 0);
  assert.deepEqual(J(P.decisionParams(after)), [["dq", "키 갱신"]]);
});

test("서랍 Esc 는 두 단계다 - 확정 줄이 서 있으면 줄만 접고(unconfirm), 다음 Esc(줄 없음)가 서랍을 닫는다", () => {
  const v = { project: "p", card: { id: "a", state: "open", choices: ["예", "아니오"] }, view: { human_state: "todo", acted: false, rev: 3, turn: "t1" } };
  const esc = { key: "Escape", target: { tagName: "BUTTON" } };
  const cf = { key: P.cardKey("p", "a"), choice: "예", rev: 3, turn: "t1" };
  assert.equal(P.detailKey(esc, true, false, v, { project: "p", item: "a", confirm: cf }), "unconfirm");
  assert.equal(P.detailKey(esc, true, false, v, { project: "p", item: "a", confirm: null }), "close");
  // 표지가 바뀐 확정 줄은 이미 사라졌다 - Esc 는 닫는다
  assert.equal(P.detailKey(esc, true, false, v, { project: "p", item: "a", confirm: { ...cf, rev: 2 } }), "close");
  assert.equal(P.detailKey(esc, true, false, v, { project: "p", item: "a", confirm: { ...cf, key: P.cardKey("p", "b") } }), "close");
  assert.equal(P.confirmShown(cf, v), true);
  assert.equal(P.confirmShown(cf, null), false);
});

test("대시보드: 날 경계 칩은 브라우저 시간대와 다를 때만, 내 차례 단추 · turn 칩은 대시보드에서 숨긴다", () => {
  assert.equal(P.dayZoneText("Asia/Seoul", "Asia/Seoul"), "");
  assert.equal(P.dayZoneText("UTC", "Asia/Seoul"), "날 경계 UTC");
  assert.equal(P.dayZoneText("", "Asia/Seoul"), "날 경계 UTC"); // 빈 tz 는 UTC 로 센 것이다
  assert.equal(P.dayZoneText("UTC", "UTC"), "");
  assert.equal(P.dayZoneText("UTC", ""), "날 경계 UTC"); // 브라우저 시간대를 모르면 같은지 모른다 - 단다
  assert.equal(E.dayZoneText("UTC", "Asia/Seoul"), "Day boundary UTC");
  const extra = [["turn", "theirs"], ["label", "a"], ["turn", "x"]];
  assert.deepEqual(J(P.extraShown(extra, "dashboard")), [1]);
  assert.deepEqual(J(P.extraShown(extra, "table")), [0, 1, 2]);
  assert.deepEqual(J(P.extraShown(null, "dashboard")), []);
  assert.equal(P.mineTabShown("dashboard"), false);
  for (const p of ["kanban", "table", "timeline", "progress"]) assert.equal(P.mineTabShown(p), true, p);
});

test("nCount 는 하나 · 여럿 틀 고르기 하나다 - 안 그린 것 줄 · 창 밖 세션 · 가족 칩이 같이 쓴다", () => {
  assert.equal(P.nCount(1, "막대 1개", "막대 N개"), "막대 1개");
  assert.equal(P.nCount(3, "막대 1개", "막대 N개"), "막대 3개");
  assert.equal(P.nCount(0, "막대 1개", "막대 N개"), "막대 0개");
  assert.equal(P.childText("open", { total: 2, open: 1 }), "하위 1개 남음");
  assert.equal(P.childText("open", { total: 3, open: 2 }), "하위 2개 남음");
  assert.equal(E.childText("done", { total: 3, open: 1 }), "1 follow-up open");
  assert.equal(E.outsideSessionsLine(1, 7200, null, NOW), "1 session outside the 120m window");
});

test("같은 한국어 낱말의 자리별 영어: 판단 종류 · 서랍 절은 단수(Decision · Branch), 화면 이름은 메뉴 단추 글, git 브랜치는 Git branch", () => {
  assert.equal(E.kindText("decision"), "Decision");
  assert.equal(E.seriesName("decision"), "Decision");
  assert.equal(E.colName("branch"), "Branch");
  assert.equal(E.colName("git_branch"), "Git branch");
  assert.equal(E.pageName("decisions"), "Decision log");
  assert.equal(E.pageName("subprojects"), "Branch definitions");
  assert.equal(P.pageName("decisions"), "결정 기록");
});

// ---- 받을 세션 · 넘기기 ----
const RNOW = "2026-12-11T10:00:00Z";
const rcv = (o) => ({ state: "alive", session: "s-a", machine: "m", cc: "cc-a", label: "맥/cc-a", turn: 7, mark: 9, last_seen: "2026-12-11T09:57:00Z",
  alive_until: "2026-12-11T10:12:00Z", ...o });

test("받을 세션 칩: 없음 · 조용함은 「받을 세션 없음」(bad), 살아 있음은 물은 대화(turn), 옛 기록 · 차례 아님은 없다", () => {
  assert.deepEqual(J(P.receiverChip(rcv({ state: "none", label: "" }))), { t: "받을 세션 없음", cls: "bad" });
  assert.deepEqual(J(P.receiverChip(rcv({ state: "quiet" }))), { t: "받을 세션 없음", cls: "bad" });
  assert.deepEqual(J(P.receiverChip(rcv({}))), { t: "물은 대화: 맥/cc-a", cls: "turn" });
  assert.equal(P.receiverChip(rcv({ state: "legacy" })), null);
  assert.equal(P.receiverChip(rcv({ state: "" })), null);
  assert.equal(P.receiverChip(null), null);
  assert.equal(P.receiverQueued(rcv({ state: "quiet" })), true);
  assert.equal(P.receiverQueued(rcv({})), false);
  assert.equal(E.receiverChip(rcv({ state: "none" })).t, "No receiver");
  assert.equal(E.receiverChip(rcv({})).t, "Asked by: 맥/cc-a");
});

test("카드 칩: 받을 세션 없음은 막힘 다음, 원장 「전달 대기」와 겹치면 받을 세션 없음만, 살아 있는 물은 대화는 맨 뒤", () => {
  const sent = { cards: { a: "waiting", b: "unread" } };
  const card = (id, receiver, o) => ({ id, receiver, labels: [], close_declared: { Done: 0, Dropped: 0 }, ...o });
  assert.deepEqual(J(P.cardChips(card("a", rcv({ state: "none" })), sent)), [{ t: "받을 세션 없음", cls: "bad" }]);
  assert.deepEqual(J(P.cardChips(card("a", rcv({})), sent)), [{ t: "전달 대기", cls: "bad" }, { t: "물은 대화: 맥/cc-a", cls: "turn" }]);
  assert.deepEqual(J(P.cardChips(card("b", rcv({ state: "quiet" }), { close_declared: { Done: 2 } }), sent)),
    [{ t: "받을 세션 없음", cls: "bad" }, { t: "종료 선언 2", cls: "bad" }]);
  assert.deepEqual(J(P.cardChips(card("b", rcv({ state: "quiet" })), sent)), [{ t: "받을 세션 없음", cls: "bad" }, { t: "안 읽힘", cls: "turn" }]);
  assert.deepEqual(J(P.cardChips(card("z", rcv({ state: "legacy" })), sent)), []);
});

test("받는 대화 글: 상태마다 한 줄 · /clear 힌트 · 넘겨받은 갈래 · 답 대기, 머리는 받을 세션 없음 장 수와 가장 오래된 답", () => {
  assert.match(P.receiverLines(rcv({ state: "none", label: "" }), RNOW)[0], /^받을 세션 없음 - 이 차례를 연 쓰기에 조정 세션이 없었다/);
  const quiet = P.receiverLines(rcv({ state: "quiet", last_seen: "2026-12-11T09:30:00Z", alive_until: "2026-12-11T09:45:00Z", cleared: "cc-new",
    handed: "board", waiting: { count: 3, since: "2026-12-11T08:00:00Z" } }), RNOW);
  assert.deepEqual(J(quiet), ["받을 세션 없음 - 조용하다: 맥/cc-a · 마지막 관측 30분 전 · 유예 끝 15분 전",
    "/clear 됐다 - 같은 세션에 새 대화가 있다(후보의 「/clear 뒤 새 대화」).", "보드에서 넘겨받은 차례다.", "답 대기 3건 · 가장 오래 2시간 전"]);
  assert.deepEqual(J(P.receiverLines(rcv({ handed: "pick" }), RNOW)), ["맥/cc-a 가 받는다 · 마지막 관측 3분 전 · 유예 끝까지 12분", "대기열에서 pick 한 대화가 맡은 차례다."]);
  assert.deepEqual(J(P.receiverLines(rcv({ state: "legacy" }), RNOW)), ["물은 세션 기록 앞의 차례 - 예전 사다리로 울린다."]);
  assert.deepEqual(J(P.receiverLines(rcv({ state: "" }), RNOW)), []);
  assert.equal(P.receiverHead({ cards: 2, count: 5, oldest: "2026-12-11T07:00:00Z", clipped: false }, RNOW), "받을 세션 없음 2장 · 가장 오래 3시간 전");
  assert.equal(P.receiverHead({ cards: 1, count: 1, oldest: null, clipped: true }, RNOW), "받을 세션 없음 1장 (앞 카드만 셈)");
  assert.equal(P.receiverHead({ cards: 0, count: 0, oldest: null, clipped: false }, RNOW), "");
  // 앞 카드에 대기가 없고 뒤를 안 셌으면(cards 0 · clipped) 실제 0장의 침묵과 다른 한 줄이다
  assert.equal(P.receiverHead({ cards: 0, count: 0, oldest: null, clipped: true }, RNOW), "받을 세션 없음 카드: 앞 카드에 없음 · 뒤 카드는 안 셌다");
  assert.equal(E.receiverHead({ cards: 0, count: 0, oldest: null, clipped: true }, RNOW), "Cards without a receiver: none in the first cards · later cards not counted");
  assert.equal(P.receiverHead(null, RNOW), "");
  assert.equal(E.receiverHead({ cards: 2, count: 5, oldest: "2026-12-11T07:00:00Z" }, RNOW), "Cards without a receiver: 2 · oldest 3h ago");
  for (const t of E.receiverLines(rcv({ state: "quiet", cleared: "x", handed: "board", waiting: { count: 1, since: RNOW } }), RNOW)) {
    assert.doesNotMatch(t.replace("맥/cc-a", ""), /[가-힣]/, t);
  }
});

const cand = (o) => ({ session: "s-b", machine: "m", machine_name: "맥", cc: "cc-b", label: "맥/cc-b", rung: 3, reachable: true,
  last_seen: "2026-12-11T09:58:00Z", alive_until: "2026-12-11T10:13:00Z", claims: [], cleared_of_current: false, recommended: false, ...o });

test("넘길 후보: 글은 표지 · 기계 · 닿음 · 마지막 관측 · /clear 관계 · 쥔 카드, 처음 고름은 추천이고 물은 대화가 살아 있으면 비운다", () => {
  assert.equal(P.candidateText(cand({ claims: [{ project: "p", item: "x" }], cleared_of_current: true }), RNOW),
    "맥/cc-b · 맥 · 초인종 닿음 · 마지막 관측 2분 전 · /clear 뒤 새 대화 · 쥔 카드 1장");
  assert.equal(P.candidateText(cand({ machine_name: "", reachable: false, last_seen: null }), RNOW), "맥/cc-b · 초인종 안 닿음");
  const rv = (state) => ({ receiver: rcv({ state }), candidates: [cand({}), cand({ session: "s-c", recommended: true })] });
  assert.equal(P.handoffPick(rv("none")), "s-c\ncc-b"); // 고름 열쇠는 (세션 행, cc) 다
  assert.equal(P.handoffPick(rv("quiet")), "s-c\ncc-b");
  assert.equal(P.handoffPick(rv("legacy")), "s-c\ncc-b");
  assert.equal(P.handoffPick(rv("alive")), "");
  assert.equal(P.handoffPick({ receiver: rcv({ state: "none" }), candidates: [cand({})] }), "");
  assert.equal(P.handoffPick(null), "");
  // 다시 읽은 뒤: 첫 읽기(null)면 처음 고름, 남아 있으면 그대로, 빠졌으면(받는 대화가 됐다) 비운다 - 다른 후보로 바꾸지 않는다
  assert.equal(P.handoffKeep(null, rv("none")), "s-c\ncc-b");
  assert.equal(P.handoffKeep("s-b\ncc-b", rv("none")), "s-b\ncc-b");
  assert.equal(P.handoffKeep("s-gone\ncc-g", rv("none")), "");
  assert.equal(P.handoffKeep("s-gone\ncc-g", { receiver: rcv({}), candidates: [] }), "");
  // 한 번 비운 고름은 다시 읽어도 추천으로 다시 채우지 않는다
  assert.equal(P.handoffKeep("", rv("none")), "");
  // 같은 세션 행이 /clear 로 cc 가 바뀌면 비운다 - 그 행의 새 대화를 골라진 채 두지 않는다
  assert.equal(P.handoffKeep("s-1\ncc-a", { receiver: rcv({ state: "none" }), candidates: [cand({ session: "s-1", cc: "cc-new" })] }), "");
  assert.equal(P.handoffKeep("s-1\ncc-a", { receiver: rcv({ state: "none" }), candidates: [cand({ session: "s-1", cc: "cc-a" })] }), "s-1\ncc-a");
  assert.equal(P.pickedCand({ candidates: [cand({ session: "s-1", cc: "cc-new" })] }, "s-1\ncc-a"), null);
  assert.equal(P.pickedCand({ candidates: [cand({ session: "s-1", cc: "cc-a" })] }, "s-1\ncc-a").cc, "cc-a");
});

test("넘기기 본문: 카드마다 그린 receiver.turn · mark(view.turn 이 아니다)와 본 쥠을 싣고, 대상은 세션 행 id 와 그린 cc 다", () => {
  const rv = { project: "p", item: "i", at: RNOW, receiver: rcv({ turn: 7, mark: 9 }), hold: { holder: "s-x", since: "2026-12-11T09:00:00Z", label: "맥/cc-x" },
    same_asker: [{ project: "p", item: "j", title: "제이", turn: 11, mark: 12, hold: null }] };
  const src = P.detailSource(rv, "아이");
  assert.deepEqual(J(src.map((c) => [c.item, c.turn, c.mark, !!c.hold, c.receiver.session])), [["i", 7, 9, true, "s-a"], ["j", 11, 12, false, "s-a"]]);
  const only = P.handoffPlan(P.handoffCards(src, { "p\ni": true }, {}), cand({}));
  assert.deepEqual(J(P.handoffBody(cand({}), only)), { to: { session: "s-b", cc: "cc-b" },
    cards: [{ project: "p", item: "i", expected_turn: 7, expected_mark: 9, release: { holder: "s-x", since: "2026-12-11T09:00:00Z" } }] });
  const both = P.handoffPlan(P.handoffCards(src, { "p\ni": true, "p\nj": true }, {}), cand({}));
  assert.deepEqual(J(P.handoffBody(cand({}), both).cards[1]), { project: "p", item: "j", expected_turn: 11, expected_mark: 12 });
  // 이동 직후: 사람 동작의 view.turn(최근 진입 id)이 달라도 넘기기는 receiver.turn(처음 진입 id)만 싣는다
  const moved = { ...rv, receiver: rcv({ turn: 7, mark: 15 }), hold: null, same_asker: [] };
  assert.deepEqual(J(P.handoffBody(cand({}), P.handoffPlan(P.handoffCards(P.detailSource(moved, "아이"), { "p\ni": true }, {}), cand({}))).cards),
    [{ project: "p", item: "i", expected_turn: 7, expected_mark: 15 }]);
});

test("머리 대기열: 답 대기가 있는 받을 세션 없음 카드만, 고른 것만 보내고 409 의 지금 값으로 덮는다(닫힌 카드는 뺀다)", () => {
  const cards = [{ id: "a", title: "가", receiver: rcv({ state: "none", turn: 3, mark: 3, waiting: { count: 1, since: RNOW } }) },
    { id: "b", title: "나", receiver: rcv({ state: "quiet", turn: 4, mark: 6, waiting: { count: 2, since: RNOW } }) },
    { id: "c", title: "다", receiver: rcv({ state: "quiet", turn: 5, mark: 5 }) }, { id: "d", title: "라", receiver: rcv({}) }, { id: "e", title: "마" }];
  const src = P.queueSource("p", cards);
  assert.deepEqual(J(src.map((c) => [c.item, c.turn, c.mark, c.hold])), [["a", 3, 3, null], ["b", 4, 6, null]]);
  const on = { "p\na": true, "p\nb": false };
  assert.deepEqual(J(P.handoffCards(src, on, {}).map((c) => c.item)), ["a"]);
  const cur = { cards: [{ project: "p", item: "a", result: "held_by_other", turn: 3, mark: 3, receiver: rcv({ state: "none", turn: 3, mark: 3 }),
    holder: "s-x", holder_label: "맥/cc-x", since: "2026-12-11T09:00:00Z" }, { project: "p", item: "b", result: "item_closed", turn: 0, mark: 0 }] };
  const over = P.handoffAdopt(src, cur, {});
  assert.deepEqual(J(over["p\na"].hold), { holder: "s-x", since: "2026-12-11T09:00:00Z", label: "맥/cc-x", machine: "", cc: "" });
  assert.deepEqual(J(over["p\nb"]), { turn: 4, mark: 6, gone: true }, "닫힌 카드는 보낸 그 차례 · 세대를 빠짐으로");
  const again = P.handoffCards(src, { "p\na": true, "p\nb": true }, over);
  assert.deepEqual(J(again.map((c) => c.item)), ["a"]);
  assert.deepEqual(J(P.handoffBody(cand({}), P.handoffPlan(again, cand({}))).cards[0].release), { holder: "s-x", since: "2026-12-11T09:00:00Z" });
  // 앞 덮개는 남고, 지금 값이 새로 온 카드만 바뀐다
  assert.equal(P.handoffAdopt(src, { cards: [] }, over)["p\nb"].gone, true);
  // 다시 읽은 칸반이 더 새 차례 · 세대를 그리면 그 값이 덮개를 이긴다: 빠진 카드도 새 차례가 열리면 다시 든다, 쥠 덮개는 그 차례 · 세대일 때만
  const later = src.map((c) => ({ ...c, turn: c.turn + 10 }));
  assert.deepEqual(J(P.handoffCards(later, { "p\na": true, "p\nb": true }, over).map((c) => [c.item, c.hold])), [["a", null], ["b", null]]);
  const remark = P.handoffAdopt(src, { cards: [{ project: "p", item: "a", result: "receiver_changed", turn: 3, mark: 8, holder: "s-x", since: RNOW }] }, {});
  assert.equal(P.handoffCards(src, { "p\na": true }, remark)[0].hold, null, "칸반이 아직 옛 세대면 덮개를 안 쓴다");
  assert.equal(P.handoffCards([{ ...src[0], mark: 8 }], { "p\na": true }, remark)[0].hold.holder, "s-x", "칸반이 그 세대를 그리면 쥠을 덧댄다");
});

test("확인 창: 받는 대화 · 장 수 · 닿음, 물은 대화의 마지막 관측 · 살아 있음 · /clear 힌트, 쥠을 풀면 「선점 회수하고 넘기기」(묶음은 푸는 장수)", () => {
  const card = (item, o) => ({ project: "p", item, title: item, turn: 7, mark: 9, receiver: rcv({ cleared: "cc-z" }), hold: null, ...o });
  const hold = { holder: "s-x", since: "2026-12-11T09:40:00Z", label: "맥/cc-x", machine: "m", cc: "cc-x" };
  const conf = (cards, to, now) => P.handoffConfirm(P.handoffPlan(cards, to), to, now);
  const one = conf([card("i", { hold })], cand({}), RNOW);
  assert.equal(one.ok, "선점 회수하고 넘기기");
  assert.deepEqual(J(one.lines), ["받는 대화: 맥/cc-b · 1장 · 초인종이 닿는다",
    "쥐고 있음: 맥/cc-x · 선점 20분 전 · 카드 i - 넘기면 이 쥠도 푼다(선점 회수)",
    "지금 물은 대화: 맥/cc-a · 마지막 관측 3분 전 · 살아 있음(유예 끝까지 12분)",
    "/clear 힌트: 맥/cc-a 는 /clear 됐다(같은 세션에 새 대화가 있다).",
    "맥/cc-a 는 넘긴 카드를 더 집거나 닫지 못한다(한 일은 판단으로 남기라는 409 를 받는다)."]);
  // 쥔 대화가 받는 대화 자신이면 풀지 않는다 - 단추는 그냥 넘기기
  assert.equal(conf([card("i", { hold: { ...hold, holder: "s-b", label: "맥/cc-b", cc: "cc-b" } })], cand({}), RNOW).ok, "넘기기");
  const many = conf([card("i", { hold }), card("j", { hold }), card("k")], cand({ reachable: false }), RNOW);
  assert.equal(many.ok, "선점 회수하고 넘기기 (2장 풀기)");
  assert.equal(many.lines[0], "받는 대화: 맥/cc-b · 3장 · 초인종이 안 닿는다 - 그 대화가 스스로 fd inbox 를 읽을 때까지 기다린다");
  assert.equal(many.lines.filter((l) => l.startsWith("지금 물은 대화")).length, 1); // 같은 물은 대화는 한 번
  const quiet = conf([card("q", { receiver: rcv({ state: "quiet" }) }), card("n", { receiver: rcv({ state: "none", label: "" }) })], cand({}), RNOW);
  assert.equal(quiet.ok, "넘기기");
  assert.ok(quiet.lines.some((l) => l === "지금 물은 대화: 맥/cc-a · 마지막 관측 3분 전 · 조용함"));
  assert.ok(!quiet.lines.some((l) => /더 집거나 닫지 못한다/.test(l)));
  const en = E.handoffConfirm(E.handoffPlan([card("i", { hold })], cand({})), cand({}), RNOW);
  for (const l of en.lines.concat([en.ok])) {
    assert.doesNotMatch(l.replace(/맥\/cc-[a-z]/g, ""), /[가-힣]/, l);
  }
});

test("대화의 정체는 (기계, cc) 전체다: 표지만 같은 두 대화에서 확인 창의 「선점 회수」와 본문의 release 가 한 계획에서 나오고, 표지는 cc 전체로 가른다", () => {
  const card = (item, o) => ({ project: "p", item, title: item, turn: 7, mark: 9, receiver: rcv({ state: "quiet" }), hold: null, ...o });
  const to = cand({ session: "s-b", machine: "m", cc: "cc-bbbbbbbb-1", label: "맥/cc-bbbbb" });
  const twin = { holder: "s-t", since: "2026-12-11T09:40:00Z", label: "맥/cc-bbbbb", machine: "m", cc: "cc-bbbbbbbb-2" }; // 표지만 같은 다른 대화
  const self = { holder: "s-b", since: "2026-12-11T09:40:00Z", label: "맥/cc-bbbbb", machine: "m", cc: "cc-bbbbbbbb-1" }; // 받는 대화 자신
  const before = { ...self, cc: "cc-old" }; // 같은 세션 행의 /clear 전 대화(세션 행 id 는 받는 대화와 같다)
  const unknown = { holder: "s-u", since: "2026-12-11T09:40:00Z", label: "" }; // 대화를 모르는 쥠 - 서버도 푼다
  for (const [name, hold, frees] of [["표지만 같은 다른 대화", twin, true], ["받는 대화 자신", self, false], ["/clear 전 대화", before, true], ["모르는 대화", unknown, true]]) {
    const plan = P.handoffPlan([card("i", { hold })], to);
    const cf = P.handoffConfirm(plan, to, RNOW), body = P.handoffBody(to, plan);
    assert.equal(cf.ok, frees ? "선점 회수하고 넘기기" : "넘기기", name);
    assert.equal(cf.lines.some((l) => l.startsWith("쥐고 있음: ")), frees, name);
    assert.equal(!!body.cards[0].release, frees, name + ": 확인 창이 「선점 회수」를 보였을 때만 release 를 싣는다");
  }
  assert.equal(P.sameConv(twin, to), false);
  assert.equal(P.sameConv(self, to), true);
  assert.equal(P.sameConv({ machine: "", cc: "" }, { machine: "", cc: "" }), false, "모르는 대화는 무엇과도 같지 않다");
  // 표지가 같은 다른 대화가 함께 보이면 cc 전체를 덧붙인다(/clear 짝을 가른다) - 홀로면 표지 그대로
  const lines = P.handoffConfirm(P.handoffPlan([card("i", { hold: twin })], to), to, RNOW).lines;
  assert.equal(lines[0], "받는 대화: 맥/cc-bbbbb · cc cc-bbbbbbbb-1 · 1장 · 초인종이 닿는다");
  assert.match(lines[1], /^쥐고 있음: 맥\/cc-bbbbb · cc cc-bbbbbbbb-2 · 선점 20분 전/);
  // 칸에 보인 대화(seen - 후보 목록)도 가른다: 창에 둘째가 없어도 목록과 같은 이름이다
  assert.equal(P.handoffConfirm(P.handoffPlan([card("i")], to), to, RNOW, [twin]).lines[0],
    "받는 대화: 맥/cc-bbbbb · cc cc-bbbbbbbb-1 · 1장 · 초인종이 닿는다");
  assert.equal(P.handoffConfirm(P.handoffPlan([card("i")], to), to, RNOW).lines[0], "받는 대화: 맥/cc-bbbbb · 1장 · 초인종이 닿는다");
  assert.equal(P.convName(to, [to]), "맥/cc-bbbbb");
  assert.equal(P.convName(to, [to, cand({ label: "맥/cc-zzzzz", cc: "cc-z" })]), "맥/cc-bbbbb");
  assert.equal(P.convName({ label: "" }, []), "미확인");
  // 같은 물은 대화(기계 · cc)는 창에 한 번, 표지만 같은 다른 물은 대화는 따로 선다
  const asker2 = rcv({ state: "quiet", session: "s-a2", cc: "cc-a-2" }), asker1 = rcv({ state: "quiet", cc: "cc-a-1" });
  const two = P.handoffConfirm(P.handoffPlan([card("i", { receiver: asker1 }), card("j", { receiver: asker2 }), card("k", { receiver: asker1 })], to), to, RNOW);
  assert.deepEqual(J(two.lines.filter((l) => l.startsWith("지금 물은 대화"))), ["지금 물은 대화: 맥/cc-a · cc cc-a-1 · 마지막 관측 3분 전 · 조용함",
    "지금 물은 대화: 맥/cc-a · cc cc-a-2 · 마지막 관측 3분 전 · 조용함"]);
  // 후보 줄 · 받는 대화 칸도 함께 보이는 대화(handoffPeers - 물은 대화 · 쥔 대화 · 후보)와 가른다
  const rv = { receiver: rcv({ cc: "cc-aaaaaaaa-1", label: "맥/cc-aaaaa" }), hold: null, same_asker: [],
    candidates: [cand({ session: "s-a", machine: "m", cc: "cc-aaaaaaaa-2", label: "맥/cc-aaaaa", cleared_of_current: true })] };
  assert.match(P.candidateText(rv.candidates[0], RNOW, P.handoffPeers(rv)), /^맥\/cc-aaaaa · cc cc-aaaaaaaa-2 · 맥 · /);
  assert.match(P.receiverLines(rv.receiver, RNOW, P.handoffPeers(rv))[0], /^맥\/cc-aaaaa · cc cc-aaaaaaaa-1 가 받는다/);
  assert.match(P.receiverLines(rv.receiver, RNOW)[0], /^맥\/cc-aaaaa 가 받는다/);
});

test("넘기기 상한 · 못 넘긴 카드 · 409 글: 한 번에 그 카드 포함 50장(남은 장 수), target_unfit 카드는 그 대상에서만 빼고, 409 글은 코드로 가른다", () => {
  assert.equal(P.HANDOFF_MAX, 50);
  const src = Array.from({ length: 51 }, (_, i) => ({ project: "p", item: "c" + i, turn: 1, mark: 1 }));
  const lim = P.handoffLimit(src);
  assert.equal(lim.src.length, 50);
  assert.equal(lim.rest, 1);
  assert.equal(lim.src[0].item, "c0", "상세의 그 카드(맨 앞)는 늘 든다");
  assert.deepEqual(J(P.handoffLimit(src.slice(0, 3))), J({ src: src.slice(0, 3), rest: 0 }));
  const to = cand({}), other = cand({ session: "s-c", cc: "cc-c" });
  const cur = { cards: [{ project: "p", item: "c0", result: "ok" }, { project: "p", item: "c1", result: "target_unfit", why: "not_recipient" },
    { project: "p", item: "c2", result: "target_unfit", why: "brand_new" }] };
  const u = P.handoffUnfit(cur, to, null);
  assert.deepEqual(J(u), { to: "s-b\ncc-b", label: "맥/cc-b", cards: { "p\nc1": "그 세션의 계정은 이 카드의 알림을 받지 않는다", "p\nc2": "brand_new" }, gone: false });
  const on = { "p\nc0": true, "p\nc1": true, "p\nc2": true };
  assert.deepEqual(J(P.handoffCards(src.slice(0, 3), on, {}, P.unfitFor(u, P.candKey(to))).map((c) => c.item)), ["c0"]);
  assert.deepEqual(J(P.handoffCards(src.slice(0, 3), on, {}, P.unfitFor(u, P.candKey(other))).map((c) => c.item)), ["c0", "c1", "c2"], "다른 대상이면 다시 든다");
  assert.equal(P.unfitText(u, "제목", u.cards["p\nc1"]), "못 넘김: 제목 · 대상 맥/cc-b - 그 세션의 계정은 이 카드의 알림을 받지 않는다 (그 대화를 고르면 이 카드는 빼고 보낸다)");
  // 같은 대상의 거절은 쌓고, 다른 대상이면 새로 적는다, 대상이 끝났으면 gone
  const more = P.handoffUnfit({ cards: [{ project: "p", item: "c3", result: "target_unfit", why: "out_of_scope" }] }, to, u);
  assert.deepEqual(Object.keys(more.cards).sort(), ["p\nc1", "p\nc2", "p\nc3"]);
  assert.deepEqual(Object.keys(P.handoffUnfit({ cards: [] }, other, u).cards), []);
  assert.equal(P.handoffUnfit({ cards: [{ project: "p", item: "c0", result: "target_gone", why: "target_gone" }] }, to, null).gone, true);
  assert.match(P.handoffConflictText("target_changed"), /^받을 대화가 그사이 \/clear 됐다/);
  assert.match(P.handoffConflictText("target_gone"), /^받을 대화가 그사이 끝났다/);
  assert.match(P.handoffConflictText("target_unfit"), /^그 대화로는 못 넘기는 카드가 있다/);
  assert.match(P.handoffConflictText("turn_changed"), /^그사이 바뀌어 넘기지 않았다/);
  for (const t of [E.handoffConflictText("target_changed"), E.handoffConflictText("target_gone"), E.handoffConflictText("target_unfit"),
    E.unfitText(u, "x", "y"), E.handoffUnfit({ cards: [{ project: "p", item: "a", result: "target_unfit", why: "out_of_scope" }] }, to, null).cards["p\na"]]) {
    assert.doesNotMatch(t.replace(/맥\/cc-[a-z]/g, ""), /[가-힣]/, t);
  }
});

test("넘기기 결과: 성공 글은 넘긴 장 · 받는 대화 · 이미 그 대화 · 회수한 쥠, 늦은 답(다른 칸 · 다시 연 칸)은 칸을 고치지 않는다", () => {
  assert.equal(P.handoffDoneText({ to: { label: "맥/cc-b" }, cards: [{ result: "handed", released: "j1" }, { result: "unchanged", released: null },
    { result: "released", released: "j2" }] }), "2장을 넘겼다: 맥/cc-b · 이미 그 대화 1장 · 선점 2장 회수");
  assert.equal(P.handoffDoneText({ to: { label: "맥/cc-b" }, cards: [{ result: "handed", released: null }] }), "1장을 넘겼다: 맥/cc-b");
  assert.equal(E.handoffDoneText({ to: { label: "m/c" }, cards: [{ result: "handed" }] }), "Handed off 1 cards: m/c");
  const sent = { where: "detail", key: "p\ni", seq: 4 };
  assert.equal(P.handoffFresh(sent, { where: "detail", key: "p\ni", seq: 4 }), true);
  assert.equal(P.handoffFresh(sent, { where: "detail", key: "p\ni", seq: 5 }), false);
  assert.equal(P.handoffFresh(sent, { where: "detail", key: "p\nj", seq: 4 }), false);
  assert.equal(P.handoffFresh(sent, { where: "queue", key: "p\ni", seq: 4 }), false);
  assert.equal(P.handoffFresh(sent, null), false);
  assert.equal(P.pendingLabel({ path: "ui/handoff", body: { to: { session: "s" }, cards: [{}, {}] } }), "넘기기 · 카드 2장");
});

test("plainText 는 C0 · DEL · C1 · 글 방향 제어 문자를 걷고 공백을 접는다(그리기는 텍스트 노드 - 이 함수는 읽히게 할 뿐)", () => {
  assert.equal(P.plainText("a\u0000b\tc\nd\u001fe\u007ff\u0085g\u009fh"), "a b c d e f g h");
  assert.equal(P.plainText("x‮y⁦z‏w"), "x y z w");
  assert.equal(P.plainText("  <b>굵게</b>  &amp; "), "<b>굵게</b> &amp;"); // 꺾쇠 · 개체는 글 그대로(텍스트 노드가 막는다)
  assert.equal(P.plainText(null), "");
  assert.equal(P.plainText(undefined), "");
  assert.equal(P.plainText("\u0001\u0002"), "");
});

test("convLines 는 대화 표지 줄이다: 질문 대기 · 미연결 N건 · 최근 소유자 지시 · 사람 손, 없으면 빈 목록", () => {
  const now = "2026-01-01T00:10:00Z", at = "2026-01-01T00:00:00Z";
  assert.deepEqual(J(P.convLines(null, now)), []);
  assert.deepEqual(J(P.convLines({ ask_mark: null, unlinked: null, heads: [], human: null }, now)), []);
  const l = J(P.convLines({
    ask_mark: { shape: "yesno", head: "배포할까?\n", at },
    unlinked: { count: 3, more: true, head: "A로\u0007 해", at },
    heads: [{ head: "다음은 B", at }, { head: "\u0000", at }],
    human: { verdict: "yes", via: "wrapper", at }
  }, now));
  assert.equal(l.length, 4); // 빈 지시는 줄을 안 낸다
  assert.match(l[0].t, /^질문 대기\(예\/아니오\) · .+: 「배포할까\?」$/);
  assert.equal(l[0].cls, "sub");
  assert.match(l[1].t, /^연결할 카드 미확인 3건 넘게 · .+ · 마지막 「A로 해」$/);
  assert.equal(l[1].cls, "bad-text");
  assert.match(l[2].t, /^최근 소유자 지시 · .+: 「다음은 B」$/);
  assert.equal(l[3].t, "사람 손 판정: 예 · via wrapper");
  const p = J(P.convLines({ ask_mark: { shape: "prose", head: "", at }, unlinked: { count: 1, more: false, head: "", at }, human: { verdict: "odd", via: "env" } }, now));
  assert.match(p[0].t, /^질문 대기\(산문\) · [^:]+$/); // 머리 없는 질문은 「」 없이
  assert.match(p[1].t, /^연결할 카드 미확인 1건 · [^「]+$/);
  assert.equal(p[2].t, "사람 손 판정: odd · via env");
});

test("전달 미확인 칩: 카드의 delivery_unconfirmed 가 있으면 칸반 칩, 받을 세션 없음 칩이 서면 그것만", () => {
  assert.equal(P.deliveryChip({}), null);
  assert.deepEqual(J(P.deliveryChip({ delivery_unconfirmed: { id: "d1", emit_count: 4 } })), { t: "전달 미확인 · 4회", cls: "bad" });
  const C = (c) => J(P.cardChips({ id: "a", column: "owner", ...c }, null)).map((x) => x.t);
  assert.deepEqual(C({ delivery_unconfirmed: { emit_count: 2 } }), ["전달 미확인 · 2회"]);
  assert.deepEqual(C({ blocked: true, delivery_unconfirmed: { emit_count: 2 }, close_declared: [{}, {}] }).slice(0, 2)[1], "전달 미확인 · 2회");
});

test("채팅 답 줄 · 단추 자리: 후보는 [이대로 확정], 엇갈림은 [정정], 후보 · 엇갈림이 없으면 단추 0", () => {
  const now = "2026-01-01T00:10:00Z", at = "2026-01-01T00:00:00Z";
  const todo = { rev: 1, column: "owner", human_state: "todo", acted: false, turn: 7 };
  const card = { state: "open", decision: { options: [{ name: "A안", choice: "A" }, { name: "B안", choice: "B" }] } };
  const cand = { token: "c0123abcd", choice: "B", quote: "B로\n해", at };
  const d = (view, answers, extra) => ({ card, view, stale: false, answers, at: now, ...extra });
  assert.deepEqual(J(P.answerLines(d(todo, null))), []);
  assert.deepEqual(J(P.answerLines(d(todo, { candidate: null, conflict: null }))), []);
  const s0 = P.slotsOf(d(todo, null));
  assert.equal(s0.candidate, false);
  assert.equal(s0.correct, false);
  // 후보
  const l = J(P.answerLines(d(todo, { candidate: cand })));
  assert.equal(l.length, 1);
  assert.equal(l[0].slot, "candidate");
  assert.match(l[0].t, /^채팅 후보: 「B」 · 원문 「B로 해」 · /);
  assert.equal(P.slotsOf(d(todo, { candidate: cand })).candidate, true);
  assert.deepEqual(J(P.candidateBody(d(todo, { candidate: cand }))), { choice: "B", candidate: "c0123abcd" }); // 토큰을 그대로 싣는다
  assert.equal(P.candidateBody(d(todo, {})), null);
  assert.equal(P.slotsOf(d(todo, { candidate: { ...cand, choice: "Z" } })).candidate, false); // 고를 수 없는 값
  assert.equal(P.slotsOf(d(todo, { candidate: { ...cand, token: "" } })).candidate, false);
  assert.equal(P.slotsOf(d({ ...todo, acted: true }, { candidate: cand })).candidate, false); // 이미 고른 차례
  assert.equal(P.slotsOf(d(todo, { candidate: cand }, { stale: true })).candidate, false); // 다시 읽는 중
  assert.equal(P.slotsOf({ ...d(todo, { candidate: cand }), card: { ...card, state: "done" } }).candidate, false); // 닫힌 카드
  // 엇갈림
  const chosen = { ...todo, human_state: "", acted: true, chosen: "A" };
  const x = { kept: "A", kept_via: "board", late: "B", late_via: "chat", quote: "아니 B", at };
  const lx = J(P.answerLines(d(chosen, { conflict: x })));
  assert.equal(lx[0].slot, "correct");
  assert.equal(lx[0].t, "답 엇갈림: 확정 「A」(보드에서 고름) · 늦은 답 「B」(채팅으로 고름) · 원문 「아니 B」");
  assert.equal(P.slotsOf(d(chosen, { conflict: x })).correct, true);
  // 폐기한 카드: [정정]은 그대로 달리고(서버가 기록한다), 줄 꼬리가 대화에 전하지 않는다고 적는다 - 열린 · done 카드에는 꼬리가 없다.
  const dropped = { ...card, state: "dropped" };
  const lxd = J(P.answerLines({ ...d(chosen, { conflict: x }), card: dropped }));
  assert.equal(lxd[0].t, "답 엇갈림: 확정 「A」(보드에서 고름) · 늦은 답 「B」(채팅으로 고름) · 원문 「아니 B」 · 폐기한 카드라 정정해도 대화에 전하지 않는다");
  assert.equal(P.slotsOf({ ...d(chosen, { conflict: x }), card: dropped }).correct, true);
  assert.ok(!J(P.answerLines({ ...d(chosen, { conflict: x }), card: { ...card, state: "done" } }))[0].t.includes("폐기한 카드"));
  assert.equal(J(E.answerLines({ ...d(chosen, { conflict: x }), card: dropped }))[0].t.endsWith(
    " · the card is dropped - a correction is recorded but not delivered to the conversation"), true);
  assert.equal(P.slotsOf(d(chosen, { conflict: { ...x, late: "A" } })).correct, false); // 확정과 같은 값
  assert.equal(P.slotsOf(d(chosen, { conflict: { ...x, late: "Q" } })).correct, false); // 고를 수 없는 값
  assert.equal(P.slotsOf(d({ ...chosen, chosen: "" }, { conflict: x })).correct, false); // 고르지 않은 차례
  // 전달 미확인
  const ld = J(P.answerLines(d(todo, null, { card: { ...card, delivery_unconfirmed: { emit_count: 3, last_emit_at: at } } })));
  assert.equal(ld.length, 1);
  assert.equal(ld[0].slot, "");
  assert.match(ld[0].t, /^전달 미확인: 보드 답을 받을 대화에 3번 출력했지만 받았다는 기록이 없다 · 마지막 /);
});

test("pickedOf: 보기 하나는 choice, ChoiceSep 으로 이은 묶음은 choices, 고를 수 없으면 null - 이름에 가름이 든 보기는 통째 먼저", () => {
  const picks = ["A", "B", "C", "D, E"];
  assert.deepEqual(J(P.pickedOf("B", picks)), { choice: "B" });
  assert.deepEqual(J(P.pickedOf("A, C", picks)), { choices: ["A", "C"] });
  assert.deepEqual(J(P.pickedOf("D, E", picks)), { choice: "D, E" });
  assert.equal(P.pickedOf("A, Z", picks), null); // 묶음 안 하나라도 보기가 아니면
  assert.equal(P.pickedOf("A, A", picks), null); // 겹친 보기
  assert.equal(P.pickedOf("Z", picks), null);
  assert.equal(P.pickedOf("", picks), null);
  assert.equal(P.pickedOf(null, picks), null);
  assert.equal(P.pickedOf("A,C", picks), null); // 가름 꼴이 아니면 한 이름 - 보기가 아니다
  assert.equal(P.pickedText({ choices: ["A", "C"] }), "A, C");
  assert.equal(P.pickedText({ choice: "B" }), "B");
  assert.equal(P.pickedText(null), "");
});

test("여럿 고름 후보는 choices 로 단추를 달고, [정정]은 닫힌 카드(채팅 확정으로 닫힘)에도 단다 - 열림 판정은 서버 몫", () => {
  const card = { state: "open", choices: ["A", "B", "C"] };
  const todo = { rev: 1, column: "owner", human_state: "todo", acted: false, turn: 7 };
  const cand = { token: "c0123abcd", choice: "A, C", quote: "A랑 C", at: "2026-01-01T00:00:00Z" };
  const d = (c, view, answers, extra) => ({ card: c, view, stale: false, answers, ...extra });
  assert.equal(P.slotsOf(d(card, todo, { candidate: cand })).candidate, true);
  assert.deepEqual(J(P.candidateBody(d(card, todo, { candidate: cand }))), { choices: ["A", "C"], candidate: "c0123abcd" });
  assert.equal(P.slotsOf(d(card, todo, { candidate: { ...cand, choice: "A, Q" } })).candidate, false);
  assert.equal(P.candidateBody(d(card, todo, { candidate: { ...cand, choice: "A, Q" } })), null);
  const chosen = { rev: 2, column: "done", human_state: "", acted: true, chosen: "A", turn: 7 };
  const x = { kept: "A", kept_via: "chat", late: "B, C", late_via: "chat", quote: "아니 B랑 C", at: "2026-01-01T00:00:00Z" };
  for (const state of ["done", "dropped", "open"]) {
    assert.equal(P.slotsOf(d({ ...card, state }, chosen, { conflict: x })).correct, true, state);
  }
  assert.deepEqual(J(P.correctBody(d({ ...card, state: "done" }, chosen, { conflict: x }))), { choices: ["B", "C"] });
  assert.equal(P.slotsOf(d({ ...card, state: "done" }, chosen, { conflict: x }, { stale: true })).correct, false); // 다시 읽는 중
  assert.equal(P.slotsOf(d({ ...card, state: "done" }, null, { conflict: x })).correct, false); // 표지 없음
  assert.equal(P.slotsOf(d({ ...card, state: "done" }, chosen, { conflict: x })).candidate, false); // 후보는 열린 차례만
});

test("사람 손 「모름」은 한국어 글이고, plainText 는 아랍 글자 표지 · 폭 없는 문자 · BOM 도 걷는다", () => {
  assert.equal(J(P.convLines({ human: { verdict: "unknown", via: "unobserved" } }, "2026-01-01T00:00:00Z"))[0].t, "사람 손 판정: 모름 · via unobserved");
  assert.equal(P.plainText("a\u061cb\u200bc\u200cd\u200de\ufefff"), "a b c d e f");
});

test("후보가 낡았으면(candidate_stale) 표지가 같아도 다시 읽고, 정정 응답은 정정 글", () => {
  const seen = { rev: 3, column: "owner", turn: 1 };
  assert.equal(P.nextView(seen, { rev: 3, column: "owner" }, "candidate_stale"), "reload");
  assert.deepEqual(J(P.chooseSay({ outcome: "corrected", view: { chosen: "B" } }, "B", "ok")), { text: "「B」 로 정정했다 - 새 차례로 다시 확정됐다.", bad: false });
});

test("recWhy: 추천 보기 카드 안의 추천 까닭은 서버가 지은 첫 줄 「→ 이름」을 뺀다(이름 · 추천 칩이 이미 말한다), 다른 꼴은 그대로", () => {
  assert.equal(P.recWhy("→ 2,500원\n되돌리기 쉬운 쪽이다.", "2,500원"), "되돌리기 쉬운 쪽이다.");
  assert.equal(P.recWhy("→ 2,500원", "2,500원"), "");
  assert.equal(P.recWhy("→ 3,900원\n까닭", "2,500원"), "→ 3,900원\n까닭"); // 다른 이름이면 건드리지 않는다
  assert.equal(P.recWhy("그냥 까닭", "2,500원"), "그냥 까닭");
  assert.equal(P.recWhy(null, "a"), "");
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

