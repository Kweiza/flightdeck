<!-- 이 파일은 사람이 읽는 참조본이다. Claude Code 는 SKILL.md 만 읽는다 —
     이 파일을 고쳐도 스킬 동작은 안 바뀐다.
     한글이 정본이다: 여기를 먼저 고치고 SKILL.md 를 맞춰라. -->
---
name: fd-update
description: 서버·플러그인·DB 를 최신으로 올린다. "갱신" · "업데이트" · "최신인지 확인" · "새 버전 나왔다" · 보드가 낡았거나 브랜치를 못 읽을 때 쓴다.
---

# 갱신

낡음은 세 축이다 — **플러그인 · 서버 · DB**. 셋은 따로 낡고, 하나만 고치면 나머지는 그대로다.

## 1. 무엇이 낡았는지 잰다

```
fd status | head -1
fd doctor
claude plugin list
```

`fd status` **첫 줄이 판정이다.** `파생 git@…` 이어야 서버가 git 을 읽고 있다.
`파생 db@…` 나 `브랜치 ?(못 읽음)` 이면 **그 서버의 겹침·브랜치·발자국은 전부 못 믿는다** —
갱신 대상이지 참고 자료가 아니다.

**`/healthz` 의 `ok=true` 를 최신 판정으로 쓰지 마라.** 몇 달 낡은 서버도, git 을 못 읽는
서버도 똑같이 `ok` 를 낸다. 그것은 "떠 있다"만 말한다.

## 2. 순서가 있다

**푸시 → 마켓플레이스 → 플러그인 → 컨테이너.** 마켓플레이스가 git 원격이라,
`plugin.json` 버전을 올려 **푸시하지 않으면 갱신이 아예 오지 않는다.** 순서를 건너뛰면
옛 판을 다시 설치하고는 최신이라고 믿게 된다.

## 3. 바꾸기 전에 새 판에게 묻는다

원장은 Postgres 다(README 「Postgres 원장」). 4 의 플러그인 갱신 뒤 새 자리에서 `if [ -e ~/.flightdeck/compose.env ]; then echo '선택 파일의 옛 자리 ~/.flightdeck/compose.env 는 서버가 쓸 수 있는 /data 안이라 더는 읽지 않는다 - 내용을 확인한 뒤 /etc/flightdeck/compose.env 로 옮기고 다시 돌린다: sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /etc/flightdeck && mv -n ~/.flightdeck/compose.env /etc/flightdeck/compose.env (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PG_INSTANCE+x}${FD_PG_DATABASE+x}" ]; then echo 'FD_PG_INSTANCE · FD_PG_DATABASE 는 셸에서 주지 않는다 - 어느 원장(볼륨 · DB)인지는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저라 새 셸에서 빠지면 다른 원장으로 뜬다: 값을 선택 파일에 적고 unset FD_PG_INSTANCE FD_PG_DATABASE 뒤 다시 돌린다 (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PUBLISH_ADDR+x}" ]; then echo 'FD_PUBLISH_ADDR 는 셸에서 주지 않는다 - 서버 포트를 게시할 주소는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저고 빈 값은 모든 인터페이스로 접혀 루프백 묶기를 말없이 푼다: 값을 선택 파일에 적고 unset FD_PUBLISH_ADDR 뒤 다시 돌린다 (README 「계정 단계로 옮기기」)' >&2; false; fi && FD_UID=$(id -u) FD_GID=$(id -g) COMPOSE_ENV_FILES="$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)" docker compose run --rm --build --no-deps migrate selfcheck --migrate-first` 로 묻는다.

