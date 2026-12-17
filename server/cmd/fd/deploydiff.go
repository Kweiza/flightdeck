package main

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
)

// runDeployDiff 는 `fd deploy-diff` 다. 표준 입력으로 JSON 둘을 차례로 받는다: 도는 컨테이너의 `docker inspect` 배열, 그리고 다음
// 기동이 쓸 렌더(`docker compose config --format json`). 갱신 사슬(fd-update 스킬)이 옛 서버를 내리기 **전에** 부른다 - 다르면
// 1 로 끝나 사슬이 내리지 않는다.
//
// ★ 렌더는 실제 up 과 **같은 입력**(같은 판 자리 · 선택 파일 · 토큰 · 인증 단계 · UID/GID · 저장소 마운트)으로 뜬 것이어야 한다 -
// 그 입력을 고르는 것은 사슬이고, 이 명령은 둘을 구조로 맞대기만 한다. 문자열 두 개(FD_DB · 볼륨 이름)를 찾던 맞대기는 게시
// 주소 · 원장 기록 자리(/ledger) · 시크릿 파일이 바뀐 렌더를 같다고 냈다.
// ★ 맞대는 것은 늘 도는 서비스 셋(deployServices)의 게시 포트(주소 포함) · 마운트(원본 · 대상) · 원장 환경 키(deployLedgerEnv)와,
// 서버의 기동 명령 --db(FD_DB 보다 먼저인 원장 - FD_DB 만 보면 명령으로 바꾼 원장을 같다고 낸다)다.
// one-shot(migrate · db-roles)은 맞대지 않는다 - 매 up 에 다시 만들어진다. 이 판들에서 처음 실린 칸(deployEnvIntroduced ·
// deployMountIntroduced)만 정해 둔 모양일 때 옛 판에 없어도 같다고 친다.
// ★ 구조가 같아도 새 서버가 기동 판정에서 서면 내린 뒤에 선다 - 렌더의 flightdeck 환경 · 기동 명령으로 서버와 같은 판정을 돌린다
// (deployStartGate). 거절이면 1 이다.
// ★ 사슬은 이 명령을 새 판의 **flightdeck 서비스 일회 컨테이너**(`compose run --no-deps flightdeck deploy-diff`)로 올리기와 같은
// 입력(UID/GID · 토큰 · 선택 파일)에서 부른다 - 새 서버와 같은 마운트 · 사용자로 돌아야 인증서 파일 읽기(auth.ServerTLSConfig)와
// 원장 관문(ledgerGate 의 /data 원장 자리)이 서버가 볼 것을 본다.
// ★ 새 서버가 뜨더라도 프록시의 연결을 신뢰 밖으로 거절하게 되면 내린 뒤 모든 요청이 403 이다 - 도는 서버가 제 망 게이트웨이를 신뢰
// 프록시로 받는 배치면 다음 기동의 망 게이트웨이(이 일회 컨테이너가 붙은 망)가 다음 기동의 신뢰 목록 안인지 잰다(deployProxyPeerGate).
// ★ `--proxy-peer` 는 그 피어 판정만 한다(구조 맞대기 · 기동 판정 없이 - 다음 기동의 전송 정책은 서버와 같은 해석 readTransport 로
// 읽는다). 도는 서버가 다른 배치(SQLite 원장의 옛 판)라 구조가 늘 다르고 이관 전 원장 관문이 서는 자리 - README 「업그레이드: SQLite
// 원장을 Postgres 로」 - 가 옛 서버를 내리기 전에 부른다. 도는 flightdeck 컨테이너가 꼭 하나여야 한다.
// ★ 출력은 다른 칸의 **이름**(서비스 · 칸 · 대상 경로 · 키 이름)과 기동 판정의 거절 코드뿐이다. 값(원본 경로 · 게시 주소 · 환경 값)은 싣지 않는다 - 입력의
// inspect 에는 서버 토큰(FD_TOKEN)도 들어 있다. 예외는 프록시 피어 판정이 내는 **잰 망 게이트웨이**다(입력이 아니라 이 컨테이너의
// 경로 표에서 읽어 netip 정규형으로 낸다 - 고칠 줄이 그 값이다). 입력을 읽지 못하면 2 로 끝나고 무엇을 못 읽었는지만 낸다.
// 경고(내림을 막지 않는 줄)는 0 으로 끝나는 출력에도 앞에 싣는다.
func runDeployDiff(args []string, stdin io.Reader, out io.Writer) int {
	return deployDiffWith(args, stdin, out, nextGateway)
}

