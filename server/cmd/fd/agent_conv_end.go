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
// ★ 서버 항목마다 그 서버가 발급한 증표(credScope)의 창만 맡는다 - 다른 서버의 증표를 이 서버에 싣지 않는다. 기기는 서버가 토큰으로 잰다:
//   다른 기기 · 다른 계정의 창이면 증표 · 방문 번호를 다 실어도 404 conversation_unknown 이고 쓰기 0 이다(store.Tx.ReportEnd).
// ★ 파일은 서버가 받았을 때만 지운다(그 창을 이 기기의 것으로 증명했다). 옛 서버 · 증명 못 함 · 그 밖 확정 거절 · 재시도를 다 쓴 결과
//   모름은 이 실행에서 다시 안 보내고 파일은 그대로 둔다 - 증명 못 한 창은 이 기기의 것이 아닐 수 있고(같은 상태 폴더를 함께 쓰는 다른
//   기기의 산 창), 그 파일들은 SessionStart 의 가지치기가 오래된 뒤(convRetireAge) 걷는다.
// ★ 끝난 것을 처음 본 뒤 convEndGrace 를 기다려 보낸다 - 같은 창의 종료 훅(async, 기한 5초)이 아직 증표 파일을 읽는 중일 수 있다. 그 사이
//   파일을 지우면 종료 훅의 보고가 빠져 「종료 훅 누락」 계측이 거짓으로 오른다.
// ★ 결과 모름은 같은 본문 · 같은 멱등 키로 정해진 횟수(ConvEndTries)까지만, 갈수록 긴 간격으로 다시 보낸다. 같은 (기계, 방문, 갈래)는
//   원장에서 한 행이라 재시도가 표지를 늘리지 않는다.

// goneWindow 는 끝난 창 하나에 대한 이 실행의 기억이다(끝 보고 고루틴 하나만 쓴다).
type goneWindow struct {
	seen    time.Time // 끝난 것을 처음 본 때(단조)
	tries   int       // 결과 모름으로 끝난 보냄 수
	next    time.Time // 다음에 보낼 수 있는 때(단조)
	settled bool      // 이 실행에서 다시 안 본다(보낼 재료 없음 · 확정 결과 · 재시도 다 씀)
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

// reportGoneWindows 는 끝난 창 훑기 한 번이다: 이 기기의 끝난 창 가운데 이 서버의 증표가 있는 것마다 그 창의 마지막 대화의 끝을
// process_gone 으로 알린다.
func (s *serverAgent) reportGoneWindows(ctx context.Context) {
	if s.isStopped() {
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
	if s.gone == nil {
		s.gone = map[string]*goneWindow{}
	}
	dead, present := scanConvWindows(s.r.root, machine, func(name string, _ time.Time) bool {
		g := s.gone[name]
		return g == nil || !g.settled
	}, convPruneMax)
	for name := range s.gone {
		if !present[name] {
			delete(s.gone, name)
		}
	}
	scope := credScope(s.spec.URL)
	for _, k := range dead {
		if ctx.Err() != nil {
			return
		}
		now := s.k.Mono()
		g := s.gone[k.FileName()]
		if g == nil {
			g = &goneWindow{seen: now}
			s.gone[k.FileName()] = g
		}
		if now.Sub(g.seen) < s.k.ConvEndGrace || now.Before(g.next) {
			continue
		}
		req, ok := goneReportOf(s.r.root, k, scope)
		if !ok {
			g.settled = true // 이 서버의 증표가 없다(다른 서버 · 옛 클라이언트) 또는 대화를 모른다 - 보낼 것이 없다
			continue
		}
		o := s.sendConvEnd(ctx, req)
		switch {
		case o == convEndSent:
			retireConvWindowAt(s.r.root, k, s.log)
			g.settled = true
		case o != convEndUnsure:
			g.settled = true
		default:
			g.tries++
			if g.tries >= s.k.ConvEndTries {
				s.log.Info("끝 보고: 정해진 횟수를 다 썼다 - 이 창은 다시 안 보낸다", "how", req.How, "tries", g.tries)
				g.settled = true
				continue
			}
			g.next = now.Add(convEndRetryAfter(s.k.ConvEndEvery, g.tries))
		}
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

// sendConvEnd 는 끝 보고 req 를 이 서버에 한 번 보내고 결과 갈래를 낸다(로그 한 줄). 멱등 키는 agent 의 다른 쓰기와 같이 (경로, 본문)에서
// 짓는다 - 결과 모름의 재시도는 같은 본문이라 같은 키다.
func (s *serverAgent) sendConvEnd(ctx context.Context, req convEndReq) convEndOutcome {
	raw, err := json.Marshal(req)
	if err != nil {
		return convEndRefused
	}
	// 본문은 짓는 꼴(convEndReq) 그대로 넘긴다 - 직행 전송의 본문 감사(attach_audit_test)가 꼴로 거른다. 키는 같은 직렬화에서 짓는다.
	_, _, err = s.api.do(ctx, http.MethodPost, conversationEndedPath, req, agentWriteKey(http.MethodPost, conversationEndedPath, raw))
	o := convEndOutcomeOf(err)
	logConvEnd(s.log, o, err, req)
	return o
}