**재기동해도 되는가**에만 답한다 — 그 바이너리가 실행되는가, DB 증분 계획이 거절이 아닌가. `--migrate-first` 는 판올림을 기다리는 원장(이 판보다 낮은 Postgres 원장 - 4 의 올리기에서 migrate 가 서버보다 먼저 올린다)을 거절로 세지 않는다 — 다만 migrate 가 원장을 바꾸기 전에 거는 판정(증분 경로 · 로케일 · 인덱스 키 상한)을 **같은 함수**로 읽기만 해서 지나야 받는다(지나지 못하면 migrate 도 4 에서 선다 - 그 사이 옛 서버를 내리지 않게 여기서 선다). 원장이 이 판보다 높거나 판올림 계획이 거절이면 그대로 거절이다. 점검 컨테이너는 4 의 올리기와 같은 `FD_UID` · `FD_GID` 로 돈다 — 원장 디렉토리(0700)의 주인이 기본 uid 1000 이 아니면 그 uid 로는 `/data` 를 못 읽어 정상 원장을 거절한다.
**서버 · 원장 컨테이너가 붙는 망은 고정 이름 external 이다**(`<배포 이름>-net`, 기본 `flightdeck-net` - README 「Postgres 로 띄우기」 준비 1). 그 망이 생기기 전의 판은 판 디렉토리의 기본 망이라 갱신마다 새 망 · 새 게이트웨이였다. 망이 없으면 위 점검이 `network flightdeck-net declared as external, but could not be found` 로 선다 - 아무것도 안 내렸다. 그때 한 번 만들고 그 망의 IPv4 게이트웨이를 잰다(배포 이름은 선택 파일의 `FD_PG_INSTANCE=` 줄, 없으면 `flightdeck` - 만들기와 재기가 같은 이름을 쓴다): `fdi=$(sed -n 's/^FD_PG_INSTANCE=//p' /etc/flightdeck/compose.env | tail -n 1) && docker network create "${fdi:-flightdeck}-net" >/dev/null && docker network inspect "${fdi:-flightdeck}-net" -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' | grep -v -e : -e '^$'` (만들기가 내는 망 id 는 버린다. 게이트웨이마다 한 줄이고 IPv6 를 켠 망의 IPv6 줄은 거른다 - 남는 한 줄이 잰 값이다). 도는 서버가 `FD_TLS=proxy` 이고 신뢰 주소(`FD_TRUSTED_PROXY`)에 지금 망의 게이트웨이 항목이 있으면 선택 파일의 그 목록에서 옛 게이트웨이 항목만 잰 값의 `/32` 로 바꾸고 다른 항목은 그대로 둔다(README 「계정 단계로 옮기기」의 신뢰 주소) - 도는 서버는 선택 파일을 다시 읽지 않아 그대로 돈다. 그 뒤 이 점검부터 다시 돈다. 항목을 고치지 않으면 4 의 ④ 가 고칠 줄을 내고 내리기 전에 선다.
**되돌릴 때도 이걸 먼저 물어라.** DB 버전이 그 판이 아는 것보다 높으면 거절이 나온다. 망이 생기기 전의 판으로 되돌리면 그 판은 판 디렉토리의 기본 망(`<그 판의 compose 프로젝트>_default` - 프로젝트 이름은 판 디렉토리 이름에서 점을 뺀 것이다)에 붙어 게이트웨이가 바뀌고, 그 판의 맞대기는 이것을 안 잰다. 그래서 `FD_TLS=proxy` 이고 신뢰 주소가 지금 망의 게이트웨이면 **4 를 돌기 전에** 고친다: 위 점검(그 판 자리의 `compose run`)이 그 망을 이미 만들었다(그 판이 `selfcheck` 를 몰라 점검이 서도 망은 만들어진다). 그 판 자리에서 `docker network inspect "$(basename "$PWD" | tr -d .)_default" -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' | grep -v -e : -e '^$'` 로 IPv4 게이트웨이를 재고, 선택 파일 `FD_TRUSTED_PROXY` 목록에서 지금 게이트웨이 항목만 그 값의 `/32` 로 바꾼 뒤(다른 항목은 그대로) 4 를 돈다 - 도는 서버는 선택 파일을 다시 읽지 않아 4 가 내릴 때까지 그대로 받는다. 올린 뒤 README 「계정 단계로 옮기기」의 재기 줄로 다시 재 고치는 것은 이 순서를 놓쳤을 때의 복구다(고칠 때까지 프록시로 오는 요청이 모두 403 이다). 망(`<배포 이름>-net`)은 되돌린 동안 안 쓰이지만 `docker network prune` · `docker system prune` 으로 지워지지 않았다면 그대로 남아, 다시 앞으로 올리면 같은 게이트웨이다 - 지워졌으면 위 점검이 망 없음으로 서니 위 문단대로 다시 만들고 잰다.
(`모르는 명령: selfcheck` 가 나올 만큼 옛 판이면, 그 판의 `serve` 가 기동에서 같은 이유로 멈춘다.)
**도는 서버가 SQLite 원장이면**(`docker inspect flightdeck` 의 `FD_DB` 가 `postgres://` 접속 URL 이 아니다) 이 판으로 갱신하지 않는다 — 이 판은 SQLite 원장을 열지 않고, compose 는 Postgres 배치 하나다. 옛 서버를 그대로 두고 README 「업그레이드: SQLite 원장을 Postgres 로」로 옮긴다. 4 의 내리기 줄은 넷을 먼저 재고 하나라도 걸리면 내리지 않고 선다 — **서면 올리지 말고 멈추고 묻는다**. ① 선택 파일의 옛 자리 `~/.flightdeck/compose.env` 에 파일이 남았거나, 셸이 `FD_PG_INSTANCE` · `FD_PG_DATABASE` 를 주거나, 셸이 `FD_PUBLISH_ADDR` 를 준다(둘 다 빈 값도): 첫째는 서버가 쓰는 `/data` 안이라 더는 안 읽고(줄이 옮기는 명령을 낸다), 둘째는 어느 원장(볼륨 · DB)인지를 정하는 값이라 선택 파일에만 둔다 — 셸 값이 선택 파일보다 먼저라, 그 값이 빠진 셸에서는 다른 원장으로 뜬다. 셋째는 서버 포트의 게시 주소라 역시 선택 파일에만 둔다 — 셸의 빈 값은 기본값(모든 인터페이스)으로 접혀 선택 파일의 루프백 묶기를 말없이 푼다(README 「계정 단계로 옮기기」 1). ② 손으로 돌린 덤프(`run … db-backup once`)가 돈다: `down` 이 그것을 안 멈추고, 그 표 잠금에 새 판 migrate 의 DDL 이 실패한다 — 끝나기를 기다린다. ③ 도는 서버의 원장이 SQLite 다(위). 선택 파일이 없든, 계정 단계 줄만 있든, Postgres 준비를 꺼 둔 이름(`.off`)으로만 마쳤든 같다 — 옮기기는 README 절차가 한다. ④ 다음 기동이 도는 컨테이너와 다르다: 새 판 자리에서 올리기와 **같은 입력**(선택 파일 · 서버 토큰 · 인증 단계 · UID/GID · 읽은 저장소 마운트)으로 렌더한(compose 의 `config`) 설정과 도는 컨테이너(`flightdeck` · `db` · `db-backup`)의 `docker inspect` 를 새 판의 `fd deploy-diff`(새 서버와 같은 마운트 · UID/GID · 토큰 · 선택 파일로 띄운 `flightdeck` 서비스의 일회 컨테이너, 둘 다 표준 입력으로)가 구조로 맞댄다 - 서비스마다 게시 포트(주소 포함) · 마운트(원본 · 대상, 시크릿 파일 포함) · 원장 환경 키(`FD_DB` · `FD_LEDGER` · `FD_ATTACH_DIR` · `PGPASSFILE` · `POSTGRES_DB` · 덤프의 `PG*` · `FD_DB_BACKUP_DIR`)가 같아야 한다(`FD_ATTACH_DIR` 를 처음 싣는 갱신은 도는 쪽에 그 키가 없고 렌더가 compose 고정값 `/data/attachments` 일 때 같다고 친다 - 그 자리는 `/data` 마운트 맞대기가 진다). 구조가 같아도 새 서버가 기동 판정에서 서면 어긋남이다 — 같은 `fd deploy-diff` 가 렌더의 `flightdeck` 환경 · 기동 명령으로 서버가 기동 때 쓰는 **같은 판정 함수**(토큰 · 인증 단계 · 전송(`FD_TLS` · `FD_TRUSTED_PROXY` …) · 무인증 노출 · 듣는 주소 · 원장 관문)를 돌리고 - `FD_TLS=files` 면 인증서 · 키를 서버와 같은 함수로 실제로 읽어 짝을 재고(그래서 서버와 같은 마운트 · UID/GID 의 일회 컨테이너에서 돈다), 기동 명령의 `command: []` 는 이미지 기본값이 아니라 빈 명령이라 거절이며, 명령의 `--db` 는 `FD_DB` 대신 원장 관문 · 맞대기에 든다 -, 원장의 인증 단계 표지(도는 서버의 `FD_AUTH`)와도 맞댄다(예: `FD_TLS=proxy` 인데 `FD_TRUSTED_PROXY` 줄이 빠진 선택 파일). 기동 판정을 지나도 새 서버가 프록시의 연결을 거절하면 어긋남이다 - 도는 서버가 `FD_TLS=proxy` 이고 제 망 게이트웨이를 그 주소 하나짜리 항목(`/32` · `/128`)으로 신뢰하면(호스트의 프록시가 게시 포트로 붙는 배치) 같은 `fd deploy-diff` 가 다음 기동의 같은 계열 망 게이트웨이(그 일회 컨테이너가 붙은 새 판의 망 - 올리기가 붙을 바로 그 망)를 다음 기동의 `FD_TRUSTED_PROXY` 와 서버의 전송 관문과 같은 술어로 맞대고, 밖이거나 못 읽으면 잰 게이트웨이와 고칠 줄(목록에서 옛 게이트웨이 항목만 `<게이트웨이>/32` 로 바꾸고 다른 항목은 그대로 둔다)을 낸다. 넓은 범위가 게이트웨이를 우연히 덮을 뿐이면 근거가 아니다 - 다음 게이트웨이가 밖이어도 경고 줄만 내고 지난다. 도는 서버가 멈췄거나 재시작 중이라 게이트웨이를 못 읽으면(또는 그 전송 정책을 서버의 해석으로 못 읽으면) 근거를 모르는 것이다 - 다음 기동의 망 게이트웨이가 다음 신뢰 목록 안일 때만 지나고, 아니면 `proxy-peer-unknown` 과 손으로 맞댈 줄을 낸다. 다르면 다른 칸의 **이름**만, 기동 판정은 거절 코드와 칸 이름만 낸다(값 · 처방 글은 안 낸다 - inspect · 렌더에 서버 토큰이 있다). 값은 잰 게이트웨이뿐이다(입력이 아니라 그 컨테이너의 경로 표에서 읽는다). 원장 접속 URL 은 명령 인자로 넘기지 않는다. 렌더가 서도(선택 파일이 없거나 `.off` 로 꺼 두었거나 pgpass 자리 줄이 없다 - compose 가 그 변수를 대고 선다) 어긋남이다. 선택 파일의 `COMPOSE_FILE` 줄은 그대로 둔다 — 이 판의 `compose.postgres.yaml` 은 빈 덮개라 렌더가 같고, 옛 판 설치본(되돌리기 배포)은 그 줄로 Postgres 배치를 고른다. 이 절과 아래 4 의 compose 머리(`COMPOSE_ENV_FILES=…`)는 `fd setup` 의 기동 명령 · 감시기의 컨테이너 사유와 같은 한 줄이다 — 그 파일이 있으면 compose 에 주고, 없으면 빈 값이라 기본 compose 다(Postgres 배치의 pgpass · 덤프 자리가 비어 렌더가 선다). 따로 고쳐 쓰지 않는다.

