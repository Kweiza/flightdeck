package service

import (
	"context"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 자격증명 위생 - 인증된 요청이 남기는 「마지막 본 시각」(machine.last_seen · web_session.last_seen_at)과 끝난 화면 세션 치우기.
//
// ## 왜 모아서 쓰나
//
// 원장의 업무 쓰기는 모두 전역 쓰기 잠금 하나를 잡는다(store.Tx). 요청마다 그 잠금을 잡으면 보드 폴링 · 훅 · MCP 호출 하나하나가 선점 ·
// 판단 쓰기와 한 줄로 선다. 마지막 본 시각은 판정의 재료가 아니라 표시라 그 비용을 치를 까닭이 없다 - 그래서 게이트를 지난 요청은
// 메모리의 모음(seenLog)에 「그 자격증명을 그때 봤다」만 남기고, SeenFlushEvery 마다 모음 전체를 한 트랜잭션에 쓴다. 잠금은 자격증명
// 수와 상관없이 간격마다 한 번이고, 쓸 것이 없으면 잡지 않는다.
//
// 남는 값은 그 간격 안에서 본 **가장 늦은 인증 시각**이다(쓴 시각이 아니다). 쓰기가 늦어도 값이 미래로 밀리지 않으므로, 관측 그림자의
// 「기기가 마지막 관측 뒤 말했나」(judge.ObsDeviceState 의 last_seen ≤ received_at)가 관측을 올린 그 요청 자신을 말한 것으로 세지 않는다
// (그 요청의 인증 시각은 받은 시각보다 앞이다). 대신 읽는 쪽은 최대 SeenFlushEvery 만큼 늦은 값을 본다.
//
// 서버가 내려가면 아직 안 쓴 모음은 버린다(간격 하나만큼의 표시를 잃을 뿐이다). 모음은 서버 잠금 아래에서만 흘린다(serve 의 뒤 작업) -
// 잠금을 잃은 서버가 원장에 쓰지 않는다.

const (
	// SeenFlushEvery 는 마지막 본 시각 모음을 원장에 쓰는 간격이다. 관측 그림자의 신선함 경계(judge.ShadowFreshAge 120초)보다 충분히 짧게
	// 둔다 - 늦은 표시 때문에 말한 기기를 조용하다고 읽는 창이 이 간격이다.
	SeenFlushEvery = 30 * time.Second
	// SessionSweepFirst · SessionSweepEvery 는 끝난 화면 세션 치우기의 첫 회까지 · 그 뒤 간격이다. 끝난 행은 아무것도 통과시키지 않으니
	// 자주 치울 까닭이 없다 - 표가 끝난 행으로 끝없이 자라지만 않으면 된다.
	SessionSweepFirst = time.Minute
	SessionSweepEvery = time.Hour
)

// seenKey 는 모음의 열쇠다 - 같은 자격증명의 여러 요청은 한 줄로 접힌다.
type seenKey struct {
	kind      store.SeenKind
	id, token string
}

// seenLog 는 아직 안 쓴 마지막 본 시각 모음이다. 크기는 간격 안에 게이트를 지난 서로 다른 자격증명 수다(인증을 못 지난 요청은 안 남는다).
type seenLog struct {
	mu    sync.Mutex
	marks map[seenKey]time.Time
}

func newSeenLog() *seenLog { return &seenLog{marks: map[seenKey]time.Time{}} }

// seenMarkOf 는 주체가 마지막 본 시각을 남기는 자격증명인가와 그 열쇠다. 순수 함수다. 계정 기기 토큰과 화면 세션만 남긴다 - 공용 토큰 ·
// 무인증 · 부트스트랩은 원장에 가리킬 행이 없다.
func seenMarkOf(p auth.Principal) (seenKey, bool) {
	switch {
	case p.Kind == auth.KindDevice && p.MachineID != "" && p.DeviceToken != "":
		return seenKey{kind: store.SeenMachine, id: p.MachineID, token: p.DeviceToken}, true
	case p.Kind == auth.KindWeb && p.WebSession != "":
		return seenKey{kind: store.SeenWebSession, id: p.WebSession}, true
	}
	return seenKey{}, false
}

// note 는 k 를 at 에 봤다는 것을 남긴다. 늦은 시각만 이긴다.
func (l *seenLog) note(k seenKey, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at.After(l.marks[k]) {
		l.marks[k] = at
	}
}

// take 는 모음을 비우고 그 내용을 돌려준다.
func (l *seenLog) take() []store.SeenMark {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]store.SeenMark, 0, len(l.marks))
	for k, at := range l.marks {
		out = append(out, store.SeenMark{Kind: k.kind, ID: k.id, Token: k.token, At: at})
	}
	clear(l.marks)
	return out
}

// restore 는 못 쓴 모음을 되돌린다(그새 들어온 더 늦은 시각이 이긴다) - 원장 장애가 지나간 다음 회차가 다시 쓴다.
func (l *seenLog) restore(marks []store.SeenMark) {
	for _, m := range marks {
		l.note(seenKey{kind: m.Kind, id: m.ID, token: m.Token}, m.At)
	}
}

// NoteSeen 은 게이트를 지난 요청의 주체를 마지막 본 시각 모음에 남긴다. 원장에 쓰지 않는다(RunCredentialHygiene 이 모아서 쓴다).
// 부르는 자리는 REST · 화면의 게이트(api withAuth) 하나다. 서비스 없이 조립한 표면(nil)이면 아무것도 안 한다.
func (s *Service) NoteSeen(p auth.Principal) {
	if k, ok := seenMarkOf(p); ok && s != nil {
		s.seen.note(k, s.now())
	}
}

// RunCredentialHygiene 은 ctx 가 끝날 때까지 마지막 본 시각 모음을 SeenFlushEvery 마다 쓰고, 끝난 화면 세션을 SessionSweepEvery 마다
// 치운다. 서버 잠금 아래의 뒤 작업으로만 띄운다(fd serve).
func (s *Service) RunCredentialHygiene(ctx context.Context) {
	flush := time.NewTicker(SeenFlushEvery)
	defer flush.Stop()
	sweep := time.NewTimer(SessionSweepFirst)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			s.flushSeen(ctx)
		case <-sweep.C:
			s.sweepWebSessions(ctx)
			sweep.Reset(SessionSweepEvery)
		}
	}
}

// flushSeen 은 모음을 한 번 원장에 쓴다. 쓸 것이 없으면 트랜잭션을 안 연다. 실패하면 모음을 되돌리고 경고 한 줄이다.
func (s *Service) flushSeen(ctx context.Context) {
	marks := s.seen.take()
	if len(marks) == 0 {
		return
	}
	if _, err := s.st.TouchSeen(ctx, marks); err != nil {
		s.seen.restore(marks)
		s.log.WarnContext(ctx, "마지막 본 시각 쓰기 실패 - 다음 회차에 다시", "marks", len(marks), "error", err.Error())
	}
}

// sweepWebSessions 는 끝난 화면 세션을 한 번 치운다.
func (s *Service) sweepWebSessions(ctx context.Context) {
	n, err := s.st.SweepExpiredWebSessions(ctx, s.now)
	switch {
	case err != nil:
		s.log.WarnContext(ctx, "끝난 화면 세션 치우기 실패 - 다음 회차에 다시", "error", err.Error())
	case n > 0:
		s.log.InfoContext(ctx, "끝난 화면 세션 치우기", "deleted", n)
	}
}