// deployDiffWith 는 runDeployDiff 의 몸이다 - gateway 는 다음 기동의 망 게이트웨이를 재는 자리(제품은 nextGateway, 시험은 대역)다.
func deployDiffWith(args []string, stdin io.Reader, out io.Writer, gateway gatewayReader) int {
	peerOnly := false
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "--proxy-peer":
		peerOnly = true
	default:
		fmt.Fprintln(out, "deploy-diff: 인자는 --proxy-peer 하나만 받는다 - 표준 입력으로 docker inspect 배열과 compose config JSON 을 차례로 준다")
		return 2
	}
	dec := json.NewDecoder(stdin)
	var running []inspectedContainer
	if err := dec.Decode(&running); err != nil {
		fmt.Fprintln(out, "deploy-diff: 첫 입력(도는 컨테이너의 docker inspect 배열)을 읽지 못했다")
		return 2
	}
	var next renderedDeploy
	if err := dec.Decode(&next); err != nil {
		fmt.Fprintln(out, "deploy-diff: 둘째 입력(다음 기동의 compose config JSON)을 읽지 못했다")
		return 2
	}
	var diffs, refusals []string
	var nextTLS *auth.TLSPolicy
	pass := "deploy-diff: 같다 - 다음 기동의 게시 포트 · 마운트 · 원장 환경이 도는 컨테이너와 같고, 새 서버의 기동 판정(인증 · 전송 · 토큰 · 듣는 주소 · 원장 인증 단계)을 지나며, 도는 서버가 제 망 게이트웨이를 그 주소 하나짜리 항목으로 신뢰하면 다음 기동의 망 게이트웨이도 신뢰 프록시 안이다"
	if peerOnly {
		if d, ok := runningCountDiff("flightdeck", len(byService(running)["flightdeck"])); !ok {
			diffs = []string{d}
		}
		refusals, nextTLS = deployNextTransport(next)
		pass = "deploy-diff --proxy-peer: 지난다 - 도는 서버가 제 망 게이트웨이를 그 주소 하나짜리 항목으로 신뢰하면 다음 기동의 망 게이트웨이도 다음 기동의 신뢰 프록시 안이다(구조 맞대기 · 기동 판정은 하지 않았다)"
	} else {
		diffs = deployDiff(running, next)
		refusals, nextTLS = deployStartGate(running, next)
	}
	var peer, warn []string
	if nextTLS != nil {
		peer, warn = deployProxyPeerGate(running, *nextTLS, gateway)
	}
	if n := retiredMounts(running, next); n > 0 && !peerOnly {
		warn = append(warn, fmt.Sprintf("flightdeck: 저장소 마운트 %d개를 뗀다(FD_GIT_READER=observed-only - 서버는 기기 관측만 읽는다, 관측 없는 기기 몫은 미확인)", n))
	}
	if len(warn) > 0 {
		fmt.Fprintln(out, "deploy-diff: 경고 - 내림은 막지 않는다(값은 잰 망 게이트웨이만 낸다):")
		for _, w := range warn {
			fmt.Fprintln(out, "  "+w)
		}
	}
	if len(diffs) == 0 && len(refusals) == 0 && len(peer) == 0 {
		fmt.Fprintln(out, pass)
		return 0
	}
	if len(diffs) > 0 {
		fmt.Fprintln(out, "deploy-diff: 다음 기동이 도는 컨테이너와 다르다(칸 이름만 낸다 - 값은 docker inspect 와 같은 입력의 compose config 로 본다):")
		for _, d := range diffs {
			fmt.Fprintln(out, "  "+d)
		}
	}
	if len(refusals) > 0 {
		fmt.Fprintln(out, "deploy-diff: 다음 기동의 서버가 기동 판정에서 선다 - 내리면 새 서버가 뜨지 않는다(거절 코드 · 칸 이름만 낸다):")
		for _, r := range refusals {
			fmt.Fprintln(out, "  "+r)
		}
	}
	if len(peer) > 0 {
		fmt.Fprintln(out, "deploy-diff: 다음 기동의 서버가 프록시의 연결을 신뢰 프록시 밖으로 거절하거나 그런지 모른다 - 내리면 프록시로 오는 요청이 모두 403 일 수 있다(값은 잰 망 게이트웨이만 낸다):")
		for _, r := range peer {
			fmt.Fprintln(out, "  "+r)
		}
	}
	return 1
}

// deployNextTransport 는 다음 기동 flightdeck 서비스의 전송 정책이다 - 렌더의 환경을 서버와 같은 해석(readTransport)으로 읽는다
// (--proxy-peer). 못 읽으면 거절 줄(코드 · 칸 이름)이고 정책은 nil 이다.
func deployNextTransport(next renderedDeploy) ([]string, *auth.TLSPolicy) {
	r, ok := next.Services["flightdeck"]
	if !ok {
		return []string{"flightdeck: 다음 기동의 렌더에 없다"}, nil
	}
	_, tp, err := readTransport(renderedEnv(r.Environment))
	if err != nil {
		return []string{startRefusalLine(err)}, nil
	}
	return nil, &tp
}

// startRefusalLine 은 기동 판정 거절 한 줄이다 - 거절 코드와 칸 이름뿐이다(startRefusal 의 ★).
func startRefusalLine(err error) string {
	if ref := (*startRefusal)(nil); errors.As(err, &ref) {
		return "flightdeck: 기동 판정 거절(" + ref.Code + ") - 칸 " + strings.Join(ref.Fields, " · ")
	}
	return "flightdeck: 기동 판정 거절(unknown)"
}

// deployStartGate 는 다음 기동의 flightdeck 서비스가 기동 판정에서 서는가다 - 렌더의 환경 · 기동 명령으로 서버와 **같은 함수**
// (parseServeFlags · judgeServeStart)를 돌리고, 원장의 인증 단계 표지 판정(auth.JudgeLedgerMode)을 도는 서버의 FD_AUTH 와 맞댄다.
// 비면 선다는 근거가 없다. 줄은 거절 코드와 칸 이름뿐이다(값 · 처방 글은 싣지 않는다 - startRefusal 의 ★).
//
// ★ 원장 표지는 도는 서버의 명시한 FD_AUTH 다. 그 서버는 기동 때 명시한 단계를 원장에 적었거나(noteLedgerMode), 명시하지 않았으면
// accounts 표지가 없는 원장이라 떴다(gateLedgerMode) - 어느 쪽이든 표지는 그 값으로 읽힌다.
// ★ 인증서 파일(FD_TLS=files 의 FD_TLS_CERT · FD_TLS_KEY)은 서버와 같은 함수(auth.ServerTLSConfig)로 실제로 읽어 짝을 잰다 - 이름만
// 잘못 적은 키 파일은 judgeServeStart 를 지나고 기동에서야 선다. 이 명령이 새 서버와 같은 마운트 · UID/GID 로 돌 때(위 ★)만 그 읽기가
// 서버의 읽기다. 거절 줄은 코드와 칸 이름뿐이다(오류 글에는 파일 경로가 든다).
// ★ 기동 명령: compose 렌더의 command 가 없으면(null) 이미지의 CMD(serve)지만, `command: []` 는 이미지 기본값이 아니라 **빈 명령**이다
// (fd 가 인자 없이 2 로 끝난다) - 거절이다. entrypoint 도 같다(빈 목록도 덮어쓰기다). 명령의 --db 는 FD_DB 보다 먼저라 원장 관문은
// 서버처럼 그 값(resolveDBPath)으로 돈다.
// 판정을 다 지나면 다음 기동의 전송 정책도 낸다(프록시 피어 판정이 그 신뢰 목록으로 잰다) - 서면 nil 이다.
func deployStartGate(running []inspectedContainer, next renderedDeploy) ([]string, *auth.TLSPolicy) {
	r, ok := next.Services["flightdeck"]
	if !ok {
		return nil, nil // deployDiff 가 「렌더에 없다」로 이미 선다
	}
	env := renderedEnv(r.Environment)
	opts, ok := renderedServe(r.Entrypoint, r.Command, env)
	if !ok {
		return []string{"flightdeck: 기동 판정 거절(command) - 칸 entrypoint · command(fd serve 와 그 플래그가 아니다)"}, nil
	}
	ac, _, err := judgeServeStart(env, opts.addr)
	if err != nil {
		return []string{startRefusalLine(err)}, nil
	}
	if _, err := auth.ServerTLSConfig(ac.TLS); err != nil {
		return []string{"flightdeck: 기동 판정 거절(tls-files) - 칸 FD_TLS_CERT · FD_TLS_KEY"}, nil
	}
	if err := ledgerGate(env, resolveDBPath(env, opts.db), strings.TrimSpace(opts.db) != "", 0); err != nil {
		return []string{"flightdeck: 기동 판정 거절(ledger) - 칸 FD_DB · command --db"}, nil
	}
	recorded := ""
	for _, c := range running {
		if c.Config.Labels["com.docker.compose.service"] != "flightdeck" {
			continue
		}
		for _, kv := range c.Config.Env {
			if k, v, _ := strings.Cut(kv, "="); k == "FD_AUTH" {
				recorded = v
			}
		}
	}
	if v := auth.JudgeLedgerMode(ac.Mode, ac.ModeExplicit, recorded); v.Refuse {
		return []string{"flightdeck: 기동 판정 거절(ledger-mode) - 칸 FD_AUTH"}, nil
	}
	return nil, &ac.TLS
}

