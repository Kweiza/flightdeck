[English](reference.md) | **한국어**

# 도구 레퍼런스

MCP 도구, 터미널 `fd`, 스킬의 전체 목록과 쓰는 규율.

[← README](../README.ko.md)

---

## 세션 안에서 — MCP 도구 10개

외워야 할 것은 넷이다: **집고(`pick`) · 남기고(`note`) · 끝내고(`finish`) · 줄 선다(`land`).**

| 도구 | 파라미터 | 언제 부르나 |
|---|---|---|
| `board` | `detail` | 지금 어느 작업이 잡혀 있나. 선점을 든 카드만 낸다 |
| `pick` | — | 추천 1건 + 왜 + **탈락 사유 전부**. 선점하지 않는다 |
| `pick` | `item_id` / `item_ids` | 선점 + 항목 본문 + 연결된 판단 + 브랜치·워크트리 명령 |
| `pick` | `leave` | 내 선점을 놓는다. 항목은 `open` 으로 돌아가고 **id·이력이 산다** |
| `note` | `kind` `body` `item_id` `supersedes` | 판단을 남긴다. 종류 8: `handoff` `decision` `blocked` `ask` `rejected` `not-done` `verified` `draft` |
| `add` | `id` `title` `body` `paths` `after` `labels` | 큐 항목. **id 가 그대로 브랜치 이름**이 된다 |
| `finish` | `item_id` `outcome` `body` `followups` | 판단+후속+종료+반납을 한 호출·한 트랜잭션으로 |
| `alloc` | `counter_name` | 원자 발번(개정 차수 같은 논리 카운터) |
| `land` | `resources` `result` `detail` `leave` | 랜딩 줄에 선다 / 내 차례를 본다 / 보고하고 반납한다 |
| `label` | `item_id` `add` `rm` | 표시 전용 꼬리표. `tickler` 만 굶김 축에서 빠진다 |
| `amend` | `item_id` `title` `body` `paths` `reason` | 항목의 **제목·본문·경로**를 제자리에서 고친다 — 고치는 축은 그 셋뿐이다. 준 것만 바뀌고 옛 값은 개정 이력에 남는다 |
| `show` | `item_id` | 항목 하나를 읽는다 — 지금 본문 + 개정 이력 + 걸린 판단 전문. **닫힌 항목도 된다**: 선점이 아니라 읽기다. 그것이 이 동사의 전부다 — `judgment_link` 를 역방향으로 읽던 것이 `pick` 하나였고 그쪽은 `state='open'` 만 줘서, 닫힌 항목에 걸린 판단 1,985건이 도달 불가였다(그중 `ask` 5건). 출력은 6,000토큰 상한이고 넘치면 오래된 판단부터 제목만 내며 **그 사실을 말한다** |

세 가지 규율이 이 표에 숨어 있다.

1. **후속은 `add` 가 아니라 `finish` 의 `followups` 에 싣는다.** 미리 `add` 하면 판단과의
   연결을 영영 못 산다 — 같은 호출에 넣어야 판단에 이어진다.
2. **선점을 놓을 때는 `pick(leave:)` 다.** `finish(dropped)` 로 때우면 id 가 바뀌어 이력이 끊긴다.
3. **판단은 덮어쓰지 않는다.** 정정은 `note(supersedes: <판단 id>)` 로 새 행을 얹는다.

## 터미널에서 — `fd`

```bash
fd status                 # 서버 상태 배너 + 보드
fd next                   # 추천만
fd pick <item-id> [<item-id>…]  # 선점(여럿이면 첫째가 선두)
fd note --kind decision --body "왜 그렇게 했나"
fd finish <item-id> --outcome done --body "① 왜 ② 기각 ③ 안 한 것 ④ 확인만 한 것"
fd land                   # 랜딩 줄에 선다(--ok|--fail <사유>|--leave <사유> 로 보고·이탈)
fd lane wait              # 내 차례를 턴 안에서 기다린다
fd lane release --row <id> --reason "왜 끊었나"   # 물린 줄 행을 사람이 회수한다
fd claim release --item <id> --reason "왜 끊었나" # 무신호 세션의 선점을 사람이 회수한다
fd inbox                  # 내 계정의 보드 알림, 세션 안에서는 그 대화의 몫만(fd inbox ack <번호> 로 손 확인)
fd doctor                 # 이 머신의 플랫폼 축과 서버 상태를 실제로 잰다
```

