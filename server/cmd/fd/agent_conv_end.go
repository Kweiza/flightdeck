package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/window"
)

// fd agent 의 끝난 창 보고 - 하네스 프로세스가 사라진 창의 마지막 방문 끝(process_gone)을 서버에 한 번 알리고, 그 창의 파일(대화 비콘 · 창
// 증표)을 지운다(DESIGN 「끝은 표시다」). 종료 훅의 끝 보고(conv_end.go)와 같은 경로 · 같은 본문이고 표시 · 계측 전용이다: 선점 · 카드 ·
// 넘겨받기 자격을 바꾸지 않는다.
//
// ★ 끝은 이 호스트에서 잰 창만 보낸다 - 그 창 파일의 호스트 판별자가 이 호스트의 이 부팅 · 이 pid 이름공간(pid 로 잰다)이거나 이 호스트의
//   앞 부팅(재부팅으로 끝)일 때다(scanConvWindows). 상태 폴더를 함께 쓰는 다른 호스트 · 컨테이너는 같은 기계 축 · 같은 기기 토큰이라 서버가
//   남의 산 창 보고를 받아 버린다 - 「받음」은 그 창이 이 호스트의 것이라는 증명이 아니다. 판별자 없는 옛 창도 보내지 않는다(그 파일은
//   가지치기의 30일 상한이 걷는다). 남의 호스트 창은 보고도 지우기도 안 하고 그 수만 로그에 남긴다(바뀔 때) - 이 실행 동안 다시 읽지 않고
//   훑기 상한에도 세지 않는다(지금 호스트의 ID 까지 읽은 실행에서만 묶는다 - 모르면 앞 부팅 창도 남의 것으로 읽힌다).
// ★ 서버 항목마다 그 서버가 발급한 증표(credScope)의 창만 맡는다 - 다른 서버의 증표를 이 서버에 싣지 않는다. 기기는 서버가 토큰으로 잰다:
//   다른 기기 · 다른 계정의 창이면 증표 · 방문 번호를 다 실어도 404 conversation_unknown 이고 쓰기 0 이다(store.Tx.ReportEnd).
// ★ 파일은 서버가 받았을 때만 지운다 - 200 이고 본문이 끝 보고 결과(marked · duplicate · no_visit 가운데 하나가 참)일 때다(convEndResultOf).
//   같은 출처의 로그인 화면 · 프록시 대체 페이지가 200 으로 HTML · 빈 본문 · {} 를 내도 받음이 아니다. 404(증명 못 함)는 이 서버 항목의 토큰이 그 창을 증명하지 못했다는 뜻일 뿐이다: 같은 주소에 계정이
//   다른 서버 항목이 둘이면 범위(credScope - 주소만 본다)가 같아 두 고루틴이 같은 창을 보내고, 그 창을 발급받은 계정의 항목만 받는다. 404 뒤에
//   지우면 어느 고루틴이 먼저 도느냐에 따라 받을 항목의 보고 재료가 사라진다. 그래서 404 · 그 밖 확정 거절 · 재시도를 다 쓴 결과 모름은 이
//   실행에서 다시 안 보내고(settled) 파일은 SessionStart 의 가지치기가 오래된 뒤(convRetireAge) 걷는다. 이 실행의 기억은 메모리뿐이라 agent 를
//   다시 띄우면 그런 창에 한 번씩 더 보낸다(같은 키는 서버가 24시간 재생한다). 로그인이 바뀌면 설정 지문이 바뀌어 서버 agent 를 새로 띄우므로
//   토큰 거절(401 · 403)로 정한 창도 새 토큰으로 다시 본다.
// ★ 옛 서버(경로 없음)는 창마다 정하지 않는다 - 그 훑기를 멈추고 convEndNoRouteWait 뒤에 다시 묻는다(서버를 올리면 agent 를 다시 띄우지 않아도
//   끝 보고가 나간다).
// ★ 끝난 것을 처음 본 뒤 convEndGrace 를 기다려 보낸다 - 같은 창의 종료 훅(async, 기한 5초)이 아직 증표 파일을 읽는 중일 수 있다. 그 사이
//   파일을 지우면 종료 훅의 보고가 빠져 「종료 훅 누락」 계측이 거짓으로 오른다.
// ★ 결과 모름은 같은 본문 · 같은 멱등 키로 정해진 횟수(ConvEndTries)까지만, 갈수록 긴 간격으로 다시 보낸다. 같은 (기계, 방문, 갈래)는
//   원장에서 한 행이라 재시도가 표지를 늘리지 않는다. 서버에 못 닿았으면(상태를 못 받음 · 끝 보고 결과가 아닌 200) 횟수를 쓰지 않고 그 창의
//   다음 보냄만 같은 간격으로 미룬 뒤 그 훑기를 멈춘다 - 오프라인 동안 끝난 창을 이 실행에서 포기하지 않고, 남은 창마다 기한(APITimeout)을
//   기다리지 않는다.

