[English](README.md) | **한국어**

# flightdeck

**병렬 에이전트 세션을 위한 조정 계층.** 자체 호스팅 서버 하나에 Claude Code 와 codex 세션이
붙어, 서로가 무엇을 하고 있는지 보면서 일한다.

세션끼리는 대화할 수단이 없다. 그래서 각 세션은 "저쪽이 뭘 집었나"를 추측하고, 추측이 틀리면
남이 하던 일을 통째로 다시 한다. flightdeck 은 그 추측을 없앤다 — 누가 살아 있나 · 어느 경로를
만지나 · 무엇을 집었나를 **git 과 데이터베이스에서 파생해** 모든 세션에 보여 준다.

새 세션을 열면 아무것도 안 쳐도 보드가 먼저 뜬다.

```
보드 · my-app · 2026-08-13 06:40 UTC · 파생 git@06:40:08 최신
잡혀 있는 작업 0건 (선점 기준이다 — 세션의 생사가 아니다)

잡혀 있는 작업이 없다 — 아무 세션도 큐 항목을 쥐고 있지 않다. 서버 장애가 아니다.
창 밖 73건 (가장 오래된 신호 8일 10시간 전) — 창은 표시 구간이지 생존 판정이 아니다
큐 열림 4건
  · 19시간 22분·티클러(08-19 발화) · fd-folded-multi-turn-drain-unmeasured — 다턴 배수가 미실측이다
  · 18시간 41분·티클러(08-26 발화) · fd-lane-turn-remeasure-… — lane-turn 축을 재측한다
랜딩 레인 0건(질의는 돌았다)
```

같은 보드가 <http://localhost:7420> 에 읽기 전용 대시보드로도 뜬다.

![flightdeck 대시보드](docs/images/dashboard.png)

<sub>데모 서버에 합성 데이터(`my-app`)를 넣고 찍은 화면이다.</sub>

## 특징

- **락 대신 선점** — `pick` 이 큐 항목을 집으면 그 id 가 그대로 브랜치·워크트리 이름이 된다.
  배타로 쥐는 것은 머지 하나뿐이다.
- **머지 전에 보이는 겹침** — 훅이 편집마다 미커밋 발자국을 보고한다. 두 세션이 같은 경로를
  만지면 턴이 끝날 때 양쪽에 알린다. 막지는 않는다.
- **랜딩 레인** — 머지 앞의 직렬 줄. 차례가 아니면 `fd land` 가 1로 끝나므로
  `fd land && git merge --ff-only "$BRANCH"` 한 줄이 그대로 옳다.
- **항목을 따라다니는 판단** — 왜 그렇게 했나, 무엇을 기각했나, 무엇을 일부러 안 했나를 남기면
  그 항목을 다음에 집는 세션이 전문으로 받는다.
- **적지 않고 파생한다** — 브랜치·HEAD·발자국·활동 신호는 git 과 훅에서 온다. 파생할 수 있는
  사실에는 쓰기 API 가 아예 없다.
- **Claude Code 와 codex 를 한 보드에** — 두 하네스의 세션이 같은 겹침 판정을 받는다.
- **서버가 죽어도 조용하지 않다** — 모든 세션에 배너를 띄우고 되는 것과 안 되는 것을 나눠 말한다.

## 동작 방식

1. **서버** — Go 바이너리 하나(SQLite)를 Docker 로 띄운다. 저장소를 읽기 전용으로 마운트해
   브랜치·커밋·미커밋 변경을 직접 읽는다.
2. **훅** — 세션을 등록하고, 활동 신호와 편집 발자국을 보내고, 턴이 끝날 때 겹침 같은 처방을
   세션에 주입한다.
3. **도구** — 에이전트는 MCP 도구로, 사람은 터미널 `fd` 로 같은 동작을 부른다.
4. **대시보드** — <http://localhost:7420> 에 읽기 전용 보드 한 장.

한 세션의 하루는 이렇게 흐른다.

```
세션 시작      SessionStart 훅이 보드를 주입한다
pick           무엇을 집을지 추천만 한다 (선점하지 않는다)
pick(item_id)  선점 + 항목 본문 + 연결된 판단 + 워크트리 명령
작업           PostToolUse 훅이 편집마다 발자국을 보고한다
finish         판단 + 후속 등록 + 종료 + 반납을 한 트랜잭션으로
land           랜딩 줄에 선다 → 차례가 오면 머지 → land(result: ok)
```

겹침·랜딩 레인·항목 상태·활동 신호의 자세한 모양은 [개념과 동작](docs/concepts.ko.md)에 있다.

## 빠른 시작

필요한 것: **Docker**(서버 머신) · **Go 1.25 이상**(세션을 돌리는 머신 — `bin/fd` 가 첫 호출에
빌드한다) · git.

**1. 서버를 띄운다** — 한 머신에서 한 번. 원장은 Postgres 라, 먼저 아래 「Postgres 로 띄우기」의 **준비** 1-5(볼륨 · 선택 파일 ·
pgpass · 덤프 자리 · 셸 함수 `fdc`)를 한 번 돌린다. 그 뒤 받은 자리에서 선택 파일을 켜고 띄운다.

```bash
git clone https://github.com/Kweiza/flightdeck.git
cd flightdeck
{ [ -s ~/.flightdeck/token ] || (umask 077 && mkdir -p ~/.flightdeck && openssl rand -hex 32 > ~/.flightdeck/token); }
mv -n /etc/flightdeck/compose.env.off /etc/flightdeck/compose.env && [ ! -e /etc/flightdeck/compose.env.off ] &&
  FD_TOKEN="$(cat ~/.flightdeck/token)" fdc up -d --build
curl -s localhost:7420/healthz
```

`/healthz` 가 `{"ok":true,"api_version":"1","db_ok":true,…}` 를 내면 된 것이다. 준비 없이 띄우면 compose 가 빠진 자리(pgpass ·
덤프 자리)를 대고 아무것도 띄우지 않는다. SQLite 판에서 쓰던 원장(`~/.flightdeck/fd.db`)이 있으면 이렇게 띄우지 말고 아래
「업그레이드: SQLite 원장을 Postgres 로」를 따른다. `--build` 는 받은 판으로 이미지를 짓는다 -
이미지 이름이 판을 안 타는 고정 이름(`flightdeck:local`)이라 빼면 앞서 지은 옛 이미지로 뜬다.
둘째 줄은 서버 토큰(공용 토큰 `FD_TOKEN`)을 `~/.flightdeck/token`(0600)에 한 번 만든다(있으면 그대로, 값은 화면에 안 낸다).
**토큰 없이는 서버가 뜨지 않는다** - 컨테이너는 모든 인터페이스에서 들어서, 빈 `FD_TOKEN` 의 전환 단계 서버는 누구나 붙는 무인증
관리자가 되기 때문이다(기동이 그 사유와 함께 선다). 이 머신의 세션은 `fd setup --token-file ~/.flightdeck/token`(또는 stdin 의 `--token -`)으로 같은 값을 갖는다.
토큰 값을 명령줄에 적지 마라 - argv 는 `ps` · 셸 이력이 읽는다(`--token "$(cat …)"` 도 셸이 펼치면 argv 다).

**2. 플러그인을 설치한다** — 세션을 돌리는 머신마다.

```
/plugin marketplace add Kweiza/flightdeck
/plugin install flightdeck@flightdeck
```

**3. 세션을 연다.** 보드가 먼저 뜨면 된 것이다. 일은 `/fd-pickup` 으로 시작한다.

> 1·2 단계는 `/fd-setup` 스킬이 대신 해 준다 — 이 머신이 서버인지 클라이언트인지 묻고,
> 없는 것만 승인받아 설치한다.

- **새 원장에는 계정이 없다.** 사람 차례(`status:human`, 작업자의 `FD_OWNER`)에는 담당자가 있어야 해서, 계정이 하나도 없으면 서버가
  그 쓰기를 409 `no_assignee_account` 로 거절한다. 서버 호스트에서 `fd admin bootstrap --login <이름>` 으로 첫 관리자를 만들면 그 계정이 기본 담당자다.

- **서버가 다른 머신이면** 기기마다 `fd login https://<서버>:7420` 으로 기기 토큰을 받는다(계정이 있는 서버, 아래 「계정 단계로 옮기기」).
  계정이 아직 없는 전환 단계 서버면 공용 토큰을 표준 입력으로 준다:
  `read -rs T; printf '%s\n' "$T" | fd setup --url https://<서버>:7420 --token -; unset T`(서버의 `~/.flightdeck/token` 값을 붙여 넣고
  Enter, 화면에 안 보인다). 셸 설정에 `FD_TOKEN` 을 두지 않는다 - 환경 값은 저장한 기기 토큰보다 먼저라 `fd login` 뒤에도 공용 토큰으로 간다.
  토큰은 평문 `http` 로 루프백 밖에 안 나간다 - 서버를 `FD_TLS=files` · `proxy` 로 열거나, 망 자체를 믿으면 `FD_INSECURE_HTTP=1`.
  **토큰을 바꾸기 전에 아웃박스를 비운다**(`fd doctor` 가 남은 건수를 낸다). 멱등 키는 주체마다 따로라, 옛 토큰으로 닿았는데
  답을 못 받은 판단을 새 토큰이 다시 보내면 두 번 남는다. `fd setup --token` · `--url` 은 저장 전에 지금 자격증명으로 먼저 보내고, 그래도
  지금 자격증명의 줄이 남으면 바꾸지 않는다(남은 건수와 비우는 법을 낸다). 옛 토큰이 철회됐거나 서버에 영영 못 닿으면 `--hold-outbox` 로
  바꾼다 - 남은 줄은 지우지 않고 옛 자격증명에 묶인 채 보류로 남는다.
- **도커 없이** 돌리려면 Postgres(17)를 직접 마련해 접속 URL 을 `FD_DB`(또는 `--db`)로 준다: 빈 원장이면 먼저
  `cd server && FD_DB='postgres://…' go run ./cmd/fd migrate` 로 스키마를 깔고, `FD_DB='postgres://…' FD_TOKEN="$(cat ~/.flightdeck/token)" go run ./cmd/fd serve --addr :7420`
  으로 띄운다(토큰은 위와 같다 - 루프백 밖에서 듣는 서버는 토큰 없이 안 뜬다. `--addr 127.0.0.1:7420` 이면 이 머신에서만 토큰 없이 뜬다).
  접속 계정은 「Postgres 원장」의 표처럼 나눈다(스키마를 까는 `migrate` 는 초사용자, 서버는 앱 계정). 컨테이너와 같은 원장을 가리키면 **둘을 같이 돌리지 마라.**
- **이미 `flightdeck@kweiza-cc-plugins` 로 깔았다면** 그대로 둬라 — 같은 저장소를 받는다. 둘을 함께 켜지는 마라.

## 쓰는 법

### 세션 안에서 — MCP 도구 10개

외워야 할 것은 넷이다: 집고(`pick`) · 남기고(`note`) · 끝내고(`finish`) · 줄 선다(`land`).

| 도구 | 하는 일 |
|---|---|
| `board` | 지금 누가 무엇을 쥐고 있나 |
| `pick` | 인자 없으면 추천만 한다. `item_id` 를 주면 선점, `leave` 를 주면 반납 |
| `note` | 판단을 남긴다 — `decision` `handoff` `blocked` `ask` `rejected` `not-done` `verified` `draft` |
| `add` | 큐 항목을 만든다. id 가 그대로 브랜치 이름이 된다. `parent` 로 부모 카드 밑에 만든다 |
| `finish` | 판단 + 후속 등록 + 종료 + 반납을 한 트랜잭션으로 |
| `land` | 랜딩 레인(또는 이름 붙인 자원)의 줄에 선다 / 보고하고 반납한다 |
| `alloc` | 원자 발번 — 개정 차수 같은 논리 카운터 |
| `label` | 표시용 꼬리표 |
| `amend` | 항목의 제목·본문·경로를 고친다. 옛 값은 개정 이력에 남는다 |
| `show` | 항목 하나를 읽는다 — 닫힌 항목도 된다. 부모 · 자식 n/m 도 낸다 |

### 터미널에서 — `fd`

```bash
fd status                         # 서버 상태 배너 + 보드
fd next                           # 추천만
fd pick <item-id>                 # 선점
fd finish <item-id> --outcome done --body "왜 · 기각한 것 · 안 한 것 · 확인한 것"
fd land && git merge --ff-only "$BRANCH"
fd doctor                         # 이 머신과 서버의 상태를 실제로 잰다
```

### 부모 카드(서브태스크)

카드는 한 단계까지 부모 · 자식으로 묶는다. 만들 때 부모를 준다:

```bash
fd add --id ui-login --title "로그인 화면" --body "…" --parent ui           # 같은 프로젝트의 카드 ui 밑
fd add --id api-login --title "…" --body "…" --parent ui --parent-project web  # 같은 워크스페이스의 다른 프로젝트
```

MCP 는 `add(parent: {item: "ui", project?: "web"})` 다. 부모는 원장에 **있는** 카드여야 하고 같은 워크스페이스 안이어야 한다. 자식을
부모로 고르면 그 부모 밑으로 편다(응답이 「폈다」를 말한다). 자식이 있는 카드는 자식이 되지 않고, 자식은 자기 부모를 선행(after)으로
걸 수 없다. 거절하면 아무것도 만들지 않는다 - 부모 카드를 만든 뒤 같은 명령을 다시 치면 된다. 서버가 부모를 모르는 옛 판이면 fd 가
보내기 전에 멈춘다(`/healthz` 의 `item_parent` 가 없다 - 서버를 올려라). `--cc-session` 으로 댄 세션을 못 열어도 보내지 않는다.
응답에 부모가 없으면(「부모 미확인」) 카드는 이미 생겼으니 다시 만들지 말고 안내된 `fd show` 로 부모를 확인한다.

`finish` 의 followups 는 따로 적지 않아도 마무리하는 카드의 자식이 된다. 마무리하는 카드가 자식이면 그 부모 밑으로 간다(형제가
된다). 이미 있는 카드를 id 로 이을 때는 부모가 없는 카드에만 붙이고, 부모가 있는 카드는 그대로 둔다. 후속이 마무리하는 카드(펴진
부모)를 선행(after)으로 걸면 선행이 이긴다 - 그 후속은 부모 없이 만들어진다(`after_is_parent`). 응답이 붙인 수 · 부모 · 그대로 둔 것 ·
건너뛴 것을 갈라 말하고, 건너뛴 후속에는 나중에 붙이는 명령(`fd parent <후속> <부모>`)을 함께 낸다. 판 26 서버에서는 기본 부모가 붙지
않는다(응답에 부모 줄이 없다 - 서버를 올려라).

`fd show`(MCP `show`)는 가족을 같이 낸다. 자식 카드는 「부모: <id> (프로젝트 <p>) — 상태 · 제목」 한 줄(부모가 원장에 없으면
「원장에 없다」), 부모 카드는 「자식 n/m 열림 · 닫힘 k」(n 은 열린 자식(open · claimed), m 은 전체, 닫힘은 m-n)과 자식 목록이다.
목록은 만든 순(같으면 프로젝트 · id 순) 앞 50 개만 싣고 넘으면 「외 N」이다 - 셈은 늘 전부다. 셈 · 목록 · 본문은 한 시점에 읽는다.
화면의 자식 줄은 출력 예산 안에서 판단 절 다음 차례로 싣고, 접은 줄 수도 「외 N」에 든다(셈 줄은 늘 남는다). 부모 · 자식 좌표에도
show 가 요청 카드에 거는 워크스페이스 관문을 같이 건다: 이 세션의 워크스페이스 밖 프로젝트의 자식은 좌표 · 제목 없이 「범위 밖 N」
수로만(열림 · 전체 셈에는 든다), 그런 부모는 「부모: 범위 밖」이다(원장에 없다는 뜻이 아니다). 가족을 못 읽었으면 「가족: 미확인」과
원인을 낸다(「부모 · 자식 없음」이 아니다). REST `GET /api/v1/items/{id}` 응답의 `family` 칸(`parent` · `parent_missing` ·
`parent_out_of_scope` · `open` · `total` · `out_of_scope` · `children` · `truncated`, 좌표는 `{project, item}`)이 그 값이다. `truncated` 는
목록이 범위 안 자식을 다 싣지 못했는지이고, 부모 · 자식 제목은 서버가 200 자에서 자른다(잘렸으면 `title_truncated`). 부모도 자식도
없으면 줄이 없다. 이 칸을 모르는 옛 서버의 응답이면 가족 줄도 없다.

열린(open · claimed) 자식이 있는 부모는 새로 집지 않는다 - 자식이 다 닫혀야 부모(마무리 일)를 집는다. 추천에서는 사유 `open-children`
으로 빠지고, `fd pick <부모>`(MCP `pick(item_id)`)는 409 `open_children` 으로 거절된다(아무것도 안 쓴다). 거절에는 열린 자식 수와 앞 3개의
명령(`fd pick <자식> --project <프로젝트>`)이 실리고, 읽을 수 없는 프로젝트의 자식은 수로만 나온다(그런 자식만 남았으면 그 프로젝트의
담당에게 묻거나 사람이 `fd parent` 로 뗀다). 묶음 선점에서 부모가 선두면 묶음 전체를, 뒤 구성원이면 그 부모만 못 집고, 같은 키의 재시도는
서버가 재기동돼도 첫 응답을 그대로 받는다(서버가 그 응답을 기록하지 못했으면 응답 대신 500 `claim_unrecorded` 가 오고, 같은 키로 다시
부르면 지금 상태로 다시 판정한다 - 이미 쥔 구성원은 재개로 나온다). 이미 쥔 부모는 그대로 이어 쥔다(재개). 서버가 이 판정을 모르는
옛 판이면(선점 응답에 `pick_open_children` 이 없다) 선점은 되고 응답 맨 앞에 「자식이 열린 부모가 집혔을 수 있다」와 이번에 새로 집은
항목 하나만 놓는 `fd pick <항목> --project <프로젝트> --leave "<사유>"` 가 붙는다(이미 쥐던 것에는 안 붙고, 새로 집었는지 가를 수 없는
묶음 구성원에는 명령 대신 `fd show` 로 확인하라는 안내만 붙는다). 이미 닫힌 카드를 다시 `finish` 하면 409 `item_closed` 이고 아무것도 안
쓴다 - 첫 종료(판단 · 사유)가 그대로 남는다.

마지막 열린 자식을 닫으면(finish · 화면 폐기) 부모는 자동으로 닫히지 않고 닫을 차례가 된다. 그 finish 응답 끝에 「부모 … 의 자식 n개가 다
닫혀 닫을 차례다」 줄이 붙고, 부모를 누가 쥐었는지에 따라 할 일이 나온다 - 아무도 안 쥐었으면 `fd pick <부모> --project <프로젝트>` 뒤
판단 본문과 함께 finish, 이 세션이 쥐었으면 바로 finish, 다른 세션이 쥐었으면 그 세션이 닫는다. 그 세션이 이미 닫힌 카드인데 선점이
남았으면 누구도 부모를 집지 못하므로, 사람이 사유를 달아 회수(`fd claim release`)한 뒤 집으라고 나온다. 읽을 수 없는 프로젝트의 부모면
수만 나온다.
원장에는 `item.children_closed` 가 하나 남고, 보드 카드에는 「자식 n/n 닫힘 · 닫을 차례」 칩이 붙는다. 같은 finish 가 같은 부모 아래 후속을
만들었으면 아직 차례가 아니다. 부모 담당 세션에 가는 알림은 아직 없다(알림 원장이 생기면 그리로 간다).

부모를 쥔 세션(조정)과 그 자식을 쥔 세션(작업자)은 같은 일을 나눠 한다. 그래서 둘 사이의 겹침에는 「같은 일의 갈래: 부모 P 의
자식 C」 표지가 붙는다(pick · amend · board 꼬리, CLI `fd pick` · `fd amend` 꼬리도 같은 줄이다). 표지일 뿐 겹침에서 빼지 않는다 - 같은
일이라도 같은 파일을 함께 고치면 조율해야 하므로 겹침 수와 턴 끝 「조율하라」 처방은 그대로다. 읽을 수 없는 프로젝트의 카드는 표지에
안 나온다. 옛 서버나 옛 MCP 와 섞이면 표지만 빠진다.

이미 있는 카드의 부모는 사람이 바꾼다(MCP 도구는 없다):

```bash
fd parent kid ui                       # kid 를 ui 밑으로(ui 가 자식이면 그 부모 밑으로 편다)
fd parent kid ui --parent-project web  # 같은 워크스페이스의 다른 프로젝트 카드 밑으로
fd parent kid --none                   # 부모를 뗀다(닫힌 카드도)
fd parent kid ui --expect-none         # 그 사이 남이 붙였으면 거절한다(409 parent_mismatch, 쓰기 0)
fd parent kid --none --expect ui       # 지금 부모가 ui 일 때만 뗀다
```

- REST 는 `POST /api/v1/items/{id}/parent` 에 `{"project", "parent": {item, project?} | null, "expected_parent"?}` 다.
  `expected_parent` 는 안 보내면 맞대지 않고, `null` 이면 「부모가 없었다」, 좌표면 「그 부모였다」이며, 쓰기 **전 지금 부모**와
  맞댄다(지금 A 인 카드를 B 로 옮길 때는 A 를 보낸다). 요청을 편 최종 부모가 이미 지금 부모면 맞대지 않고 「바뀐 것 없음」이다.
  맞대기는 없는 카드(404 `item_missing`) 다음, 다른 판정 거절보다 먼저다.
- 바꾸는 것은 계정이 정해진 기기 토큰(`fd login`)이다(서브 프로젝트 고정과 같은 판정). 공용 토큰 · 무인증은 403
  `parent_forbidden` 이다. 세션 안에서 부르면 그 세션의 몫으로 남는다.
- 결과 줄은 서버가 정한 실제 앞 → 뒤다. 이미 그 부모면 「바뀐 것 없음」이고 원장 기록도 보드 알림도 없다. 같은 멱등 키의 재시도는
  지금 인가를 다시 거친 뒤 처음 응답을 그대로 돌려준다(기록 · 알림 없음).
- 서버가 부모를 모르는 옛 판이면 보내기 전에 멈추고(`/healthz` 의 `item_parent`), 라우트를 모르는 서버(평문 404 · `no_route`)와
  없는 카드 · 없는 부모(404 `item_missing` · `parent_missing`)를 다른 줄로 말한다.

부모 칸이 생기기 전(판 27 전) finish 의 followups 로 만든 카드는 부모가 비어 있다. `fd migrate backfill-parents` 가 원장 기록에서 그
마무리 카드를 찾아 부모로 채운다. 후속 기록(`item.followup_created`)의 짝은 같은 세션의 바로 앞 마무리 기록(`item.finish`)이고, 그
마무리의 후속 수(count)가 짝지은 기록 수와 맞고 커밋된 기록일 때만 쓴다. 쓰기는 `fd parent` 와 같은 판정(같은 워크스페이스 · 뿌리로
펴기 · 자식이 있는 카드 · 자식의 선행)을 지나고, 이미 부모가 있는 카드는 그대로 둔다 - 다시 돌리면 쓰기 0 이다. `import-sqlite` 처럼
원장을 직접 여는 명령이라 compose 배포는 `migrate` 서비스로 돌린다(`FD_DB` 가 원장이라 `--db` 를 뺀다 - 아래 「Postgres 로 띄우기」의
`fdc`). 전역 쓰기 잠금 아래 한 트랜잭션이라 서버를 내리지 않아도 되고, 그동안 서버의 쓰기가 기다린다.

```bash
: '1. 미리 보기: 셈 · 사슬 깊이 · 비운 카드 전부(코드 · 사유)와 지문을 낸다. 아무것도 안 바꾼다.'
fdc run --rm --no-deps migrate migrate backfill-parents --dry-run
: '2. 적용: 1 이 낸 지문을 --expect 로 넘긴다. 그 사이 원장이 바뀌었으면 되감고 지금 목록과 새 지문을 낸다.'
fdc run --rm --no-deps migrate migrate backfill-parents --expect <지문>
: '되돌리기도 같은 왕복이다(--restore --dry-run 뒤 --restore --expect <지문>).'
fdc run --rm --no-deps migrate migrate backfill-parents --restore --dry-run
```

- 셈은 「후속 기록이 가리킨 항목 N = 채움 + 그대로 + 비움」이다. 비움 코드는 짝 쪽의 `pair_missing`(앞 마무리 기록이 없다) ·
  `pair_mismatch`(count · 결말이 안 맞거나 못 읽었다) · `parent_ambiguous`(커밋된 기록이 부모를 둘 이상 댄다) · `uncommitted`(롤백된
  시도뿐이다) · `card_changed`(그 좌표의 카드가 기록 뒤에 새로 만들어졌다)와, 위 `fd parent` 와 같은 부모 판정의 거절 코드다.
- 원장에는 `item.parent`(via `backfill`, 되돌리기는 `backfill_restore`)가 카드마다 하나 남는다. 원장을 직접 열어 쓰므로 세션이 없고
  행위자는 `unknown` 이다.
- 되돌리기는 그 카드의 마지막 부모 기록이 소급이고 지금 부모가 그 소급 부모일 때만 뗀다. 그 뒤 사람이 바꾼 카드는 `changed_since` 로
  건너뛴다.
- 판이 이 fd 와 다른 원장은 열지 않는다. 종료 코드는 0 = 미리 보기 · 적용, 1 = 거절(판 · 지문 · 원장) · 실패, 2 = 사용법이다.

### 스킬 4개

| 스킬 | 언제 |
|---|---|
| `/fd-setup` | 머신을 처음 켤 때 — 서버/클라이언트를 정하고 필요한 것만 설치·기동 |
| `/fd-pickup` | 세션을 시작할 때 — 보드 → 추천 → 선점 → 연결된 판단 읽기 |
| `/fd-handoff` | 작업을 마칠 때 — 판단·후속·종료·반납을 한 호출로 |
| `/fd-update` | 서버·플러그인·DB 를 최신으로 |

파라미터 전체와 쓰는 규율은 [도구 레퍼런스](docs/reference.ko.md)에 있다.

### 칸반 보드: `board/`

사람이 큐를 칸반으로 보고 그 자리에서 답하는 웹 보드(파이썬 표준 라이브러리 한 파일, 호스트 프로세스).
열은 꼬리표(`status:running` · `status:human` · `status:human-done` · `status:human-ask`, 옛 이름 `status:owner*` 도 읽는다)로 갈리고, 카드는 본문의
규약 줄(`미리보기:` · `그림:` · `커밋:` · `사람:` · `선택:` …)로 그려진다. 세션은 그 규약을 MCP 안내문 한 줄로 받는다.
설치 · 설정 · 규약 전문은 [board/README.ko.md](board/README.ko.md).

## codex

```bash
fd setup --install-codex   # ~/.local/bin/fd-hook · ~/.local/bin/fd · ~/.codex/hooks.json
codex                      # 한 번은 TUI 로 띄워 "Hooks need review" 를 승인한다
```