// gatewayReader 는 다음 기동의 망 게이트웨이를 재는 자리다(v6 면 IPv6). 제품은 nextGateway, 시험은 대역이다. 못 재면 ok=false 다.
type gatewayReader func(v6 bool) (netip.Addr, bool)

// peerBasis 는 도는 서버가 한 주소 계열의 제 망 게이트웨이를 프록시의 피어로 받는다는 근거의 세기다.
type peerBasis int

const (
	basisNone  peerBasis = iota // 근거 없음 - 재지 않는다
	basisWide                   // 넓은 신뢰 범위가 게이트웨이를 덮을 뿐이다(프록시가 다른 자리일 수 있다) - 재되 경고만 낸다
	basisExact                  // 게이트웨이 주소 하나짜리 항목을 신뢰한다(그 게이트웨이가 프록시의 피어다) - 밖이거나 못 재면 거절한다
)

// runningPeer 는 도는 서버(flightdeck)의 근거다: 주소 계열마다의 세기와, 근거가 있는지 모르는가(unknown).
type runningPeer struct {
	v4, v6  peerBasis
	unknown bool
}

// deployProxyPeerGate 는 다음 기동의 서버가 프록시의 연결을 신뢰 프록시 밖으로 거절하게 되는가다. refusals 가 비면 거절할 근거가 없고,
// warnings 는 내림을 막지 않는 줄이다.
//
// ★ 컨테이너의 서버에는 호스트의 프록시(tailscale serve · 리버스 프록시)가 게시 포트로 붙은 연결이 망 게이트웨이에서 온 것으로 보일 수
// 있다(맥 도커 · userland-proxy). 그 배치는 FD_TRUSTED_PROXY 에 게이트웨이 주소를 적는데, 망이 바뀌면(판 디렉토리가 compose 프로젝트
// 이름이던 판들의 판올림, 그런 판으로의 되돌리기, 망을 지웠다 다시 만든 것) 게이트웨이가 바뀌어 새 서버는 뜨되 모든 요청을 403 으로
// 거절한다 - 기동 판정(deployStartGate)은 그것을 못 본다.
// ★ 잴 근거는 도는 서버다(runningPeerBasis). 그 서버가 제 망 게이트웨이와 **같은 주소 하나짜리 항목**(/32 · /128)을 신뢰하면 그
// 게이트웨이가 프록시의 피어다 - 다음 기동의 같은 계열 망 게이트웨이(이 명령이 도는 새 판 flightdeck 일회 컨테이너의 기본 경로, up 이
// 붙을 바로 그 망)가 다음 기동의 신뢰 목록 안이어야 하고, 밖이거나 못 재면 거절한다. 넓은 범위가 게이트웨이를 우연히 덮을 뿐이면(LAN
// 프록시용 사설 대역이 도커 대역과 겹친다) 증거가 아니다 - 재서 밖이면 경고만 내고 내림은 막지 않는다. proxy 가 아니거나 게이트웨이를
// 안 덮으면(프록시가 다른 호스트 · 출발 주소를 보존하는 배치) 재지 않는다: 밖이라고 세우면 정상 갱신을 막는다.
// ★ 근거를 모르면(도는 서버가 proxy 이고 주소 하나짜리 항목이 있는데 게이트웨이를 하나도 못 읽었다 - 멈췄거나 재시작 중이다 - 또는 그
// 전송 정책을 서버의 해석으로 못 읽었다) 「근거 없음」으로 지나지 않는다: 다음 기동의 망 게이트웨이를 두 계열 다 재서, 하나라도 쟀고
// 잰 것이 모두 다음 기동의 신뢰 안일 때만 지난다(다음 서버가 그 피어를 받는다). 아니면 손으로 맞댈 줄과 함께 거절한다.
// ★ 판정은 전송 관문과 같은 술어(auth.ProxyPeerTrusted)다. 고칠 줄은 목록의 옛 게이트웨이 항목만 바꾸라고 한다 - 다른 프록시의 항목을
// 지우게 하지 않는다. 값은 잰 게이트웨이뿐이다(입력의 신뢰 목록 · 도는 서버의 주소는 안 낸다).
func deployProxyPeerGate(running []inspectedContainer, nextTLS auth.TLSPolicy, gateway gatewayReader) (refusals, warnings []string) {
	if nextTLS.Mode != auth.TLSProxy {
		return nil, nil
	}
	rp := runningPeerBasis(running)
	for _, v6 := range []bool{false, true} {
		b := rp.v4
		if v6 {
			b = rp.v6
		}
		if b == basisNone {
			continue
		}
		gw, ok := gateway(v6)
		switch {
		case ok && auth.ProxyPeerTrusted(gw, nextTLS.Trusted):
		case b == basisWide && ok:
			warnings = append(warnings, "flightdeck: 프록시 피어 경고(proxy-peer-wide) - 칸 FD_TRUSTED_PROXY. 도는 서버의 신뢰 범위가 제 망 게이트웨이를 "+
				"덮지만 그 주소 하나짜리 항목은 아니다(프록시가 다른 자리일 수 있다). 다음 기동의 망 게이트웨이 "+gw.String()+" 는 다음 기동의 신뢰 "+
				"프록시 밖이다 - 프록시가 이 호스트에서 게시 포트로 붙는 배치면 올린 뒤 403 이니 선택 파일의 FD_TRUSTED_PROXY 목록에 "+hostEntry(gw)+
				" 항목을 더한다(내림은 막지 않는다)")
		case b == basisWide:
			warnings = append(warnings, "flightdeck: 프록시 피어 경고(proxy-peer-wide) - 칸 FD_TRUSTED_PROXY. 도는 서버의 신뢰 범위가 제 망 게이트웨이를 "+
				"덮지만 그 주소 하나짜리 항목은 아니다(프록시가 다른 자리일 수 있다). 다음 기동의 "+familyName(v6)+" 망 게이트웨이를 못 읽었다 - "+
				"프록시가 이 호스트에서 게시 포트로 붙는 배치면 올린 뒤 그 게이트웨이를 재 확인한다(내림은 막지 않는다)")
		case ok:
			refusals = append(refusals, "flightdeck: 프록시 피어 판정 거절(proxy-peer) - 칸 FD_TRUSTED_PROXY. 도는 서버는 제 망 게이트웨이를 그 주소 "+
				"하나짜리 항목으로 신뢰 프록시에 두었는데(그 게이트웨이가 프록시의 피어다), 다음 기동의 망 게이트웨이 "+gw.String()+" 는 다음 "+
				"기동의 신뢰 프록시 밖이다 - 선택 파일의 FD_TRUSTED_PROXY 목록에서 옛 게이트웨이 항목만 "+hostEntry(gw)+" 로 바꾸고 다른 "+
				"항목은 그대로 둔 뒤 다시 돌린다")
		default:
			refusals = append(refusals, "flightdeck: 프록시 피어 판정 거절(proxy-peer-unknown) - 칸 FD_TRUSTED_PROXY. 도는 서버는 제 "+familyName(v6)+
				" 망 게이트웨이를 그 주소 하나짜리 항목으로 신뢰 프록시에 두었는데, 다음 기동의 "+familyName(v6)+" 망 게이트웨이(새 판 flightdeck "+
				"일회 컨테이너의 기본 경로)를 못 읽었다 - 내리지 않는다. `docker network inspect <배포 이름>-net` 에 그 계열의 게이트웨이가 "+
				"있는지, internal 망이 아닌지 본다")
		}
	}
	if !rp.unknown {
		return refusals, warnings
	}
	var outside []string
	measured := false
	for _, v6 := range []bool{false, true} {
		gw, ok := gateway(v6)
		if !ok {
			continue
		}
		measured = true
		if !auth.ProxyPeerTrusted(gw, nextTLS.Trusted) {
			outside = append(outside, gw.String())
		}
	}
	if measured && len(outside) == 0 {
		return refusals, warnings
	}
	why := "다음 기동의 망 게이트웨이를 못 읽었다"
	if len(outside) > 0 {
		why = "다음 기동의 망 게이트웨이 " + strings.Join(outside, " · ") + " 가 다음 기동의 신뢰 프록시 밖이다"
	}
	refusals = append(refusals, "flightdeck: 프록시 피어 판정 거절(proxy-peer-unknown) - 칸 FD_TRUSTED_PROXY. 도는 서버가 제 망 게이트웨이를 "+
		"프록시의 피어로 받는지 모른다(proxy 인데 망 게이트웨이를 못 읽었다 - 멈췄거나 재시작 중이다 - 또는 그 전송 정책을 이 판의 해석으로 "+
		"못 읽었다). 그리고 "+why+" - 내리지 않는다. 손으로 맞댄다: 서버가 돌 때 `docker inspect flightdeck -f '{{range "+
		".NetworkSettings.Networks}}{{println .Gateway}}{{println .IPv6Gateway}}{{end}}'` 의 게이트웨이가 신뢰 항목이면 선택 파일의 그 "+
		"항목만 다음 기동의 망 게이트웨이(`docker network inspect <배포 이름>-net`)로 바꾸고, 아니면 서버를 띄워 둔 채 다시 돌린다")
	return refusals, warnings
}