## 4. 갱신한다

```
claude plugin marketplace update <마켓플레이스>
claude plugin update flightdeck@<마켓플레이스>
[ ! -d ~/.config/flightdeck-board ] || ~/.claude/plugins/cache/<마켓플레이스>/flightdeck/<새 버전>/board/install.sh &&
fdp=$(docker inspect flightdeck -f '{{index .Config.Labels "com.docker.compose.project"}}') && fdw=$(docker inspect flightdeck -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}') && [ -n "$fdp" ] && [ -d "$fdw" ] &&
mounts=$(docker inspect flightdeck --format '{{range .Mounts}}{{if eq .Source .Destination}}{{println .Source}}{{end}}{{end}}') && nmounts=$(printf '%s\n' "$mounts" | grep -c .) && if [ "$nmounts" -gt 4 ]; then echo "도는 서버의 저장소 마운트가 $nmounts 개다 - 슬롯(FD_REPOS…FD_REPOS4)은 넷이라 다섯째부터 빠진다: 멈추고 묻는다" >&2; false; fi &&
export FD_REPOS="$(printf '%s\n' "$mounts" | sed -n 1p)" FD_REPOS2="$(printf '%s\n' "$mounts" | sed -n 2p)" FD_REPOS3="$(printf '%s\n' "$mounts" | sed -n 3p)" FD_REPOS4="$(printf '%s\n' "$mounts" | sed -n 4p)" &&
if [ -e ~/.flightdeck/compose.env ]; then echo '선택 파일의 옛 자리 ~/.flightdeck/compose.env 는 서버가 쓸 수 있는 /data 안이라 더는 읽지 않는다 - 내용을 확인한 뒤 /etc/flightdeck/compose.env 로 옮기고 다시 돌린다: sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /etc/flightdeck && mv -n ~/.flightdeck/compose.env /etc/flightdeck/compose.env (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PG_INSTANCE+x}${FD_PG_DATABASE+x}" ]; then echo 'FD_PG_INSTANCE · FD_PG_DATABASE 는 셸에서 주지 않는다 - 어느 원장(볼륨 · DB)인지는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저라 새 셸에서 빠지면 다른 원장으로 뜬다: 값을 선택 파일에 적고 unset FD_PG_INSTANCE FD_PG_DATABASE 뒤 다시 돌린다 (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PUBLISH_ADDR+x}" ]; then echo 'FD_PUBLISH_ADDR 는 셸에서 주지 않는다 - 서버 포트를 게시할 주소는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저고 빈 값은 모든 인터페이스로 접혀 루프백 묶기를 말없이 푼다: 값을 선택 파일에 적고 unset FD_PUBLISH_ADDR 뒤 다시 돌린다 (README 「계정 단계로 옮기기」)' >&2; false; fi && fdenv=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}') && dumps=$(docker ps -q --filter label=com.docker.compose.service=db-backup --filter label=com.docker.compose.oneoff=True) && if [ -n "$dumps" ]; then echo '손으로 돌린 덤프(db-backup once)가 돈다 - 끝나기를 기다렸다가 다시 돌린다' >&2; false; fi && fdtok=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_TOKEN=//p') && fdauth=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_AUTH=//p') && fdnext=$(if grep -qs '^FD_AUTH=' /etc/flightdeck/compose.env; then sed -n 's/^FD_AUTH=//p' /etc/flightdeck/compose.env | tail -n 1; else printf '%s' "$fdauth"; fi) && if [ -z "$(printf '%s' "$fdtok" | tr -d '[:space:]')" ] && [ "$fdnext" != accounts ]; then echo '도는 서버의 FD_TOKEN 이 비었거나(공백뿐도) 못 읽었는데 다음 기동의 인증 단계(선택 파일의 FD_AUTH= 줄, 없으면 도는 서버의 값)가 accounts 가 아니다 - 그대로 올리면 공용 토큰 없이(무인증으로) 뜬다: 내리지 않는다, 멈추고 묻는다' >&2; false; fi && fddb=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_DB=//p') && case "$fddb" in postgres://*) :;; *) echo '도는 서버의 원장(FD_DB)이 Postgres 접속 URL 이 아니다(SQLite 원장) - 이 판은 Postgres 배치뿐이라 그 원장을 열지 않는다: 내리지 않는다, 옛 서버를 그대로 두고 README 「업그레이드: SQLite 원장을 Postgres 로」를 따른다' >&2; false;; esac && if [ -n "$fdauth" ] && ! grep -qs '^FD_AUTH=' /etc/flightdeck/compose.env; then export FD_AUTH="$fdauth"; else unset FD_AUTH; fi && fddbc=$(docker ps -aq --filter label=com.docker.compose.project="$fdp" --filter label=com.docker.compose.service=db) && fdbkc=$(docker ps -aq --filter label=com.docker.compose.project="$fdp" --filter label=com.docker.compose.service=db-backup --filter label=com.docker.compose.oneoff=False) && fdins=$(docker inspect flightdeck "$fddbc" "$fdbkc") && fdcfg=$(cd ~/.claude/plugins/cache/<마켓플레이스>/flightdeck/<새 버전> && FD_TOKEN="$fdtok" FD_UID=$(id -u) FD_GID=$(id -g) COMPOSE_ENV_FILES="$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)" docker compose config --format json) && if ! printf '%s\n%s\n' "$fdins" "$fdcfg" | (cd ~/.claude/plugins/cache/<마켓플레이스>/flightdeck/<새 버전> && FD_TOKEN="$fdtok" FD_UID=$(id -u) FD_GID=$(id -g) COMPOSE_ENV_FILES="$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)" docker compose run --rm --build --no-deps -T flightdeck deploy-diff); then echo '다음 기동(새 판 자리에서 올리기와 같은 선택 파일 · 토큰 · 인증 단계 · UID/GID · 저장소 마운트로 렌더한 설정)이 도는 컨테이너와 다르다(위 줄이 다른 칸 이름 · 새 서버의 기동 판정 거절 코드 · 신뢰 프록시를 고칠 줄을 댄다) - 내리지 않는다, 옛 서버를 그대로 두고 멈추고 묻는다' >&2; false; fi && cd "$fdw" && COMPOSE_PROJECT_NAME="$fdp" COMPOSE_ENV_FILES="$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)" docker compose down &&
cd ~/.claude/plugins/cache/<마켓플레이스>/flightdeck/<새 버전> &&
{ FD_TOKEN="$fdtok" FD_UID=$(id -u) FD_GID=$(id -g) COMPOSE_ENV_FILES="$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)" docker compose up -d --build || { COMPOSE_ENV_FILES="$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)" docker compose logs --no-log-prefix migrate; false; }; } && { [ ! -d ~/.config/flightdeck-board ] || ~/.claude/plugins/cache/<마켓플레이스>/flightdeck/<새 버전>/board/install.sh --check; }
```