- **승인 전에는 훅이 아무 말 없이 안 돈다.** 확인은 `fd doctor` 의 codex 절로 한다.
- codex 기본 샌드박스는 네트워크를 끊는다 — `codex -c sandbox_workspace_write.network_access=true`.
- `~/.local/bin` 을 PATH 에 넣는다. codex 에는 MCP 도구가 없고 터미널 `fd` 를 쓴다.

왜 그렇게 생겼는지와 되는 것·안 되는 것의 전체 표는 [codex 에서 쓰기](docs/codex.ko.md)에 있다.

## 설정

서버는 compose 가 읽는 환경 변수로, 세션은 `fd setup` 이 쓰는 `~/.flightdeck/config.json` 이나
환경 변수로 설정한다. Postgres 원장의 변수(`FD_PG_*` · `FD_BACKUP_HOST`)는 선택 파일 `/etc/flightdeck/compose.env` 에 적는다(아래 「Postgres 원장」).

| 변수 | 쪽 | 뜻 |
|---|---|---|
| `FD_TOKEN` | 서버 · 세션 | 공용 토큰. 전환 단계(`transition`)에서는 기기 토큰과 함께 통하고, 계정 단계(`accounts`)에서는 관리자가 0명일 때 첫 관리자를 만드는 데만 통한다. 비었고 `FD_AUTH` 가 `accounts` 가 아니면 루프백 밖에서 듣는 서버는 기동을 거절한다 - 루프백에 묶은 서버만 인증 없이 뜨고 `/healthz` 가 그 사실을 알린다. 세션 쪽 환경 값은 저장한 기기 토큰보다 먼저다 |
| `FD_AUTH` | 서버 | 인증 단계. 비거나 `transition` 이면 공용 토큰과 기기 토큰 · 화면 로그인을 함께 받고, `accounts` 면 기기 토큰 · 화면 로그인만 받는다. 한 번 `accounts` 로 띄운 원장은 그 뒤 빈 값으로 뜨지 않는다 - 되돌리기는 명시적인 `transition` 뿐이다(아래 「계정 단계로 옮기기」) |
| `FD_TLS` | 서버 | 전송. 비면 평문, `files` 는 서버가 `FD_TLS_CERT` · `FD_TLS_KEY`(컨테이너 안 경로)로 직접 TLS 로 듣고, `proxy` 는 앞의 프록시가 TLS 를 끝내며 서버는 `FD_TRUSTED_PROXY`(CIDR 목록)와 루프백에서 온 연결만 받는다. 루프백 밖 평문은 `accounts` 에서 기동을 거절한다 |
| `FD_PUBLISH_ADDR` | 서버 | compose 가 서버 포트를 게시할 호스트 주소 · 포트(`<주소>:<포트>`, 예 `127.0.0.1:7420`). 비면 지금처럼 모든 인터페이스의 7420 이다. `FD_TLS=proxy` 면 루프백에 묶는다(아래 「계정 단계로 옮기기」 1). 선택 파일에 적고 셸로 넘기지 않는다 - 셸의 빈 값이 선택 파일을 이겨 모든 인터페이스로 돌아간다 |
| `FD_REPOS` | 서버 | 저장소가 있는 자리(기본 `$HOME`). 파생의 전부가 여기서 나온다 — **갱신할 때 잃지 마라** |
| `FD_REPOS2`–`FD_REPOS4` | 서버 | 저장소가 여러 트리에 흩어져 있을 때 추가 마운트 |
| `FD_UID` · `FD_GID` | 서버 | 호스트 사용자 id(기본 1000) |
| `FD_LEDGER_HOST` | 서버 | 원장 백업 자리(기본 `~/.flightdeck-ledger`) |
| `FD_BACKUP_DIR` | 서버 | `fd migrate` 가 Postgres 원장의 판을 올리기 전에 뜨는 덤프 자리(`--backup-dir` 가 먼저고, 둘 다 비면 `/backups` 가 있을 때 그곳). Postgres 겹의 compose 는 `/backups`(호스트 쪽은 `FD_BACKUP_HOST`)로 준다. **배포마다 따로 둔다**: 물리 복제로 떠 온 시험 시스템은 원래 시스템과 원장 식별(클러스터 식별자 · DB 이름)이 같아서, 한 자리를 나눠 쓰면 되돌리기가 다른 배포의 덤프를 고를 수 있다 |
| `FD_DUMP_TIMEOUT` | 서버 | Postgres 원장의 덤프 한 번의 기한(Go 시간 표기, 기본 `30m`, 1초 이상). `fd migrate` 가 판을 올리기 전에 뜨는 덤프와 `db-backup` 의 매일 덤프가 같은 값을 쓴다 - 둘 다 「이 원장의 정상 덤프 시간 + 여유」다. 판올림 전 덤프 동안에는 업무 쓰기가 기다리므로, 덤프가 멈추면(백업 볼륨이 응답을 멈추면) 이 기한이 쓰기가 막히는 가장 긴 시간이다. 기한이 지나면 pg_dump 를 멈추고 서버가 실행기 연결을 끊어 잠금을 풀며, 판은 올리지 않는다. 매일 덤프는 기한이 지나면 pg_dump 를 끊고 그날을 실패로 친다(멈춘 덤프가 표 잠금을 쥔 채 서 있으면 `fd migrate` 의 DDL 이 실패한다). 큰 원장에서 정상 덤프가 더 걸리면 늘린다 |
| `FD_BACKUP_HOST` | 서버 | Postgres 겹의 덤프 자리. **기본값이 없다** - 비면 Postgres 겹의 `up` 이 선다. `fd migrate` 의 판올림 전 덤프가 바로 아래에, `db-backup` 의 매일 덤프가 `daily/<DB>/` 에 쌓인다(새것 14개). 덤프는 원장 전체라 **서버 마운트(`FD_REPOS` - 기본 홈 전체 - 와 `~/.flightdeck`) 밖에 미리 만든다**(예 `/var/backups/flightdeck`, 주인 `FD_UID`, 권한 `0700`). **배포마다 따로 둔다**: 같은 DB 이름을 쓰는 두 배포가 한 자리를 나누면 서로의 덤프로 때를 재고 서로의 덤프를 회전한다. 준비는 아래 「Postgres 로 띄우기」 |
| `FD_PG_INSTANCE` | 서버 | Postgres 겹의 배포 이름(기본 `flightdeck`). db 컨테이너(`<이름>-db`)와 두 볼륨(`<이름>-pgdata` · `<이름>-pgrun`)의 이름이 여기서 함께 나온다. **선택 파일에만 적는다** - 셸에서 주면(빈 값도) `fdc` · `fd setup` 의 기동 · `fd-update` 의 관문이 compose 를 부르기 전에 선다. 셸 값은 선택 파일보다 먼저라 그 값이 빠진 새 셸에서 다른 볼륨(빈 원장)을 고르기 때문이다. 운영은 기본값 그대로 두고, 예행 · 시험만 그 환경의 선택 파일에 다른 값을 적는다(아래 「업그레이드: SQLite 원장을 Postgres 로」의 예행) |
| `FD_PG_SERVER_PGPASS_HOST` · `FD_PG_BACKUP_PGPASS_HOST` | 서버 | Postgres 겹의 접속 계정 둘(서버 · 매일 덤프)의 pgpass 파일. **기본값이 없다** - 비면 Postgres 겹의 `up` 이 선다. 주인 `FD_UID`, 권한 `0600`, 줄 `db:5432:<DB>:<계정>:<비밀번호>`. 비밀번호가 들어가는 유일한 자리다(환경 변수 · 명령줄 · URL 에 두지 않는다). **서버 마운트 밖에 둔다** - 서버는 `FD_REPOS`(기본 홈 전체)를 읽는다(아래 「Postgres 로 띄우기」) |
| `FD_PG_DATABASE` · `FD_PG_SERVER_USER` · `FD_PG_BACKUP_USER` | 서버 | Postgres 겹의 DB 와 접속 계정 이름(기본 `flightdeck` · `fd_server` · `fd_backup`, 소문자 · 숫자 · `_` 만). 바꾸면 선택 파일에 적는다 - `FD_PG_DATABASE` 는 어느 원장인지를 정해 `FD_PG_INSTANCE` 처럼 셸에서 주면 관문이 선다. 계정은 `db-roles` 가 만들고 잰다 - 서버 계정은 `fd_app`, 덤프 계정은 `pg_read_all_data` 의 구성원이고 특권 속성이 없다. 덤프 자리는 DB 마다 따로라(`daily/<DB>/`) DB 를 바꿔도 옛 DB 의 덤프를 새 DB 가 세거나 지우지 않는다 |
| `FD_URL` | 세션 | 서버 주소(기본 `http://127.0.0.1:7420`, 같은 환경에 `FD_ADDR` · `FD_TLS` 가 있으면 그 서버를 친다) |
| `FD_INSECURE_HTTP` | 세션 | `1` 이면 루프백 밖 평문 `http` 주소로도 토큰을 보낸다(기본은 보내기 전에 거절) |
| `FD_STATE_DIR` | 세션 | 상태 파일(아웃박스·캐시·머신 id)을 한 자리로 모은다 |
| `FD_LANG` | 서버 · 세션 | 출력 언어. `en` 이면 영어로 낸다(기본 한국어). 서버 쪽은 대시보드, 세션 쪽은 CLI·훅·MCP 결과다 |

각 변수의 함정과 이유는 [서버 운영](docs/server.ko.md)에 있다.

**세션 설정 파일(판 2).** 파일이 둘이다. `~/.flightdeck/config.json` 은 **옛 판 꼴(`{url, token}`) 그대로** 첫 서버의 주소와 공용
토큰을 적는다 - 옛 판 fd · 보드가 함께 읽고 쓰는 파일이다. 서버 목록(`servers[]`)과 저장소 묶기(`repos[]`)는 그 옆
`~/.flightdeck/servers.json`(0600)에 적는다 - 옛 판은 그 파일을 모르므로 쓰지 않고, 그래서 섞여 도는 동안 옛 판 `fd setup` 이
`config.json` 을 다시 써도 묶기가 사라지지 않는다. 첫 서버의 주소는 늘 `config.json` 의 `url` 이다(옛 판 `fd setup --url` 이 바꾸면
새 판도 그 주소를 본다). 기기 토큰은 서버마다 `~/.flightdeck/tokens/<서버 이름>`(0600)에 그 토큰을 받은 주소와 함께 둔다. 요청은
주소의 체계 · 호스트 · 포트가 그 주소와 같을 때만 저장된 토큰을 싣는다 - 기기 토큰 파일이 먼저, 없으면 `config.json` 의 공용 토큰이다.
그래서 `FD_URL` 로 다른 주소를 주면 저장된 토큰은 안 따라가고, 그 주소에 토큰을 보내려면 `FD_TOKEN` 을 함께 준다. 옛 판만 있는
머신(`servers.json` 없음)은 **읽기만 하고 옮기지 않는다** — 새 판은 `config.json` 을 서버 `default` 하나와 그 토큰으로 읽는다. 공용
토큰은 `fd setup --token` · `--clear-token`(그리고 주소를 다른 곳으로 바꾸는 `--url`) 으로만 바뀐다 — `fd logout` 은 기기 토큰 파일만
지운다. 설정 쓰기는 모두 같은 파일 잠금 아래서 다시 읽고 고쳐
쓴다. 저장소에 묶인 서버가 설정에 없으면(묶기가 깨졌다) 그 저장소의 요청은 첫 서버로 접지 않고 거절된다(`FD_URL` 을 주면 그
주소로 간다). `servers.json` 이 있는데 두 파일 가운데 하나라도 못 읽으면 같다 - 묶기를 모르는 채 `config.json` 의 첫 서버로 보내지
않고, 어느 파일이 왜 깨졌는지를 `fd doctor` 가 낸다(설정을 고치는 `fd login` · `fd logout` · `fd setup` 도 서버에 묻기 전에 선다).
`fd login` 은 서버가 준 새 기기 토큰을 설정보다 **먼저** 토큰 파일에 쓴다 - 서버는 그 순간 옛 토큰을 이미 갈았으므로, 설정 쓰기가
실패해도 새 토큰은 남고 까닭을 고친 뒤 다시 로그인하면 같은 기기 행을 이어 받는다.

```bash
fd login https://fd.example.internal:7420   # 브라우저에서 보이는 코드를 넣어 기기 토큰을 받는다(--name 으로 서버 이름)
read -rs L; printf '%s\n' "$L" | fd login --invite -; unset L   # 받은 초대 링크를 붙여 넣고 Enter(화면에 안 보인다) - 가입하며 로그인
fd whoami                                    # 지금 요청이 가는 서버와 서버가 읽은 계정 · 기기
fd project register                          # 이 저장소를 첫 서버(또는 --server)에 묶는다
fd logout                                    # 서버에서 이 기기를 철회하고 토큰 파일을 지운다
```

기기 id 는 이 머신의 machine-id 다 — 로그인 전에 이 머신이 연 세션이 로그인 뒤에도 이어진다. `fd login` · `fd logout` 은
`fd setup --token` 과 같은 관문을 지난다: 지금 자격증명으로 쌓인 아웃박스 줄이 남아 있으면 바꾸지 않는다(`--hold-outbox`).

**초대 링크로 가입하며 로그인.** 초대 링크(`https://<서버>/invite/<토큰>`)를 받았으면 `fd login --invite -` 의 표준 입력으로 넣는다.
서버 주소는 링크에서 읽는다(경로 접두를 둔 배포면 그 접두까지, 서버 주소 인자와 함께 주면 거절한다). fd 가 그 초대에 묶인 기기 코드를
보이면 같은 링크를 브라우저로 열어 가입하고, 가입 화면 「함께 승인할 기기」에서 터미널의 코드와 같은 기기를 고른다 - 그 한 건만 승인되고
그 뒤는 `fd login` 과 같다. 다른 기기 · 주소에서 가입했으면 `<서버>/device` 에서 그 코드를 친다. 초대 링크는 쓰기 전까지 그 자체가
비밀이라 명령줄 인자로 주지 않는다 - 셸 기록과 같은 머신의 다른 사용자가 보는 프로세스 인자에 남는다(`--invite <링크>` 도 받지만 권하지
않는다). 표준 입력이 터미널이면 친 링크가 화면에 보이므로 읽기 전에 거절한다(`fd setup --token -` 과 같은 판정이다). fd 는 링크 · 토큰
원값을 화면 · 오류 · 로그에 다시 찍지 않고, 다른 출처로 가는 리다이렉트를 따라가지 않는다. 이 머신이 그 서버에 이미 기기 토큰을
쥐고 있으면 그 기기 행을 이어 쓰는데, 링크의 서버가 저장한 서버와 기본 경로까지 같을 때만이다 - 같은 호스트의 다른 경로는 다른 서버로
보고 그 토큰을 싣지 않는다(새 기기로 들어간다). 그 토큰을 실을 때 요청은 링크가 아니라 저장한 서버 주소로 가고(링크에서는 초대 토큰만
꺼낸다), 그 기본 경로 밖으로 가는 리다이렉트는 따라가지 않는다. 초대 로그인을 모르는 옛 서버면 그 사실을
말하고 선다 - 브라우저로 링크를 열어 가입한 뒤 `fd login <서버>` 를 한다.

**계정 화면(웹).** 계정이 있는 서버에서 사람은 브라우저로 다음을 한다. 대시보드 머리에 「기기 승인」 · 「관리」(관리자만) 링크가 있다.

- `/login` - 로그인 이름 · 암호로, 또는 로그인 코드(부트스트랩 · `fd admin recover` 가 낸다)로 들어간다.
- `/invite/<토큰>` - 초대받은 사람이 로그인 이름 · 표시 이름 · 암호를 정해 가입하고, 그 자리에서 로그인된다(링크는 7일, 한 번).
- `/reset/<토큰>` - 새 암호를 정한다(링크는 24시간, 한 번). 그 계정의 다른 화면 로그인은 모두 끝난다.
- `/device` - `fd login` 이 터미널에 보인 코드를 쳐서 그 기기를 승인한다. 승인 전에 요청한 기기 이름 · 주소 · 시각과 어느 기기에
  토큰이 달리는지(새 기기 · 기존 기기 대체)를 보인다.
- `/admin` - 관리자의 화면 로그인만 연다(관리자의 기기 토큰으로는 안 열린다). 초대 링크 내기 · 철회, 계정의 역할 바꾸기 · 끄기 ·
  암호 재설정 링크 내기, 기기 철회, 프로젝트 지우기(세어 본 뒤 확인)를 한다. 서버 설정은 읽기만 한다(첨부 상한은 「미적용」).

낸 초대 · 재설정 링크는 결과 화면에 **한 번만** 보인다. 복사해서 받을 사람에게 직접 전한다(서버는 아직 메일을 안 보낸다). 관리자가
그 링크를 열어 제출하면 그 링크를 써 버리므로 복사만 한다. 관리자를 회원으로 내리거나 끄면 그가 낸, 아직 안 쓴 초대 · 재설정 링크도
끝난다. 로그인 · 가입 · 암호 정하기 · 기기 코드 입력에는 시도 한도가 있다 - 주소마다 · 계정(또는 링크)마다 분당 10회이고 서버 전체에도
상한이 있다. 막히면 1분쯤 뒤에 다시 한다.

`FD_LANG=en` 은 **출력 경계에서** 옮긴다 — 보드, 대시보드, add·next·pick·note·finish·show, land,
꼬리, Stop 처방이 1차 범위다. 번역표(`server/internal/lang/catalog.go`)에 없는 줄은 **줄째 한국어로**
남는다(반쪽 번역을 안 낸다). 로그인 화면은 머리 · 안내 · 칸 이름만 옮긴다. `fd doctor` · 계정 화면(가입 · 암호 정하기 · 기기 승인 · 관리) ·
드문 진단 문구는 아직 한국어다.

## 계정 단계로 옮기기

전환 단계(`FD_AUTH` 가 비었거나 `transition`)의 서버는 공용 토큰(`FD_TOKEN`)과 기기 토큰 · 화면 로그인을 함께 받는다. 계정
단계(`accounts`)는 기기 토큰 · 화면 로그인만 받고, `FD_TOKEN` 은 관리자가 0명일 때 첫 관리자를 만드는 데만 쓴다. 순서는 **모든
기기가 기기 토큰으로 붙은 것을 확인하고, 좁히고, 공용 토큰을 바꾼 뒤에 둘째 사람을 초대한다**이다. 거꾸로 가면 다시 열지 않은
세션이 공용 토큰으로 쓴 줄이 401 로 아웃박스에 남는다. 아래 명령은 토큰 값을 화면 · 명령줄 인자에 싣지 않는다.

**전제 - 판이 둘이다.** 1-5 는 서버와 모든 기기의 플러그인이 0.62 이상이면 된다(`/fd-update`, 기기마다 플러그인 갱신) - 가입 ·
기기 승인 · 관리 화면과 `fd login` 이 그 판부터다. **6 의 좁히기부터는 서버가 이 절이 실린 판이어야 한다.** 좁힌 원장을 `FD_AUTH`
없이 띄우지 않는 기동 판정(원장의 인증 단계 표지)이 그 판부터다 - 0.62 서버도 `FD_AUTH=accounts` 로 뜨고 `/healthz` 가
`"auth_mode":"accounts"` 를 내지만 표지를 안 적어, 그 뒤 `FD_AUTH` 가 빠진 기동이 말없이 전환 단계로 연다. 6 앞의 확인 줄이 도는
서버를 잰다. 보드의 `fd=` 칸, `fd doctor` 의 「주체별 요청 수」, 기기 토큰을 덮는 `fd setup --token*` 의 거절도 그 판부터다 - 옛 판
서버면 `fd doctor` 가 「서버가 안 낸다(옛 판)」를, 옛 판 보드면 `fd=unknown` 을 낸다. 서버 `/healthz` 가 `"auth_mode":"transition"` 이다. 아래의 `fdc` · `fdwhere` 는 「Postgres 로 띄우기」 준비
5 의 셸 함수다(SQLite 원장의 컨테이너에도 그대로 쓴다). 선택 파일은 `/etc/flightdeck/compose.env` 다 - SQLite 원장이라 없으면
준비 2 의 첫 디렉토리(`/etc/flightdeck`)를 만들고 그 안에 새로 쓴다. SQLite 원장의 선택 파일에는 덮개 줄(`COMPOSE_FILE`)이 없다 -
`fd-update` · 업그레이드는 그 줄로 Postgres 원장인지 가르고(파일이 있다는 것만으로는 아니다), 나중에 Postgres 로 옮기면 준비 4 가
이 파일의 줄을 꺼 둔 파일에 잇는다. 꺼 둔 파일(`.off`)만 있으면 업그레이드 도중이다 - 그것부터 끝낸다. 이 절의 `fdwhere` 는 모두
부분 셸 `( … )` 안에서 돈다 - `fdwhere` 는 도는 서버의 공용 토큰을 셸에 읽어 두고, 그 값이 남은 셸의 `fd whoami` · 세션은 기기
토큰 대신 공용 토큰으로 간다.

**1. 전송과 주소(컨테이너).** 컨테이너는 기본으로 모든 인터페이스(`:7420`)에 게시해서, 평문 그대로는 `accounts` 로 뜨지 않는다(기동이
사유와 함께 선다). 앞의 리버스 프록시가 TLS 를 끝내는 배치면 `FD_TLS=proxy` 로 연다. 먼저 각 기기(서버 호스트 포함)가 프록시의
`https` 주소로 붙게 한다 - `proxy` 는 헬스체크 밖의 모든 요청에 프록시가 덮어쓴 `X-Forwarded-Proto: https` 를 요구해서, 서버
호스트의 세션도 루프백 평문 주소로는 403 `transport_refused` 다. 그 주소로 붙지 않는 기기는 공용 토큰과 함께 옮긴다(주소만 바꾸면
공용 칸이 새 주소로 안 따라간다). 예의 주소를 그 프록시 주소로 바꿔 친다:

```bash
read -rs T; printf '%s\n' "$T" | fd setup --url https://fd.example.internal:7420 --token -; unset T
```

`proxy` 는 **직행 길을 닫아야** 성립한다. 컨테이너에는 호스트의 프록시도, 다른 기기가 `:7420` 으로 곧장 붙은 연결도 같은
게이트웨이 주소로 보일 수 있다 - 직행 길이 열려 있으면 평문 요청이 `X-Forwarded-Proto: https` 한 줄로 전송 관문을 지나고(그 요청의
토큰 · 쿠키는 평문으로 망을 건넜다) `X-Forwarded-For` 로 시도 한도의 요청자 몫을 피한다. 그래서 순서는 이렇다: 여기 1 에서 프록시의
대상을 루프백에 맞추고 게시를 호스트 루프백에 묶어 직행 길을 닫는다 → 2(소유자 계정) → 신뢰 주소를 잰다 → `proxy` 를 켜고 다시
띄워 확인한다 → 3. 신뢰 주소의 둘째 재는 길이 화면 로그인을 써서 `proxy` 켜기가 2 뒤에 온다.

먼저 프록시를 맞춘다. 프록시의 대상(프록시가 붙는 서버 주소)을 `127.0.0.1:7420` 로 바꾼다 - 아래에서 선택 파일에 적을
`FD_PUBLISH_ADDR` 와 같은 루프백 주소 · 포트다. 그리고 프록시가 기기에서 들어온 `X-Forwarded-For` 를 버리고 실제 접속 주소로
덮어쓰는지 확인한다 - 그대로 넘기면 직행 길을 닫아도 기기가 지어 보낸 요청자 주소가 서버에 닿는다. **덮어쓰는지 모르면 멈춘다** -
프록시의 설정부터 확인한다.

서버 호스트에서 지금 게시를 잰다:

```bash
( set -eu
  pa=$(docker port flightdeck 7420/tcp)
  printf '게시: %s\n' "$pa"
  if printf '%s\n' "$pa" | grep -Evq '^(127\.0\.0\.1|\[::1\]):'; then echo '1: 게시가 루프백 밖에도 열렸다 - 묶기 전이면 아래 직행 대조로 간다. 묶어 띄운 뒤면 멈춘다: 셸의 FD_PUBLISH_ADDR(빈 값도)를 지우고 선택 파일의 줄을 고쳐 다시 띄운다' >&2; exit 1; fi
  echo '1: 게시가 루프백뿐이다'
)
```

`1: 게시가 루프백뿐이다` 면 직행 길이 이미 닫힌 배치다 - 아래 대조는 건너뛴다. 대조하려고 포트를 다시 열지 않는다. 루프백 밖에도
열렸으면 바꾸기 전에 직행 길을 대조한다. 직행 재기 줄은 서버 호스트가 아닌 기기에서 돌린다. `h` 에 서버 호스트 자신의 이름 ·
주소(프록시 주소가 아니다)를 둔다(예 `h=fd-host.example.internal`). 토큰은 싣지 않고, 환경의 프록시 · `~/.curlrc` 를 타지 않는다:

```bash
( set -u
  : "${h:?h 에 서버 호스트 자신의 이름 · 주소를 둔다}"
  c=$(curl -q --noproxy '*' -s -o /dev/null -w '%{http_code}' --max-time 5 -H 'X-Forwarded-Proto: https' "http://$h:7420/api/v1/whoami"); e=$?
  echo "직행: curl $e · HTTP $c"
  if [ "$e" = 7 ]; then echo '직행 길이 닫혔다(연결 거절)'
  elif [ "$e" = 0 ] && [ "$c" = 403 ]; then echo '직행 길이 닫혔다(403 - 서버에 닿았지만 전송 관문이 신뢰 주소 밖이라 거절했다)'
  elif [ "$e" = 0 ] && [ "$c" = 401 ]; then echo '직행 평문이 전송 관문을 지났다(401) - 묶기 전의 대조면 맞고, 묶은 뒤면 멈춘다' >&2; exit 1
  elif [ "$e" = 28 ]; then echo '시간이 다 됐다(curl 28) - 막혔는지 망이 느린지 못 가른다: 서버 호스트의 게시 재기 줄(docker port) 결과로 판정한다 - 멈춘다' >&2; exit 1
  else echo '직행 길을 못 쟀다 - 멈춘다' >&2; exit 1; fi
)
```

**바꾸기 전에 한 번 돌린다** - 그때는 `HTTP 401` 로 서야 맞다(그 주소로 서버에 곧장 닿는다는 대조다). 401 이 아니면 `h` 가
서버 호스트가 아니다 - 고친 뒤 다시 잰다.

그 뒤 쓰기를 멈춘 때 선택 파일에 `FD_PUBLISH_ADDR=127.0.0.1:7420`(프록시의 대상과 같은 루프백 주소 · 포트) 한 줄을 적는다.
`FD_PUBLISH_ADDR` 는 셸에 두지 않는다 - compose 는 셸 값을 선택 파일보다 먼저 읽고, 빈 값은 기본값(모든 인터페이스)으로 접혀
루프백 묶기를 말없이 푼다(`fdc` · `/fd-update` 는 셸에 그 값이 있으면 빈 값도 선다). 그리고 다시 띄운다 - 이 줄은 띄우기 전에
렌더한 설정의 게시 주소(`host_ip`)를 재고, 루프백이 아니면 띄우지 않는다:

```bash
(
  fdwhere || exit 1
  cd "$w" || exit 1
  hi=$(fdc -p "$p" config | sed -n 's/^ *host_ip: *//p')
  printf '렌더한 게시 주소: %s\n' "${hi:-(없다 - 모든 인터페이스)}"
  case "$hi" in 127.0.0.1|::1) ;; *) echo '1: 멈춘다 - 렌더한 게시가 루프백이 아니다: 선택 파일의 FD_PUBLISH_ADDR 줄을 고치고 셸의 값(빈 값도)을 지운 뒤 다시 돌린다' >&2; exit 1 ;; esac
  fdc -p "$p" up -d --build
)
```

띄운 뒤 위 게시 재기 줄을 다시 돌려 `1: 게시가 루프백뿐이다` 를 보고, 다른 기기에서 위 직행 재기 줄을 다시 돌려
`직행 길이 닫혔다` 를 본다. **401 이면 멈춘다** - 직행 평문이 관문을 지났다(게시가 루프백 밖에도 열렸다).

서버가 직접 TLS 로 들으려면 `FD_TLS=files`(`FD_TLS_CERT` · `FD_TLS_KEY` 는 컨테이너 안 경로라 마운트가 따로 있어야 한다)다 - 그
재기동 뒤에는 평문 주소가 안 닿으므로, 먼저 각 기기의 아웃박스를 비우고(5 의 `fd status` · `fd doctor`) 재기동 뒤에 주소를 옮긴다.
직행 길을 확실히 닫을 수 없는 배치(프록시가 다른 호스트에 있어 루프백에 묶을 수 없다)면 `files` 가 더 안전하다.
컨테이너 밖에서 `fd serve --addr 127.0.0.1:7420` 으로 띄운 서버는 루프백 평문이라 이 단계가 없다.

**2. 소유자 계정.** 옛 판에서 올린 원장이면 관리자 `owner`(암호 없음)가 이미 있다. 서버 호스트에서 로그인 코드를 한 번 낸다:

```bash
docker exec flightdeck fd admin recover owner
```

빈 원장으로 새로 띄웠으면 서버 호스트에서 `fd admin bootstrap --login <이름>` 이 첫 관리자를 만들고 코드를 낸다(이 머신의 공용
토큰으로 친다 - 관리자가 0명일 때만 통한다). 어느 쪽이든 그 코드(한 번 · 1시간)를 브라우저 `<서버 주소>/login` 에 넣고, `/admin`
에서 자기 계정의 암호 재설정 링크를 내 열어 암호를 정한다.

**2 를 마친 뒤 - `proxy` 켜기(1 에서 프록시 배치를 골랐을 때).** 신뢰 주소(`FD_TRUSTED_PROXY`)는 범위가 아니라 **잰 한 주소**다
(IPv4 면 `/32`, IPv6 면 `/128`). 두 길로 재서 맞댄다. 둘 다 `FD_TLS` 를 켜기 **전에** 잰다 - 켠 뒤의 승인 화면은 프록시가 전한
기기 주소를 보인다.

- 서버 호스트에서 컨테이너 망의 게이트웨이:

  ```bash
  (g=$(docker inspect flightdeck -f '{{range .NetworkSettings.Networks}}{{println .Gateway}}{{end}}') && printf '게이트웨이: %s\n' "$g")
  ```

- 서버 호스트에서 `fd login <프록시 주소>` 를 시작하고, 터미널에 뜬 코드를 브라우저 `<프록시 주소>/device` 에 친다. 승인하기 전
  화면의 요청 주소가 서버가 본 프록시의 주소다. **승인하지 않고** 터미널을 Ctrl-C 로 끊는다(코드는 시간이 지나면 끝난다 - 기기
  토큰은 3 에서 받는다).

둘이 같으면 그 주소다. 다르면 승인 화면의 값이 서버가 실제로 본 주소다 - 그 하나만 쓰고, 둘을 덮는 범위로 넓히지 않는다.

그 뒤 쓰기를 멈춘 때 선택 파일에 두 줄을 더한다: `FD_TLS=proxy`, `FD_TRUSTED_PROXY=<잰 주소>/32`(IPv6 면 `/128`). 1 의 띄우기 줄로
다시 띄우고(렌더한 게시가 루프백이 아니면 띄우지 않는다), 게시 재기 줄로 `1: 게시가 루프백뿐이다` 를 본다. 각 기기 `fd whoami` 가
그대로 답하면 신뢰 주소가 맞다 - 403 `transport_refused` 면 신뢰 주소나 프록시의 머리 덮어쓰기를 고친다. 그리고 다른 기기에서 직행
재기 줄을 다시 돌려 `직행 길이 닫혔다` 를 본다. **401 이면 멈춘다** - 직행 평문이 관문을 지났다(게시가 루프백 밖에도 열렸거나 신뢰
주소가 직행 연결까지 덮는다). 그 뒤 3 으로 간다.

**3. 각 기기(서버 호스트 포함)에서 기기 토큰을 받는다.** **먼저 클라이언트 환경의 `FD_TOKEN` 을 지운다.** 셸 설정 · Claude Code
설정의 env 따위에 `FD_TOKEN` 이 있으면 빼고 새 터미널을 연다(`fdwhere` 를 부분 셸 밖에서 돌린 셸도 닫는다 - 도는 서버의 공용
토큰을 그 셸에 읽어 둔다). 환경 값은 저장한 기기 토큰보다 먼저라, 남기면 아래 `fd whoami` 부터 그 환경에서 뜬 것은 모두 공용
토큰으로 간다(`fd whoami` 의 `토큰` 줄이 어디서 읽었는지 낸다, `fd setup` 도 경고한다). 그 새 터미널에서:

```bash
fd login
fd whoami
```

터미널에 뜬 코드를 브라우저 `<서버 주소>/device` 에 친다. `fd whoami` 가 `주체 device · 계정 <이름>` 을 내고 `토큰` 줄이
`FD_TOKEN 환경변수` 가 아니면 받은 것이다. 그 뒤 순서대로 한다.

- **그 기기의 Claude Code 창을 모두 닫고 다시 연다.** MCP 서버는 뜰 때 자격증명을 읽는다 - 열려 있던 창의 MCP 는 창을 닫을 때까지
  공용 토큰으로 쓴다.
- **다시 연 창 안에서 확인한다.** 그 세션의 셸로 `fd whoami` 를 쳐 서버 · 계정 · 기기가 기대한 것인지 본다(세션의 셸과 MCP 는 같은
  환경을 물려받는다). `fd setup` 의 `인증` 줄이 `기기 토큰 · 계정 …` 이다.
- 기기 토큰을 받은 뒤에는 `fd setup --token*` 으로 공용 토큰을 다시 넣지 않는다. 이 판은 거절하고, 그 전 판은 기기 토큰을 덮는다.

**4. 보드(쓰는 기기만).** 지금 판 플러그인 자리에서 `FD_BOARD_REQUIRE_DEVICE=1 board/install.sh` 로 다시 부른다. 보드가 fd 를
기기 토큰으로 읽지 않으면 `BOARD_READY` 대신 `BOARD_INSTALL_FAILED` 로 선다. `BOARD_READY` 의 `board=` 가 그 판 자리이고
`fd=device` 면 된 것이다. 뒤의 확인은 그 줄의 `local=` 주소로 한다(`<local=>/healthz` 의 `fd_principal` · `fd_auth_mode`).

**5. 교체 전.** 쓰기를 멈춘다 - 새 일을 시작하지 않고, 도는 세션은 일을 끝내게 둔다. 그리고 각 기기에서:

```bash
fd status
fd doctor
```

`fd status` 가 아웃박스를 지금 자격증명으로 재생하고, `fd doctor` 의 `아웃박스 대기` 가 0건이어야 한다. 대기가 있으면 그 아래
줄을 읽는다 - 양수라고 모두 공용 토큰의 줄은 아니다. 「다른 자격증명(서버 · 토큰)으로 쌓여 자동 재생하지 않는다」 는 줄이면
다시 열지 않은 창(공용 토큰)이 쌓은 것이다. 옛 자격증명이 아직 통하는 지금, 그 기기에서 공용 토큰으로 한 번 재생한다(값을
붙여 넣고 Enter, 화면에 안 보인다):

```bash
(printf 'FD_TOKEN: ' >&2; read -rs FD_TOKEN; echo >&2; export FD_TOKEN; fd status >/dev/null; fd doctor)
```

같은 묶음의 줄은 멱등 키가 같아 두 번 보내도 한 건이다. 그 밖의 대기(서버에 못 닿았다 · 복구 대기)는 `fd doctor` 가 내는
처방대로 비운다. 서버 쪽 보조로, 한 기기에서 `fd doctor` 의 `주체별 요청 수` 를 몇 분 사이를 두고 두 번 잰다. `shared` ·
`anonymous` 가 늘지 않아야 한다(서버가 뜬 뒤의 누적이고, `fd doctor` 자신도 한 번씩 센다). 늘면 아직 공용 토큰으로 오는 것이
있다(다시 안 연 창, 환경 `FD_TOKEN`, 옛 보드, 스크립트). **계수 0은 쉬는 옛 MCP 까지 증명하지 않는다** - 그 사이에 안 불렀을
뿐일 수 있다. 그래서 3 의 창 다시 열기가 본 절차이고 이 수는 보조다.

**6. 좁힌다.** 먼저 도는 서버가 좁힌 원장의 기동 판정(표지)을 아는 판인지 잰다(전제). 표지는 「주체별 요청 수」와 같은 판에
실렸다 - 서버가 그 수를 안 내면(「서버가 안 낸다(옛 판)」) 표지도 모르고, 못 읽었으면 판을 모른다. 이 기기에서:

```bash
fd doctor | grep -Eq '(주체별 요청 수|requests by principal)  [a-z_]+ [0-9]' && echo '6 으로 간다' || echo '멈춘다 - 도는 서버가 표지를 모르는 판이거나 수를 못 읽었다: /fd-update 로 서버를 올리고 5 부터 다시 한다'
```

`6 으로 간다` 가 나올 때만 잇는다. 선택 파일에 `FD_AUTH=accounts` 한 줄을 둔다(이미 `FD_AUTH=` 줄이 있으면 그 줄을 고친다). 그리고
다시 띄운다 - `fdwhere` 는 선택 파일에 `FD_AUTH=` 줄이 있으면 도는 서버의 값을 셸에 싣지 않아 선택 파일이 정한다(`/fd-update` 의
올리기도 같은 판정이다):

```bash
(fdwhere && cd "$w" && fdc -p "$p" up -d --build)
```

컨테이너 밖 `fd serve` 면 기동 명령에 `FD_AUTH=accounts` 를 더한다. 서버 주소의 `/healthz` 가 `"auth_mode":"accounts"` 면
좁혀졌다. 이 기동이 원장에 「계정 단계로 올렸다」 표지를 남긴다. 그 뒤 이 원장은 `FD_AUTH` 없이(빈 값도) 뜨지 않는다 - 기동이
사유를 내고 선다(컨테이너는 재시작을 되풀이하고 `docker logs flightdeck` 이 사유를 낸다). 새 셸 · `fd setup` 의 기동 안내 · 손
compose up 처럼 `FD_AUTH` 를 안 넘기는 길이 조용히 전환 단계로(공용 토큰이 다시 통하게) 여는 것을 막는다. 되돌리기는 명시적인
`FD_AUTH=transition` 뿐이다(아래 「되돌리기」). 이 표지를 모르는 옛 판 이미지로 띄우면 표지를 안 본다 - 판을 내릴 때는
`FD_AUTH=accounts` 를 함께 준다.

좁힌 뒤 각 기기에서 다시 잰다: `fd whoami` 가 그대로 `주체 device`, `fd status` 뒤 `fd doctor` 의 아웃박스 대기가 0건, 보드
`<local=>/healthz` 의 `fd_principal` 이 `device` · `fd_auth_mode` 가 `accounts`. **0건이 아니면 7 로 가지 않는다.** 재기동
사이에 다시 열지 않은 세션이 쌓은 줄이다 - 401 로 남을 뿐 잃지도 격리되지도 않는다. 명시적으로 되돌리고(「되돌리기」), 5 의
공용 토큰 재생으로 그 줄을 한 번 보내고, 그 창을 다시 연 뒤 6 을 다시 한다.

**7. 공용 토큰을 바꾼다.** 옛 값은 확인(8)이 끝날 때까지 옆 파일(`token.old`)에 둔다. 새 값은 서버 기동 명령에만 넘긴다 -
`unset FD_TOKEN` 이면 `fdc` 가 서버 토큰 파일을 읽는다. 덩이는 `set -eu` 를 건 부분 셸이라 새 값을 못 만들면 다시 띄우지 않고
선다 - 만든 값이 비었거나(공백뿐도) 옛값과 같아도 띄우기 전에 선다. 띄운 뒤 도는 서버의 `FD_TOKEN` 이 새 토큰 파일의 값인지 지문(sha256)으로 맞댄다 - 값은 화면에 안 낸다. `token.old` 가 이미
있으면 앞 교체를 잇는다(새 값을 또 만들지 않는다):

```bash
( set -eu
  d=$HOME/.flightdeck; umask 077
  fp() { printf '%s' "$1" | openssl dgst -sha256; }
  if [ -e "$d/token.old" ]; then echo "7: 앞 교체를 잇는다($d/token.old 가 있다 - 8 이 끝나야 지운다)"; else cp "$d/token" "$d/token.old"; fi
  if [ "$(fp "$(cat "$d/token")")" = "$(fp "$(cat "$d/token.old")")" ]; then
    openssl rand -hex 32 > "$d/token.new"; [ -s "$d/token.new" ]; mv "$d/token.new" "$d/token"
  fi
  if [ -z "$(tr -d '[:space:]' < "$d/token")" ] || [ "$(fp "$(cat "$d/token")")" = "$(fp "$(cat "$d/token.old")")" ]; then echo '7: 새 토큰이 비었거나 옛값과 같다(새 값을 못 만들었다) - 다시 띄우지 않는다' >&2; exit 1; fi
  fdwhere || exit 1
  unset FD_TOKEN
  cd "$w"; fdc -p "$p" up -d --build
  run=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}')
  run=$(printf '%s\n' "$run" | sed -n 's/^FD_TOKEN=//p')
  if [ "$(fp "$run")" != "$(fp "$(cat "$d/token")")" ]; then echo '7: 도는 서버의 FD_TOKEN 이 새 토큰 파일의 값이 아니다 - 8 로 가지 않는다' >&2; exit 1; fi
  echo '7 끝: 도는 서버가 새 공용 토큰으로 떴다(지문이 맞다)'
)
```

컨테이너 밖 `fd serve` 면 `FD_AUTH=accounts FD_TOKEN="$(cat ~/.flightdeck/token)"` 로 다시 띄운다. 각 기기 `config.json` 의 공용
칸에 남은 옛 값은 이제 어디서도 안 통한다(지우지 않아도 된다 - 기기는 기기 토큰으로 간다).

**8. 교체 후 확인.** 새 셸(터미널을 새로 연다)에서 선택 파일만으로 다시 띄워도 `accounts` 로 뜨는지 본다. 줄이 빠졌으면 서버가
기동을 거절한다 - 어느 쪽도 전환 단계로 열리지 않는다. 셸의 `FD_AUTH` 를 지워(`fdwhere` 가 실었어도) 선택 파일만 남긴다:

```bash
(fdwhere && unset FD_TOKEN FD_AUTH && cd "$w" && fdc -p "$p" up -d --build --force-recreate --no-deps flightdeck)
```

그리고 서버 호스트에서 **같은 서버**의 보호 API 에 네 자격증명을 대 본다. 먼저 `u` 에 서버 주소를, `o` 에 소유자 계정 이름(2 의
`owner` 나 `--login` 으로 만든 이름)을 둔다(예 `u=https://fd.example.internal:7420 o=owner`, `files` 의 인증서를 시스템이 안 믿으면
덩이의 curl 에 `--cacert <인증서>` 를 더한다). 응답 본문은 버리고 상태 숫자만 낸다. 덩이는 옛 공용 · 새 공용 · 무토큰이 모두 401 이고
같은 주소(`FD_URL="$u"`)로 이 기기의 `fd whoami` 가 `주체 device · 계정 <o>`(소유자의 기기, 200)이며, 지우기 직전에 다시 잰 지문으로
옛값 ≠ 새 값 = 도는 서버가 받는 값일 때만 `token.old` 를 지운다 - 하나라도 아니면 지우지 않고 선다:

```bash
( set -eu
  : "${u:?u 에 서버 주소를 둔다}" "${o:?o 에 소유자 계정 이름을 둔다}"
  d=$HOME/.flightdeck
  fp() { printf '%s' "$1" | openssl dgst -sha256; }
  unset FD_TOKEN
  st() { curl -s -o /dev/null -w '%{http_code}' -K - "$u/api/v1/whoami"; }
  old=$(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$d/token.old")" | st)
  new=$(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$d/token")" | st)
  none=$(: | st)
  echo "old-shared $old · new-shared $new · no-token $none"
  if [ "$old" != 401 ] || [ "$new" != 401 ] || [ "$none" != 401 ]; then echo '8: 셋이 모두 401 이 아니다 - token.old 를 지우지 않는다' >&2; exit 1; fi
  me=$(FD_URL="$u" fd whoami)
  who=$(printf '%s\n' "$me" | grep '^주체 ' || :)
  case "$who" in "주체 device · 계정 $o"|"주체 device · 계정 $o "*) ;; *) echo "8: 같은 주소에서 이 기기가 소유자 계정($o)의 device 로 안 읽힌다 - token.old 를 지우지 않는다" >&2; exit 1 ;; esac
  run=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}')
  run=$(printf '%s\n' "$run" | sed -n 's/^FD_TOKEN=//p')
  if [ "$(fp "$(cat "$d/token.old")")" = "$(fp "$(cat "$d/token")")" ] || [ "$(fp "$run")" != "$(fp "$(cat "$d/token")")" ]; then echo '8: 옛값과 새 값이 같거나 도는 서버가 새 값을 받지 않는다(지문) - token.old 를 지우지 않는다' >&2; exit 1; fi
  rm "$d/token.old"
  echo '8 끝: 같은 서버에서 옛 공용 · 새 공용 · 무토큰이 401 이고 이 기기가 소유자의 device 이며 도는 서버가 새 값을 받는다 - token.old 를 지웠다'
)
```

토큰은 `printf`(셸 내장)가 curl 의 표준 입력 설정(`-K -`)으로 넘겨 명령줄 인자에 안 실린다.

**9. 둘째 사람.** 초대 전에, 보드를 쓰면 둘째 사람이 자기 tailnet 로그인 기기에서 보드에 막히는지 본다. `b` 에 보드 주소를
두고(`BOARD_READY` 의 `hosts=` 이름, 예 `b=https://board.example.internal:37430`) 본문은 버린다 - 막힘이 풀려 있으면 그 화면을 받는다:

```bash
curl -s -o /dev/null -w '%{http_code}\n' "$b/"
```

403 이어야 하고, 소유자 기기에서 같은 줄은 200 이다(대조). 둘째 사람 쪽이 403 이 아니면 멈춘다 - 보드 접근 설정의 소유자
로그인 목록에 그 사람이 있거나 보드가 serve 밖으로 열렸다. `BOARD_READY` 의 `owners=` 는 소유자 로그인의 수일 뿐 누구인지는
말하지 않는다. 그 뒤 `/admin` 에서 초대 링크를 내 직접 전한다(한 번만 보인다). 받은 사람은 자기 기기에서:

```bash
read -rs L; printf '%s\n' "$L" | fd login --invite -; unset L
```

프로젝트 등록 단계 전에는 소유자 밖 계정의 기기가 세션을 못 연다(409 `owner_devices_only`) - 화면 · `fd whoami` 까지다.

**되돌리기.** accounts → transition 은 명시적으로만 한다: 선택 파일의 줄을 `FD_AUTH=transition` 으로 고치고(지우면 빈 값이라
기동이 선다) 6 과 같은 줄로 다시 띄운다. 컨테이너 밖이면 기동 명령에 `FD_AUTH=transition` 을 준다. 이 기동이 표지를
`transition` 으로 다시 적어, 그 뒤 빈 `FD_AUTH` 는 지금처럼 전환 단계로 뜬다. 기기 토큰은 그대로 통하고, 7 에서 바꿨으면 공용
주체로 통하는 것은 새 값뿐이다.

**실패 리허설(처음 옮기는 배포면 한 번 해 본다).** 다시 열지 않은 창 하나를 일부러 남기고, 서버를 내린 채
(`(fdwhere && cd "$w" && fdc -p "$p" stop flightdeck)`) 그 창에서 판단 하나를 남긴다 - 아웃박스에 공용 토큰으로 쌓인다. 6 으로 좁혀 띄우면
그 기기의 `fd doctor` 가 그 줄을 다른 자격증명의 줄로 센다(전환이 멈추는 자리). 되돌리고, 5 의 공용 토큰 재생을 하면 그 판단이
원장에 정확히 한 건 남고 대기가 0건이 된다. 같은 흐름을 `cmd/fd` 의 `TestCutoverRehearsalReplaysTheOldWriteExactlyOnce` 가 잰다.

## Postgres 원장

원장은 Postgres 하나다. `compose.yaml` 이 원장 DB(`db`, Postgres 17) · 접속 계정 one-shot(`db-roles`) · 매일 덤프(`db-backup`)를
품고, `migrate` 와 서버가 그 DB 를 본다. `compose.postgres.yaml` 은 빈 덮개로 남는다 - 옛 선택 파일의
`COMPOSE_FILE=compose.yaml:compose.postgres.yaml` 줄이 그대로 풀리게 둔 것이라, 그 줄은 지우지 않는다(아래 준비 4). 이 판은 SQLite
원장(`~/.flightdeck/fd.db`)을 열지 않는다 - 서버 · `migrate` 가 원장을 열기 전에 거절한다. SQLite 판에서 쌓은 원장은 아래
「업그레이드: SQLite 원장을 Postgres 로」로 옮긴다. **SQLite 원장이면 `/fd-update` 를 돌리지 않고 그 절로 간다** - 옛 판의
`/fd-update` 를 돌려 서버가 이미 내려갔으면 그 절 머리의 한 줄로 옛 판을 다시 띄운다.

| 서비스 | 붙는 계정 | 길 · 하는 일 |
|---|---|---|
| `migrate` | 초사용자 `postgres` | 소켓 볼륨(trust). 스키마를 올리고, 손으로 하는 관리 명령(옮기기 · 되돌리기 · 되살리기 · psql)을 맡는다 |
| `db-roles` | 초사용자 | 소켓. 접속 계정 둘을 만들고 재고 비밀번호를 둔다(`deploy/db-roles.sh`). 어긋난 계정은 고치지 않고 멈춘다 |
| `flightdeck` | 서버 계정(`fd_app` 의 구성원) | TCP `db:5432`, pgpass 파일 |
| `db-backup` | 덤프 계정(`pg_read_all_data` 의 구성원) | TCP, pgpass 파일 |

초사용자는 비밀번호가 없다(아무도 모르는 난수로 초기화한다). 접속 규칙(`deploy/pg_hba.conf`)이 초사용자의 TCP 접속을 IPv4 ·
IPv6 모두 거절하므로 소켓 볼륨을 붙인 `migrate` · `db-roles` 만 붙는다. 그 규칙은 기동마다 이미지에 구운 파일에서 읽는다 - 이미
있는 볼륨도 같다. `db` 는 포트를 내지 않는다.

★ **판 디렉토리를 붙이지 않는다.** `db` · `db-roles` · `db-backup` 은 접속 규칙 · 계정 스크립트 · 덤프 스크립트를 구운 이미지
하나(`deploy/Dockerfile`, `flightdeck-pg:local`)로 뜬다. 플러그인 설치본(`…/flightdeck/<버전>`)에서 bind 하면, 갱신 뒤 정리가 그
판 디렉토리를 지운 다음 재부팅 · 크래시로 Docker 가 `db` 를 다시 띄울 때 원천이 없어 원장 DB 가 안 뜬다. 파일 모드도 이미지가
정한다(0644) - 체크아웃의 umask 가 077 이어도 `db` 의 postgres 사용자가 규칙을 읽는다. 이 파일들을 고쳤으면 `--build` 로 다시
짓는다(`/fd-update` 가 그렇게 띄운다).

### Postgres 로 띄우기

이 절과 아래 두 절차(업그레이드 · 켜기 전에 섰을 때)의 명령 덩이는 터미널에 그대로 붙여 넣는 꼴이다. 덩이 안의
설명 줄은 `#` 가 아니라 `: '…'` 다 - 대화형 zsh(macOS 의 기본 셸)는 `#` 를 주석으로 읽지 않아(`interactivecomments` 가 꺼져
있다) `#` 줄을 명령으로 돌리고, `set -e` 덩이는 그 첫 줄에서 선다. 덩이의 docker 조회(`docker ps` · `docker inspect`)는 따로 선
대입(`x=$(docker …)`)으로 받는다 - `[ -n "$(docker …)" ]` · `set -- $(docker …)` 는 docker 가 실패해도 빈 출력을 「없다 · 섰다」로
읽고 지나가지만, 대입은 docker 의 실패로 끝나 덩이가 그 자리에서 선다. `up` 은 모두 `--build` 로 짓고 띄운다 - 이미지 이름이
판을 안 타는 고정 이름(`flightdeck:local` · `flightdeck-pg:local`)이라, 다른 판의 자리에서 지은 이미지가 남아 있으면 `up -d` 는
그것으로 뜬다.

**준비** - 한 번. `FD_UID` 인 사용자로 돌린다.