// runningPeerBasis 는 도는 서버(flightdeck)가 제 망 게이트웨이를 프록시의 피어로 받는다는 근거다(deployProxyPeerGate 의 ★).
// 정책은 서버와 같은 해석(readTransport)으로 읽는다. 게이트웨이는 inspect 의 망마다 Gateway · IPv6Gateway 다. 순수 함수다.
func runningPeerBasis(running []inspectedContainer) runningPeer {
	var rp runningPeer
	for _, c := range running {
		if c.Config.Labels["com.docker.compose.service"] != "flightdeck" {
			continue
		}
		_, tp, err := readTransport(renderedEnv(inspectedEnv(c)))
		if err != nil {
			rp.unknown = true
			continue
		}
		if tp.Mode != auth.TLSProxy {
			continue
		}
		gws := containerGateways(c)
		if len(gws) == 0 {
			rp.unknown = rp.unknown || slices.ContainsFunc(tp.Trusted, func(p netip.Prefix) bool { return p.IsSingleIP() && !p.Addr().IsLoopback() })
			continue
		}
		for _, gw := range gws {
			b := gatewayBasis(gw, tp.Trusted)
			if gw.Is6() {
				rp.v6 = max(rp.v6, b)
			} else {
				rp.v4 = max(rp.v4, b)
			}
		}
	}
	return rp
}