**보드 다시 설치부터 올리기까지 일곱 줄이 `&&` 한 사슬이다.** **보드는 컨테이너보다 먼저 다시 설치한다**(첫 줄, 보드를 쓰는 머신만): 새 보드는 옛 이름도 읽어 옛 서버와 함께 돌아도 되고, 새 서버가 새 이름(`status:human*`)으로 저장하기 시작하기 **전에** 깔려 있어야 옛 보드가 그 카드를 「대기」에 두고 수신함에서 놓치는 창이 없다(훅 · 보드는 이 판에서도 옛 철자로 보낸다 - 새 이름으로 적는 것은 서버다). `BOARD_READY` 대신 `BOARD_INSTALL_FAILED` 면 내리기 전에 선다. 올린 뒤 끝의 `install.sh --check` 가 떠 있는 보드가 새 서버를 읽고 `/healthz` 에 `convention: human` 을 내는지 다시 잰다. **내리기 전에 저장소 마운트를 전부 읽는다** — 이 값들은 어디에도 안 남는다. 둘째 줄은 README 「Postgres 로 띄우기」의 `fdwhere`, 셋째 · 넷째 줄은 `fdrepos` 의 조회 줄과 같은 글자다(시험이 맞댄다): 도는 서버의 compose 라벨(프로젝트 · 자리)과 저장소 마운트를 읽는다. docker 조회는 모두 따로 선 대입(`x=$(docker …)`)이라 docker 가 실패하면 그 자리에서 선다 — `[ -n "$(docker …)" ]` · `cd "$(docker …)"` 는 실패를 빈 값으로 읽고 지나간다. 마운트는 docker 가 낸 **한 줄을 경로 하나로** 읽어(`sed -n 1p` …) 차례로 슬롯에 넣는다 — 공백이 든 경로(`/repos/team one`)도 한 경로다. 하나도 못 읽으면(줄을 세는 `grep -c .` 가 0 으로 실패한다) 서고, 넷을 넘으면 다섯째부터 빠지므로 내리기 **전에** 선다. 공백으로 가르는 `set -- $(…)` · `readarray` · 배열은 쓰지 않는다: 앞은 공백 경로를 둘로 갈라 없는 경로를 붙이고, zsh 와 macOS 의 bash 3.2 에는 `readarray` 가 없어 사슬이 첫 줄에서 서고(127), zsh 의 배열은 1 부터 센다. 읽은 값은 `export` 로 이 셸에 남고 올리기가 그대로 넘긴다. 서버 · 마운트를 못 읽거나 내리기 줄의 관문이 서면 새 자리로 옮기지도
올리지도 않는다 — 서면 멈추고 묻는다. 줄을 나눠 따로 돌리지 않는다(앞 줄이 서도 뒷줄의 `up` 이 돈다).
**옛 자리에서 먼저 내린다** — 도는 컨테이너의 compose 라벨(프로젝트 · 자리)로 그 자리에서. compose 프로젝트 이름이 **버전 디렉토리**라,
새 자리에서 바로 올리면 컨테이너 이름이 충돌해 멈춘다. **서버 토큰 · 인증 단계(`FD_TOKEN` · `FD_AUTH`)도 내리기 전에 도는 서버에서 읽는다** — 내리기 줄이 이미 읽어 둔 그 서버의 env(`fdenv`)에서 꺼내고, 값은 출력하지 않는다. `FD_TOKEN` 은 올리기에 그대로 넘긴다. 클라이언트 쪽 사본(`~/.flightdeck/token` · `config.json`)은 읽지 않는다: 그것은 이 머신의 세션 자격증명이라 비었거나(기기 토큰으로 로그인한 머신) 옛 값일 수 있고, 그 값으로 올리면 서버가 무인증 · 다른 토큰으로 뜬다. `FD_TOKEN` 이 비었으면(공백뿐인 값도 - 서버는 그 값으로 기동을 거절한다) 다음 기동의 인증 단계가 `accounts` 가 아닐 때 내리기 **전에** 선다 — 다음 기동의 단계는 선택 파일의 `FD_AUTH=` 줄(마지막 줄, 빈 값이면 기본 `transition`), 그 줄이 없을 때만 도는 서버의 값이다(README 의 `fdwhere` 와 같은 글자) — 서면 멈추고 묻는다. `FD_AUTH` 는 값이 있고 선택 파일에 `FD_AUTH=` 줄이 없을 때만 넘긴다 — 비었거나(그 칸이 생기기 전의 판도) 파일에 그 줄이 있으면 넘기지 않고 선택 파일(없으면 기본 `transition`)이 정한다. 이 판정은 ④ 의 렌더 앞에서 한 번 한다 - 맞대기 렌더와 올리기가 같은 인증 단계를 본다. compose 는 셸 값을 선택 파일보다 먼저 읽어(빈 값도), 넘기면 파일에 고쳐 적은 단계(좁히기 · 되돌리기)를 도는 서버의 옛 값이 이기고 빈 값이 `accounts` 줄을 이긴다. 이 판정은 README 의 `fdwhere` 와 같은 글자다(시험이 맞댄다).