// convEndNoRouteWait 는 옛 서버(끝 보고 경로 없음)를 본 뒤 다시 묻기까지의 간격이다.
const convEndNoRouteWait = time.Hour

// goneWindow 는 끝난 창 하나에 대한 이 실행의 기억이다(끝 보고 고루틴 하나만 쓴다).
type goneWindow struct {
	seen    time.Time // 끝난 것을 처음 본 때(단조)
	tries   int       // 서버의 상태를 받은 결과 모름(5xx · 429 · 408)으로 끝난 보냄 수
	misses  int       // 서버에 못 닿은 보냄 수(횟수 상한에 안 든다 - 간격만 미룬다)
	next    time.Time // 다음에 보낼 수 있는 때(단조)
	settled bool      // 이 실행에서 다시 안 본다(보낼 재료 없음 · 판별자 없음 · 남의 호스트 · 확정 결과 · 재시도 다 씀)
	// elsewhere 는 남의 호스트 창으로 정했나다(newest - 그때 그 창 파일들 가운데 가장 새 수정 시각, 로그 몫).
	elsewhere bool
	newest    time.Time
}

// convEndRetryAfter 는 결과 모름 tries 번 뒤 다음 보냄까지의 간격이다: 주기 every 를 tries-1 번 곱절한 것(16배까지). 순수 함수다.
func convEndRetryAfter(every time.Duration, tries int) time.Duration {
	return every << min(max(tries-1, 0), 4)
}

// convEndLoop 는 ConvEndEvery 마다 끝난 창을 훑어 보고한다.
func (s *serverAgent) convEndLoop(ctx context.Context) {
	t := time.NewTicker(s.k.ConvEndEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reportGoneWindows(ctx)
		}
	}
}

// reportGoneWindows 는 끝난 창 훑기 한 번이다: 이 호스트에서 끝을 잰 이 기기의 창 가운데 이 서버의 증표가 있는 것마다 그 창의 마지막 대화의
// 끝을 process_gone 으로 알린다.
func (s *serverAgent) reportGoneWindows(ctx context.Context) {
	if s.isStopped() || s.k.Mono().Before(s.convEndPause) {
		return
	}
	if _, err := convLaunchedOf(os.Getpid()); errors.Is(err, window.ErrUnsupported) {
		return
	}
	idPath, _ := MachineIDPath(s.r.get, s.r.home)
	machine := storedMachineID(idPath)
	if machine == "" {
		return // 이 기기의 훅이 아직 아무 창도 적지 않았다
	}
	cur := s.r.curHost() // 못 읽었으면 영값 - 판별자 있는 창은 모두 남의 것으로 읽히고(보낼 것 없음), ID 를 몰라 기억에 묶지 않는다
	if s.gone == nil {
		s.gone = map[string]*goneWindow{}
	}
	sc := scanConvWindows(s.r.root, machine, &hostProbe{cur: cur, idRead: true}, func(name string, _ func() time.Time) bool {
		g := s.gone[name]
		return g == nil || !g.settled
	}, convPruneMax, s.convScanFrom)
	s.convScanFrom = sc.next
	if sc.ok { // 폴더를 못 읽은 훑기는 「파일이 사라졌다」가 아니다 - 기억(유예 · 횟수 · settled)을 지우지 않는다
		for name := range s.gone {
			if !sc.present[name] {
				delete(s.gone, name)
			}
		}
	}
	s.noteElsewhere(sc, cur.ID != "")
	scope := credScope(s.spec.URL)
	for _, w := range sc.ended {
		if ctx.Err() != nil {
			return
		}
		k, now := w.Key, s.k.Mono()
		g := s.gone[k.FileName()]
		if g == nil {
			g = &goneWindow{seen: now}
			s.gone[k.FileName()] = g
		}
		if w.Rel == window.HostUnmarked {
			g.settled = true // 판별자 없는 옛 창 - 이 호스트의 창이라는 증명이 없다
			continue
		}
		if now.Sub(g.seen) < s.k.ConvEndGrace || now.Before(g.next) {
			continue
		}
		req, ok := goneReportOf(s.r.root, k, scope)
		if !ok {
			g.settled = true // 이 서버의 증표가 없다(다른 서버 · 옛 클라이언트) 또는 대화를 모른다 - 보낼 것이 없다
			continue
		}
		o, reached := s.sendConvEnd(ctx, req)
		switch o {
		case convEndSent:
			retireConvWindowAt(s.r.root, k, s.log)
			g.settled = true
		case convEndNoRoute:
			s.convEndPause = now.Add(convEndNoRouteWait)
			return
		case convEndUnsure:
			if !reached { // 서버에 못 닿았다 - 횟수를 쓰지 않고 이 창만 미룬 뒤, 남은 창은 다음 주기에
				g.misses++
				g.next = now.Add(convEndRetryAfter(s.k.ConvEndEvery, g.misses))
				return
			}
			g.tries++
			if g.tries >= s.k.ConvEndTries {
				s.log.Info("끝 보고: 정해진 횟수를 다 썼다 - 이 창은 다시 안 보낸다", "how", req.How, "tries", g.tries)
				g.settled = true
			} else {
				g.next = now.Add(convEndRetryAfter(s.k.ConvEndEvery, g.tries))
			}
		default:
			g.settled = true
		}
	}
}