// gatewayBasis 는 신뢰 목록 trustedList 가 게이트웨이 gw 를 받는 세기다: 그 주소 하나짜리 항목이 담으면 basisExact, 넓은 범위만 담으면
// basisWide, 전송 관문의 술어(auth.ProxyPeerTrusted)가 안 받으면 basisNone. 순수 함수다.
func gatewayBasis(gw netip.Addr, trustedList []netip.Prefix) peerBasis {
	if !auth.ProxyPeerTrusted(gw, trustedList) {
		return basisNone
	}
	if slices.ContainsFunc(trustedList, func(p netip.Prefix) bool { return p.IsSingleIP() && p.Contains(gw) }) {
		return basisExact
	}
	return basisWide
}

// containerGateways 는 도는 컨테이너가 붙은 망들의 게이트웨이(읽힌 것만, IPv4 · IPv6)다. 멈췄거나 재시작 중인 컨테이너는 빈 글이라
// 하나도 없다.
func containerGateways(c inspectedContainer) []netip.Addr {
	var out []netip.Addr
	for _, n := range c.NetworkSettings.Networks {
		for _, s := range []string{n.Gateway, n.IPv6Gateway} {
			if a, err := netip.ParseAddr(s); err == nil && !a.IsUnspecified() {
				out = append(out, a.Unmap())
			}
		}
	}
	return out
}

// hostEntry 는 주소 하나짜리 신뢰 항목(/32 · /128)이다.
func hostEntry(a netip.Addr) string { return netip.PrefixFrom(a, a.BitLen()).String() }

func familyName(v6 bool) string {
	if v6 {
		return "IPv6"
	}
	return "IPv4"
}

// procNetRoute · procNetIPv6Route 는 이 컨테이너의 경로 표다. deploy-diff 는 새 판의 flightdeck 일회 컨테이너(다음 기동과 같은 망)에서
// 돌므로 그 기본 경로의 게이트웨이가 다음 기동의 망 게이트웨이다. 시험 바이너리만 바꾼다(TestMain).
var procNetRoute, procNetIPv6Route = "/proc/net/route", "/proc/net/ipv6_route"

// routeTableLimit 은 경로 표를 읽는 상한이다. 넘으면 모른다 - 상한에서 자른 표의 뒤쪽에 다른 기본 경로가 있으면 「둘이 다르면 모름」이
// 깨진다.
const routeTableLimit = 1 << 16

// 경로 표의 플래그(include/uapi/linux/route.h)다.
const rtfUp, rtfGateway = 0x1, 0x2

// nextGateway 는 이 컨테이너 경로 표의 기본 경로 게이트웨이다(v6 면 IPv6). 못 읽으면 ok=false 다.
func nextGateway(v6 bool) (netip.Addr, bool) {
	path, parse := procNetRoute, defaultGatewayV4
	if v6 {
		path, parse = procNetIPv6Route, defaultGatewayV6
	}
	table, ok := readRouteTable(path)
	if !ok {
		return netip.Addr{}, false
	}
	return parse(table)
}

// readRouteTable 은 경로 표를 상한(routeTableLimit)까지 읽는다. 상한보다 한 바이트 더 읽어 넘치면 ok=false 다(말없이 자르지 않는다).
func readRouteTable(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, routeTableLimit+1))
	if err != nil || len(b) > routeTableLimit {
		return "", false
	}
	return string(b), true
}

// defaultGatewayV4 는 /proc/net/route 꼴의 표에서 기본 경로(목적지 · 마스크 0, 플래그 RTF_UP · RTF_GATEWAY)의 게이트웨이다. 순수
// 함수다. 표는 머리 한 줄(Iface Destination Gateway Flags RefCnt Use Metric Mask …) 뒤 경로마다 한 줄이고, 주소 칸은 커널이 네트워크
// 순서의 32비트를 이 기계의 바이트 순서로 읽어 %08X 로 찍은 것이다 - 같은 순서로 되돌린다.
// 머리가 그 꼴이 아니거나 · 칸을 못 읽거나 · 기본 경로가 없거나 · 둘 이상인데 게이트웨이가 다르거나 · 게이트웨이가 0.0.0.0 이면 ok=false
// 다 - 모르는 것을 한 값으로 고르지 않는다.
func defaultGatewayV4(table string) (netip.Addr, bool) {
	lines := strings.Split(table, "\n")
	head := strings.Fields(lines[0])
	if len(head) < 8 || head[0] != "Iface" || head[1] != "Destination" || head[2] != "Gateway" || head[3] != "Flags" || head[7] != "Mask" {
		return netip.Addr{}, false
	}
	hex32 := func(s string) (uint32, bool) {
		v, err := strconv.ParseUint(s, 16, 32)
		return uint32(v), err == nil && len(s) == 8
	}
	var got netip.Addr
	for _, ln := range lines[1:] {
		f := strings.Fields(ln)
		if len(f) == 0 {
			continue
		}
		if len(f) < 8 {
			return netip.Addr{}, false
		}
		dst, ok1 := hex32(f[1])
		gw, ok2 := hex32(f[2])
		mask, ok3 := hex32(f[7])
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if !ok1 || !ok2 || !ok3 || err != nil {
			return netip.Addr{}, false
		}
		if dst != 0 || mask != 0 || flags&rtfUp == 0 || flags&rtfGateway == 0 {
			continue
		}
		var b [4]byte
		binary.NativeEndian.PutUint32(b[:], gw)
		a := netip.AddrFrom4(b)
		if a.IsUnspecified() || got.IsValid() && got != a {
			return netip.Addr{}, false
		}
		got = a
	}
	return got, got.IsValid()
}