## 물은 차례 관문 - 거절 코드 · 수신함 가르기

카드에 열린 물은 차례(`status:human` · 사람이 답한 `status:human-done`)가 있고 물은 대화가 살아 있으면(마지막 관측 + 15분, 기기 관측은
120초를 더 쳐 준다) 그 카드의 처리는 물은 대화만 한다. 관문이 걸리는 쓰기는 새 선점(`pick` - 재개는 아니다) · `finish`(done ·
dropped) · 물은 차례를 건드리는 `label`(사람 상태를 바꾸거나 차례를 끝내거나 다시 묻기) · 세션을 실은 손 확인이다. 지나가는 것은 물은
대화(같은 cc 의 `--resume` · 하위 작업자 포함), 그 카드 선점의 주인이 하는 `finish`(같은 카드의 지금 대화 - 계정으로 연 카드면 그 계정 ·
기기의 토큰으로 - 또는 한 계정의 한 기기 안에서 원장 cc 가 같은 형제 카드), 세션 없는 쓰기(사람 셸 · 보드 동작), 물은 세션이 없거나
유예가 지난 차례다.

| 코드 | HTTP | 언제 | 처방 |
|---|---|---|---|
| `asker_only` | 409 | 살아 있는 다른 대화가 물은 차례 카드를 처리하려 했다. 아무것도 안 쓴다(`pick` 만 실패 계측 `item.claim.fail` 하나). 「아직 준비 안 됨」이라 멱등 기록에 안 남는다 | 건너뛴다. 쥔 선점은 `fd pick --leave`, 쥔 랜딩 레인은 `fd land --leave`(이 거절은 자원을 풀지 않는다). 유예 뒤 같은 요청이 선다. 사람은 보드에서 카드를 옮겨 차례를 끝낼 수 있다 |
| `turn_changed` | 409 | `finish` 의 `expect_turn` 이 지금 열린 물은 차례와 다르거나 차례가 끝났거나 카드가 이미 닫혔다. `expect_mark` 없이 `expect_turn` 만 실었는데 그 차례가 넘겨졌어도 같은 코드다(세대를 모르는 옛 묶음 - 닫지 않는다). 관문보다 먼저 잰다. 확정 거절 · 쓰기 0 · `current` 없음. 같은 코드가 보드 사람 동작(`/act`)에서도 나지만 그쪽은 `current` 를 싣는 다른 라우트의 거절이다(board/README 「사람 동작」) | 그 보고를 물은 세션에 넘긴다(인계) |
| `bad_expect_turn` | 400 | `expect_turn` 이 음수다 | 칸을 빼거나 처음 진입 id(양수)를 싣는다 |
| `bad_session_cc` | 400 | `session_cc` 에 앞뒤 공백이 있거나 `session_id` 없이 실렸다 | 요청을 만들 때 본 그 세션 행의 cc 원값을 `session_id` 와 함께 싣거나 칸을 뺀다 |
| `bad_query` | 400 | 수신함의 `for_cc` 가 두 번 · 빈 값 · 앞뒤 공백이다. 또는 `queue` 가 `hide` 하나가 아니거나 `for_cc` 없이 실렸다 | 원값 하나를 싣는다. 가르지 않으려면 둘 다 뺀다 |
| `not_found` | 404 | `for_cc` 의 대화가 이 기계(토큰의 기계)의 원장에 없다 | 부른 대화의 cc 를 확인한다 |

- `asker_only` 본문: `message`(누구 몫 · 언제까지 산다고 보는지) · `guidance` · `current{op, turn, asker{session, machine, cc}(앞 8자),
  last_seen, alive_until}`. MCP 도 같은 message · guidance 를 낸다. 묶음 선점은 선두가 거절되면 전체 409(구성원도 안 집힌다), 뒤
  구성원이면 200 부분 성공(그 구성원 `reason_code: asker-only`)이고 같은 키는 재기동 뒤에도 첫 응답을 재생한다. 추천(`pick` 인자 없음)은
  같은 판정의 미리 보기로 탈락 사유 `asker-only` 를 낸다.