**저장소 마운트는 슬롯 넷이다(`FD_REPOS`~`FD_REPOS4`). 하나라도 빠뜨리면 조용히 기본값(홈)으로 되돌아간다.**
빈 슬롯은 첫 슬롯으로 접히도록 설계돼 있으니 그대로 넘겨도 된다. 그 값은 compose 치환 시점에만 쓰이고
컨테이너 env 에도 안 남아 흔적이 **마운트뿐**이라, 내린 뒤에는 못 읽는다. 좁혀 둔 머신에서 이걸
빠뜨리면 갱신마다 풀린다 — 실측(NAS): 등록 7건 중 **6건이 파생 불능**이었고 `healthz` 는 ok 였다.

**설치된 캐시 자리에서 띄운다.** 개발 저장소에서 띄우면 설치된 판과 도는 판이 갈라진다.
DB 증분은 compose 의 `migrate` 단계가 서버보다 먼저 얹고 얹기 전에 백업을 뜬다(서버는 그것이 성공한 뒤에만 뜬다). 올리기가 서면 사슬이 `logs migrate` 로 그 사유를 보인다 — 인덱스 키 상한을 넘는 행이 있으면 migrate 가 덤프를 뜨기 전에 그 행 좌표를 대며 원장을 그대로 둔 채 선다. 그 행을 고치지 말고 멈추고 묻는다(README 「판올림은 옮긴 때와 상관없이 한다」). Postgres 원장은 고정 이름 볼륨이라 자리가 바뀌어도 그대로다.