// defaultGatewayV6 는 /proc/net/ipv6_route 꼴의 표에서 기본 경로(목적지 ::/0, 플래그 RTF_UP · RTF_GATEWAY)의 다음 홉이다. 순수
// 함수다. 표는 머리 없이 경로마다 한 줄이고, 칸은 목적지(32 자리 16진) · 목적지 길이(2 자리) · 출발지 · 출발지 길이 · 다음 홉 · 메트릭 ·
// 참조 수 · 쓰임 · 플래그(8 자리) · 장치다. 주소는 네트워크 순서의 바이트 그대로 찍혀 바이트 순서를 되돌리지 않는다.
// 칸을 못 읽거나 · 기본 경로가 없거나 · 둘 이상인데 다음 홉이 다르거나 · 다음 홉이 :: 나 링크 로컬이면 ok=false 다(defaultGatewayV4 와
// 같은 규칙) - 링크 로컬 다음 홉은 망 게이트웨이 주소(서버가 볼 피어)가 아니다.
func defaultGatewayV6(table string) (netip.Addr, bool) {
	hex128 := func(s string) (netip.Addr, bool) {
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != 16 {
			return netip.Addr{}, false
		}
		return netip.AddrFrom16([16]byte(b)), true
	}
	hexN := func(s string, n int) (uint64, bool) {
		v, err := strconv.ParseUint(s, 16, 32)
		return v, err == nil && len(s) == n
	}
	var got netip.Addr
	for _, ln := range strings.Split(table, "\n") {
		f := strings.Fields(ln)
		if len(f) == 0 {
			continue
		}
		if len(f) < 10 {
			return netip.Addr{}, false
		}
		dst, ok1 := hex128(f[0])
		plen, ok2 := hexN(f[1], 2)
		hop, ok3 := hex128(f[4])
		flags, ok4 := hexN(f[8], 8)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return netip.Addr{}, false
		}
		if !dst.IsUnspecified() || plen != 0 || flags&rtfUp == 0 || flags&rtfGateway == 0 {
			continue
		}
		if hop.IsUnspecified() || hop.IsLinkLocalUnicast() || got.IsValid() && got != hop {
			return netip.Addr{}, false
		}
		got = hop
	}
	return got, got.IsValid()
}

// renderedEnv 는 렌더의 environment 를 env 조회로 읽는다(값 없는 키는 없는 것이다).
func renderedEnv(m map[string]*string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		if !ok || v == nil {
			return "", false
		}
		return *v, true
	}
}

// renderedServe 는 entrypoint · command 가 이미지의 진입점(fd)으로 `fd serve` 를 띄우는지와 그 플래그다. nil 은 덮어쓰지 않은
// 것(이미지 값)이고, 빈 목록은 덮어쓴 것이다 - command 의 빈 목록은 serve 가 아니다.
func renderedServe(entrypoint, command []string, env func(string) (string, bool)) (serveOptions, bool) {
	args := command
	if args == nil {
		args = []string{"serve"} // 이미지의 CMD
	}
	if entrypoint != nil || len(args) == 0 || args[0] != "serve" {
		return serveOptions{}, false
	}
	opts, err := parseServeFlags(args[1:], env, io.Discard)
	return opts, err == nil
}

// deployServices 는 맞대는 서비스다 - 늘 도는 셋.
var deployServices = []string{"db", "db-backup", "flightdeck"}

// deployLedgerEnv 는 서비스마다 맞대는 원장 환경 키다: 어느 원장(DB · 계정 · 비밀번호 파일)과 원장 기록 자리 · 첨부 바이트 자리를 고르는 키.
// 이미지가 심는 키(PATH · PG_VERSION …)는 렌더에 없어 맞대지 않는다.
var deployLedgerEnv = map[string][]string{
	"db":         {"POSTGRES_DB"},
	"db-backup":  {"FD_DB_BACKUP_DIR", "PGDATABASE", "PGHOST", "PGPASSFILE", "PGPORT", "PGUSER"},
	"flightdeck": {"FD_ATTACH_DIR", "FD_DB", "FD_LEDGER", "PGPASSFILE"},
}

// deployEnvIntroduced 는 서비스마다 「이 판들에서 처음 실린 원장 환경 키」와 그 키의 compose 고정값이다. 도는 컨테이너(옛 판)에 그 키가
// 없고 다음 렌더가 꼭 그 값이면 같다고 친다 - 그 키를 처음 싣는 갱신이 맞대기에서 서지 않게. 값이 다르거나 도는 쪽에도 있으면 그대로 맞댄다.
// FD_ATTACH_DIR 의 값은 이미 묶인 /data 아래라 그 자리는 /data 마운트 맞대기가 진다(마운트가 바뀌면 거기서 선다).
var deployEnvIntroduced = map[string]map[string]string{
	"flightdeck": {"FD_ATTACH_DIR": "/data/attachments"},
}

// deployMountIntroduced 는 서비스마다 「이 판들에서 처음 붙은 마운트 대상」과 그 원천을 함께 쓰는 서비스다. 도는 컨테이너(옛 판)에 그
// 대상이 없고, 다음 렌더가 그 대상을 **읽기 전용 bind** 로 붙이며 원천이 짝 서비스의 같은 대상과 같으면 같다고 친다 - 그 마운트를 처음
// 싣는 갱신이 맞대기에서 서지 않게(TLS 덮개 · deployEnvIntroduced 와 같은 까닭). 짝 서비스의 그 마운트는 제 맞대기가 진다(바뀌면
// 거기서 선다). 원천이 다르거나 쓰기 가능이거나 도는 쪽에도 있으면 그대로 맞댄다.
//   - db-backup 의 /data: 덤프 뒤 첨부 사본(FD_DB_BACKUP_ATTACH_SRC=/data/attachments)이 서버와 같은 ~/.flightdeck 를 읽기 전용으로 붙인다.
var deployMountIntroduced = map[string]map[string]string{
	"db-backup": {"/data": "flightdeck"},
}