// noteElsewhere 는 훑기 sc 가 읽은 남의 호스트 창을 기억하고(remember 가 참일 때 - 지금 판별자의 ID 까지 읽었을 때만. ID 를 모르면 앞
// 부팅 창도 남의 것으로 읽히니 이 실행 동안 묶지 않는다) 그 수가 바뀌면 로그 한 줄을 남긴다(90일 넘은 수 함께). 보고도 지우기도 안 한다 -
// 살아 있는 남의 창이 그 파일을 다시 쓴다는 보장이 없어 나이로는 끝을 모른다(convElsewhereOld).
func (s *serverAgent) noteElsewhere(sc convScan, remember bool) {
	now := s.k.Wall()
	fresh := convScan{}
	for _, e := range sc.elsewhere {
		if remember {
			s.gone[e.Name] = &goneWindow{settled: true, elsewhere: true, newest: e.Newest}
		} else {
			fresh.elsewhere = append(fresh.elsewhere, e)
		}
	}
	for _, g := range s.gone {
		if g.elsewhere {
			fresh.elsewhere = append(fresh.elsewhere, elsewhereWindow{Newest: g.newest})
		}
	}
	if n := len(fresh.elsewhere); n != s.convElsewhere {
		s.convElsewhere = n
		s.log.Info("끝 보고: 남의 호스트 · 이름공간 창은 보고도 지우기도 안 한다", "elsewhere", n, "elsewhere_old", fresh.elsewhereOld(now))
	}
}

// goneReportOf 는 상태 폴더 root 의 끝난 창 k 에 대해 범위 scope 의 서버에 보낼 process_gone 보고다. 그 서버가 발급한 증표 파일이 있어야 하고,
// 대화는 그 창의 비콘(마지막 cc)이며 비콘이 없으면 증표 파일의 마지막 방문의 대화다. 둘 다 없으면 ok 가 거짓이다.
func goneReportOf(root string, k window.Key, scope string) (req convEndReq, ok bool) {
	win, f := windowProofAt(root, k, scope)
	if win == "" || f.Cred == "" {
		return convEndReq{}, false
	}
	cc, found := readConvBeaconIn(root, k)
	if !found && len(f.Visits) > 0 {
		cc = f.Visits[len(f.Visits)-1].CC
	}
	if !ccShape.MatchString(cc) {
		return convEndReq{}, false
	}
	return convEndReqOf(win, f, cc, judge.EndProcessGone, ""), true
}

// sendConvEnd 는 끝 보고 req 를 이 서버에 한 번 보내고 결과 갈래와 서버의 상태를 받았나(convEndReached)를 낸다(로그 한 줄). 멱등 키는 agent 의 다른 쓰기와 같이 (경로, 본문)에서
// 짓는다 - 결과 모름의 재시도는 같은 본문이라 같은 키다.
func (s *serverAgent) sendConvEnd(ctx context.Context, req convEndReq) (o convEndOutcome, reached bool) {
	raw, err := json.Marshal(req)
	if err != nil {
		return convEndRefused, true
	}
	// 본문은 짓는 꼴(convEndReq) 그대로 넘긴다 - 직행 전송의 본문 감사(attach_audit_test)가 꼴로 거른다. 키는 같은 직렬화에서 짓는다.
	body, _, err := s.api.do(ctx, http.MethodPost, conversationEndedPath, req, agentWriteKey(http.MethodPost, conversationEndedPath, raw))
	o, reached = convEndResultOf(body, err)
	logConvEnd(s.log, o, err, req)
	return o, reached
}
