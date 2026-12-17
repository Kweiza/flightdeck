# flightdeck 조정 서버 — 멀티스테이지, CGO 0.
#
# CGO 를 끄는 것이 첫 결정이다. SQLite 드라이버가 순수 Go 구현(modernc.org/sqlite)이라
# 가능하고, 그래서 이 바이너리 자체는 libc 조차 필요 없다.
#
# ★ 그런데도 최종 이미지가 distroless 가 아니라 alpine+git 이다. 이 서버의 파생이
#   **git 을 exec 로 부르기 때문이다**(internal/gitreader — for-each-ref · log · diff ·
#   merge-base · worktree list · status). 브랜치 · sha · 미커밋 발자국 · 경로 겹침이
#   전부 그 축 위에 서 있어서, git 없는 이미지에서는 보드가 `브랜치 ?(못 읽음)` 과
#   `파생 결손` 만 낸다 — 서버는 멀쩡히 200 을 내므로 **고장이 안 보인 채로 반쪽이 된다.**
#   설계 §2 의 "공급망 표면을 바이너리 하나로"를 여기서 한 번 접는다. 접지 않으면
#   조정 계층의 절반이 없다. Postgres 원장의 도구(아래 postgresql17-client)가 같은 까닭으로
#   두 번째로 접는다 - 판올림 전 덤프가 pg_dump 를 exec 로 부른다.

# ★ 짓는 단은 **짓는 머신의 판**(BUILDPLATFORM)으로 돌고 대상 판(TARGETARCH)으로 교차 컴파일한다. 공개 이미지는 두 판
#   (linux/amd64 · linux/arm64, .github/workflows/image.yml)으로 올라가는데, 짓는 단까지 대상 판으로 돌리면 Go 컴파일 전체가
#   에뮬레이터 위에서 돈다. CGO 0 이라 교차 컴파일이 그대로 된다. 로컬 `--build`(BuildKit)에서는 두 값이 이 머신의 판이라 전과 같다.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETARCH
WORKDIR /src

# 의존을 먼저 받는다. 소스만 바뀌었을 때 이 계층이 캐시된다.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# ★ **이 컨텍스트에는 git 이 없다.** 빌드 컨텍스트가 `./server` 라 `.git` 은 애초에 안
#   들어온다 — 그래서 go 의 VCS 스탬프가 한 줄도 안 붙는다. 실측(2026-08-06)에서 살아 있는
#   :7420 이 `/healthz` 에 `build.known=false` 를 냈다. 서버가 자기 판을 못 말하면
#   클라이언트와의 대조가 통째로 성립하지 않는다.
#
# ★ 그래서 **소스 지문**을 박는다. 런처 `bin/fd` 가 플러그인 캐시에서 계산하는 것과
#   **같은 규칙 · 같은 범위**(둘 다 `server/` 트리, 상대경로)여서 sha 없이도 두 판이
#   같은 소스인지 정확히 대조된다. 목록이 한쪽만 바뀌면 그 대조가 조용히 거짓이 되므로,
#   아래 `-name` 목록은 `bin/fd` 의 `src_inputs` 와 **글자 그대로 같아야 한다.**
#
# -trimpath: 빌드 머신의 경로가 바이너리에 안 박힌다(재현 가능성 + 정보 노출).
# -s -w: 디버그 심볼 제거. 진단은 구조화 로그가 하지 스택 심볼이 하지 않는다.
RUN set -eu; \
    pkg=github.com/kweiza/flightdeck/internal/buildinfo; \
    fp="$(find . -type f \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.sql' -o -name '*.gohtml' \) \
          | LC_ALL=C sort | xargs sha256sum | sha256sum | cut -d' ' -f1)"; \
    at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"; \
    CGO_ENABLED=0 GOOS=linux GOARCH="$TARGETARCH" go build -trimpath \
      -ldflags="-s -w -X $pkg.injectedFingerprint=$fp -X $pkg.injectedTime=$at" \
      -o /out/fd ./cmd/fd

# ── 헬스체크용 최소 도구 ──────────────────────────────────────────────────
# 셸도 wget 도 쓰지 않는다. HEALTHCHECK 를 **바이너리 자신**이 한다:
# `fd doctor` 는 서버를 치고, 미도달이면 0 이 아닌 값을 낸다.

FROM alpine:3.21
# git 은 파생의 유일한 외부 의존이다.
#
# ★ postgresql17-client(psql · pg_dump · pg_restore)는 Postgres 원장의 도구다. `fd migrate` 는 판을 올리기 전에 pg_dump 로
#   덤프를 뜨고(없으면 판올림이 그 자리에서 선다), 되돌리기 · 되살리기 절차는 이 이미지(compose.yaml 의
#   migrate 관리 컨테이너)의 psql · pg_restore 로 돈다. **큰 판은 원장 서버(compose.yaml 의 db 이미지)와 같거나
#   높아야 한다** - pg_dump 는 자기보다 높은 서버를 거절한다. db 의 큰 판을 올리는 사람은 이 줄도 올린다
#   (TestPostgresClientMatchesTheLedgerServer 가 둘을 맞댄다).
RUN apk add --no-cache git postgresql17-client
WORKDIR /data
COPY --from=build /out/fd /usr/local/bin/fd