// mountIntroduced 는 도는 쪽에 없는 대상 target 을 다음 렌더 will 이 처음 붙이는 모양(위 규칙)으로 들이는가다. peer 는 짝 서비스의 다음
// 렌더 모양이다. 순수 함수다.
func mountIntroduced(svc, target string, inRunning bool, will deployShape, peer func(string) deployShape) bool {
	other, ok := deployMountIntroduced[svc][target]
	if !ok || inRunning || !will.readOnly[target] {
		return false
	}
	src, ok := will.mounts[target]
	if !ok || !strings.HasPrefix(src, "bind:") {
		return false
	}
	want, ok := peer(other).mounts[target]
	return ok && want == src
}

// mountRetired 는 도는 서버의 저장소 마운트 target 을 다음 렌더가 떼는 모양(덮개 compose.observed.yaml - 설계 「마운트 제거」)으로 내리는가다.
// 순수 함수다. 서버(flightdeck)만이고, 도는 쪽이 **원본과 대상이 같은 읽기 전용 bind**(compose.yaml 의 저장소 슬롯 꼴 - 고정 대상
// /data · /ledger · 시크릿은 원본과 대상이 다르다)이며, 다음 렌더에 그 대상이 없고, 다음 렌더의 FD_GIT_READER 가 observed-only(서버가
// 마운트를 안 읽는다)일 때만 같다고 친다. 그 밖(다른 서비스 · 쓰기 가능 · 대상이 바뀜 · 깃발 없음 - 마운트만 떼고 서버는 마운트로 읽으려
// 듦)은 그대로 맞댄다. 거꾸로(마운트를 다시 붙임)는 들이지 않는다 - 붙일 범위는 사람이 정한다(README 「저장소 마운트 떼기」의 되돌리기).
func mountRetired(svc, target string, was, will deployShape) bool {
	src, inWas := was.mounts[target]
	_, inWill := will.mounts[target]
	return svc == "flightdeck" && inWas && !inWill && src == "bind:"+target && was.readOnly[target] && will.gitReader == "observed-only"
}

// retiredMounts 는 다음 기동이 떼는 저장소 마운트 수다(mountRetired - 맞대기를 지나는 줄을 경고로 알린다).
func retiredMounts(running []inspectedContainer, next renderedDeploy) int {
	got := byService(running)["flightdeck"]
	if len(got) != 1 {
		return 0
	}
	was, will := runningShape(got[0]), renderedShape(next, "flightdeck")
	n := 0
	for target := range was.mounts {
		if mountRetired("flightdeck", target, was, will) {
			n++
		}
	}
	return n
}

// envIntroduced 는 도는 쪽에 없는 키 k 를 다음 렌더가 처음 싣는 고정값(b)으로 들이는가다. 순수 함수다.
func envIntroduced(svc, k string, inRunning bool, next string) bool {
	want, ok := deployEnvIntroduced[svc][k]
	return ok && !inRunning && next == want
}