- `POST /api/v1/items/{id}/finish` 본문 `expect_turn`(선택, 0 이상): 그 카드의 지금 열린 물은 차례(처음 진입 id)가 이것일 때만 닫는다.
  작업자 닫기 훅의 다시 태우기가 싣는다(`fd finish --expect-turn N` - 관문 표지가 없는 서버면 보내지 않는다, 쓰기 0). 다시 태우기는 이
  `finish` 하나만 보낸다(선점 · 꼬리표 떼기를 먼저 보내면 끝난 차례를 되살린다). 차례 번호가 없는 `asker_only` 묶음은 보내지 않고 인계한다.
- `POST /api/v1/notifications/{id}/ack` 본문 `session_id`(선택): 실으면 그 세션의 확인이고, 지금 열린 차례에 묶인 미확인 답이면 관문을 탄다.
- 대화 증명 `session_cc`(선택 - `pick`(`POST /items/{id}/claim`) · `finish` · 선점 놓기(`POST /claims/leave`) · 꼬리표 · 손 확인 본문,
  추천 `GET /items/next` 의 질의 인자): 그 요청을 만들 때 본 `session_id` 세션 행의 cc 다. 세션 행은 /clear 를 지나도 같은 id 라, 관문과
  선점 주인 판정은 이 값을 쓴 대화로 잰다 - 지금 cc 와 다르면 /clear 전 대화의 늦은 요청이라 물은 대화일 때만 지나고 선점 행 예외(같은
  카드의 재개 · 마무리 · 놓기, 같은 대화의 형제 카드의 마무리 · 놓기)도 못 탄다. 형제 갈래는 이 값을 실은 요청에만 있다 - 계정 · 기기
  토큰 하나 안에서 두 카드의 원장 cc 가 같을 때다(README 「선점은 대화의 것이다」). 형제가 쥔 선점의 `pick` 은 409 `claim_held`(「같은
  대화의 다른 카드」 - 거기서 이어 하거나 이 카드에서 `finish` · `fd pick <id> --leave "사유"`)이고, 추천의 탈락 사유는 `claimed-by-sibling`
  이다. 안 실으면(옛 클라이언트) 그 행의 지금 cc 로
  읽되, 사람이 보드에서 같은 세션 행 안(/clear 전 대화 → 지금 대화)으로 넘긴 열린 차례는 409 `handed_off`(`current.unproven: true`, 안내 「fd 를 올려라」)다. `fd` 와
  MCP 는 쓰기마다 세션 행을 서버에서 방금 읽어 싣는다.