# 볼륨: 원장 관문이 재는 옛 SQLite 원장 자리(이관 원본 · 이관 표지)다. 원장은 Postgres 다(FD_DB 에 접속 URL - compose.yaml).
VOLUME ["/data"]
EXPOSE 7420

# FD_URL 은 일부러 안 준다. 헬스체크(fd doctor)는 서버와 같은 환경(FD_ADDR · FD_TLS)에서 칠 주소를 고른다 - 고정 주소를 따로 적어
# 두면 FD_TLS=files 로 띄운 서버를 평문으로 쳐서 unhealthy 가 된다.
# ★ FD_DB 도 안 준다. 원장은 Postgres 라 접속 URL 을 띄우는 쪽(compose.yaml)이 준다 - 비면 원장 관문이 「Postgres 접속 URL 을 준다」로
#   선다(SQLite 기본 자리로 떨어지지 않는다).
ENV FD_ADDR=":7420"

# ★ 아래 git 환경(GIT_OPTIONAL_LOCKS · GIT_CONFIG_*)은 **마운트 리더 몫**이다(FD_GIT_READER 가 mount · observed). observed-only
#   배치(compose.observed.yaml - 저장소 마운트 없음)의 서버는 git 을 한 번도 안 부르므로 이 값들은 아무것도 안 한다. 이미지는 두 배치가
#   같은 하나라 여기 남긴다 - 마운트 리더를 지우는 뒤늦은 작업이 이 줄들도 함께 지운다.
#
# 저장소는 읽기 전용으로 마운트된다. `status` 는 인덱스를 갱신하려 락을 잡는데,
# 그 자리가 못 쓰면 관측이 통째로 실패한다 — 갱신을 아예 포기시킨다(읽기만 한다).
ENV GIT_OPTIONAL_LOCKS="0"

# 컨테이너 uid 와 저장소 소유자가 어긋나면 git 이 `dubious ownership` 으로 거절한다.
# 파일에 안 쓰고 환경으로 준다 — 이미지에 설정 파일을 남기지 않기 위해서다.
#
# ★ `core.checkStat=minimal` · `core.trustctime=false` 도 같은 이유로 여기서 준다.
#   인덱스의 stat 기록(inode·장치·ctime)은 호스트가 적은 값이고, 바인드 마운트 너머의
#   컨테이너에는 다른 값으로 보인다. 그러면 git 이 추적 파일 **전부를** 바뀐 것으로 보고
#   매 호출 내용을 다시 읽는다. 마운트가 읽기 전용이고 위의 GIT_OPTIONAL_LOCKS=0 이라
#   인덱스를 고쳐 둘 수도 없어서 이 비용은 영영 안 줄어든다. minimal 은 mtime 초와 크기만
#   대조한다 — 호스트에서 한 초 안에 같은 크기로 고친 파일만 놓치는데, 그 파일은 다음
#   관측에서 잡힌다.
#   2026-09-22 실측(OrbStack virtiofs, 추적 파일 약 11,000개): `status --porcelain` 이
#   호스트 0.23초 ↔ 컨테이너 21초(추적 2.4GB)·5초였다. 미커밋 관측 두 번이 각각
#   gitreader.DefaultTimeout(10초)에 걸려 dashboard 가 20초 걸렸고, 5초 예산의
#   UserPromptSubmit 훅이 프롬프트마다 시간 초과했다. 두 설정을 넣자 같은 저장소가
#   컨테이너에서도 1초 안에 끝났다.
ENV GIT_CONFIG_COUNT="3" \
    GIT_CONFIG_KEY_0="safe.directory" \
    GIT_CONFIG_VALUE_0="*" \
    GIT_CONFIG_KEY_1="core.checkStat" \
    GIT_CONFIG_VALUE_1="minimal" \
    GIT_CONFIG_KEY_2="core.trustctime" \
    GIT_CONFIG_VALUE_2="false"

# ★ 헬스체크가 /healthz 를 친다. 종료코드가 아니라 **그 응답**이 판정 근거다 —
#   서버 프로세스가 살아 있는 것과 DB 가 열려 있는 것은 다른 사실이고,
#   /healthz 의 db_ok 가 후자를 말한다.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/fd", "doctor"]

# 기본값일 뿐이다 — compose 가 `user:` 로 덮는다. 볼륨(DB)과 마운트(저장소)의 주인이
# 호스트 사용자라, 그 uid 로 돌지 않으면 DB 는 못 쓰고 git 은 소유권을 의심한다.
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/fd"]
CMD ["serve"]