type inspectedContainer struct {
	Config struct {
		Env    []string          `json:"Env"`
		Cmd    []string          `json:"Cmd"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	// NetworkSettings 는 붙은 망마다의 게이트웨이다(runningPeerBasis 의 근거 - 도는 서버가 제 게이트웨이를 신뢰하는가).
	NetworkSettings struct {
		Networks map[string]struct {
			Gateway     string `json:"Gateway"`
			IPv6Gateway string `json:"IPv6Gateway"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
	HostConfig struct {
		PortBindings map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"PortBindings"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
}

type renderedDeploy struct {
	Services map[string]struct {
		Entrypoint  []string           `json:"entrypoint"`
		Command     []string           `json:"command"`
		Environment map[string]*string `json:"environment"`
		Ports       []struct {
			HostIP    string          `json:"host_ip"`
			Target    json.RawMessage `json:"target"`
			Published string          `json:"published"`
			Protocol  string          `json:"protocol"`
		} `json:"ports"`
		Volumes []struct {
			Type     string `json:"type"`
			Source   string `json:"source"`
			Target   string `json:"target"`
			ReadOnly bool   `json:"read_only"`
		} `json:"volumes"`
		Secrets []struct {
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"secrets"`
	} `json:"services"`
	Volumes map[string]struct {
		Name string `json:"name"`
	} `json:"volumes"`
	Secrets map[string]struct {
		File string `json:"file"`
	} `json:"secrets"`
}

// deployShape 는 서비스 하나의 맞댈 모양이다: 게시 포트 집합, 마운트(대상 → 원본), 원장 환경(키 → 값, 없으면 키가 없다), 그리고
// 서버(flightdeck)면 기동 명령의 --db(FD_DB 보다 먼저인 원장, 없으면 빈 값). 맞대기 자체는 원본 · 대상만 본다.
type deployShape struct {
	ports  map[string]bool
	mounts map[string]string
	env    map[string]string
	db     string
	// readOnly 는 읽기 전용으로 붙은 마운트 대상이다(도는 쪽은 bind 만 - mountRetired 의 근거, 렌더 쪽은 처음 붙는 마운트의 판정
	// mountIntroduced 몫도 진다). gitReader 는 서버(flightdeck)의 FD_GIT_READER 값이다(mountRetired 의 근거).
	readOnly  map[string]bool
	gitReader string
}

// anonVolume 은 이미지의 VOLUME 이 만든 이름 없는 볼륨이다(64자 16진). 렌더에는 없다 - 맞대지 않는다.
var anonVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

// inspectedEnv 는 도는 컨테이너의 환경(inspect 의 Config.Env, `키=값` 줄)이다 - 렌더의 environment 와 같은 꼴이라 renderedEnv 로 읽는다.
// 같은 키가 여럿이면 뒤의 것이다(Docker 와 같다).
func inspectedEnv(c inspectedContainer) map[string]*string {
	all := map[string]*string{}
	for _, kv := range c.Config.Env {
		k, v, _ := strings.Cut(kv, "=")
		all[k] = &v
	}
	return all
}

func runningShape(c inspectedContainer) deployShape {
	s := deployShape{ports: map[string]bool{}, mounts: map[string]string{}, env: map[string]string{}, readOnly: map[string]bool{}}
	for port, binds := range c.HostConfig.PortBindings {
		for _, b := range binds {
			s.ports[b.HostIP+"|"+b.HostPort+"|"+port] = true
		}
	}
	for _, m := range c.Mounts {
		switch {
		case m.Type == "volume" && anonVolume.MatchString(m.Name):
		case m.Type == "volume":
			s.mounts[m.Destination] = "volume:" + m.Name
		default:
			s.mounts[m.Destination] = m.Type + ":" + m.Source
			s.readOnly[m.Destination] = m.Type == "bind" && !m.RW
		}
	}
	svc := c.Config.Labels["com.docker.compose.service"]
	all := inspectedEnv(c)
	if v, ok := all["FD_GIT_READER"]; ok && svc == "flightdeck" {
		s.gitReader = *v
	}
	for _, k := range deployLedgerEnv[svc] {
		if v, ok := all[k]; ok {
			s.env[k] = *v
		}
	}
	// 도는 컨테이너의 Cmd 는 이미지 진입점(fd) 뒤의 인자다.
	if svc == "flightdeck" && len(c.Config.Cmd) > 0 && c.Config.Cmd[0] == "serve" {
		if opts, err := parseServeFlags(c.Config.Cmd[1:], renderedEnv(all), io.Discard); err == nil {
			s.db = opts.db
		}
	}
	return s
}

func renderedShape(d renderedDeploy, svc string) deployShape {
	r := d.Services[svc]
	s := deployShape{ports: map[string]bool{}, mounts: map[string]string{}, readOnly: map[string]bool{}, env: map[string]string{}}
	for _, p := range r.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		s.ports[p.HostIP+"|"+p.Published+"|"+strings.Trim(string(p.Target), `"`)+"/"+proto] = true
	}
	for _, v := range r.Volumes {
		switch {
		case v.Type == "volume" && v.Source == "":
		case v.Type == "volume":
			name := v.Source
			if top, ok := d.Volumes[v.Source]; ok && top.Name != "" {
				name = top.Name
			}
			s.mounts[v.Target] = "volume:" + name
		default:
			s.mounts[v.Target] = v.Type + ":" + v.Source
		}
		if v.ReadOnly {
			s.readOnly[v.Target] = true
		}
	}
	if v, ok := r.Environment["FD_GIT_READER"]; ok && v != nil && svc == "flightdeck" {
		s.gitReader = *v
	}
	// compose(스웜 밖)는 파일 시크릿을 /run/secrets/<대상> 에 bind 로 붙인다 - 도는 컨테이너의 inspect 에는 bind 마운트로 보인다.
	for _, sec := range r.Secrets {
		target := sec.Target
		if target == "" {
			target = sec.Source
		}
		if !strings.HasPrefix(target, "/") {
			target = "/run/secrets/" + target
		}
		s.mounts[target] = "bind:" + d.Secrets[sec.Source].File
	}
	for _, k := range deployLedgerEnv[svc] {
		if v, ok := r.Environment[k]; ok && v != nil {
			s.env[k] = *v
		}
	}
	if svc == "flightdeck" {
		if opts, ok := renderedServe(r.Entrypoint, r.Command, renderedEnv(r.Environment)); ok {
			s.db = opts.db
		}
	}
	return s
}

// deployDiff 는 다른 칸의 이름이다(차례가 정해진 목록). 비면 같다.
func deployDiff(running []inspectedContainer, next renderedDeploy) []string {
	got := byService(running)
	var diffs []string
	for _, svc := range deployServices {
		_, rendered := next.Services[svc]
		if d, ok := runningCountDiff(svc, len(got[svc])); !ok {
			diffs = append(diffs, d)
			continue
		}
		if !rendered {
			diffs = append(diffs, svc+": 다음 기동의 렌더에 없다")
			continue
		}
		was, will := runningShape(got[svc][0]), renderedShape(next, svc)
		if !maps.Equal(was.ports, will.ports) {
			diffs = append(diffs, svc+": 게시 포트")
		}
		peer := func(other string) deployShape { return renderedShape(next, other) }
		for _, target := range unionKeys(was.mounts, will.mounts) {
			_, inA := was.mounts[target]
			if was.mounts[target] != will.mounts[target] && !mountIntroduced(svc, target, inA, will, peer) && !mountRetired(svc, target, was, will) {
				diffs = append(diffs, svc+": 마운트 "+target)
			}
		}
		for _, k := range unionKeys(was.env, will.env) {
			a, inA := was.env[k]
			b, inB := will.env[k]
			if (a != b || inA != inB) && !(inB && envIntroduced(svc, k, inA, b)) {
				diffs = append(diffs, svc+": 환경 "+k)
			}
		}
		if was.db != will.db {
			diffs = append(diffs, svc+": 기동 명령 --db")
		}
	}
	return diffs
}

// byService 는 도는 컨테이너를 compose 서비스 이름으로 묶는다.
func byService(running []inspectedContainer) map[string][]inspectedContainer {
	got := map[string][]inspectedContainer{}
	for _, c := range running {
		svc := c.Config.Labels["com.docker.compose.service"]
		got[svc] = append(got[svc], c)
	}
	return got
}

// runningCountDiff 는 서비스 svc 의 도는 컨테이너가 꼭 하나인가다 - 아니면 그 줄이다.
func runningCountDiff(svc string, n int) (string, bool) {
	switch {
	case n == 0:
		return svc + ": 도는 컨테이너가 없다", false
	case n > 1:
		return svc + ": 도는 컨테이너가 둘 이상이다", false
	}
	return "", true
}

func unionKeys(a, b map[string]string) []string {
	seen := map[string]bool{}
	for k := range a {
		seen[k] = true
	}
	for k := range b {
		seen[k] = true
	}
	out := slices.Collect(maps.Keys(seen))
	sort.Strings(out)
	return out
}