```bash
: '1. 볼륨 둘. 프로젝트 밖의 고정 이름이라 판마다 디렉토리가 바뀌어도 같은 원장이고, `down -v` 가 못 지운다. compose 가
   만들지 않는다 - 없으면 빈 원장을 새로 만드는 대신 `up` 이 선다. 이름은 4 의 배포 이름(FD_PG_INSTANCE)에서 나온다.'
docker volume create flightdeck-pgdata && docker volume create flightdeck-pgrun

: '2. 서버 마운트 밖의 자리(아래 ★): 선택 파일 · pgpass 와 덤프. 덤프 자리가 없으면 Linux 의 Docker 가 root 소유 0755 로
   만들어 첫 덤프부터 못 쓴다.'
sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /etc/flightdeck /var/backups/flightdeck

: '3. 접속 계정 둘의 pgpass. 주인 FD_UID, 권한 0600, 한 줄씩.'
(umask 077
 printf 'db:5432:flightdeck:fd_server:%s\n' "$(openssl rand -hex 24)" > /etc/flightdeck/server.pgpass
 printf 'db:5432:flightdeck:fd_backup:%s\n' "$(openssl rand -hex 24)" > /etc/flightdeck/backup.pgpass)

: '4. 고른 것을 선택 파일에 적는다. 비밀번호는 없고 자리 · 이름만 있다. 어느 원장인지(배포 이름 FD_PG_INSTANCE - db 컨테이너 ·
   두 볼륨의 이름, 바꾸면 DB 이름 FD_PG_DATABASE)는 이 파일에만 둔다. 꺼 둔 이름(.off)으로 쓴다 - 켜는 것은 아래 띄우기 ·
   업그레이드의 한 단계다. COMPOSE_FILE 줄은 이 판에서는 빈 덮개를 얹을 뿐이지만 계속 적는다 - 같은 선택 파일을 읽는 옛 판
   설치본이 그 줄로 Postgres 배치를 고르고, 아래 절차가 그 줄로 켜졌는지 가른다. SQLite 원장을 계정 단계로 좁혀 선택 파일이
   이미 있으면(덮개 줄 없이 FD_AUTH · FD_TLS …) 그 줄도 잇는다 - 업그레이드 7 이 켤 때 이 파일로 바꿔 끼운다.'
{ cat <<'EOF'
COMPOSE_FILE=compose.yaml:compose.postgres.yaml
FD_PG_INSTANCE=flightdeck
FD_PG_SERVER_PGPASS_HOST=/etc/flightdeck/server.pgpass
FD_PG_BACKUP_PGPASS_HOST=/etc/flightdeck/backup.pgpass
FD_BACKUP_HOST=/var/backups/flightdeck
EOF
  grep -sv '^COMPOSE_FILE=' /etc/flightdeck/compose.env || :
} > /etc/flightdeck/compose.env.off

: '5. 셸 설정에 둔다. fdc 는 compose 를 부르는 머리, fdrepos 는 도는 서버의 저장소 마운트를 FD_REPOS…FD_REPOS4 로, fdwhere 는
   거기에 더해 도는 서버의 compose 프로젝트(p) · 자리(w)를 이 셸에 읽는다. 둘 다 끝 줄이 새 셸에서 다시 줄 값이다. sql · srvsql ·
   nodump 는 아래 「관리 명령」의 셋이다 - 업그레이드 6 이 srvsql 을 쓴다. fdsamever · fdlast 는 SQLite 원장의 업그레이드가 옛 판을 다시
   띄우거나 사본만 올릴 때 쓴다.'
fdc() {
  if [ -e ~/.flightdeck/compose.env ]; then echo '선택 파일의 옛 자리 ~/.flightdeck/compose.env 는 서버가 쓸 수 있는 /data 안이라 더는 읽지 않는다 - 내용을 확인한 뒤 /etc/flightdeck/compose.env 로 옮기고 다시 돌린다: sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /etc/flightdeck && mv -n ~/.flightdeck/compose.env /etc/flightdeck/compose.env (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PG_INSTANCE+x}${FD_PG_DATABASE+x}" ]; then echo 'FD_PG_INSTANCE · FD_PG_DATABASE 는 셸에서 주지 않는다 - 어느 원장(볼륨 · DB)인지는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저라 새 셸에서 빠지면 다른 원장으로 뜬다: 값을 선택 파일에 적고 unset FD_PG_INSTANCE FD_PG_DATABASE 뒤 다시 돌린다 (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PUBLISH_ADDR+x}" ]; then echo 'FD_PUBLISH_ADDR 는 셸에서 주지 않는다 - 서버 포트를 게시할 주소는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저고 빈 값은 모든 인터페이스로 접혀 루프백 묶기를 말없이 푼다: 값을 선택 파일에 적고 unset FD_PUBLISH_ADDR 뒤 다시 돌린다 (README 「계정 단계로 옮기기」)' >&2; false; fi || return
  fdct="${FD_TOKEN-$(cat ~/.flightdeck/token 2>/dev/null || :)}"
  fdca="${FD_AUTH-$(sed -n 's/^FD_AUTH=//p' "${FDC_ENV:-/etc/flightdeck/compose.env}" 2>/dev/null | tail -n 1)}"
  case " $* " in *" up "*|*" config "*) if [ -z "$(printf '%s' "$fdct" | tr -d '[:space:]')" ] && [ "$fdca" != accounts ]; then echo 'FD_TOKEN 이 비었고(공백뿐도) 인증 단계(셸의 FD_AUTH, 없으면 선택 파일의 FD_AUTH= 줄)가 accounts 가 아니다 - 이대로 렌더 · 기동하면 서버가 공용 토큰 없이(무인증으로) 뜬다: 서버가 도는 동안이면 fdwhere 로 읽고, 내린 뒤 새 셸이면 1 이 export FD_AUTH=… 를 냈을 때만 그 값을 주고 서버 토큰을 read -rs FD_TOKEN && export FD_TOKEN 으로 준다(값은 화면에 안 뜬다, README 「다시 돌 때(새 셸)」)' >&2; return 1; fi ;; esac
  FD_TOKEN="$fdct" \
  FD_UID="${FD_UID:-$(id -u)}" FD_GID="${FD_GID:-$(id -g)}" \
  COMPOSE_ENV_FILES="${FDC_ENV:-$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)}" docker compose "$@"
}
fdrepos() {
  unset FD_REPOS FD_REPOS2 FD_REPOS3 FD_REPOS4
  mounts=$(docker inspect flightdeck --format '{{range .Mounts}}{{if eq .Source .Destination}}{{println .Source}}{{end}}{{end}}') && nmounts=$(printf '%s\n' "$mounts" | grep -c .) && if [ "$nmounts" -gt 4 ]; then echo "도는 서버의 저장소 마운트가 $nmounts 개다 - 슬롯(FD_REPOS…FD_REPOS4)은 넷이라 다섯째부터 빠진다: 멈추고 묻는다" >&2; false; fi &&
    export FD_REPOS="$(printf '%s\n' "$mounts" | sed -n 1p)" FD_REPOS2="$(printf '%s\n' "$mounts" | sed -n 2p)" FD_REPOS3="$(printf '%s\n' "$mounts" | sed -n 3p)" FD_REPOS4="$(printf '%s\n' "$mounts" | sed -n 4p)" &&
    echo "저장소 마운트(새 셸에서 다시 줄 값): export FD_REPOS='$FD_REPOS' FD_REPOS2='$FD_REPOS2' FD_REPOS3='$FD_REPOS3' FD_REPOS4='$FD_REPOS4'"
}
fdwhere() {
  unset p w FD_REPOS FD_REPOS2 FD_REPOS3 FD_REPOS4 FD_TOKEN FD_AUTH
  fdp=$(docker inspect flightdeck -f '{{index .Config.Labels "com.docker.compose.project"}}') && fdw=$(docker inspect flightdeck -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}') && [ -n "$fdp" ] && [ -d "$fdw" ] &&
    fdenv=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}') && fdtok=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_TOKEN=//p') && fdauth=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_AUTH=//p') && fdnext=$(if grep -qs '^FD_AUTH=' /etc/flightdeck/compose.env; then sed -n 's/^FD_AUTH=//p' /etc/flightdeck/compose.env | tail -n 1; else printf '%s' "$fdauth"; fi) && if [ -z "$(printf '%s' "$fdtok" | tr -d '[:space:]')" ] && [ "$fdnext" != accounts ]; then echo '도는 서버의 FD_TOKEN 이 비었거나(공백뿐도) 못 읽었는데 다음 기동의 인증 단계(선택 파일의 FD_AUTH= 줄, 없으면 도는 서버의 값)가 accounts 가 아니다 - 그대로 올리면 공용 토큰 없이(무인증으로) 뜬다: 내리지 않는다, 멈추고 묻는다' >&2; false; fi &&
    fdrepos && export FD_TOKEN="$fdtok" && if [ -n "$fdauth" ] && ! grep -qs '^FD_AUTH=' /etc/flightdeck/compose.env; then export FD_AUTH="$fdauth"; else unset FD_AUTH; fi && p=$fdp w=$fdw && echo "도는 서버(새 셸에서 다시 줄 값): p='$p' w='$w' · 인증 단계: ${FD_AUTH:+새 셸에서 다시 줄 값 export FD_AUTH=}${FD_AUTH:-선택 파일이 정한다(셸로 넘기지 않는다)} · FD_TOKEN 은 이 셸에 읽어 두었다(출력하지 않는다 - 새 셸이면 「다시 돌 때」의 읽기 줄)"
}
sql() { fdc run --rm --no-deps --entrypoint psql migrate -X -v ON_ERROR_STOP=1 "$@"; }
srvsql() { fdc run --rm --no-deps -T --entrypoint sh flightdeck -c 'exec psql -X -v ON_ERROR_STOP=1 -d "$FD_DB" "$@"' sh "$@"; }
nodump() { if ! dumps=$(docker ps --filter label=com.docker.compose.service=db-backup --format '{{.Names}}(once={{.Label "com.docker.compose.oneoff"}})'); then echo 'docker ps 가 실패했다 - db-backup 컨테이너가 도는지 모른다: Docker 를 확인하고 다시 잰다' >&2; return 1; fi; if [ -n "$dumps" ]; then echo "db-backup 컨테이너가 돈다: $dumps - once=True 는 손으로 돌린 덤프다(끝나기를 기다렸다가 다시 잰다). once=False 는 서비스 컨테이너다(그 프로젝트에서 stop db-backup 한 뒤 다시 잰다)" >&2; return 1; fi; }
fdsamever() {
  fdsv=$(find "$1/server/internal/store/migrations" -maxdepth 1 -name '[0-9]*_*.sql' 2>/dev/null | sed -n 's|.*/0*\([0-9][0-9]*\)_[^/]*\.sql$|\1|p' | sort -n | tail -n 1)
  fdlv=$(sqlite3 -readonly "$HOME/.flightdeck/fd.db" 'SELECT MAX(version) FROM schema_version' 2>/dev/null) || fdlv=
  if [ -z "$fdsv" ] || [ "$fdsv" != "$fdlv" ]; then echo "자리($1)가 아는 SQLite 판(${fdsv:-못 읽었다})과 원장(~/.flightdeck/fd.db)의 판(${fdlv:-못 읽었다 - sqlite3 가 있어야 한다})이 같지 않다 - 그 자리의 compose 로 띄우면 서버보다 먼저 도는 migrate 가 원본을 그 판으로 올리거나 서버가 원장을 못 연다: 원장과 같은 판의 설치본 · 체크아웃 루트를 준다(README 「업그레이드: SQLite 원장을 Postgres 로」)" >&2; return 1; fi
}
fdlast() { cd "$HOME" && { [ -d flightdeck-sqlite-last ] || git clone https://github.com/Kweiza/flightdeck.git flightdeck-sqlite-last; } && cd flightdeck-sqlite-last && fdgs=$(git status --porcelain --untracked-files=all --ignored) && if [ -n "$fdgs" ]; then echo '~/flightdeck-sqlite-last 가 깨끗하지 않다(고친 · 추적 안 된 · 무시된 파일이 있다 - git status 로 본다) - 그 파일이 빌드 · 사본 올리기에 실린다: 아무것도 지우지 않고 선다. 손으로 옮기거나 지운 뒤 다시 돈다' >&2; false; fi && git fetch -q --tags origin && git checkout -q sqlite-last && [ "$(git rev-parse 'sqlite-last^{commit}')" = 777d366c2536867f6daa00f6675164613375fed6 ]; }
```

- `fdc` 는 선택 파일이 켜져 있으면(`/etc/flightdeck/compose.env`) 그것을 compose 의 env 파일로 준다(`COMPOSE_ENV_FILES`,
  `--env-file` 과 같다). `fd setup` 의 기동 · `fd-update` 스킬과 같은 판정이다. `FDC_ENV` 를 주면 그 파일을 대신 준다(업그레이드가
  켜기 전에 꺼 둔 파일로 돌린다). compose 파일(`compose.yaml` - 선택 파일의 `COMPOSE_FILE` 줄은 빈 덮개를 더 얹을 뿐이다)은
  compose 를 돌리는 디렉토리 기준이라 저장소(또는 플러그인 설치본)의 루트에서 돌린다. 서버 토큰(`FD_TOKEN`)은 셸 값(업그레이드 · 되돌리기는 `fdwhere` 가 도는 서버에서
  읽어 둔 값), 없으면 서버 토큰 파일 `~/.flightdeck/token` 이다 - 클라이언트 설정(`config.json`)은 읽지 않는다(이 머신의 세션 자격증명이라
  비었거나 옛 값일 수 있다). 사용자 id 는 `fd-update` 와 같게 채우고, 저장소 마운트
  (`FD_REPOS` …)는 지금처럼 셸에서 준다(`fdrepos`). 셸 값이 선택 파일보다 먼저고, 선택 파일을 주면 그 디렉토리의 `.env` 는
  안 읽는다.
- `fdc` 의 첫 줄은 `fd setup` 의 기동 · `fd-update` 와 같은 관문이다(글자까지 같다). 셋 가운데 하나면 처방을 내고 compose 를
  부르지 않는다: 선택 파일의 옛 자리에 파일이 남아 있다(아래 ★), 셸이 `FD_PG_INSTANCE` · `FD_PG_DATABASE` 를 준다(빈
  값도), 또는 셸이 `FD_PUBLISH_ADDR` 를 준다(빈 값도). 앞의 둘은 어느 원장(볼륨 · DB)인지를 정하는데 셸 값이 선택 파일보다 먼저라, 한 셸에서 준 값으로 옮기고 그 값이 빠진 새
  셸에서 이어 띄우면 다른 볼륨(빈 원장)을 고른다 - 그래서 선택 파일 한 곳에만 둔다(준비 4). `FD_PUBLISH_ADDR` 는 셸의 빈 값이
  기본값(모든 인터페이스)으로 접혀 선택 파일의 루프백 묶기를 말없이 푼다 - 그래서 역시 선택 파일에만 둔다(「계정 단계로 옮기기」 1). 관문 뒤는 `&&` 가 아니라
  `|| return` 이고 몸의 끝은 compose 한 줄이다 - zsh 는 몸이 `if … fi && …` 로 끝난 함수가 실패해도 그 함수를 부른 `set -e`
  덩이를 세우지 않는다(bash 는 세운다).
- `fdrepos` · `fdwhere` 는 서버가 돌 때만 읽는다. 시작에서 이 셸의 값(`FD_REPOS` … · `p` · `w`)부터 지우고, 못 읽으면(서버가
  내려갔다) 빈 채로 실패한다 - 앞서 다른 서버 · 다른 때에 읽은 값을 다음 덩이가 이어받지 않는다. `fdwhere` 는 조회(프로젝트 ·
  자리 · 마운트 · 서버 env)가 **모두** 성공한 뒤에야 값을 한꺼번에 둔다 - 하나라도 못 읽으면 다 빈 채다. 서버를 내린 뒤에는 끝 줄이 낸
  값을 다시 준다.
- `fdwhere` 는 도는 서버의 `FD_TOKEN` · `FD_AUTH` 도 이 셸에 읽어 둔다(`export`, 출력하지 않는다) - 내린 뒤 올리기(`fdc up`)가 그 서버와
  같은 토큰 · 인증 단계로 뜨게. `FD_TOKEN` 이 비었으면(공백뿐도 - 서버는 그 값으로 기동을 거절한다) 다음 기동의 인증 단계가 `accounts` 가
  아닐 때 선다 - 그대로 올리면 무인증으로 뜬다. 다음 기동의 단계는 도는 서버의 값이 아니라 선택 파일의 `FD_AUTH=` 줄(마지막 줄, 빈 값이면
  기본 `transition`), 그 줄이 없을 때만 도는 서버의 값이다 - 파일을 `transition` 으로 고친 되돌리기 · 빈 `FD_AUTH=` 줄도 내리기 전에 선다. `FD_AUTH` 는 값이 있고 선택 파일에 `FD_AUTH=` 줄이 없을 때만 싣는다 - 비었거나 그 줄이
  있으면 이 셸의 값을 지우고 선택 파일(없으면 기본 `transition`)이 정한다. 셸 값은 선택 파일보다 먼저라(빈 값도), 실으면 파일에
  고쳐 적은 단계를 도는 서버의 옛 값이 이긴다(`fd-update` 의 올리기와 같은 글자다). 인증 단계는 비밀이 아니라 끝 줄에 낸다(실었으면
  `export FD_AUTH=…`, 아니면 「선택 파일이 정한다」). 새 셸에서 이어 갈 때는
  서버가 도는 동안 `fdwhere` 를 다시 돌리거나, 내린 뒤면 아래 「다시 돌 때(새 셸)」의 읽기 줄로 준다.
- `fdc` 는 `up` · `config`(서버 설정을 렌더하는 두 명령)에서 `FD_TOKEN`(셸 값, 없으면 `~/.flightdeck/token`)이 비었고(공백뿐도)
  인증 단계가 `accounts` 가 아니면 compose 를 부르지 않고 무엇을 줄지 낸다 - 서버를 내린 뒤 새 셸에서 두 값 없이 `fdc up` 하면
  공용 토큰 없는 전환 단계(무인증 관리자)로 뜬다. 인증 단계는 compose 가 읽는 차례 그대로 셸의 `FD_AUTH`(빈 값도), 없으면 선택
  파일(`FDC_ENV` 가 고른 꺼 둔 파일도)의 `FD_AUTH=` 줄이다 - `fdwhere` 가 그 줄이 있어 셸로 넘기지 않은 계정 단계도 지난다. `ps` · `down` · `run` · `build` 따위는 그대로 부른다.
- 마운트는 docker 가 낸 출력 **한 줄을 경로 하나로** 읽어 차례대로 슬롯에 넣는다 - 공백이 든 경로(`/repos/team one`)도 한
  경로다. 공백으로 가르는 `set -- $(…)` 는 그 경로를 둘로 갈라 없는 경로 둘을 붙인다. 줄이 넷을 넘으면(슬롯은 넷이다) 다섯째부터
  조용히 빠지므로 읽기가 선다. `fd-update` 의 갱신 사슬이 이 두 함수의 조회 줄을 글자 그대로 쓴다(시험이 맞댄다).
- 비밀번호는 공백 · 역빗금 · 콜론이 없는 인쇄 가능한 ASCII 여야 한다. 같은 파일을 서버(pgx)와 매일 덤프(libpq)가 읽는데
  두 구현이 그 밖의 글자를 다르게 푼다. `db-roles` 가 어긋난 줄을 줄 번호와 함께 거절한다(비밀번호는 안 낸다).
- DB · 계정 이름을 바꾸면(`FD_PG_DATABASE` · `FD_PG_SERVER_USER` · `FD_PG_BACKUP_USER`, 선택 파일에) pgpass 의 줄도 같이
  바꾼다.
- `fdsamever <자리>` 는 그 자리(설치본 · 체크아웃의 루트)가 아는 SQLite 판(`server/internal/store/migrations` 의 마지막 증분 번호)과
  원장(`~/.flightdeck/fd.db`)의 판(`schema_version` - `sqlite3 -readonly` 로 읽기만 한다)이 같은지 잰다. 다르거나 못 재면 선다 - SQLite
  판의 compose 는 서버보다 먼저 migrate 를 돌려 원장을 그 판까지 올리므로, 옛 판을 다시 띄우는 자리(업그레이드 머리의 복구 ·
  「켜기 전에 섰을 때」의 나)가 원장과 같은 판이어야 원본이 그대로다. 증분 번호만 맞댄다(같은 번호의 다른 커밋은 가르지 않는다).
  `fdlast` 는 마지막 SQLite 판(태그 `sqlite-last`)의 체크아웃 `~/flightdeck-sqlite-last` 를 받고(있으면 다시 받지 않고 태그만 읽는다)
  태그가 그 커밋인지 확인한 뒤 그 자리로 옮긴다 - 셸의 자리를 바꾸므로 부분 셸에서 부른다. 있던 체크아웃의 작업 트리가 깨끗하지
  않으면(`git status` 에 고친 · 추적 안 된 · 무시된 파일 - compose · 증분을 고친 자국도) 아무것도 지우지 않고 선다 - 태그의 커밋이
  맞아도 그 파일이 빌드 · 사본 올리기에 실린다. 그 판은 사본만 올리는 데 쓴다(「원장이 이관 판(22)이어야 한다」) - 원장이 22 가
  아니면 서버로 띄우지 않고, 원본을 22 로 올려도 된다고 고른 복구(업그레이드 머리의 `raise_original=yes`)만 그 판으로 띄워 원본을
  올린다.

★ **선택 파일 · pgpass · 덤프를 서버 마운트 밖에 둔다.** 서버는 같은 uid 로 `FD_REPOS`(기본 홈 전체)를 읽기 전용으로,
`~/.flightdeck` 를 읽고 쓰게 붙인다. 홈 안에 두면 `0600` 이어도 서버가 덤프 계정의 비밀번호와 원장 전체의 덤프를 읽고,
`~/.flightdeck` 안의 선택 파일은 서버가 고쳐 쓸 수 있다 - 다음 갱신(사람이, 때로 root 로 돌린다)이 그 덮개 · 시크릿 자리를
믿는다. 그래서 compose 는 pgpass · 덤프 자리에 기본값을 두지 않는다(비면 `up` 이 그 변수 이름을 대고 선다). `FD_REPOS` 를
`/` · `/etc` · `/var` 로 넓히지 않는다. 선택 파일의 옛 자리 `~/.flightdeck/compose.env` 에 파일이 남아 있으면 `fd setup` 의
기동 · `fd-update` · `fdc` 가 옮기는 명령을 내고 멈춘다.

**띄우기** - 빈 원장으로 새로 시작할 때. 선택 파일을 켜고 띄운다.

```bash
mv -n /etc/flightdeck/compose.env.off /etc/flightdeck/compose.env && [ ! -e /etc/flightdeck/compose.env.off ] &&
  fdc up -d --build && fdc ps -a
curl -s localhost:7420/healthz
```

`ps -a` 에서 `db` · `flightdeck` · `db-backup` 은 healthy, `migrate` · `db-roles` 는 `Exited (0)` 이고, `/healthz` 의 `db_ok` ·
`db_locale_ok` 가 true 면 된 것이다. 빈 원장이면 `migrate` 가 기준선부터 깐다. **SQLite 원장을 들고 옮기려면** 이렇게 띄우지
말고 아래 「업그레이드: SQLite 원장을 Postgres 로」를 따른다 - `~/.flightdeck/fd.db` 가 이관 표지 없이 남아 있으면 이렇게 띄운
`migrate` 가 거절한다(이관을 거치지 않은 새 원장).

**관리 명령**은 `migrate` 서비스로 한다. 원장(`/data`) · 덤프 자리(`/backups`) · psql · pg_dump · pg_restore 가 그 안에 있고,
초사용자로 소켓에 붙는다. `--no-deps` 는 `db` 가 떠 있을 때 쓴다. 판 · 증분 계획은 `fdc run --rm --no-deps migrate selfcheck`
다. 준비 5 가 셸 설정에 둔 셋을 쓴다: `sql` 은 초사용자 psql, `srvsql` 은 서버 계정으로 서버의 원장(서버의 `FD_DB` 그대로)에 붙는
psql(SQL 은 표준 입력), `nodump` 는 `db-backup` 컨테이너가 하나도 안 도는지 잰다(`docker ps` 가 실패하면 「안 돈다」로 읽지
않고 선다).

- **손으로 `fd migrate` · 되살리기를 돌리기 전에는 매일 덤프를 멈추고 손으로 돌린 덤프까지 끝났는지 본다**:
  `fdc stop db-backup && nodump`. pg_dump 는 끝날 때까지 모든 표의 잠금을 쥐고, 판을 올리는 DDL 은 그 잠금을
  lock_timeout(5초) 안에 못 얻으면 실패한다. `fdc up` 이 migrate 를 다시 만들 때(새 이미지 · 설정)는 compose 가 매일 덤프를
  먼저 멈췄다가 migrate 가 성공한 뒤 다시 띄운다(`depends_on` 의 `restart: true`). `run` 과 `up --no-deps migrate` 에는 그것이
  없고, `stop` 도 `restart: true` 도 서비스의 컨테이너만 멈춘다 - `fdc run --rm db-backup once` 로 손으로 돌린 덤프는 그대로
  돈다(`down` 도 남긴다). `nodump` 가 서면 그 줄이 대는 컨테이너를 본다: 손으로 돌린 덤프는 끝나기를 기다리고, 서비스
  컨테이너면 그 프로젝트(다른 판의 자리일 수 있다)에서 멈춘다.
- **비밀번호를 바꾸려면** 두 pgpass 파일을 **제자리에서** 고치고(새 파일로 바꿔 끼우면 붙어 있는 컨테이너에서 파일이
  사라진다) `fdc up -d --build --force-recreate --no-deps db-roles flightdeck db-backup` 한다. 서버는 기동 때 한 번 읽는다.

★ **SQLite 로 뜨는 길은 없다.** 이 판의 `compose.yaml` 은 Postgres 배치 하나라, 선택 파일 없이 띄우면(`docker compose up`,
꺼 둔 채의 `fdc up`) SQLite 로 뜨는 대신 렌더가 pgpass 자리(`FD_PG_SERVER_PGPASS_HOST`)를 대고 선다 - compose 는 설정이 안 서면
컨테이너를 하나도 바꾸지 않는다. 그렇게 섰으면 선택 파일이 켜져 있는지 보고 `fdc up -d --build` 로 다시 띄운다. 원장 자리
(`~/.flightdeck`)에 이관 표지(`fd.db.moved-to-postgres`) 없는 `fd.db` 가 남아 있으면 `migrate` · 서버가 거절한다(이관 판까지만
까는 `--to 22` 는 받는다 - 업그레이드 4). 그 표지는 업그레이드가 옮긴 사본을 Postgres 원장과 맞댄 뒤에 남긴다. 표지를 손으로
지우는 것은 아래 「켜기 전에 섰을 때」(양쪽 서버를 내린 채 맞댄 뒤 옛 판으로 돌아갈 때)뿐이다.

### 업그레이드: SQLite 원장을 Postgres 로

SQLite 판에서 쌓은 원장을 들고 Postgres 원장으로 넘어가는 절차다. 옮기는 동안 서버는 내려가 있다. 이 판은 SQLite 원장을 열지
않으므로 옮기는 것은 원장의 일관 사본이다: 옛 서버를 내리고, 이 기계의 `sqlite3` 로 사본을 뜨고, 판이 낮으면 **사본만** 올리고,
빈 Postgres 원장에 옮기고, 따로 맞대 본 뒤에야 새 서버를 띄운다. 원본(`~/.flightdeck/fd.db`)은 읽기만 한다. 서버가 Postgres 에
쓰기 시작한 뒤에는 SQLite 로 돌아가는 길이 없다 - 복구는 Postgres 안에서 한다(아래 「옮긴 뒤 되돌리기」).

