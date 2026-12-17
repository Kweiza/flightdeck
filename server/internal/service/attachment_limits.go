package service

import (
	"context"
	"net/http"

	"github.com/kweiza/flightdeck/internal/blob"
)

// 첨부 상한의 두 근원: 기동 환경(FD_ATTACH_* - blob.ParseLimits, 못 읽으면 기동 거절)과 관리 화면이 첨부 자리에 적은 LIMITS
// (blob.Volume.ReadLimits). LIMITS 가 있으면 그것이 이긴다. 자리를 열 때마다(처음 · 잠김 뒤 다시) 읽고, 화면이 바꾸면 곧바로 쓴다.
//
// ★ 못 읽는 LIMITS 는 환경값으로 떨어지지 않는다: 종류 상한은 환경값, 전체 상한은 0(새 올리기 끔)으로 두고 까닭을 남긴다(관리 화면 · ERROR
//   로그). 사람이 좁힌 경계가 조용히 넓어지는 것보다 올리기가 서는 쪽이 낫다 - 관리자가 다시 저장하면 풀린다.

// LimitsState 는 관리 화면의 상한 칸이다.
type LimitsState struct {
	// Effective 는 지금 쓰는 값, Env 는 기동 환경이 정한 값이다.
	Effective, Env blob.Limits
	// Saved 는 관리 화면이 정한 값(LIMITS)을 쓰고 있는가다.
	Saved bool
	// Err 는 LIMITS 를 못 읽은 까닭이다(비면 없음). 그동안 새 올리기는 꺼져 있다.
	Err string
	// Editable 은 지금 고칠 수 있는가다 - 첨부 자리가 열려 있고 내려가는 중이 아니어야 한다.
	Editable bool
}

// Limits 는 지금 쓰는 첨부 상한이다(올리기 판정 · 관리 화면 · 보드 머리).
func (a *Attachments) Limits() blob.Limits {
	a.limMu.Lock()
	defer a.limMu.Unlock()
	return a.lim
}

// LimitsState 는 관리 화면이 보일 상한의 근원 · 고칠 수 있는가다.
func (a *Attachments) LimitsState() LimitsState {
	a.mu.Lock()
	editable := a.vol != nil && !a.draining
	a.mu.Unlock()
	a.limMu.Lock()
	defer a.limMu.Unlock()
	return LimitsState{Effective: a.lim, Env: a.envLim, Saved: a.limSaved, Err: a.limErr, Editable: editable}
}

// loadLimits 는 막 연 볼륨의 LIMITS 를 지금 값으로 삼는다(open 이 내놓기 직전에 부른다).
func (a *Attachments) loadLimits(vol *blob.Volume) {
	l, ok, err := vol.ReadLimits()
	a.limMu.Lock()
	defer a.limMu.Unlock()
	switch {
	case err != nil:
		a.lim, a.limSaved, a.limErr = a.envLim, false, err.Error()
		a.lim.Total = 0
		a.log.Error("관리 화면이 정한 첨부 상한(LIMITS)을 못 읽어 새 올리기를 끈다 - 관리 화면에서 다시 저장하면 풀린다", "error", err.Error())
	case ok:
		a.lim, a.limSaved, a.limErr = l, true, ""
	default:
		a.lim, a.limSaved, a.limErr = a.envLim, false, ""
	}
}

// SetLimits 는 관리 화면의 상한 저장이다. l 이 nil 이면 LIMITS 를 지우고 기동 환경값으로 되돌린다. 파일이 바뀐 뒤에만 지금 값을 바꾼다
// (쓰기가 실패하면 그대로다). 자리가 열려 있어야 한다 - 볼륨 잠금을 쥔 서버만 그 자리의 파일을 쓴다(enter: 내려가는 중이면 503).
// 주체 판정(관리자 화면 세션)은 부르는 쪽의 몫이다. actor 는 기록에만 쓴다.
func (a *Attachments) SetLimits(ctx context.Context, actor string, l *blob.Limits) error {
	if l != nil {
		if err := blob.CheckLimits(*l); err != nil {
			return attErr(http.StatusBadRequest, CodeLimitsInvalid, err.Error())
		}
	}
	vol, done, err := a.enter()
	if err != nil {
		return err
	}
	defer done()
	a.limMu.Lock()
	defer a.limMu.Unlock()
	if l == nil {
		if err := vol.RemoveLimits(); err != nil {
			return putErr(err)
		}
		a.lim, a.limSaved, a.limErr = a.envLim, false, ""
		a.log.InfoContext(ctx, "첨부 상한을 기동 환경값으로 되돌렸다", "account", actor, "limits", blob.FormatLimitsFile(a.lim))
		return nil
	}
	if err := vol.WriteLimits(*l); err != nil {
		return putErr(err)
	}
	a.lim, a.limSaved, a.limErr = *l, true, ""
	a.log.InfoContext(ctx, "관리 화면에서 첨부 상한을 바꿨다", "account", actor, "limits", blob.FormatLimitsFile(*l))
	return nil
}