- `GET /api/v1/inbox?project=P&view=notifications&for_cc=<cc>[&queue=hide]`: 부른 대화(토큰의 기계, cc)의 몫만 낸다. 빼면 가르지 않는다. 응답에 선택
  칸 `scope{for_cc(앞 8자), split, hidden, no_receiver, truncated, unacked, hidden_notifications, queued, queued_notifications}`, 돌아온 카드에 `share`(`mine` 물은 대화 · `open` 열린 물은 차례 아님 ·
  `no_receiver` 받을 세션 없음 - pick 하면 맡는다). 몫은 (프로젝트, 카드)마다 「그 대화가 지금 pick 하면」의 관문 판정이고 돌아온 카드 ·
  그 카드의 지금 열린 차례에 묶인 알림 · 그 카드의 사람 노트에 같이 걸린다. 차례 묶음이 없는 옛 알림(`turn` 없음)도 그 카드에 열린 물은
  차례가 있으면 카드의 몫을 따른다(울림이 가는 대화와 같다). 살아 있는 다른 대화의 몫은 숨기고 `hidden` 으로 센다. 차례 밖(`turn` 0) ·
  끝난 차례의 알림은 다 보인다. `queue=hide`(값은 `hide` 하나, `for_cc` 와 함께만)를 실으면 `no_receiver` 몫(대기열)도 숨기고
  `queued`(카드 수) · `queued_notifications`(그 몫의 미확인 알림 수)로 센다 - 안 실으면 그 카드는 묶음으로 보인다. 몫을 먼저 가르고 표시 상한(알림 20 · 돌아온 카드 50 · 사람 노트 30)을 건다. 목록마다 읽기 상한 256 에 닿으면
  `truncated`. 알림 칸의 미확인 수(`notifications.unacked`)는 계정 전체 그대로이고, `scope.unacked` · `scope.hidden_notifications` 는 읽은
  범위의 미확인 알림 가운데 보이는 몫 · 숨긴 몫의 수다(표시 상한 밖의 보이는 몫 = `scope.unacked` - 실린 줄 수). 조회는 원장을 쓰지 않는다.
  `fd inbox` 는 하네스 세션 변수의 cc 를 그대로 for_cc 로 싣고(그 대화의 세션 행이 없으면 404), `FD_SESSION` 만 있으면 그 세션 행의 지금
  cc 를 싣는다 - `FD_SESSION` 을 못 찾거나 하네스 cc 와 다른 대화이거나 그 세션에 대화가 없으면 읽지 않고 1 로 끝난다(대화가 없으면
  그 줄에 「사람 셸이면 FD_SESSION 을 비우고 부르면 계정 전체를 가르지 않고 읽는다」를 붙인다). 실을 때는
  `queue=hide` 도 싣고 대기열을 「대기열(받을 세션 없음) n장 · 미확인 m건 - 이 대화 몫이 아니다. 맡으려면 fd board 에서 보고 pick」 한
  줄로 센다. 단서가 없으면 안 싣고 「계정 전체 열람(가르지 않음)」 머리 줄을 단다(`--json` 이면 표준 오류).
- `GET /healthz` 의 `asker_gate: true`: 관문을 켠 서버의 표지. 새 CLI 는 이것이 없는 서버에 차례 조건을 안 보내고 자동 재전송도 안 한다.

### 받을 세션 읽기

카드의 열린 물은 차례를 다른 대화로 넘기는 쓰기(`POST /api/v1/handoffs`)의 기대값과 후보를 읽는 칸이다. 모두 조회만 한다.

- 받을 세션 칸 `receiver{state, session, machine, cc, label, turn, mark, handed, last_seen, alive_until, cleared, waiting{count, since}}`:
  열린 물은 차례 카드에만 있다. `state` 는 `none`(그 차례를 연 쓰기에 조정 세션이 없었다) · `quiet`(물은 대화가 조용하다) · `alive` ·
  `legacy`(물은 세션 기록 앞의 차례)다. `none` · `quiet` 이 대기열(받을 세션 없음)이고 남의 `pick` 이 그 답을 맡는다. `turn` 은 그 차례의
  처음 진입 id, `mark` 는 물은 세션의 세대(넘기기 · `finish` 의 `expect_mark` 가 이 값)다 - `view.turn`(사람 동작의 기대값)과 다른 칸이다.
  `cleared` 는 물은 세션 행이 `/clear` 로 연 새 대화의 cc(힌트), `waiting` 은 대기열 차례에 묶인 열린 답(확인 · 처리됨 아님)의 수와
  가장 이른 시각이다. 실리는 곳: `GET /api/v1/items/{id}` 의 `receiver`, `GET /api/v1/dashboard.json` 의 `open_receivers.<id>`,
  서버 보드의 `/ui/item.json` · `/ui/board.json` 카드의 `receiver`. 표지(`view` · `mark` · `open_marks`) 안이 아니라 그 옆 칸이다 - 표지는
  사람 동작 · 옮기기의 기대값이라 읽을 때마다 바뀌는 표시 칸을 섞지 않는다. 못 읽으면 칸이 없고 `failures` 에 `receiver` 한 줄이다.
- 답 대기 집계 `receiver_waits{cards, count, oldest, clipped}`: `GET /api/v1/dashboard.json`(열린 큐를 물을 때)과 `/ui/board.json` 이 같은
  칸으로 싣는다. 원장 전달 대기(받을 세션은 있는데 초인종이 안 닿는다)와 따로 센다. 카드 id 순 앞 500장만 세고 넘으면 `clipped` 다.
  `fd board` 는 0 장이 아니면 「답 대기열 n장(받을 세션 없음) · 가장 오래 t」 한 줄을, 0 장인데 `clipped` 면 「앞 500장에 없음 · 뒤 카드는
  안 셌다」를 낸다(실제 0 장은 침묵).