**SQLite 원장이면 `/fd-update` 를 돌리지 않고 이 절을 따른다.** 이 판의 `/fd-update` 는 도는 서버가 SQLite 원장이면 내리기 전에
서지만, 설치된 옛 판(0.64 이하)의 스킬은 그것을 모른다 - 옛 서버를 내린 뒤 이 판의 compose 로 띄우려다 렌더(pgpass 자리)에서 서고
서버 없이 남는다. 이미 그렇게 내려갔으면 옛 서버를 **원장과 같은 SQLite 판**으로 다시 띄운 뒤 이 절을 처음부터 한다. ★ **다른 판으로
띄우지 않는다** - SQLite 판의 compose 는 서버보다 먼저 migrate 를 돌려 원본(`~/.flightdeck/fd.db`)을 그 판까지 올린다(마지막 SQLite 판
`sqlite-last` 로 띄우면 22 로 오르고, 옛 판은 그 원장을 못 연다). 아래 줄은 `o` 에 준 자리가 원장과 같은 판일 때만 그 자리에서
띄운다(준비 5 의 `fdsamever` · `fdc` 를 쓴다 - 준비는 아무것도 띄우지 않으니 먼저 둔다). `o` 는 내려간 판의 플러그인 설치본 자리이고,
지워졌으면 그 판의 체크아웃이다: SQLite 판 N 은 증분 N+1 을 더한 커밋의 바로 앞 커밋이고, 판 22 면 `sqlite-last` 그 자체다(`fdlast` 가
받는 `~/flightdeck-sqlite-last`). 판 21 이면
`(fdlast && git worktree add ../flightdeck-sqlite-21 "$(git log -1 --format=%H --diff-filter=A sqlite-last -- 'server/internal/store/migrations/022_*')^")`
로 받고 `o=~/flightdeck-sqlite-21` 을 준다(다른 판이면 두 숫자를 바꾼다). 내리기 전에 저장소 마운트를 좁혀 두었으면 같은 `FD_REPOS` … 를
셸에 주고 돈다(토큰은 셸의 `FD_TOKEN`, 없으면 서버 토큰 파일이다).

```bash
( set -eu
  if [ ! -s "$HOME/.flightdeck/fd.db" ]; then echo '원본 원장(~/.flightdeck/fd.db)이 없거나 비었다 - 옛 판의 migrate 가 그 자리에 새 원장을 만들고 서버가 빈 원장으로 뜬다: 원본을 제자리에 둔 뒤 다시 돈다' >&2; exit 1; fi
  if [ "${raise_original-}" = yes ]; then fdlast || exit 1; o=$PWD; else : "${o:?원장과 같은 SQLite 판의 설치본 루트를 o 에 준다}"; fdsamever "$o" || exit 1; fi
  cd "$o"; fdc up -d --build; fdc ps -a
)
```

같은 판을 구하지 못하면(판 15 이하는 이 저장소 이력에 없다) 원본을 22 로 올려도 된다고 **고를 때만** `raise_original=yes` 를 주고 위
줄을 돈다 - `o` 대신 `fdlast` 의 체크아웃에서 띄우고, 그 판의 migrate 가 원본을 22 로 올린다(올리기 전 원본을 옆에
`fd.db.bak-<시각>` 으로 남긴다). 어느 쪽이든 원본(`~/.flightdeck/fd.db`)이 없거나 비었으면 띄우기 전에 선다 - 옛 판의 migrate 가 그
자리에 새 원장을 만든다. 그 뒤의 옛 판은 `sqlite-last` 다 - 「켜기 전에 섰을 때」의 나 도 그 자리(1 이 읽는 `w`)에서 띄운다.

**원장이 이관 판(22)이어야 한다.** 이관은 표 · 칸이 마지막 SQLite 판(22)과 같은 판만 받는다 - 20 은 19 에 계정 표와 행위자
칸을 더하고 옛 행을 소유자 계정에 귀속했고, 21 은 20 에 표 하나(`password_reset`)를 더했고, 22 는 21 에 항목의 담당자 · 띄운 세션 칸을 더하고 사람 차례 항목에 담당자를
채웠다(셋 다 인덱스만 더한 것이 아니라 범위가 한 판이다). 이 판은 SQLite 원장을 올리지 못한다 - 더 옛 판이면 5 의 예행이 사본의
판을 대며 선다. 그때는 덩이 밖에서 **사본만** 마지막 SQLite 판(태그 `sqlite-last` - 0.64.1, SQLite 사본을 22 까지 올리는 마지막 판)의
fd 로 올리고 덩이를 다시 붙여 넣는다(Go 가 든다). `sqlite-last` 는 여기서 사본을 올리는 데만 쓴다 - 원장이 22 가 아니면 기본으로는
서버로 띄우지 않고, 원본을 22 로 올려도 된다고 고른 복구(위의 `raise_original=yes`)만 그 판으로 띄워 원본을 올린다. 아래 줄은
준비 5 의 `fdlast` 로 그 판의 체크아웃을 받아 확인하고 부분 셸에서 돈다 - 이 셸의 자리를 바꾸지 않으므로 같은
자리(저장소 또는 이 판의 설치본 루트)에서 덩이를 다시 붙여 넣는다. 다시 붙여 넣은 덩이는 올린 사본을 다시 뜨지 않는다. 원본은 옛 판
그대로 남아 옛 판이 계속 연다.

```bash
( set -eu; fdlast || exit 1; cd server; go run ./cmd/fd migrate --db ~/.flightdeck/fd-move.db )
```

**옮기기 직전에 원본 원장 전체(닫힌 카드 포함)의 담당자 없는 사람 차례 행을 센다 - 0 이어야 한다.** 옛 서버가 아직 떠 있을 때
(1 을 돌리기 전) `docker exec flightdeck fd admin board-convention --dry-run` 의 끝 줄
「바꾸기 전 원장의 담당자 없는 사람 차례 행(닫힌 카드 포함): N」의 N 이다. 그 위 줄 「남은 열린 카드」의 수는 가상 적용 뒤의 열린 카드라 이 확인에 쓰지 않는다 - 0 이어도 원장에 그 행이
남아 있을 수 있다. Postgres 원장의 트리거(사람 차례에는 담당자가 있어야 한다)가 그런 행의 INSERT 를 막아 5 의 예행에서 선다.
미리 보기가 담당자 거절(소유자 계정이 꺼졌다 · 소유자 기록이 없다)로 1 로 끝나도 이 줄은 거절 사유와 안내 다음 끝 줄에 나온다 - 아래 이관
명령도 같은 거절로 서니 그 안내대로 먼저 푼다.
0 이 아니면: 계정이 하나도 없으면 `fd admin bootstrap` 으로 첫 관리자를 만들고, `docker exec flightdeck fd admin board-convention` 으로
열린 카드의 담당자를 채운 뒤 같은 미리 보기로 다시 센다. 그래도 0 이 아니면 남은 것은 닫힌 카드다(이관 명령은 열린 카드만 바꾼다) -
옮기지 말고 멈추고 묻는다. 떠 있는 서버가 그 명령 · 줄이 없는 옛 판(0.63 이하 - 원장 판 21 이하)이면 이 확인을 건너뛴다 - 세려고 옛
서버를 다른 판으로 다시 띄우지 않는다(그 판의 migrate 가 원본을 올린다, 위). 그 원장은 사본만 올릴 때(5 가 판을 대며 선 뒤 위 한 줄)
판 22 의 증분이 사람 차례(`status:human`) 행의 빈 담당자를 소유자 계정으로 채우고(소유자가 있을 때), 그래도 남은 행은 5 의 예행이
Postgres 원장의 트리거로 거절한다 - 그때는 아무것도 커밋되지 않았고 원본도 그대로니 멈추고 묻는다.

**0 은 준비, 1 은 이 셸에 값을 읽고, 2-8 은 덩이 하나다.** 0 은 「Postgres 로 띄우기」의 준비 1-5(볼륨 · 자리 · pgpass · 꺼 둔
선택 파일 · 셸 함수)다 - 켜지도 띄우지도 않는다. 이 기계에 `sqlite3` **3.28.0 이상**이 있어야 한다(3 이 읽기 전용 원본을 `VACUUM INTO` 로 떠 사본을 만든다 - 읽기 전용 원본의
`VACUUM INTO` 는 3.28.0 부터다. 없거나 낮으면 덩이가 옛 서버를 내리기 전, 2 앞에서 판을 재고 선다). 3 · 6 은 원본의 지문을 `openssl` 로 잰다(준비 3 이 쓰는 그것). 1 은 도는 서버의 compose 프로젝트 · 자리와 저장소 마운트를 이 셸에 읽는다.
서버를 내리면 못 읽으므로 1 의 끝 두 줄이 새 셸에서 다시 줄 값이다(아래 「다시 돌 때」). 덩이는 `set -eu` 를 건 부분 셸이라
어느 명령이든 실패하면 그 자리에서 덩이째 서고 뒤 단계는 돌지 않는다 - 옛 서버를 못 내렸는데 옮기거나, 대조가 섰는데
원장 자리에 표지를 남기거나 선택 파일을 켜는 일이 없다. 마지막으로 나온 「n 끝」 줄이 선 자리다. 사유를 고친 뒤 같은 덩이를 다시
붙여 넣으면 된 단계를 건너뛴다(사본 옆 표지가 남았으면 2-5, 선택 파일이 켜졌으면 2-6). **저장소(또는 이 판의 플러그인 설치본)
루트에서 돌린다.**

```bash
fdwhere
```

```bash
( set -eu
  on=/etc/flightdeck/compose.env; off=$on.off; d=$HOME/.flightdeck
  copy=$d/fd-move.db; cmark=$copy.moved-to-postgres; mark=$d/fd.db.moved-to-postgres
  srcprint() { for f in fd.db fd.db-wal; do if [ -s "$d/$f" ]; then n=$(wc -c < "$d/$f") && h=$(openssl dgst -sha256 < "$d/$f") || return 1; printf '%s %d %s\n' "$f" "$n" "$(printf '%s\n' "$h" | sed 's/.* //')"; else printf '%s -\n' "$f"; fi; done; }
  srcsame() { was=$(cat "$1") && now=$(srcprint) && [ "$now" = "$was" ]; }
  srvgone() { names=$(docker ps -a --format '{{.Names}}') || return 1; if printf '%s\n' "$names" | grep -qx flightdeck; then echo "$1: 서버 컨테이너(flightdeck)가 남았다 - 그 프로젝트에서 내린 뒤 다시 돈다" >&2; return 1; fi; }
  : "${FD_REPOS:?1 을 먼저 돌린다(새 셸이면 1 의 끝 두 줄을 다시 준다)}"
  unset FDC_ENV
  if grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on" && [ ! -e "$mark" ]; then
    echo "선택 파일($on)이 켜져 있는데 원장 자리의 이관 표지($mark)가 없다 - 옮기기 전이면 꺼 둔 이름($off)으로 돌리고 다시 돈다" >&2; exit 1
  fi
  if ! grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then
    if [ -e "$mark" ] && [ ! -e "$cmark" ]; then
      echo "원장 자리에 이관 표지($mark)가 있는데 사본 표지($cmark)가 없다 - 옛 판의 덩이로 옮기다 섰다: 이 판의 덩이로 잇지 않는다(「켜기 전에 섰을 때」의 「옛 판의 덩이로 옮기다 섰으면」)" >&2; exit 1
    fi
    if [ ! -e "$cmark" ]; then
      : "${p:?1 을 먼저 돌린다}" "${w:?1 을 먼저 돌린다}"
      if [ ! -e "$copy" ]; then
        sv=$(sqlite3 -version 2>/dev/null | sed -n '1s/^\([0-9][0-9]*\.[0-9][0-9]*\)\..*/\1/p') || sv=
        if [ -z "$sv" ] || ! printf '%s\n' "$sv" | awk -F. '{ exit !($1 > 3 || ($1 == 3 && $2 >= 28)) }'; then
          echo "이 기계의 sqlite3 가 없거나 3.28.0 보다 낮다(${sv:-없다}) - 3 이 그것으로 읽기 전용 원본의 일관 사본을 뜨는데(VACUUM INTO), 읽기 전용 원본은 3.28.0 부터 받는다: 설치 · 갱신한 뒤(Debian · Ubuntu 는 sudo apt-get install sqlite3, macOS 는 기본으로 있다) 다시 붙여 넣는다. 아직 아무것도 바꾸지 않았다" >&2; exit 1
        fi
      fi
      : '2. 옛 판의 자리에서 내리고, 그 프로젝트의 컨테이너가 하나도 안 남았는지(손으로 돌린 run 컨테이너도), 어느 프로젝트에도
         서버 컨테이너(flightdeck)가 없는지 본다.'
      (cd "$w" && fdc -p "$p" down)
      left=$(docker ps -aq --filter label=com.docker.compose.project="$p")
      if [ -n "$left" ]; then echo "옛 판의 프로젝트($p)에 컨테이너가 남았다 - 그 자리에서 내린 뒤 다시 돈다" >&2; exit 1; fi
      srvgone 2 || exit 1
      echo "2 끝: 내렸다"
      : '3. 원장의 일관 사본(fd-move.db)을 뜬다 - 첫 줄에서 서버 컨테이너가 없는지 다시 본다. sqlite3 를 읽기 전용(-readonly)으로 열어
         VACUUM INTO 로 뜬다: fd.db-wal 에만 있는 커밋까지 담고(cp 는 그것을 잃는다), 원본(fd.db · fd.db-wal)은 바꾸지 않는다(읽기
         전용 연결은 닫으며 체크포인트하지 않는다). 반쯤 쓴 사본을 남기지 않게 .part 로 뜬 뒤 옮긴다. 원본의 지문(크기 · sha256 - 없는
         파일과 0 바이트 파일은 같은 「-」다: 읽기 전용 연결이 빈 fd.db-wal 을 남겨도 쓴 것이 아니다)을 뜨기 앞과 뒤 두 번 재 같을 때만 사본과 그 지문(fd-move.db.source)을 확정한다 - 다르면(뜨는 동안 누가 원본에 썼다) 사본을
         버리고 선다. 6 이 원장 자리에 표지를 남기기 직전에 원본을 그 지문과 다시 맞댄다. 사본이 이미 있으면 다시 뜨지 않는다 -
         sqlite-last 로 올린 사본을 덮지 않는다. 다만 원본이 그 지문과 다르면(사본을 뜬 뒤 옛 서버가 원본에 썼다) 선다.'
      srvgone 3 || exit 1
      if [ -e "$copy" ]; then
        if ! srcsame "$copy.source"; then echo "3: 원본(fd.db · fd.db-wal)이 사본($copy)을 뜬 때의 지문($copy.source)과 다르거나 못 쟀다 - 사본을 뜬 뒤 옛 서버가 원본에 썼거나 사본의 때를 모른다: 사본과 그 옆 파일(fd-move.db*)을 옆 이름으로 옮기고 다시 붙여 넣는다(3 이 새로 뜬다)" >&2; exit 1; fi
        echo "3 끝: 사본이 이미 있다 - 다시 뜨지 않는다"
      else
        if [ ! -f "$d/fd.db" ]; then echo "3: 원장($d/fd.db)이 없다 - 옮길 SQLite 원장이 없으면 이 절차가 아니다(「Postgres 로 띄우기」의 띄우기)" >&2; exit 1; fi
        rm -f "$copy.part" "$copy.source.part"
        srcprint > "$copy.source.part"
        (cd "$d" && sqlite3 -readonly fd.db "VACUUM INTO 'fd-move.db.part'")
        if ! srcsame "$copy.source.part"; then rm -f "$copy.part" "$copy.source.part"; echo '3: 사본을 뜨는 동안 원본(fd.db · fd.db-wal)의 지문이 바뀌었거나 다시 재지 못했다 - 누가 원본에 썼다(서버 · 다른 프로세스): 사본을 버리고 선다. 쓴 것을 멈춘 뒤 다시 붙여 넣는다(3 이 새로 뜬다)' >&2; exit 1; fi
        mv "$copy.source.part" "$copy.source"; mv "$copy.part" "$copy"
        echo "3 끝: 사본을 떴다"
      fi
      : '4. 꺼 둔 선택 파일로 이 판의 이미지를 짓고, 선택 파일이 고르는 Postgres 원장이 비었는지 잰 뒤 이관 판까지만 깐다(기준선과
         그 위 증분 - 판 22 에서 멈춘다). db 가 같이 뜬다. 행이 있거나 번호를 낸 원장이면(앞 실행이 옮겼다 · 다른 원장을 골랐다) 판을
         바꾸지 않고 선다.'
      export FDC_ENV="$off"; [ -f "$FDC_ENV" ]
      fdc build
      if ! fdc run --rm migrate migrate --to 22 --require-empty; then
        echo '4 가 섰다 - 「대상이 비어 있지 않다」면 앞 실행의 5 가 표지 없이 커밋했거나 선택 파일의 배포 이름(FD_PG_INSTANCE · FD_PG_DATABASE)이 쓰던 원장을 고른다: 다시 옮기지 말고 「켜기 전에 섰을 때」의 가 로 잰다. 그 밖이면 사유를 고치고 다시 붙여 넣는다' >&2; exit 1
      fi
      echo "4 끝: 이관 판까지 깔았다"
      : '5. 예행 → 사본을 옮긴다. 옮기기가 커밋한 뒤 사본 옆에 이관 표지(fd-move.db.moved-to-postgres)를 남긴다. 표지가 없으면 선다.'
      if ! fdc run --rm --no-deps migrate migrate import-sqlite --from /data/fd-move.db --dry-run; then
        echo '5 의 예행이 섰다 - 「대상이 비어 있지 않다」면 앞 실행이 커밋했을 수 있다(표지 없이 끊겼다): 다시 옮기지 말고 「켜기 전에 섰을 때」의 가 로 잰다. 「원본이 SQLite 판 … 이다」면 「원장이 이관 판(22)이어야 한다」대로 사본만 올리고 다시 붙여 넣는다' >&2; exit 1
      fi
      if ! fdc run --rm --no-deps migrate migrate import-sqlite --from /data/fd-move.db; then
        echo "5 의 옮기기가 섰다 - 위 줄이 「커밋했다」고 했으면 다시 옮기지 말고 이 기계에서 사본 옆에 표지부터 남기고 덩이를 다시 붙여 넣는다: touch '$cmark' (위 줄이 대는 /data/… 는 컨테이너 안 자리다 - 이 기계의 ~/.flightdeck 다). 그 줄 없이 끊겼으면 다시 붙여 넣기 전에 「켜기 전에 섰을 때」의 가 로 잰다. 그 밖이면 사유를 고치고 다시 붙여 넣는다" >&2; exit 1
      fi
      [ -e "$cmark" ]
      echo "5 끝: 옮겼다"
    fi
    : '6. 꺼 둔 선택 파일로 사본과 Postgres 원장을 따로 맞댄다(verify) - 둘 다 이관 판(22)이고 맞아야 한다. 맞은 뒤에만 원장 자리에
       이관 표지를 남기고(원본이 3 의 지문과 다르면 남기지 않고 선다), 접속 계정을 만들고 재고(db-roles), 서버 계정으로 서버의
       원장에 붙어 본다 - 옮긴 표가 읽히고 TEMPORARY 권한이 없어야 한다. 대조가 서면 계정도 원장 자리의 표지도 그대로 둔다 -
       db-roles 앞의 migrate 가 맞지 않은 원장을 이 판까지 올리고 계정을 바꾸며(이관 판 위로는 인덱스 · 이관 밖의 빈 새 표 · 기존 표의
       NULL 칸만 더하므로 7 은 오른 원장도 사본과 맞댄다 - 새 표는 있고 비었는지만, 새 칸은 모양 그대로 모두 NULL 인지만 잰다), 원장 자리에 표지가 없으면 그 migrate 가 남은 fd.db 를 옮기지 않은 원장으로 보고 선다.'
    export FDC_ENV="$off"; [ -f "$FDC_ENV" ]
    fdc build
    if ! fdc run --rm migrate migrate verify --from /data/fd-move.db; then
      echo '6: 사본과 Postgres 원장이 이관 판(22)에서 맞지 않거나 못 쟀다(위 줄) - 계정을 만들지 않고 원장 자리에 표지도 남기지 않고 선다. 위 줄이 원본이나 대상의 판을 대면 옛 판에서 옮기다 선 원장이다: 이 판으로 잇지 않고 「켜기 전에 섰을 때」의 「옛 판의 덩이로 옮기다 섰으면」대로 한다. 그 밖이면 같은 절의 가 로 잰다' >&2; exit 1
    fi
    if ! srcsame "$copy.source"; then echo "6: 원본(fd.db · fd.db-wal)이 사본을 뜬 때의 지문($copy.source)과 다르거나 못 쟀다 - 사본을 뜬 뒤 옛 서버가 원본에 썼으면 Postgres 원장은 그 쓰기를 모른다: 원장 자리에 표지를 남기지 않고 선다(「켜기 전에 섰을 때」의 나 로 옛 판에 돌아간 뒤 다시 옮긴다)" >&2; exit 1; fi
    touch "$mark"
    fdc up -d --build db-roles
    [ "$(docker wait "$(fdc ps -aq db-roles)")" = 0 ]
    srvsql <<'SQL'
SELECT current_user AS 계정, current_database() AS 원장, (SELECT count(*) FROM item) AS 항목, (SELECT count(*) FROM judgment) AS 판단;
SELECT 1 / (NOT has_database_privilege(current_database(), 'TEMPORARY'))::int AS temp_권한_없음;
SQL
    echo "6 끝: 맞댔고 계정이 맞다"
  fi
  : '7. 선택 파일이 고르는 Postgres 원장을 사본과 맞댄 뒤에만 켜고 띄운다 - 새 셸에서 이어도 띄우기 전에 다시 맞댄다.
     만들기만 하고 돌지 못한 서버 컨테이너(8 의 up 이 서버를 띄우기 전에 섰다)는 원장에 쓴 적이 없으니 맞댄다. 이 자리의 서버가
     이미 돌았으면(8 이 띄운 뒤 섰다) 서버가 쓴 원장이라 사본과 맞대지 않고, 그 서버와 db 를 만든 설정(compose 의 config-hash
     라벨)이 지금 선택 파일 · 저장소 마운트로 렌더한 설정과 같은지 본다 - 같아야 8 의 up 이 그 둘을 다시 만들지 않고 같은 볼륨 ·
     같은 DB 로 띄운다. 켠 선택 파일은 이 뒤의 갱신 · 재기동이 Postgres 로 띄운다.'
  srv=$(fdc ps -aq flightdeck); st=
  if [ -n "$srv" ]; then st=$(docker inspect -f '{{.State.Status}}' "$srv"); fi
  if [ -z "$srv" ] || [ "$st" = created ]; then
    fdc run --rm migrate migrate verify --from /data/fd-move.db
  else
    for s in db flightdeck; do
      c=$(fdc ps -aq "$s")
      if [ -z "$c" ]; then echo "7: 서버가 돌았는데 이 자리에 $s 컨테이너가 없다 - 서버가 쓴 원장을 재지 못한다: 멈추고 묻는다" >&2; exit 1; fi
      l=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.config-hash"}}' "$c"); h=$(fdc config --hash "$s")
      if [ "$h" != "$s $l" ]; then echo "7: 이 자리에서 돈 $s 컨테이너를 만든 설정이 지금 선택 파일 · 저장소 마운트 · 토큰으로 렌더한 설정과 다르다 - 8 이 다른 원장(볼륨 · DB)이나 다른 마운트로 다시 만들 수 있어 띄우지 않는다: 그 서버를 띄운 때의 선택 파일과 1 의 끝 두 줄을 그대로 주고 다시 붙여 넣는다(무엇이 다른지는 docker inspect $c 와 fdc config $s 로 본다)" >&2; exit 1; fi
    done
    echo "7: 이 자리의 서버가 이미 돌았다 - 서버가 쓴 원장이라 맞대지 않고, 그 서버 · db 를 만든 설정이 지금과 같다"
  fi
  if ! grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then
    : '켠다. SQLite 원장의 선택 파일(계정 단계 줄)이 있으면 꺼 둔 파일이 그 줄을 다 담을 때만 바꿔 끼운다 - 준비 4 가 그 줄을 잇는다.'
    left=$(grep -svxF -f "$off" "$on" || :)
    if [ -n "$left" ]; then keys=$(printf '%s\n' "$left" | sed 's/=.*//' | sort -u | tr '\n' ' '); echo "7: 선택 파일($on)에 꺼 둔 파일($off)에 없는 줄이 있다 - 켜면 그 줄을 잃는다: 그 줄을 $off 에 고쳐 적고(같은 키 줄은 하나로) 다시 붙여 넣는다 - 그 줄의 키(값은 그 파일에서 본다): $keys" >&2; exit 1; fi
    mv -f "$off" "$on"; [ -e "$on" ]; [ ! -e "$off" ]
  fi
  unset FDC_ENV
  echo "7 끝: 선택 파일이 켜졌다"
  : '8. Postgres 원장으로 띄운다. 「8 끝」 뒤에 건강 확인을 따로 한다 - 띄운 서비스(flightdeck)의 실제 엔드포인트로 묻는다: 게시
     주소 · 포트는 compose 의 port 로 읽고(모든 인터페이스면 127.0.0.1), 렌더(compose config)의 FD_TLS 가 files 면 https 다. https 는
     서버 인증서 파일(FD_TLS_CERT)을 컨테이너에서 꺼내 그것을 믿을 CA 로 주고(--cacert - 검증을 끄지 않는다) 그 DNS 이름으로 그
     주소에 붙는다. 꺼내지 못하거나 DNS 이름이 없으면 「TLS 확인 건너뜀」 한 줄로 끝난다. /healthz 를 받을 때까지 몇 초 기다리고
     (환경 프록시 · ~/.curlrc 를 타지 않는다), 닿지 못하거나 db_ok · db_locale_ok 가 true 가 아니면 덩이가 0 아닌 코드로 끝난다
     (8 은 이미 끝났다 - 덩이를 다시 붙여 넣지 않는다).'
  fdc up -d --build
  fdc ps -a
  echo "8 끝: Postgres 원장으로 띄웠다(기동 요청)"
  if ! hp=$(fdc port flightdeck 7420) || ! hcfg=$(fdc config --format json); then echo '건강 확인: 띄운 서버의 게시 주소(compose port)나 렌더(compose config)를 읽지 못했다 - fdc ps -a 와 fdc logs flightdeck 로 본다(8 은 끝났다 - 덩이를 다시 붙여 넣지 않는다)' >&2; exit 1; fi
  hh=${hp%:*}; hn=${hp##*:}
  case "$hh" in ''|0.0.0.0|'[::]') hh=127.0.0.1 ;; esac
  htls=$(printf '%s\n' "$hcfg" | sed -n 's/.*"FD_TLS": *"\([^"]*\)".*/\1/p' | head -n 1)
  hu=http://$hh:$hn/healthz; hca=; set --
  if [ "$htls" = files ]; then
    hcrt=$(printf '%s\n' "$hcfg" | sed -n 's/.*"FD_TLS_CERT": *"\([^"]*\)".*/\1/p' | head -n 1); hca=$(mktemp); hcn=
    if [ -n "$hcrt" ] && fdc cp "flightdeck:$hcrt" "$hca" >/dev/null 2>&1; then hcn=$(openssl x509 -in "$hca" -noout -text 2>/dev/null | sed -n 's/.*DNS:\([^,]*\).*/\1/p' | head -n 1) || hcn=; fi
    if [ -z "$hcn" ]; then rm -f "$hca"; echo "건강 확인: TLS 확인 건너뜀 - 서버 인증서(FD_TLS_CERT)를 컨테이너에서 꺼내지 못했거나 그 인증서에 DNS 이름이 없다: 서버 주소의 /healthz 를 그 이름으로 직접 본다(8 은 끝났다)"; exit 0; fi
    hu=https://$hcn:$hn/healthz; set -- --cacert "$hca" --connect-to "$hcn:$hn:$hh:$hn"
  fi
  hc=0; h=$(curl -q --noproxy '*' -sS --max-time 5 --retry 10 --retry-connrefused --retry-delay 1 "$@" "$hu") || hc=$?
  [ -z "$hca" ] || rm -f "$hca"
  printf '%s\n' "$h"
  if [ "$hc" != 0 ]; then echo "건강 확인: $hu 에 닿지 못했다(curl $hc - 7 은 연결 거절, 28 은 시간 초과, 60 · 35 는 TLS) - 서버가 아직 안 받는다: fdc ps -a 와 fdc logs flightdeck 로 본다(8 은 끝났다 - 덩이를 다시 붙여 넣지 않는다)" >&2; exit 1; fi
  if ! printf '%s' "$h" | grep -q '"db_ok":true' || ! printf '%s' "$h" | grep -q '"db_locale_ok":true'; then echo '건강 확인: /healthz 의 db_ok · db_locale_ok 가 true 가 아니다 - 원장 DB 가 관문을 못 지났다: fdc logs flightdeck 로 본다(8 은 끝났다 - 덩이를 다시 붙여 넣지 않는다)' >&2; exit 1; fi
  echo "건강 확인: /healthz 의 db_ok · db_locale_ok 가 true 다"
)
```