## 5. 갱신됐다는 증거를 본다

`fd status | head -1` 이 `파생 git@<방금 시각>` 을 내는지, `claude plugin list` 가 새 버전을
내는지 **둘 다** 본다. 하나만 보면 반쪽 갱신을 최신으로 착각한다. **보드를 쓰는 머신이면 `BOARD_READY` 가 두 번 나왔는지도 본다**(4 의 사슬: 내리기 전 다시 설치 · 올린 뒤 `--check`). 보드는 설치한 판 자리의 `board.py` 로 계속 돌아, 다시 설치하지 않은 옛 보드는 사람 차례 새 이름(`status:human*`) 카드를 「대기」에 두고 수신함에서 놓친다. `BOARD_INSTALL_FAILED` 면 멈추고 묻는다. **같은 서버를 보는 다른 기기의 보드도 그 기기에서 같은 갱신(이 스킬)으로 다시 설치한다** - 서버가 새 이름으로 저장한 뒤로는 그 기기의 옛 보드도 사람 차례 카드를 놓친다.

## 6. 사람이 할 일을 반드시 전한다

> **Claude Code 를 다시 시작해야 한다 — 창 하나가 아니라 열려 있는 세션마다.**
> MCP 서버는 기동 시 설정을 한 번 읽고 끝이라, 안 띄운 창은 옛 토큰·옛 도구를 계속 쓴다.
> 그때까지는 MCP 대신 CLI 를 써라(`fd pick` · `fd note` · `fd finish` 는 지금 된다).

이 말을 빼면 사용자는 "갱신했는데 안 된다"를 겪는다. 서버는 이미 새 판인데 화면만 옛 판이라
원인이 안 보인다.

## 안 하는 것

버전을 안 올리고 수동 빌드로 우회하기(그 서버는 낡은 채로 계속 돈다) · `healthz` 만 보고
최신이라 말하기 · 재시작 안내 빼먹기 · **다른 세션이 참조 중인 옛 플러그인 캐시 지우기**
(그 세션들의 훅·MCP 가 그 자리에서 깨진다).