- `GET /api/v1/receivers?project=P&item=<id>`(서버 보드는 `/ui/receivers.json` - 같은 처리): `{project, item, at, receiver, hold{holder,
  since, label, machine, cc}, candidates[], same_asker[], truncated}`. `hold` 의 `machine` · `cc` 는 점유 세션 행의 지금 대화다 - 넘기면
  그 쥠을 푸는가는 표지가 아니라 이 대화 전체로 가른다(표지는 cc 앞 8자라 다른 두 대화가 같을 수 있다). 넘기기 409 의 `current.cards[]` 도
  쥔 카드면 `holder` · `holder_label` · `holder_machine` · `holder_cc` · `since` 를 싣는다. 후보는 물은 세션 제한을 푼 범위(카드 프로젝트 · 그 루트 · 카드 세션의 대화)의
  열린 대화 가운데 넘기기 쓰기와 같은 받을 대상 판정을 지난 것이고, 지금 물은 대화 자신은 빠진다. 받는 계정은 후보마다 그 대화로 넘긴
  뒤의 것이다(다른 대화가 쥔 카드는 넘기면 쥠이 풀린다) - 목록은 올바른 `release` 를 실은 넘기기가 받는 대상과 같다. 후보마다 `session,
  machine, machine_name, cc, label, rung, reachable, last_seen, alive_until, claims[], claims_out_of_scope, project, launch_rel,
  cleared_of_current, recommended`. `reachable` 은 그 대화로 넘기면 원장 초인종이 닿는가(넘긴 뒤 계획기가 그 차례를 울리는 판정 - 받는
  계정 기기의 세션 관측)이고, `rung` 은 순서 칸이다: 제한 없는 사다리 ①~⑤ 에 섰으면 그 칸, 닿지만 어느 칸에도 안 서면(띄운 자리를 모르는 ·
  루트의 하위 디렉토리에서 띄운 대화) 6, 닿지 않으면 0. 닿는 후보가 칸 순으로 먼저, 닿지 않는 후보가 마지막 관측 늦은 순으로 뒤에 선다.
  `recommended` 는 닿는 첫째(/clear 관계 후보가 닿으면 그것)이고, 물은 대화가 살아 있거나 닿는 후보가 없으면 없다 - 후보 상한에 잘리지
  않는다. `claims` 는 그 대화가 쥔 카드 가운데 이 카드 프로젝트에서 읽을 수 있는 좌표이고 범위 밖은 `claims_out_of_scope` 수만이다. `same_asker` 는 같은 물은 대화가 받을 세션인 다른 카드(넘기기 기대값 `turn` · `mark` ·
  쥠)다. 상한: 후보 32 · 같은 물은 대화 카드 50. 질의가 깨졌거나 되풀이 · 빈 값이면 400 `bad_query` · `missing_project` ·
  `missing_item`, 없는 카드는 404 다.
- 추천(`pick` 인자 없음): 선두가 대기열 카드이고 답이 묶였으면 `queued_answer{count, since}` 표지(「답 옴 · 받을 세션 없음 t」)를 싣는다 -
  순위에는 안 든다. 이 세션이 받을 대화가 될 수 없는 대기열 카드(조정 대화 없는 작업자 등)는 탈락 사유 `asker-unfit` 이다. 계정 없는
  대화가 받는 계정 밖이라 어긋나면 넘기기 기록 없이 집는다(넘기기 앞 판과 같다).
- 넘기기 응답의 카드 결과 `released`: 받을 대화가 이미 그 대화인데 남의 쥠만 풀었다(세대 그대로). 409 `asker_unfit` 의 `current.why` 는
  받을 대상 사유이고, 받을 대화를 정하지 못했으면 `no_coordinator` 다.
- 알림 전달 상태 `delivery.reassigned`: 넘기기가 다른 대화로 옮겨 끝낸 시도가 있다(「넘겨짐」).
- 수신함 돌아온 카드 `handed`: 가른 수신함에서 그 카드의 차례가 넘기기로 정해졌으면 그 갈래(`board` · `pick`)다. 넘겨받은 대화에는 앞
  맥락이 없다 - 카드 본문 · 판단부터 읽는다.