끝 줄이 「건강 확인: … true 다」면 된 것이다 - 보드에 옮긴 항목이 보인다. 「8 끝」 뒤에 건강 확인이 서면(덩이가 0 아닌 코드로 끝난다)
서버는 이미 띄웠다 - 덩이를 다시 붙여 넣지 말고 그 줄이 대는 대로 본다. 건강 확인은 띄운 서버의 게시 주소 · 포트(`FD_PUBLISH_ADDR`)와
전송(`FD_TLS=files` 면 https - 서버 인증서를 믿을 CA 로 주고 검증을 끄지 않는다)을 따른다. 「TLS 확인 건너뜀」으로 끝나면 서버 인증서를
꺼내지 못했거나 그 인증서에 DNS 이름이 없다 - 서버 주소의 `/healthz` 를 그 이름으로 직접 본다.

- **NUL 은 자유 글에만 `\x00` 로 옮겨지고, 식별자 · JSON 키의 NUL 은 거절한다.** SQLite 는 글 칸에 NUL 바이트(0x00)를
  담지만 Postgres 는 못 담는다. 5 의 예행 · 옮기기와 6 · 7 의 맞대기는 자유 글(본문 · 제목 같은 글 칸, JSON 칸의 글 값)의 NUL 을
  거절하지 않고 `\x00` 네 글자로 바꿔 옮기며, 바꾼 칸을 「옮기며 바꾼 원본 칸」에 표 · 칸 · 규칙 · 행 좌표로 적고 판정 줄
  아래에 바꾼 행 수를 한 번 더 낸다. 바꾼 칸 전부는 원래 바이트와 함께 사본 옆 `~/.flightdeck/fd-move.db.rewritten-<시각>.jsonl` 에
  남는다 - 그 칸의 원래 바이트는 이 파일이 정본이니 지우지 않는다. 자유 글의 NUL 은 손으로 고칠 단계가 없다. 식별자 칸(기본키 ·
  UNIQUE · 다른 행을 가리키는 칸)과 JSON 키의 NUL 은 바꾸지 않고 5 의 예행이 사전 검사로 거절한다 - 사본에서 그 행을 고친 뒤
  다시 돌린다. 원본은 그대로다. 규칙과 되돌리는 법은 아래 「SQLite 원장을 Postgres 로 옮기기」.
- **3 이 서면**(서버 컨테이너가 남았다 · 원장이 없다 · 사본을 뜨는 동안 원본이 바뀌었다 · 원본이 사본을 뜬 때의 지문과 다르다)
  Postgres 쪽은 아무것도 바뀌지 않았고 옛 서버만 내려가 있다(`sqlite3` 가 없거나 3.28.0 보다 낮으면 2 전에 서서 아무것도 안 바뀐다). 뜨는 동안 바뀌었으면
  3 이 그 사본을 이미 버렸다 - 쓴 것을 멈추고 다시 붙여 넣는다. 사유를 고쳐 덩이를 다시 붙여 넣거나, 옛 판으로 다시 띄운다(「켜기 전에
  섰을 때」 - 가 로 잰 뒤 나). 원본이 지문과 다르면(사본을 뜬 뒤 옛 서버가 원본에 썼다 - 수정 시각이 아니라 내용으로 잰다) 사본과 그 옆 파일
  (`fd-move.db*` - 지문 `fd-move.db.source` 도)을 옆 이름으로 옮긴 뒤 다시 붙여 넣는다 - 3 이 새로 뜬다.
- **5 의 사본 표지가 남기 전에** 서면(2-5 의 거절 · 실패) 아무것도 커밋되지 않았다(이관은 트랜잭션 하나) - **둘만 빼고**. 5 의
  옮기기가 「옮겼다(N 행, 커밋했다) - 그런데 원본 옆에 이관 표지를 남기지 못했다」로 섰으면 커밋은 됐다(그 줄의 원본은 `--from` 에
  준 사본이다). 5 의 옮기기가 **결과 없이** 끊겼으면(오류 줄도 「5 끝」도 없다 - 커밋 직후 프로세스 · 셸 · 기계가 죽었다) 커밋됐는지
  모른다. 표지가 없다고 커밋 전이 아니다. 어느 쪽이든 원본과 사본은 읽기만 했다. 커밋했다고 했으면 **다시 옮기지 않는다** - **이
  기계에서** `touch ~/.flightdeck/fd-move.db.moved-to-postgres` 로 사본 옆에 표지부터 남기고 덩이를 다시 붙여 넣는다(그 표지가 있으면
  덩이가 2-5 를 건너뛰고 6 의 대조부터 돈다). 옮기기 줄이 대는 `touch /data/…` 는 컨테이너 안 자리라(`/data` 가 이 기계의
  `~/.flightdeck` 다) 이 기계에서는 없는 자리다. 덩이도 설 때 이 기계의 자리로 그 명령을 다시 댄다. 결과를 모르면 다시 붙여
  넣기 전에 「켜기 전에 섰을 때」의 가 로 Postgres 원장의 행을 잰다 - 잊고 다시 붙여
  넣어도 두 번 옮기지는 않는다: 4 가 판을 바꾸기 전에 대상이 비었는지 재 「대상이 비어 있지 않다」로 서고(이관도 빈 원장만 받는다),
덩이가 가 를 댄다. 그
  밖의 사유면 고치고 덩이를 다시 붙여 넣는다. 옛 판으로 돌아가려면 「켜기 전에 섰을 때」의 가 로 잰 뒤 그 끝 줄대로 고른다 - 이번
  실행의 마지막 「n 끝」 줄로 고르지 않는다(4 가 「대상이 비어 있지 않다」로 섰으면 앞 실행이 커밋했을 수 있다).
- **5 의 사본 표지가 남은 뒤, 7 이 선택 파일을 켜기 전에** 서면(6 · 7) 원장은 이미 Postgres 에 있고 서버는 아직 거기 쓰지 않았다.
  사유를 고치고 덩이를 다시 붙여 넣는다 - 2-5 를 건너뛰고 6 부터 돈다. 원장 자리의 표지는 6 의 대조가 맞은 뒤에야 생긴다 - 대조가
  서면 원장 자리에는 표지가 없고, 원본은 옛 판이 그대로 연다. 옛 판으로 돌아가려면 「켜기 전에 섰을 때」.
- **7 이 선택 파일을 켠 뒤에** 서면(8) 덩이를 다시 붙여 넣으면 7 의 맞대기와 8 이 돈다. 이 자리의 서버 컨테이너가 있다는 것만으로
  맞대기를 건너뛰지 않는다: 만들기만 하고 돌지 못했으면(8 의 up 이 db · migrate 에서 섰다) 맞대고, 이미 돌았으면 사본 대신
  그 서버 · db 를 만든 설정(compose 의 config-hash 라벨)을 지금 렌더한 설정(`fdc config --hash`)과 맞대 같을 때만 8 을 돈다 -
  그 사이 선택 파일이 다른 배포 이름 · DB 를 가리키면 8 의 up 이 다른 볼륨 · DB 로 다시 만들기 때문이다.
  「8 끝」 뒤에는 이 덩이를 다시 쓰지 않는다 - 서버를 `fdc down` 으로 지운
  뒤면 서버가 쓴 원장이 옮긴 사본과 어긋나 7 이 선다. 다시 띄우기는 `fdc up -d --build` 다. 서버가 Postgres 에 쓰기 시작했으니
  SQLite 로 돌아가는 길은 없다(「옮긴 뒤 되돌리기」).
- **어느 원장인지는 선택 파일에만 있다.** 배포 이름(`FD_PG_INSTANCE` - db 컨테이너 · 두 볼륨의 이름)과 DB(`FD_PG_DATABASE`)는
  준비 4 의 선택 파일에 적고 셸에서 주지 않는다 - 셸이 주면 `fdc` 의 관문이 compose 를 부르기 전에 선다. 셸 값은 선택 파일보다
  먼저라, 한 셸에서 준 값으로 4-6 을 돌고 그 값이 빠진 새 셸에서 8 을 이으면 다른 볼륨(빈 원장)을 고른다. 7 은 새 셸에서
  이어도 띄우기 전에 그 파일이 고르는 원장을 사본과 다시 맞댄다.
- **다시 돌 때(새 셸).** `fdc` · `fdrepos` · `fdwhere` · `srvsql` 은 셸 설정에서 온다. `FDC_ENV` 는 주지 않는다 - 덩이가 선택
  파일의 상태로 정한다(켜기 전이면 꺼 둔 파일, 켠 뒤면 켠 파일). 서버를 내린 뒤에는 1 이 못 읽으므로 1 이 낸 끝 두 줄을 그대로
  다시 준다: `export FD_REPOS=… FD_REPOS2=… FD_REPOS3=… FD_REPOS4=…` 와 `p='…' w='…'`(사본 표지가 남은 뒤면 저장소 마운트만 있으면
  된다). 1 을 다시 돌리면 못 읽고 그 값들을 비운다 - 끝 두 줄을 준다. 그 뒤 2-8 덩이를 붙여 넣는다. 저장소 마운트가 없으면
  덩이가 선다 - 8 이 그 마운트로 서버를 띄우므로 1 이 읽은 값 그대로 준다.
  **서버 토큰 · 인증 단계도 다시 준다** - 1 의 `fdwhere` 가 이 셸에 읽어 둔 값은 새 셸에 없고, 없으면 8 의 `fdc up` 이 선다(위
  `fdc` 의 관문). 인증 단계는 1 이 `export FD_AUTH=…` 를 냈으면 그대로 주고(「선택 파일이 정한다」고 냈으면 주지 않는다), 토큰은 값을 화면에 내지 않는 읽기 줄로 준다(`accounts`
  단계면 토큰이 없어도 된다):
  `[ "${FD_AUTH-}" = accounts ] || { printf 'FD_TOKEN: ' >&2; read -rs FD_TOKEN; echo >&2; export FD_TOKEN; }`
- 옮긴 뒤 원본(`fd.db` 와 옆 파일)과 사본(`fd-move.db`)은 그 자리에 두어도 된다 - 이 판은 SQLite 원장을 열지 않는다. 원본을
  치우려면(선택) 서버를 내린 채 `fd.db` · `fd.db-wal` · `fd.db-shm` 을 같은 디렉토리의 다른 이름으로 옮기고 읽기 전용으로 둔다.
  **원장 자리의 표지는 옮기지도 지우지도 않는다** - 원장 자리에 `fd.db` 가 있는 동안 표지가 없으면 `migrate` · 서버가 선다. 사본
  옆의 기록 파일(`fd-move.db.rewritten-<시각>.jsonl`)은 NUL 을 바꾼 칸의 원래 바이트의 정본이라 지우지 않는다.
- **두 원장에 이미 따로 쓰였으면**(옮긴 뒤 옛 판 서버가 원본에 썼다 등) 두 서버를 다 내리고 **어느 원장도 지우지
  않는다.** `verify --from` 으로 어긋난 행을 기본키로 보고 어느 쪽을 살릴지 사람이 정한다. 합치는 명령은 없다.
- 거절 갈래와 대조의 자세한 모양은 아래 「SQLite 원장을 Postgres 로 옮기기」에 있다.

**예행은 운영과 겹치지 않게 한다.** 서버 컨테이너 이름(`flightdeck`)과 포트 7420 이 고정이라 같은 Docker 에서는 운영 서버와
같이 못 뜨고, 운영과 같은 볼륨 이름을 쓰면 예행의 `migrate` 가 운영 원장에 초사용자로 붙는다 - **다른 Docker 환경**(다른 기계 ·
VM)에서 한다. 거기서도 운영과 다른 값을 준다: 프로젝트 이름(`fdc -p <예행>`), 홈(`HOME` - `/data` 가 `~/.flightdeck` 다), 그리고
그 환경의 선택 파일에 적는 배포 이름 `FD_PG_INSTANCE`(db 컨테이너 · 두 볼륨의 이름)와 `FD_BACKUP_HOST`(셸에서 주면 `fdc` 가
선다). 볼륨은 `docker volume create <배포 이름>-pgdata && docker volume create <배포 이름>-pgrun` 으로 만들고, 끝나면
`fdc -p <예행> down` 뒤 `docker volume rm <배포 이름>-pgdata <배포 이름>-pgrun` 으로 비운다. ★ **`flightdeck-pgdata` ·
`flightdeck-pgrun` 은 지우지 않는다** - 운영 원장이다. 지우기 전에 `docker volume ls` 로 이름을 한 번 더 본다.

#### 켜기 전에 섰을 때

업그레이드가 7 에서 선택 파일을 켜기 전에 섰고, 이어 갈지 옛 판(SQLite)으로 돌아갈지 정할 때다(2 가 옛 서버를 내리기 전에
섰으면 바뀐 것이 없다 - 이 절이 필요 없다). 선택 파일이 꺼져 있는 동안 이 판의 서버는 뜨지 않으므로 서버가 Postgres 원장에 쓴
적은 없다 - 그래서 아직은 옛 판으로 돌아갈 수 있다. 다만 이 판의 compose 로는 SQLite 로 못 뜬다: 두 표지(원장 자리 · 사본 옆)를 지우고 **옛
판의 자리**(1 이 읽은 `w` - 옛 판의 플러그인 설치본이나 체크아웃, 지워졌으면 원장과 같은 판의 체크아웃 - 업그레이드 머리의 `o` 와
같다)의 compose 로 띄운다. 그 자리는 원장과 같은 판이어야 한다 - 나 가 `fdsamever` 로 재고 다르면 아무것도 바꾸기 전에 선다(다른
판의 migrate 가 원본을 올린다).
**표지 · 마지막 줄만 보고 고르지 않는다** - 이관은 커밋한 **뒤에** 사본 옆에 표지를 쓰므로 표지가 없어도 커밋됐을 수 있고, 이번 실행의
마지막 「n 끝」 줄은 앞 실행이 커밋했는지 모른다(4 가 「대상이 비어 있지 않다」로 섰으면 앞 실행의 일이다). 그때 옛 판으로 돌아가 쓰기
시작하면 두 원장이 갈라진다(다시 옮기기도 「비어 있지 않다」로 선다). 그래서 언제나 양쪽 서버를 내린 채 가 로 재고, 가 의 끝 줄로
고른다. 업그레이드와 같은 자리(저장소 또는 이 판의 설치본 루트)에서 돌린다.

```bash
( set -eu
  : '가. 잰다 - 원장 · 표지 · 선택 파일을 고치지 않는다. 선택 파일이 꺼져 있고 어느 쪽 서버도 안 도는지 보고, 이 판의 이미지를 지은
     뒤 Postgres 원장에 원장 행이나 이관 기록이 있는지 4 와 같은 판정으로 잰다(판을 바꾸지 않는다). 이관 기록은 5 의 옮기기가
     커밋하며 판 표에 남긴다 - 행 없는 사본을 옮겨도 남으니 커밋은 행 수가 아니라 그것으로 잰다. 있으면 옮긴 사본과 맞댄다 - 대조표의
     「대상 행」이 Postgres 원장의 행이다. 끝 줄(「가 끝: …」) 하나가 판정이다.'
  on=/etc/flightdeck/compose.env; d=$HOME/.flightdeck
  unset FDC_ENV
  if grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then echo '선택 파일이 Postgres 덮개를 얹는다(켜져 있다) - 이 갈래가 아니다(「옮긴 뒤 되돌리기」)' >&2; exit 1; fi
  export FDC_ENV="$on.off"; [ -f "$FDC_ENV" ]
  up=$(docker ps -q --filter label=com.docker.compose.service=flightdeck)
  if [ -n "$up" ]; then echo '서버가 돈다 - 그 프로젝트에서 내린 뒤 다시 잰다' >&2; exit 1; fi
  if [ -e "$d/fd-move.db.moved-to-postgres" ]; then cm=있다; else cm=없다; fi
  fdc build
  if fdc run --rm migrate migrate --to 22 --require-empty --dry-run; then
    if [ "$cm" = 없다 ]; then echo '가 끝: 커밋 전이다 - Postgres 원장에 원장 행도 이관 기록도 없다'; else echo '가 끝: 멈춘다 - 사본 표지가 있는데 Postgres 원장에 원장 행도 이관 기록도 없다(선택 파일이 옮긴 원장이 아닌 것을 고른다)'; fi
  elif [ ! -e "$d/fd-move.db" ]; then echo '가 끝: 멈춘다 - Postgres 원장이 비지 않았거나 재지 못했는데(위 줄) 맞댈 사본(fd-move.db)이 없다'
  elif fdc run --rm --no-deps migrate migrate verify --from /data/fd-move.db; then echo "가 끝: 옮겼다 - 사본과 맞다(사본 표지가 $cm)"
  else echo '가 끝: 사본과 맞지 않거나 못 쟀다 - 위에 대조표가 있으면 멈추고, 없으면 그 사유를 고쳐 가 를 다시 돈다'; fi
)
```

| 가 의 끝 줄 | 뜻 | 고른다 |
|---|---|---|
| 「가 끝: 커밋 전이다」 | 5 의 옮기기가 커밋하지 않았다(돌지 않았거나 커밋 전에 섰다) - Postgres 원장에 원장 행도 이관 기록도 없다 | 이어 가려면 사유를 고쳐 업그레이드의 2-8 덩이를 다시 붙여 넣는다. 돌아가려면 나 |
| 「가 끝: 옮겼다 - 사본과 맞다(사본 표지가 있다)」 | 옮겼고, 그 뒤 어느 쪽에도 안 썼다 | 이어 가려면 덩이를 다시 붙여 넣는다(6 부터 돈다). 돌아가려면 나 |
| 「가 끝: 옮겼다 - 사본과 맞다(사본 표지가 없다)」 | 옮겼는데(커밋) 표지만 못 남겼다 | 이어 가려면 `touch ~/.flightdeck/fd-move.db.moved-to-postgres` 뒤 덩이를 다시 붙여 넣는다(다시 옮기지 않는다). 돌아가려면 나 |
| 「가 끝: 멈춘다 - …」 | 사본 표지와 Postgres 원장이 어긋난다 · 행이나 이관 기록이 있는데 맞댈 사본이 없다 | **멈춘다.** 어느 원장도 지우지 않고 사람이 정한다 |
| 「가 끝: 사본과 맞지 않거나 못 쟀다」 · 위에 대조표가 있다 | 어느 쪽엔가 따로 쓰였다 | **멈춘다.** 어느 원장도 지우지 않는다. 대조표의 어긋난 행(기본키)을 보고 사람이 정한다 |
| 「가 끝: 사본과 맞지 않거나 못 쟀다」 · 대조표가 없다, 또는 끝 줄 없이 섰다 | 못 쟀다(접속 · 이미지 · 판 · 옆 파일) | 위 사유를 고치고 가 를 다시 돈다 |

**옛 판의 덩이로 옮기다 섰으면**(원장 자리에 표지가 있는데 사본 표지가 없다 - 옛 판의 덩이는 사본 없이 원본을 옮겼다) 이 판의
덩이로 잇지 않는다 - 덩이가 2 전에 이 문단을 대며 선다. 대조와 이관은 이관 판(22)의 원장만 받는데, 옛 판의 덩이는 원장 자리의
원본을 옮기고 그 옆에 표지를 남긴다. 옛 판의 자리에서 그 판의 덩이로 마저 가거나 그 판의 이 절로 돌아간 뒤, 이 판으로 갱신한다.
Postgres 원장만 이 판으로 올라 있고 원본은 표지가 막아 옛 판에 남았으면 어느 판의 덩이로도 잇지 못한다 - **멈춘다.** 어느 원장도
지우지 않고 사람이 정한다.

나 는 가 의 끝 줄이 「커밋 전이다」 · 「옮겼다 - 사본과 맞다」일 때만 돈다(표의 「돌아가려면 나」). 띄우기(`fdc up`)는 서버 토큰 ·
인증 단계와 1 의 끝 두 줄(저장소 마운트 · `p` · `w`)이 셸에 있어야 한다 - 새 셸이면 「다시 돌 때(새 셸)」대로 준다. 옛 판의 자리(`w`)가
원장과 같은 판인지 먼저 재고(`fdsamever` - 다르면 아무것도 바꾸지 않고 선다), 이 자리의 Postgres 겹(`db` 와 one-shot)을 내리고, 두
표지를 지우고(서버가 쓴 적 없는 Postgres 원장이 사본과 같거나 비었다 - 원본은 옛 판 그대로다), 옛 판의 자리에서 띄운다. 선택 파일은
꺼진 채 둔다. 사본 옆 표지도 지운다 - 옛 판이 원본에 다시 쓰기 시작하면 사본은 낡는데, 그 표지가 남으면 다음 업그레이드 덩이가 2(옛
서버 내리기)-5 를 건너뛴다. 옛 자리의 `up` 은 `--build` 로 짓는다 - 4 와 가 가 이 판으로 지은 이미지가 같은 고정 이름
(`flightdeck:local`)을 차지해, 빼면 옛 자리에서도 이 판의 이미지(SQLite 원장을 열지 않는다)로 뜬다. `--build` 가 옛 판의 소스로 다시
짓는다.

```bash
( set -eu
  : '나. 옛 판(SQLite)으로 돌아간다 - 이 자리의 Postgres 겹을 내리고, 두 표지를 지우고, 옛 판의 자리에서 띄운다.'
  on=/etc/flightdeck/compose.env
  unset FDC_ENV
  if grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then echo '선택 파일이 Postgres 덮개를 얹는다(켜져 있다) - 이 갈래가 아니다(「옮긴 뒤 되돌리기」)' >&2; exit 1; fi
  : "${FD_REPOS:?업그레이드의 1 이 낸 저장소 마운트 줄을 다시 준다}" "${p:?업그레이드의 1 이 낸 p · w 줄을 다시 준다}" "${w:?업그레이드의 1 이 낸 p · w 줄을 다시 준다}"
  fdsamever "$w" || exit 1
  export FDC_ENV="$on.off"; [ -f "$FDC_ENV" ]
  fdc down
  unset FDC_ENV
  rm -f "$HOME/.flightdeck/fd.db.moved-to-postgres" "$HOME/.flightdeck/fd-move.db.moved-to-postgres"
  (cd "$w" && fdc -p "$p" up -d --build)
  (cd "$w" && fdc -p "$p" ps -a)
  echo "나 끝: 옛 판(SQLite 원장)으로 띄웠다"
)
```

- Postgres 원장(볼륨)과 옮긴 사본(`fd-move.db` 와 기록 파일)은 그대로 남는다. 나중에 다시 업그레이드하려면 사본과 그 옆 파일을
  옆 이름으로 옮기고 Postgres 원장을 비운 뒤(볼륨을 새로 만든다) 한다 - 이관은 빈 대상만 받고, 남은 사본은 3 이 다시 뜨지
  않는다(옛 서버가 그 뒤 원본에 썼으면 원본이 사본 옆 지문과 달라 3 이 선다).

#### 옮긴 뒤 되돌리기

이 판에는 SQLite 로 되돌리는 절차가 없다. **Postgres 에 쓴 뒤 표지를 지우고 옛 SQLite 원장으로 돌아가는 것은 복구 절차가 아니다** -
옮긴 뒤 Postgres 에 쌓인 항목 · 선점 · 판단을 잃고, 이 판은 SQLite 원장을 열지 않는다(원장 관문이 선다). 서버가 Postgres 에 쓰기
전(업그레이드가 선택 파일을 켜기 전)이면 위 「켜기 전에 섰을 때」로 옛 판에 돌아간다. 옮긴 뒤는 이렇다.

- **복구는 Postgres 안에서 한다.** 판올림이 깨져 서버가 안 뜨면 `fdc run --rm --no-deps migrate migrate --rollback` 이 판올림 전
  덤프(`fd-<원장>-from<판>-<시각>.dump`)를 고르고 복원 스크립트를 낸다(살아 있는 DB 를 덮지 않는다 - 서버를 멈추고 사람이 돌린다).
  그 밖의 사고는 매일 덤프에서 DB 째 되살린다(「Postgres 원장의 매일 덤프」의 되살리기).
- **옛 판 플러그인으로 되돌리기**는 같은 Postgres 원장을 연다: 옛 판의 자리(플러그인 설치본)에서 같은 선택 파일로
  `fdc up -d --build` 한다. 선택 파일의 `COMPOSE_FILE=compose.yaml:compose.postgres.yaml` 줄이 옛 판의 덮개를 얹어 Postgres 배치를
  고르므로 그 줄은 지우지 않는다(「Postgres 로 띄우기」 준비 4). 옛 판은 그 판이 아는 원장 판까지만 연다 - 이 판이 원장을 그 위로
  올렸으면 옛 판의 `migrate` 가 「DB 판이 그 판이 아는 것보다 높다」로 선다. 이관 판 위의 다섯 판은 있던 기록을 안 바꾼다 - 판 23 은
  인덱스 하나, 판 24 는 서브 프로젝트 정의 · 개정 이력의 새 표 둘, 판 25 는 기존 표의 NULL 칸 셋(항목의 서브 프로젝트 고정, 정의
  지우기 개정의 고정 셈 둘)과 그 부분 색인, 판 26 은 세션의 NULL 칸 둘(띄운 자리, 사람이 연 세션인가), 판 27 은 항목의 NULL 칸 둘(부모 프로젝트 · 부모 항목)과 그 부분 색인이다. 내림은 이 순서다: (1) 이 판의 서버를 멈추고 멈췄는지 본다
  (`fdc stop flightdeck`) - 서브 프로젝트 쓰기가 내림과 엇갈리지 않게. 살아 있는 서버를 두면 그 쓰기는 실행기가 쥔 전역 쓰기
  잠금 뒤에서 기다리다 잠금 시한(`lock_timeout`)으로 실패하고, 내릴 표를 읽는 요청이 내림의 배타 잠금(ACCESS EXCLUSIVE)을 붙잡아
  내림도 시한에서 설 수 있으며, 내린 뒤에는 그 서버가 사라진 표 · 칸을 찾다 실패한다. (2) 판 27 을 아는 실행기(이 판의 자리)로
  `fdc run --rm --no-deps migrate migrate --to N` 을 돌린다 - 판 26 을 아는 옛 판이면 N 은 26, 판 25 를 아는 옛 판이면 25, 판 24 를 아는 옛 판이면 24, 판 23 을 아는 옛 판이면 23, 판 22
  까지만 아는 옛 판이면 22 다. 여러 판을 내려도 한 트랜잭션이다 - 어느 판에서 서든 아무것도 안 바꾼다.
  (3) 그 판에 맞는 옛 판의 서버를 띄운다. 판 27 을 내리는 것은 부모 칸 둘이 모두 비었을 때만이다 - 카드에 부모를 하나라도 붙여 두었으면
  아무것도 안 바꾸고 선다. 판 26 바이너리는 판 27 원장을 **열지 않으므로**(「DB 판이 그 판이 아는 것보다 높다」) 내림 없이 옛 서버를
  띄우는 길은 없다. 되돌리는 길은 둘뿐이다. 하나는 내림이고, 위 (1)~(3) 앞에 한 단이 붙는다: ① 판 27 서버가 **떠 있는 동안**
  자식 카드마다 `fd parent <항목> --none` 으로 부모를 뗀다(닫힌 카드도 - 이 명령은 서버가 받으므로 서버를 멈추기 전에 한다. 이 명령이
  있는 판의 fd 와 계정 기기 토큰(`fd login`)이 전제다 - 공용 토큰 · 무인증 원장은 먼저 계정 기기를 만든다, 다른 프로젝트 카드면
  `--project <p>`) ② 그 서버를 멈춘다(위 (1)) ③ 27→26 으로 내린다(위 (2), N 은 26) ④ 옛 서버를 띄운다(위 (3)). 다른 하나는
  판올림 **전에** 뜬 판 26 덤프의 복원이다(판올림 전 덤프, 또는 판올림 앞에 뜬 매일 덤프 - 그 덤프 뒤의 쓰기를 잃는다). 같은 DB 의
  판 27 덤프를 골라도 되살리기의 확인(DB 이름 · 행 · 권한)은 통과하므로, 옛 서버를 띄우기 **전에** 복원본의 판을 잰다:
  `sql -d "<DB>" -Atc 'SELECT MAX(version) FROM public.schema_version'` 이 `26` 이어야 한다 - 아니면 옛 서버를 띄우지 않는다.
  부모 칸에 이 판이 만들지 않은 색인 · 제약이 걸렸거나 색인 `item_by_parent` 가 이 판이 만든 꼴(칸 순서 · 부분 조건)이 아니어도 선다.
  판 26 을 내리는 것은 세션의 두 칸이 모두 비었을 때만이다 - 이 판의 fd 훅으로 세션을
  한 번이라도 열었으면 값이 있어 아무것도 안 바꾸고 선다(닫힌 세션의 관측은 되살릴 길이 없어 자동으로 비우지 않는다). 그때는 이 판에
  머물거나 판올림 전 덤프로 `--rollback` 한다. 판 25 를 내리는 것은 세 칸이 모두 비었을 때만이다 - 카드를 서브 프로젝트에 고정한 채
  두었거나, 고정을 실제로 푼 정의 지우기가 한 번이라도 있었으면(그 지우기 개정 행이 푼 고정 수를 남기고, 그 행은 추가 전용이라 못
  지운다 - 고정이 없던 이름의 지우기는 수를 안 남긴다) 아무것도 안 바꾸고 선다. 카드의 고정은 카드마다
  `fd project sub pin <항목> --auto` 로 푼다(닫힌 카드도). 그 칸에 이 판이 만들지 않은 색인 · 제약 · 뷰가 걸려 있어도 선다(칸을
  지우면 Postgres 가 그것을 말없이 함께 지운다 - 그것을 먼저 치운다). 이 판이 만든 색인 · 제약과 이름은 같은데 꼴(표 · 칸 · 조건)이
  다른 것도 남의 것으로 보고 선다 - 이름만 보고 지우지 않는다. 판 24 를 내리는 것은 두 표가 모두 비었을 때만이다 - 서브 프로젝트를 한 번이라도
  고쳤으면(정의 없이 ack 만 했어도) 개정 행이 있어 아무것도 안 바꾸고 선다. 그때는 이 판에 머물거나, 판올림 전 덤프로
  `--rollback` 한다(그 덤프 뒤의 쓰기를 잃는다).
- **판올림은 옮긴 때와 상관없이 한다.** 옛 판에 있던 되돌리기 창(옮긴 뒤 72시간 동안 인덱스만 더한 것이 아닌 증분을 붙잡던 것)과
  `--allow-in-rollback-window` 는 이 판에 없다. 판올림은 덤프를 뜨기 전에 인덱스 키 상한을 넘는 행을 찾고, 있으면 행 좌표를 대고
  원장을 지금 판 그대로 둔 채 선다(아래 「SQLite 원장을 Postgres 로 옮기기」의 사전 검사와 같은 상한). 그 행은 고치지 않는다 - 추가 전용 감사 원장이라 자르면
  SQLite 원본 · 덤프와 달라진다. 좌표를 실어 이슈로 알려 달라.
- `fd migrate --to N`(N 이 지금 판보다 낮다)은 인덱스 · 이관 밖의 새 표 · 기존 표의 NULL 칸만 더한 증분만 내린다 - 그것과 판
  행을 지울 뿐 기록은 그대로다. 새 표는 모두 비었을 때만, 새 칸은 모두 NULL 이고 그 증분이 만들지 않은 것이 걸려 있지 않을 때만
  지운다(지우기 전에 그 표들을 잠그고 다시 잰다) - 하나라도 걸리면 단마다 사유를 대고 거절하고 아무것도 안 바꾼다. 여러 판을 내리는
  것은 한 트랜잭션이라, 지우다 실패해도 처음 판 그대로다. 표 · 칸을 바꾼 증분 아래로도 거절하고 아무것도 안 바꾼다. 판올림 전 덤프로 덮는
  `--rollback` 은 그 덤프 뒤의 쓰기를 잃는다 - 판만 내리는 데에 쓰지 않는다.

### Postgres 원장의 매일 덤프

`db-backup` 서비스가 `pg_dump -Fc` 를 하루 한 번 `$FD_BACKUP_HOST/daily/<DB>/fd-daily-<UTC>.dump` 로 뜨고 새것 14개만
남긴다. 「Postgres 로 띄우기」의 준비를 마친 배포에서 뜬다. 회전은 덤프가 성공한 뒤에만 하고, 한 DB 자리에서는 한
실행만 돈다. 가장 새 덤프가 간격 + 확인 두 번 + 기한(기본 26시간 30분)보다 낡으면 컨테이너가 unhealthy 다.

설정은 `fdc run --rm --no-deps db-backup config` 가 한 줄로 낸다. 손으로 한 번 뜨려면 `once` 다(0 = 떴거나 아직 때가
아니다, 1 = 실패, 3 = 다른 실행이 같은 자리에서 돌고 있어 아무것도 안 했다).

**되살리기** - `migrate` 서비스로 한다(초사용자 · 소켓, 덤프가 `/backups` 에 보인다). `sql` · `srvsql` · `nodump` 는 위
「Postgres 로 띄우기」의 관리 명령이다. 단계마다 끝 줄이 나와야 다음으로 간다. 먼저 서버와 매일 덤프를 멈춰 되살릴 DB 에
붙은 연결을 끊는다.

```bash
fdc stop flightdeck db-backup && nodump && echo "내렸다"
```

1. 되살릴 DB 이름을 덤프에서 읽어 `FD_PG_DATABASE` 와 맞댄다. `--create` 는 지금 `FD_PG_DATABASE` 가 아니라 **덤프에 적힌
   이름**으로 DB 를 만든다 - 다르면 서버가 되살린 DB 를 안 본다. **다르면 멈춘다**: 어느 이름을 쓸지(`FD_PG_DATABASE` 와
   pgpass 의 줄을 덤프의 이름으로 바꿀지) 사람이 정한다. 아래 `f` 에 되살릴 덤프의 자리를 채운다.

   ```bash
   f='/backups/daily/<DB 자리>/fd-daily-<UTC>.dump'
   fdc run --rm --no-deps --entrypoint sh migrate -c 'd=$(pg_restore -l "$1" | sed -n "s/^; *dbname: //p")
     echo "덤프의 DB: $d · FD_PG_DATABASE: $PGDATABASE"; [ -n "$d" ] && [ "$d" = "$PGDATABASE" ]' sh "$f" && echo "1 끝: 이름이 같다"
   ```

   그 이름의 DB 가 이미 있으면 지우지 말고 **이름을 바꿔 남긴다**(`<DB>` 는 위에서 읽은 이름):
   `sql -d postgres -c 'ALTER DATABASE "<DB>" RENAME TO "<DB>_before_restore"'`. 옛 DB 는 4 의 확인이 끝난 뒤에 지운다.
2. 역할은 클러스터 전역이라 덤프에 없다. 같은 볼륨(`flightdeck-pgdata`)에 되살리면 이미 있다. 볼륨째 잃었으면 볼륨을 새로
   만들고 `fdc up -d --build db-roles` 로 묶음 역할 · 접속 계정과 빈 원장을 먼저 만든 뒤 1 의 이름 바꾸기부터 한다.
3. DB 째 되살린다. `--create` 가 DB 단위 권한(PUBLIC 의 `TEMPORARY` 회수)까지 되살린다 - 미리 만든 DB 에 부으면 그것이 빠진다.

   ```bash
   fdc run --rm --no-deps --entrypoint pg_restore migrate -d postgres --create --exit-on-error "$f" && echo "3 끝: 되살렸다"
   ```

4. 계정을 다시 재고(`db-roles`) **서버 계정으로 서버의 원장에** 붙어(`srvsql` - 서버의 `FD_DB` 그대로) 되살린 원장인지 본다.
   서버가 붙는 DB 가 이름을 바꿔 남긴 옛 DB 와 같은 DB(같은 oid)거나, 표가 안 읽히거나(멤버십), 항목이 0 건이거나,
   `TEMPORARY` 권한이 남아 있으면 오류로 멈추고 종료 코드가 0 이 아니다(`ON_ERROR_STOP`, 0 으로 나누기 오류를 일부러 낸다).
   마지막 이벤트 시각이 덤프 이름의 시각 바로 전인지는 첫 줄에서 눈으로 본다.

   ```bash
   fdc up -d --build db-roles && [ "$(docker wait "$(fdc ps -aq db-roles)")" = 0 ] && srvsql <<'SQL' && echo "4 끝: 되살린 원장이다"
   SELECT current_database() AS 원장, d.oid, o.oid AS 옛_oid, (SELECT count(*) FROM item) AS 항목,
          (SELECT count(*) FROM judgment) AS 판단, (SELECT max(at) FROM event) AS 마지막_이벤트
     FROM pg_database d LEFT JOIN pg_database o ON o.datname = d.datname || '_before_restore' WHERE d.datname = current_database();
   SELECT 1 / (d.oid IS DISTINCT FROM o.oid)::int AS 새_DB
     FROM pg_database d LEFT JOIN pg_database o ON o.datname = d.datname || '_before_restore' WHERE d.datname = current_database();
   SELECT 1 / (count(*) > 0)::int AS 항목_있음 FROM item;
   SELECT 1 / (NOT has_database_privilege(current_database(), 'TEMPORARY'))::int AS temp_권한_없음;
   SQL
   ```

5. `fdc up -d --build` 로 다시 띄운다. 이름을 바꿔 남긴 옛 DB 는 확인이 끝나면 지운다(`sql -d postgres -c 'DROP DATABASE "<DB>_before_restore"'`).

### SQLite 원장을 Postgres 로 옮기기

compose 배포는 위 「업그레이드: SQLite 원장을 Postgres 로」의 절차로 옮긴다. 이 절은 명령 자체의 동작과 거절 갈래이고,
아래 `<URL>` 은 초사용자나 `fd_owner` 의 구성원으로 붙는 접속 URL 이다(compose 의 `migrate` 서비스에서는 `FD_DB` 가 그것이라 `--db` 를 뺀다).

`fd migrate import-sqlite` 는 이관 판(22 - 표 · 칸이 마지막 SQLite 판과 같은 판)의 원장을 **빈** Postgres 원장으로 트랜잭션 하나에 옮긴다. 옮긴 뒤 같은
트랜잭션 안에서 두 원장을 맞대고, 어긋나면 커밋하지 않는다. `fd migrate verify` 는 그 대조만 다시 한다(쓰지 않는다).
대조는 표마다 행 수 · 전 칸 지문과 identity 순번(다음 번호가 원본에서 발급된 최고 번호보다 크다)이고, 어긋난 행은
기본키로 적는다. 종료 코드는 0 = 옮겼다 · 맞다, 1 = 거절 · 어긋남 · 실패, 2 = 사용법이다.

```bash
: '1. 원본에 쓰는 서버를 내리고 VACUUM INTO 로 일관 사본을 뜬다(compose 배포의 업그레이드 3 도 그렇게 한다).
   cp 로 복사하지 않는다(아래).'
sqlite3 fd.db "VACUUM INTO 'fd-copy.db'"
: '2. 대상 DB 에 이관 판까지 깐다(기준선과 그 위 증분). 판 22 에서 멈춘다. --require-empty 는 대상에 행이나 번호를 낸
   순번이 있으면(다른 원장을 골랐다 · 앞 실행이 옮겼다) 판을 바꾸지 않고 선다.'
fd migrate --db <URL> --to 22 --require-empty
: '3. 예행: 본 실행과 같은 트랜잭션을 끝까지 돌고 커밋 대신 되감는다. 아무것도 남지 않는다.'
fd migrate import-sqlite --from fd-copy.db --db <URL> --dry-run
: '4. 옮긴다. 성공하면 대조표와 함께 「옮겼다: N 행, 대조가 맞았다」를 낸다.'
fd migrate import-sqlite --from fd-copy.db --db <URL>
: '5. (선택) 서버를 새 원장으로 띄우기 전에 다시 맞댄다. 서버가 쓰기 시작하면 어긋난다.'
fd migrate verify --from fd-copy.db --db <URL>
```

- 사본은 `cp fd.db` 로 뜨지 않는다. SQLite 원장은 WAL 이라 커밋이 본 파일에 옮겨지기 전까지 `fd.db-wal` 에만 있고, `cp` 사본은
  그 커밋을 잃는다. 이관과 대조가 둘 다 같은 사본을 읽으므로 둘 다 맞다고 한다 - 잃은 것을 아무도 말하지 않는다.
  `VACUUM INTO`(또는 `sqlite3 fd.db ".backup fd-copy.db"`)는 -wal 까지 읽은 일관 사본을 뜬다.
- 원본은 읽기 전용으로 연다. 원본 옆 `-wal` 에 바이트가 있으면(서버가 아직 돌거나, 비정상 종료로 체크포인트가 안 됐다)
  거절한다. 서버를 내린 뒤 다시 돌리고, 그래도 남으면 위 `VACUUM INTO` 로 사본을 떠 그것을 준다.
- 접속 계정은 초사용자나 `fd_owner` 의 멤버여야 한다. 시퀀스를 원본의 최고 번호 위로 다시 시작하는데(지워진 최고 번호도
  다시 내지 않는다), 이것은 소유 역할만 한다. 앱 역할로 붙으면 예행도 본 실행과 같이 거절한다.
- `fd migrate verify` 도 같은 계정으로 돌린다. 앱 역할은 identity 시퀀스를 읽을 권한(SELECT)이 없어 순번을 대조하지 못한다.
- 원본이 판 22 보다 옛 판이면 거절한다. 먼저 마지막 SQLite 판(태그 `sqlite-last`)의 fd 로 사본만 판올림한다(`fd migrate --db <사본>` -
  위 「업그레이드: SQLite 원장을 Postgres 로」의 「원장이 이관 판(22)이어야 한다」). 이 판은 SQLite 원장을 열지 않는다. 판 범위는 코드 한 곳
  (인덱스만 더한 증분)에서 나오고, 이관 · 대조가 같은 범위를 쓴다. 지금은 한 판(22)이다 - 그 아래 증분 022 · 021 · 020 이
  인덱스만 더한 것이 아니다.
- 대조표 위에 원본의 소유자 귀속을 적는다: 소유자 계정(`owner`)이 있는가, 행위자 칸(기기 · 세션의 계정, 항목 · 판단 · 개정의
  작성자, 판단의 갈래)마다 빈 행 수. 판정에는 넣지 않는다 - 이 판의 쓰기는 아직 행위자 칸을 채우지 않아, 판올림 뒤에 쓴 행은
  그 칸이 빈다.
- 원본의 표 · 칸이 이관 판과 다르면(손으로 고친 원장) 거절한다.
- 대상의 업무 표에 한 행이라도 있거나, identity 시퀀스가 한 번이라도 번호를 냈으면(행을 지웠어도) 거절한다. 대상이 이관 밖의 새
  표를 둔 판(24 부터 - 서브 프로젝트 정의 · 개정 이력)이면 그 표는 SQLite 원본에 없어 옮기지 않는다 - 있고 비었는지만 재고, 없거나 행이
  있으면 그 표 이름을 대며 거절한다(서버가 이미 쓴 원장이다). 기존 표에 이관 밖의 칸을 더한 판(25 - 항목의 서브 프로젝트 고정,
  정의 지우기 개정의 고정 셈, 26 - 세션의 띄운 자리 `launch_rel` · 사람이 연 세션 `attended`, 27 - 항목의 부모 `parent_project` ·
  `parent_id`)이면 그 칸도 원본에 없어 옮기지 않는다 - 증분이 만든 모양(형 · NULL 허용 · 기본값 없음 · 그 CHECK 하나, `attended` ·
  부모 칸은 제약 없음) 그대로이고 모두 NULL 인지만 재고, 아니면 그 칸 이름과 다른 점을 대며 거절한다. 대조도 같다. 판이 이관 판
  (22)이 아니거나 로케일 관문을 못 지나도 거절한다.
- 대상 DB 에 이 실행 말고 붙은 연결(서버 · psql 등)이 있으면 예행 · 본 실행 모두 거절하고, 남은 연결의 pid · 역할 ·
  application_name 을 적는다. 붙은 서버의 쓰기 일부(관측 기록)는 실행기 잠금을 타지 않아 옮기는 트랜잭션에 끼어든다.
- 사전 검사: text 칸의 깨진 UTF-8, JSON 칸의 깨진 JSON(글 안에 날 NUL 바이트가 든 칸도 JSON 문서가 아니라 여기다)과 짝 없는
  서러게이트가 든 JSON, 식별자 칸의 NUL 과 JSON 키 안의 U+0000(아래), 칸과 다른 저장 타입, 기본키 NULL, 옮기며 겹치는 기본키 ·
  UNIQUE 칸(아래), FK 가 가리키는 행이 없는 것, 인덱스 키 칸(event 의 project 2048 바이트 ·
  kind 512 바이트)의 상한을 넘는 글(Postgres 의 B-tree 가 그 행을 못 받는다). 하나라도 걸리면 아무것도 쓰지 않고 표 · 칸 ·
  사유 · 행의 기본키를 적는다. 사본에서 그 행을 고친 뒤 다시 돌린다. 키 상한에 걸린 행만은 고치지 않는다 - 추가 전용 감사
  원장(event)이라 자르면 원본과 달라진다. 좌표를 실어 이슈로 알려 달라. `fd migrate verify` 도 사전 검사에 걸린 원본은 맞다고
  하지 않는다(키 상한은 빼고 - 대조는 두 원장에 이미 있는 원문을 맞댄다).
- 새로 쓰는 값은 같은 상한을 넘지 못한다: 서버가 project 2048 바이트 · kind 512 바이트를 넘는 값을 두 엔진 모두 400
  (`key_too_long`)으로 거절한다.
- **NUL 은 자유 글에만 `\x00` 로 옮겨지고, 식별자 · JSON 키의 NUL 은 거절한다.** Postgres text 는 NUL 바이트(0x00)를 못
  담고, jsonb 는 글에 U+0000(`\u0000`)이 든 문서를 거절한다. 자유 글(식별자 칸이 아닌 글 칸, JSON 칸의 글 값)은 거절하지 않고
  아래 규칙으로 바꿔 옮긴다. 규칙은 글 하나 단위이고 되돌릴 수 있다.
  - 식별자 자리는 바꾸지 않고 사전 검사가 거절한다: 식별자 칸(기본키 · UNIQUE 칸, 그리고 FK 가 있든 없든 다른 행을 이름으로
    가리키는 칸 - project · `*_id` · `dep_*` 등)의 NUL, JSON 키 안의 U+0000(행 좌표 뒤에 그 키의 JSON Pointer 를 적는다). 바꾼
    이름이 처음부터 `\x00` 네 글자를 담은 다른 이름과 같아지면 기본키 · UNIQUE 가 겹치거나, 그 이름을 가리키던 행이 다른 행을
    가리키거나(FK 없는 참조 칸은 커밋 때 아무도 잡지 않는다), 한 문서의 두 키가 하나가 된다. 식별자는 서버나 사람이 짓는 짧은
    이름이라 사본에서 고치면 된다.
  - 글 칸: NUL 이 든 칸에서 NUL 은 `\x00` 네 글자가 된다. 바로 뒤가 NUL 이나 `x00` 인 백슬래시 묶음(연달은 백슬래시)은 두 배가
    된다 - 같은 칸에 원래 있던 `\x00` 표기는 `\\x00` 이 되어 NUL 자리와 갈린다. 그 밖의 바이트(`\n` · `\x1f` 같은 다른
    표기도)와 NUL 이 없는 칸은 한 바이트도 안 바뀐다.
  - JSON 칸: 문서를 디코드해 다시 쓰지 않는다. U+0000 이 든 글 값만 그 글의 원래 바이트 구간에서 고친다 - `\u0000` 은
    `\\x00` 이 되고(디코드하면 `\x00` 네 글자다), 그 글 안에서 바로 뒤가 U+0000 이나 `x00` 인 백슬래시 묶음(`\\` · `\u005c`)은
    두 배가 된다. U+0000 이 없는 글은 같은 문서 안이어도 원래 바이트이고(그 글의 `\x00` 표기도 그대로다), 수 · 공백 · 순서와
    다른 이스케이프(`\u00e9` · `\/`)도 원래 바이트다.
  - 짝 없는 서러게이트(짝이 없는 `\ud800`-`\udfff`)가 든 JSON 은 사전 검사가 거절한다(행 좌표 뒤에 그 글의 JSON Pointer 를
    적는다). jsonb 가 받지 않고, 디코드해 다시 쓰면 U+FFFD 가 되어 다른 두 키가 하나가 된다.
  - 되돌리기: 바꾼 글(글 칸은 칸 전체)에서 `x00` 바로 앞 백슬래시 묶음이 홀수 개(2k+1)면 원래 백슬래시 k 개 + NUL, 짝수
    개(2k)면 백슬래시 k 개 + `x00` 이었다. 그 밖은 그대로다. 어느 칸 · 글을 바꿨는지는 아래 기록 파일이 댄다 - 옮긴 원장의 값만으로는
    바꾼 칸과 처음부터 `\x00` 네 글자를 담은 칸이 갈리지 않는다.
  - **바꾼 칸의 기록.** 옮기기는 커밋 **전에** 원본 옆에 `<원본>.rewritten-<시각>.jsonl` 을 남긴다. 바꾼 칸마다 JSON 한 줄이다:
    `table`, `key`(그 행의 기본키 칸 → 옮긴 값, 자르지 않는다. 비밀 키 칸 `web_session.id_hash` · `device_code.code_hash` 는
    원값 대신 `sha256:` 뒤 그 값의 sha256 전부(64자)이고, Postgres 에서 `encode(sha256(convert_to(id_hash, 'UTF8')), 'hex')` 가
    그 뒤와 같은 행 하나가 그 행이다. 화면 · 오류의 행 좌표는 그 앞 12자만 싣는다), `column`, `rule`(화면 보고의 규칙), `paths`(JSON 칸에서 고친
    글 값의 자리 - RFC 6901 JSON Pointer 의 목록, 원래 문서의 키. 글 칸은 없다), `original`(원본에서 읽은
    그 칸의 바이트, base64). 줄 수에 상한이 없다. **그 칸의 원래 바이트는 이 파일이 정본이다** - 지우지 말고 원본 사본과 함께
    둔다. 이 파일을 못 남기면 커밋하지 않는다(아무것도 옮기지 않는다). 이관 표지(`<원본>.moved-to-postgres`)의 `rewritten` 이
    그 파일을 대고, 「옮겼다」 아래에도 그 이름을 낸다. 예행 · 대조는 남기지 않는다.
  - 조용히 바꾸지 않는다: 예행 · 옮기기 · `fd migrate verify` 가 「옮기며 바꾼 원본 칸」에 표 · 칸 · 규칙 · 수 · 행 좌표(갈래마다
    앞 20 개, 줄인 좌표 - 전부는 기록 파일이다)를 적고, 판정 줄 아래에 바꾼 행 수를 한 번 더 낸다. 대조는 원본 값에 같은 규칙을
    건 값으로 맞대므로 바꾼 행도 맞다. 대상 값은 변환 없이 맞대고, 깨진 UTF-8 · 글 칸의 NUL · 칸과 다른 저장 타입 ·
    깨진 JSON 은 대상 값 검사에 건다.
  - 기본키 · UNIQUE 칸이 옮기며 다른 행과 같아지면(글 칸에 BLOB 로 든 키와 같은 바이트의 글 키) 사전 검사가 겹친 행을 표 ·
    칸 묶음 · 행 좌표로 거절한다 - 대상이 커밋 때 받을 거절을 먼저 낸다. 부분 인덱스(살아 있는 점유 하나 등)는 그 조건 안의
    행끼리만 잰다. NUL 로는 겹치지 않는다 - 그 칸은 식별자 칸이라 NUL 을 위에서 거절한다.