## 스킬 4개 — 순서를 외우지 않으려고 있다

| 스킬 | 언제 | 무엇을 하나 |
|---|---|---|
| `/fd-setup` | 머신을 처음 켤 때 | 상태를 재고 서버/클라이언트를 정한 뒤 **필요한 것만** 설치·기동 |
| `/fd-pickup` | 세션을 시작할 때 | 보드 확인 → 추천 → 선점 → **연결된 판단 읽기** 순서로 |
| `/fd-handoff` | 작업이 끝났을 때 | 판단 저장 + 후속 등록 + 항목 종료 + 자원 반납을 한 호출로 |
| `/fd-update` | 보드가 낡았을 때 | 서버·플러그인·DB 를 최신으로 |

---

## 플러그인이 붙이는 것

켜면 다음이 자동으로 붙는다.

| 무엇 | 언제 |
|---|---|
| `SessionStart`(startup\|resume\|clear\|compact\|fork) 훅 | 세션을 등록하고 보드 요약·내 선점·미확인·**서버 상태 배너**를 주입한다 |
| `UserPromptSubmit` 훅 | `prompt` 신호 + 미확인 알림 |
| `PostToolUse`(Edit\|Write\|NotebookEdit) 훅 | `tool` 신호 + **미커밋 발자국** — 경로 겹침 축의 유일한 원천 |
| `PostToolUse`(AskUserQuestion) 훅 | 질문 도구에서 사람이 고른 답을 그 질문의 결정 카드에 적는다 — 고르기는 카드를 닫는다 |
| `PreToolUse`(Agent) 훅 | 작업자 지시에 `fd:<id>`(또는 `fd:none`)가 없으면 띄우기를 **막고**, 있으면 그 카드에 `status:running` 을 단다 — 막는 훅 둘 중 하나. 같은 자리의 따로 뜬 `async` 명령이 작업자 run 시작을 보드 표시로 보고한다 |
| `PreToolUse`(AskUserQuestion) 훅 | 질문 도구로 물은 고르는 질문을 질문마다 결정 카드로 연다 — 막지 않는다 |
| `PreToolUse`(Edit\|Write\|NotebookEdit) 훅 | 고칠 파일이 이 기기에 묶인 저장소의 주 워크트리 안이고 git 이 무시하지 않는 파일이면 편집을 **막고** `pick` 한 워크트리에서 고치라고 알린다. 판정 실패는 허용, `FD_MAIN_TREE_GUARD=off` 로 끈다 |
| `SubagentStop` 훅 | 작업자 마지막 말의 `FD_FINISH` · `FD_OWNER` · `FD_BLOCKED` 줄로 그 작업자의 카드를 닫거나 꼬리표 · 막힘을 단다. 같은 자리의 따로 뜬 `async` 명령이 작업자 run 끝을 보드 표시로 보고한다 |
| `PreCompact` 훅 | 압축 직전 좌표를 초안 판단으로 남긴다 |
| `Stop` 훅 | 턴이 끝날 때 처방을 물어 `additionalContext` 로 주입한다 |
| `SessionEnd` 훅 | 그 대화가 이 프로세스를 떠난 것을 이 기기의 받는 곳에 적고(끝 사유와 무관), 끝 사유가 `/clear` 일 때만 떠나는 대화의 세션 카드를 닫는다(선점이 있으면 안 닫는다) |
| MCP 도구 10개 | `board` `pick` `note` `add` `finish` `alloc` `land` `label` `amend` `show` |
| 스킬 4개 | `fd-pickup` · `fd-handoff` · `fd-setup` · `fd-update` |

**훅은 전부 fail-open 이다.** `bin/fd` 는 셸 런처고, 첫 훅이 `server/` 를 빌드해
`~/.cache/flightdeck/bin` 에 **소스 트리별로** 캐시한다 — 자리가 채널(훅·MCP·셸)을 안 타고,
서로 다른 소스 트리는 **서로 다른 파일**을 갖는다. **Go 가 없으면 안내만 내고 세션은 그대로
진행된다.**