- **전환 뒤 서버가 쓰는 글도 위 규칙 그대로다.** 두 엔진 모두 원장에 담기는 자유 글(제목 · 본문 · 사유 · 라벨처럼 사람이 쓰는
  글, 행위자와 사유를 합친 판단 본문처럼 서버가 이어 붙인 글은 이어 붙인 전체)의 NUL 은 저장 직전에 `\x00` 로 바뀐다 - 같은 글을
  담은 SQLite 원장을 옮긴 값과 같은 바이트다. 쓰기가 어디서 왔든(MCP · CLI · 훅 · 화면 폼, REST 를 안 타는 `fd import --apply` ·
  `--judgments`) 같다. 이름 자리(id · 종류 · 상태 · 경로 · JSON 키 · URL · `Idempotency-Key` 머리)의 NUL, 짝 없는 서러게이트,
  깨진 UTF-8 은 400(`nul_refused` · `lone_surrogate` · `bad_utf8`)으로 거절하고 아무것도 쓰지 않는다. `fd import` 는 예행부터
  그런 레코드를 거절 목록에 내고, `--judgments` 는 예행부터 되쓰기 전체를 거절한다(원장 파일의 줄은 풀기 전에 잰다). 길이 상한과
  응답은 보낸 글 그대로다. 꼬리표 빼기는 원장에 그대로 있는 값부터 지운다 - 앞 판 서버가 쓴 SQLite 원장의 한 항목에 NUL 꼬리표와 `\x00`
  네 글자 꼬리표가 함께 있으면 부른 것만 빠진다. 바꿔 넣은 칸은 원장에 닿은 것만(0행 고침 · 되감은 저장점은 빼고) 커밋 뒤 서버
  로그에 표 · 칸 · 행 좌표로 한 줄씩 남는다(글 내용은 안 싣는다).
- 이관 표지(`<원본>.moved-to-postgres`)는 `--from` 에 준 파일 옆에 남는다 - 사본을 옮겼으면 사본 옆이다. 원장 자리(`fd.db` 옆)에는
  두 원장을 따로 맞댄(`verify`) 뒤에 손으로 남긴다(업그레이드 6 이 그렇게 한다) - 원장 자리에 표지 없는 `fd.db` 가 있으면 Postgres
  원장의 `migrate` · 서버가 선다.
- 옮기고 이관 표지를 남긴 뒤, 원본 옆의 판올림 전 사본(`<원본>.bak-*`, 옆 파일 포함)을 새 디렉토리
  `<원본>.pre-import-<시각>.bak/` 로 옮긴다(지우지 않는다). 그 파일은 이제 원장이 아니고, 그 사본은 뒤에 그 자리에 놓일 원장의
  사본이 아니다. 예행 · 거절 · 실패에서는 옮기지 않는다.
- 사전 검사가 못 보는 거절(대상의 CHECK, 위 상한 밖 칸의 인덱스 항목 크기, 권한)은 예행이 본 실행과 똑같이 받는다. 예행은 실행기 잠금도
  본 실행처럼 쥔다.

## 여러 저장소

한 제품이 저장소 여럿으로 갈리면 루트 폴더에 `.flightdeck.yaml` 로 멤버를 선언하고 루트에서 한 번만
띄워 전부를 관장한다. 절차는 [여러 저장소](docs/workspaces.ko.md)에 있다.

### 서브 프로젝트

저장소 하나 안을 이름 붙은 경로 범위로 나눈다(예: `board` = `web/board`). 정의는 프로젝트마다 서버 원장에 있고, 고칠 때마다
누가 · 언제 · 왜 · 무엇을 바꿨는지가 개정 하나로 남는다.

```bash
fd project sub ls [--history [--limit N]] [--project <프로젝트>]   # 정의 · 개정 머리 · 워크스페이스 명부 (· 개정 이력)
fd project sub set board web/board --reason "보드 화면을 떼어 본다" [--rev N]
fd project sub rm board --reason "합쳤다" [--rev N]
fd project sub ack --reason "새 최상위 폴더를 봤고 그대로 둔다"
fd project sub pin <항목> board [--project <프로젝트>]   # 카드를 서브 프로젝트 board 에 고정한다
fd project sub pin <항목> --auto                         # 고정을 풀고 경로로 읽는다
```

- 경로는 저장소 루트 기준이다. 절대 경로 · `..` · 글롭 · 역슬래시는 받지 않고, `a/` · `a//./` 는 `a` 로 읽는다. 대소문자를 가른다.
  앞뒤에 공백 · 탭 · 개행이 붙은 경로는 다듬지 않고 거절하고, 정리한 꼴도 같은 검사를 다시 거친다(`./C:/src` 는 정리하면 드라이브
  꼴이라 거절한다). 그래서 저장된 값을 그대로 다시 내면 늘 받는다.
  두 이름의 범위가 겹치거나(한쪽이 다른 쪽을 품는 것도) 워크스페이스 루트에서 멤버 저장소 자리와 겹치면 거절한다.
- `--rev N` 을 주면 그 사이 다른 쓰기가 있었을 때 거절한다(응답에 지금 개정과 정의가 실린다). 같은 정의로 다시 set 해도 개정이
  하나 남는다(사유 · 기준이 기록이다). `ack` 는 정의를 안 바꾸고 「지금 기본 브랜치 머리와 최상위 이름을 보고 그대로 둔다」를 남긴다.
- 고치는 것은 계정이 정해진 기기 토큰(`fd login`)이나 화면이다. 세션 안에서 부르면 그 세션의 몫으로 남는다(그 기기가 자기 세션으로
  귀속했다는 뜻이다). 세션 환경이 있는데 서버에서 그 세션을 못 찾으면 아무것도 안 쓰고 선다(밀린 아웃박스도 안 보낸다). 요청이
  나가기 전에 서버에 닿지 않으면 거절한다. 요청이 나간 뒤 응답을 잃으면(응답 없이 끊김, fd 오류 본문이 아닌 게이트웨이 502 · 503 ·
  504) 「못 고쳤다」 없이 「결과 모름 — `fd project sub ls --history --project <프로젝트>` 로 확인 뒤 다시」만 낸다 - 이미 반영됐을 수
  있다(서버 확인이 필요한 다른 쓰기 명령도 같은 갈래로 「`fd status` 로 확인 뒤 다시」를 낸다). 응답 상태를 받은 거절(4xx, fd 서버가
  낸 오류 본문의 503 등)은 본문이 끊겨도 확정 거절이다.
  같은 멱등 키로 다시 보내면 처음 성공한 응답을 그대로 돌려주고, 그 키를 다른 쓰기에 다시 쓰면 어느 쪽이 먼저였든 409 다.
- `--history` 는 개정을 새것부터 싣는다. `--limit N` 이 줄 수를 정하고(기본 · 상한 200), 응답이 바이트 상한에 닿으면 거기서 끊고
  「더 오래된 개정이 있다」를 붙인다. ack 가 본 최상위 이름 목록은 크므로 기본으로 빼고(서버가 그 칸을 읽지도 않는다), API 에서
  `base_top=1` 을 줄 때만 싣는다(빈 트리면 `[]`). 그 목록이 JSON 으로 1 MiB 를 넘으면 ack 를 남기지 않는다(409
  `subproject_base_too_large`, 사유에 크기). UTF-8 이 아닌 이름 바이트는 U+FFFD 로 바꿔 남긴다.
- 개정 이력은 추가 전용이다(UPDATE · DELETE · TRUNCATE 를 트리거가 막고 앱 역할에는 TRUNCATE 권한이 없다). 앱 접속 계정이 표의
  소유자인 배포(역할을 나누지 않은 배포)에서는 트리거를 끄거나 지우는 DDL 까지는 못 막는다 - 기준선의 판단 · 이벤트와 같은 한계다.
- 서브 프로젝트 개정이 있는 프로젝트는 `fd project rm` 으로 지우지 않는다(다른 프로젝트의 개정이 그 프로젝트의 세션을 가리켜도).
- 판단 export 에는 서브 프로젝트 정의 · 개정이 없다 — 되살리면 잃는다(`fd export --judgments` 는 판단 폐포 표만 낸다). 그것까지
  지키려면 DB 째 덤프한다(「Postgres 원장의 매일 덤프」).
- 이 판이 보장하는 것은 다음 읽기(`ls` · GET)에 반영되는 것까지다. 열린 보드에 바로 알리는 신호는 아직 없다.

카드의 갈래(어느 서브 프로젝트 몫인가)는 저장하지 않고 읽을 때 카드의 경로로 정한다.

- 경로가 모두 한 서브 프로젝트 범위 안이면 그 갈래다. 워크스페이스 루트에서는 멤버 저장소의 자리도 갈래다(서브 프로젝트가
  먼저, 멤버가 뒤). 경로가 없거나, 범위보다 넓거나(저장소 전체 `.` 포함), 둘 이상에 걸치거나, 어느 범위에도 안 드는 경로(절대
  경로 · `..` 포함)가 있으면 프로젝트 몫이고, 그 까닭과 닿은 갈래(8개까지, 넘으면 「외 N」)가 함께 나온다.
- `fd show <항목>` 머리에 「갈래: …」 줄이, `fd project sub ls` 에 「열린 카드(진행 중 포함): 갈래마다 열린 카드 수(고정 수) ·
  프로젝트 몫」 줄이 나온다. 살아 있는 서브 프로젝트도 워크스페이스 멤버 자리도 없는 프로젝트의 화면에는 이 줄이 없다(카드가 모두
  프로젝트 몫이다). show · 보드가 정의 ·
  명부를 못 읽으면 그 축만 빠지고(show 는 「갈래: 못 읽었다」와 원인) 나머지는 그대로 나온다.
- `pin` 은 사람이 고른 서브 프로젝트를 카드에 고정한다 - 경로 판정보다 이긴다. 진행 중 카드도 고정할 수 있고, 닫힌 카드는 새
  고정을 거절하되 `--auto` 풀기는 받는다. 없는 이름 · 워크스페이스 명부와 겹쳐 가려진 이름은 거절한다. 고정은 카드의 개정 번호 ·
  사람 차례 표지를 안 바꾼다. API 는 `expected_pin`(빈 글이면 「자동이었다」) · `expected_def_rev` 로 그 사이 다른 쓰기를 거절할
  수 있다. `expected_def_rev` 는 정의의 개정 번호라 ack 도 개정을 올린다 - 정의가 그대로여도 ack 뒤에는 어긋난다.
- 고정한 이름의 정의를 지우거나 그 정의가 가려지면 카드는 경로로 읽히고, show · ls 가 「고정한 서브 프로젝트 … 가 정의에 없다」를
  말한다. `rm` 결과 줄은 그 지우기가 푼 고정(그 이름에 살아 있던 고정 - 이미 가려진 정의의 고정은 자동으로 읽히고 있어 세지 않는다)의 열린 ·
  닫힌 카드 수를 내고, 없으면 「풀린 고정 0」이다. 카드를 다른 프로젝트로 옮기면 고정이 풀린다(옮긴
  기록에 앞 고정이 남는다).
- 고정 · 그 기록 · 멱등 기록이 한 트랜잭션이다. 같은 멱등 키의 재시도는 지금의 세션 · 명부 확인을 다시 지난 뒤 처음 응답을 그대로
  돌려준다(그 사이 고정이 바뀌었어도 되돌리지 않는다 - 결과 줄의 갈래도 「첫 처리 당시 갈래」다). 거절은 남기지 않아 같은 키로 다시 판정한다. 세션 · 결과 모름 갈래는 정의
  쓰기와 같고, 결과 모름의 확인 명령은 `fd show <항목> --project <프로젝트>` 다. 이 동사를 모르는 옛 서버(그 판은 모르는 경로를 화면의
  평문 404 로 낸다)면 아무것도 안 쓰고(밀린 아웃박스도 안 보낸다) 「404 (코드 없음) - 서버 판이 이 판보다 낮을 수 있다(fd doctor
  로 서버 판을 보고, 낮으면 /fd-update 로 서버를 올려라)」를 낸다.
- 갈래는 겹침 · 선점 · 레인 · 추천 판정에 안 들어간다. MCP 도구에도 갈래 인자가 없다(`show` 의 갈래 줄로 읽기만 한다).

정의가 저장소 모양을 따라가지 못하면(폴더를 옮겼다 · 새 최상위 폴더가 생겼다) 「낡음」으로 알린다. `ls` · doctor · 보드 ·
배너는 기본 브랜치 몫이다 - 서버가 기본 브랜치 끝의 나무를 같은 시점의 정의 · 명부 · 마지막 `ack` 기준과 맞댄다. 정의가 없으면 git 을 안 읽는다. 따로 경고
행 · 이벤트를 만들지 않는다(읽을 때마다 잰다).

```
낡음(기본 브랜치 1a2b3c4d5e6f · 개정 7 · 기준 개정 5): 낡음 1건 · 아직 없음 1 · 미확인 1
  ⚠ board 범위 비움. 칠 명령: fd project sub set board web/board --project p --rev 7 --reason 'board 를 web/board 로 옮김' (새 최상위 web 도 함께 풀린다)
  · api, 브랜치 mu-api 에 있음
  ? 새 최상위: 미확인(기준 없음, fd project sub ack). 칠 명령(채워라): fd project sub ack --project p --reason '<사유>'
```

- 표지: `⚠` 경고, `·` 아직 없음, `?` 미확인.
  - `⚠ 범위 비움` · `⚠ 범위 경로 없음(…)`: 범위 경로가 (전부 · 일부) 끝에 없다. 살아 있는 선점이 쥔 브랜치의 HEAD 에 있으면
    경고가 아니라 `· …, 브랜치 B 에 있음`(아직 없음, 분리된 HEAD 면 짧은 sha)이다. 선점 브랜치를 다 못 읽었으면 비었다고 정하지
    않고 미확인이다. 선점 세션의 워크트리는 서버 저장소의 워크트리 목록과 실경로가 **정확히** 같을 때만 그 HEAD 로 읽는다(워크트리의
    하위 디렉토리에서 연 세션 · 목록에서 사라진 워크트리는 미확인). 보드 · 배너는 5초보다 묵은 목록 보관본의 HEAD 를 쓰지 않는다.
  - `⚠ 가려짐`: 이름이 프로젝트 · 멤버 id 와 같거나 멤버 저장소 자리와 겹쳐 갈래로 안 읽히는 정의다(나무를 못 읽어도 낸다).
  - `⚠ 새 최상위`: 마지막 `ack` 뒤에 생긴 최상위 이름이 어느 범위 · 멤버 자리에도 안 든다. `ack` 가 한 번도 없으면 미확인(기준
    없음)이다. gitlink(서브모듈) 자리는 있음으로 보되 그 안을 열지 않는다.
- 미확인 사유: 기준 없음(`no_baseline`) · 기준 · 건강 재료를 원장에서 못 읽음(`base_unread` · `health_unread`) · 저장소 경로 없음
  (`no_repo`) · 기본 브랜치 없음(`no_ref`) · 최상위 목록 잘림 · 상한 넘음(`top_truncated` · `too_large`) · UTF-8 이 아니거나 치환 문자(�)를
  담은 최상위 이름(`top_lossy`) · 경로를 못 물음(`path_refused`) · 선점 브랜치를 다 못 읽음 · 16개 밖(`heads_unread` · `heads_capped`) · 시간 초과
  (`timeout`) · 저장소를 안전하게 못 읽음(`repo_outside` · `lazy_fetch_unguarded`) · 그 밖의 git 실패(`git_failed` 등).
- 칠 명령에는 대상 `--project` 와 잰 때의 `--rev` 가 붙는다 - 그 사이 다른 쓰기가 있으면 거절된다. 폴더 옮김이 증명될 때(범위의
  모든 경로가 한 접두로 옮겨졌다)만 경로를 채운 명령이고, 아니면 「칠 명령(채워라): fd project sub set board '<새 경로…>' …」 틀과
  「지울 것이면: fd project sub rm …」이다. `-` 로 시작하는 경로(따옴표로도 깃발로 읽힌다) · 제어 문자 · UTF-8 이 아닌 이름 · 같은
  내용의 목적지가 둘 이상인 옮김(git 이 고른 짝이 후보 하나일 뿐이다)도 틀이다. 틀은 사람이 채울 자리(경로 · 사유)가 `<…>` 자리표시라
  그대로 붙여 넣으면 CLI 와 서버가 거절한다(쓰기 0). 구체 명령의 사유는 서버 상한(2000자) 안에서 앞 몇 쌍과 「외 n곳」으로 짓는다.
  `ls` 만 옮김을 잰다 - 보드 JSON · 배너는 diff 를 안 띄워 늘 틀이다.
- 어디에 나오나: `fd project sub ls`(위 블록), `fd doctor` 서버 절의 「서브 프로젝트 낡음」 줄, 보드 JSON 의 `subproject_health`,
  조정 세션(사람이 띄운 Claude Code 세션) 배너 첫 줄 끝의 ` · 서브 프로젝트 낡음 N건(fd project sub ls)`(경고가 있을 때만).
  그 앞에 조정 역할이 붙는다: ` · 이 세션: 서브 프로젝트 board 조정(보드 알림 받음)` · ` · 이 세션: 프로젝트 조정(이 기계에 보드 없음)`.
  역할은 이 세션을 띄운 폴더(`CLAUDE_PROJECT_DIR`)가 그 저장소의 어느 서브 프로젝트 범위 안인가이고, 괄호는 이 기계의 보드가 이
  세션에 알림을 보낼 수 있게 받는 곳을 적었는가다(보드 알림 받음 · 이 기계에 보드 없음 · 보드 알림 등록 못 함 · 보드 알림 등록
  미확인 - 요청은 나갔는데 응답을 잃어 적혔는지 모른다). 띄운 자리를 못 쟀거나 옛 서버면 역할을 안 붙인다. 서버는 카드 하나에 대해 어느 조정 세션부터 알릴지(받는 세션 사다리: ① 그 카드의 세션 ② 카드
  서브 프로젝트 ③ 프로젝트 ④ 워크스페이스 루트 ⑤ 프로젝트 전체)를 `GET /api/v1/inbox?project&item` 으로 낸다(accounts 단계는 원장 소유자의 기기만).
  `set` · `rm` · `ack` 뒤에는 서버에서 다시 읽어 「남은 낡음(쓰기 개정 N · 지금 개정 M): …」를 낸다 - 두 수가 다르면 그 사이 남의
  쓰기가 끼었다. 그 읽기가 실패해도 쓰기는 끝났고(「쓰기는 끝났다(개정 N). 남은 낡음은 못 읽었다(…)」) 종료 코드는 0 이다.
- 안 받음은 깨끗함이 아니다: 이 칸을 모르는 옛 서버면 `ls` 는 「낡음: 이 서버는 안 낸다(재지 않았다)」, doctor 는 「이 서버는 서브
  프로젝트 낡음을 안 낸다」다. 서버에 못 닿아 캐시를 보이면 「캐시된 응답이라 지금 경고가 아니다」를 붙이고, 배너는 꼬리를 안 단다.
- `land` 차례와 `finish` 응답 끝에는 이 브랜치 몫이 붙는다(CLI · MCP · `fd lane wait` 가 같은 글을 낸다). 세션 워크트리의 HEAD
  가 아직 기본 브랜치 끝의 조상이 아니면 갈림점(merge-base) · HEAD · 끝의 나무로 「이 브랜치가 비운 범위 · 더한 최상위」를 잰다:

  ```
  서브 프로젝트 낡음(이 브랜치 몫) 1건:
    ⚠ board 범위 비움. 칠 명령: fd project sub set board web/board --project p --rev 2 --reason 'board 를 web/board 로 옮김' (새 최상위 web 도 함께 풀린다)
  ```

  - 앞 3건만 명령과 함께 내고 나머지는 「외 n건(이 브랜치 몫이라 fd project sub ls 에는 없다)」로 센다 - `ls` 는 기본 브랜치 몫만
    보인다. 이 브랜치가 더한 최상위의 `ack` 는 랜딩 뒤에 쳐야 듣는다(「프로젝트 몫이면 랜딩 뒤: …」).
  - `land` 는 비운 범위가 있을 때만 옮김 diff 를 하나 띄워 명령을 채운다. `finish` 는 diff 를 새로 띄우지 않는다 - 그 명령은 틀이다.
  - 랜딩 뒤에는 `land` 가 아무 말도 안 하고, `finish` 는 기본 브랜치 몫에 경고가 있을 때만 「서브 프로젝트 낡음 N건(기본 브랜치, 이
    브랜치 탓인지는 안 쟀다): fd project sub ls」 한 줄이다.
  - 조상 판정이 실패하면(그런 ref 없음 · 공통 조상 없음) 랜딩 전으로 접지 않고 미확인이다. 세션 워크트리는 서버 저장소의 워크트리
    목록에서 찾는다(못 찾으면 HEAD 미확인).
  - 꼬리는 차례 · 마무리가 커밋된 **뒤** 응답 기한(요청이 들어온 때부터 3초)의 남은 몫 안에서만 잰다. 넘기면 「서브 프로젝트
    낡음(이 브랜치 몫): 미확인(시간 초과)」이고 차례 · 마무리는 그대로 성공이다. 기한 안에 정의가 있는지조차 못 읽었으면 꼬리가 없다
  (서브 프로젝트를 안 쓰는 프로젝트에 미확인을 내지 않는다). `finish` 의 꼬리는 첫 응답에 실려, 같은 멱등 키로
    다시 보내면 지금 다시 재지 않고 그 꼬리를 그대로 받는다. 정의가 없으면 꼬리가 없다. 옛 서버도 꼬리가 없다(「0건」이라고 쓰지 않는다).
- 시간 상한은 보드 · 배너 2초, `ls` · doctor 5초다. 넘으면 그 축만 미확인(시간 초과)이고 나머지는 그대로 나온다.
- 한계:
  - 선점 브랜치의 HEAD 는 서버 저장소의 워크트리 목록에서 세션의 워크트리를 찾아 읽는다. 다른 기기의 워크트리는 못 찾아 미확인이
    된다(서버 저장소의 HEAD 로 대신하지 않는다).
  - `ack` 기준은 이름만 남긴다. 기준 때 gitlink 였던 이름이 같은 이름의 디렉터리로 바뀌어도(또는 그 반대) 새 최상위로 안 잡힌다.
  - 원장 재료 일부를 못 읽으면 그 단계부터만 미확인이다(기준만 못 읽었으면 범위 · 가려짐은 그대로 낸다).

## 서버가 죽으면

`SessionStart` 가 배너를 주입한다 — 조정 기구가 있는 줄 알고 움직이는 에이전트가 없도록.

```
⚠ 조정 서버 미도달(http://localhost:7420, 마지막 접속 14:02 · 37분 전).
  되는 것: 코드 작성·커밋·조사 전부. 이미 선점한 항목의 작업.
  안 되는 것: 새 항목 선점 · 다른 세션의 현재 상태.
```

읽기는 마지막 스냅숏을 낡음 표시와 함께 내고, 판단·노트는 쌓였다가 재연결 때 재생된다. 선점·발번·
랜딩 레인은 거절된다 — 오프라인에서 허용하면 배타가 거짓이 된다.

## 문제 해결

먼저 `fd doctor` 를 돌려라. 플랫폼 축과 서버 상태를 하나씩 이름으로 낸다.

| 증상 | 볼 곳 |
|---|---|
| 보드가 비어 있다 | 아무도 항목을 안 쥐었으면 그것이 정상이다. 이상하면 `fd doctor` 의 `FD_URL` 부터 |
| 훅이 아무것도 안 한다 | `bin/fd` 를 직접 돌려 본다 — Go 가 없으면 안내가 나온다 |
| 도구가 안 보인다 | `.mcp.json` 의 `type` 이 `stdio` 인가 |
| 보드에 `브랜치 ?(못 읽음)` | 서버 컨테이너에 저장소가 안 마운트됐다(`FD_REPOS`) |
| codex 에서 카드가 안 뜬다 | 훅 승인 전이다 — `codex` TUI 를 한 번 띄운다 |

## 설계 원칙

1. **파생 가능한 사실에는 쓰기 API 를 만들지 않는다.** 검사가 아니라 부재로 강제한다.
2. **세션이 외워야 할 개념 수를 늘리지 않는다.** 도구가 늘면 핸드오프·후속 등록 같은 뒤쪽 규율이 먼저 빠진다.
3. **정합성은 REST, MCP 는 그 위의 얇은 껍데기.** 둘 다 같은 함수를 부른다.

그리고 **생존 판정 불리언이 없다.** "저 세션 살아 있나"에 예/아니오로 답하지 않고 신호별 나이만 낸다 —
그 판정이 실측에서 두 번 틀렸기 때문이다. 이유와 안 만든 것의 목록은 [개념과 동작](docs/concepts.ko.md)과
설계 정본 [DESIGN.md](DESIGN.md)에 있다.

## 실제 운영

2026년 8월 운영 원장에서, 한 머신의 **세션 24개가 10분 창 안에 동시에** 신호를 냈고 그중 22개가
같은 두 저장소를 만지고 있었다. 첫 열흘 동안 겹침 처방이 601건 나갔고 랜딩 줄서기는 두 저장소 합쳐
157회였다.

## 개발

저장소 루트가 곧 플러그인 루트다. 서버·CLI·MCP·훅은 `server/` 의 Go 모듈 하나에서 나온다.

```bash
cd server
gofmt -l .                                            # 빈 출력
go vet ./... && GOOS=linux go vet ./... && GOOS=windows go vet ./...
# 시험: PG 시험 컨테이너를 띄워 FD_TEST_PG 로 주고, 끝나면 내린다(수 분 걸린다)
(p=fdtest-$(basename "$(dirname "$PWD")"); trap 'docker compose -f ../compose.test.yaml -p "$p" down' EXIT; trap 'exit 143' HUP INT TERM; docker compose -f ../compose.test.yaml -p "$p" up -d --wait && FD_TEST_PG="postgres://postgres@$(docker compose -f ../compose.test.yaml -p "$p" port pg-test 5432)/postgres?sslmode=disable" go test ./...)
```

시험은 Postgres 에서 돈다. 시험 전용 컨테이너는 `compose.test.yaml` 이고(Docker 가 필요하다), 시험은 그 주소를
`FD_TEST_PG` 로 받는다. `FD_TEST_PG` 가 없으면 시험은 건너뛰지 않고 **실패**한다. 위 한 줄이 띄우기 · 돌리기 ·
내리기를 다 하고, 시험이 실패하거나 셸이 끊겨도 컨테이너를 내린다.

코드가 바뀐 push 는 `.claude-plugin/plugin.json` 의 `version` 을 같이 올린다 — 안 올리면
`/plugin update` 가 새 코드를 안 가져온다. 구성과 관문의 자세한 이유는 [개발](docs/development.ko.md)에 있다.

## 출처

flightdeck 은 플러그인 모음 [kweiza-cc-plugins](https://github.com/Kweiza/kweiza-cc-plugins) 의
`plugins/flightdeck` 에서 자랐고 2026-09-24 에 0.38.3 을 기준으로 여기로 분리됐다. 그전의 이력과,
문서·코드 주석이 인용하는 커밋 sha 는 그 저장소에 있다.

## 라이선스

MIT — [LICENSE](LICENSE) 를 보라.
