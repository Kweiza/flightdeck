package service

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 워크트리가 서버에서 사라진 카드를 **표시만** 한다 - 설계 §4 「세션은 어떻게 닫히나」의 셋째 경로(고침 2 의 막음 1 로 닫기를 뺐다).
//
// ★ 판정은 judge/gone_worktree.go 에 있다. 이 파일은 관측(git 목록 · lstat)을 모아 넘기고 그 결과를 카드의 표시
// (SessionCard.WorktreeGoneOnServer)로 옮긴다. **세션 · 항목 · 이벤트를 쓰지 않는다**(보드 파생은 파생 캐시 ref_state · change_set 만
// 채운다 - git 에서 다시 읽을 수 있는 값이고 소유권 · 세션 상태를 안 바꾼다).
//
// ★★ 왜 조회가 닫지 않나. 서버 디스크에서 사라졌다는 것은 **서버의** 관측이다 - 그 기기에서 사라졌다는 증거가 아니다(컨테이너
// 서버의 마운트 · 다른 기기의 체크아웃 · 이동). 그리고 보드 GET 은 공용 표면이라(무인증 화면 · 다른 계정 · 같은 계정의 다른 기기)
// 그 요청자의 관측으로 남의 카드 상태를 바꾸면 읽기가 상태 전이를 한다. 앞선 판은 「그 카드의 기기가 보낸 조회만」 으로 좁혔지만, 그
// 기기의 조회라도 판정의 근거는 여전히 서버 디스크였다 - 근거의 주인이 틀렸다.
//
//	닫기는 **기기가 직접 관측한 소실**로만 와야 한다(그 기기의 클라이언트 · 훅이 보낸 요청). 그 길은 아직 없다 - 그때까지 카드는
//	열린 채 이 표시를 달고 나가고, 사람(또는 그 기기)이 fd close 로 닫는다. 그 길이 생기면 store.Tx.CloseSessionWhoseWorktreeIsGone ·
//	judge.MayCloseGoneCard · judge.PriorAutoCloseAllows 가 그 판정 · 쓰기의 재료다(조회에서는 안 부른다).
//
//	표시한 카드는 git 파생의 미커밋 두 축을 **안 탄다**(sessionCardsAndRoots - 사라진 워크트리의 status 는 반드시 실패한다). 대신
//	그 카드의 미커밋 경로 축(uncommitted:<세션>)을 **못 읽은 파생 축으로 센다** - 서버에서 안 보이는 것이 그 기기에 없다는 뜻이
//	아니라서, 그 기기에서 진행 중인 미커밋 편집이 겹침 판정에 안 들어간다. 안 세면 pick · 보드가 「겹침: 없음」을 신선한 사실로 낸다.

// worktreeList 는 `git worktree list` 한 번의 결과다.
//
// ★ ok 를 따로 나른다. 경로 목록이 비었는지로 대신하면 "못 읽었다"와 "목록에 없다"가 한 값이
// 되고, 그 구분이 이 경로의 첫째 안전 조건이다(judge.GoneWorktreeFacts.ListOK).
type worktreeList struct {
	paths []string
	ok    bool
}

// worktreeGoneOnServer 는 카드 한 장의 좌표가 서버에서 사라졌는가를 잰다. **읽기만 한다** - 원장 조회도 쓰기도 없다. 사라졌으면
// 그 근거 문장과 true 다.
//
// wl 은 **그 카드 프로젝트 저장소(proj.Path)** 에서 읽은 목록이다 - 카드는 ListLive(proj.ID) 에서 왔으므로 둘이 같은 저장소다.
// 싼 것부터 잰다: 문자열(목록 비교 · 관례 자리)에서 살아 있는 카드는 거의 전부 끝나고, 그 뒤에만 서버 파일시스템(lstat · stat)을 탄다.
func worktreeGoneOnServer(v model.SessionView, wl worktreeList) (string, bool) {
	cand := judge.WorktreeGoneCandidate(v.Session.Worktree, wl.ok, wl.paths)
	if !cand.OK {
		return "", false
	}
	gone := judge.WorktreeGone(judge.GoneWorktreeFacts{
		Worktree:     v.Session.Worktree,
		ListOK:       wl.ok,
		Listed:       wl.paths,
		TreePresence: lstatPresence(cand.Tree),
		HomePresence: dirPresence(cand.Home),
	})
	if !gone.Gone {
		return "", false
	}
	return gone.Reason, true
}

// lstatPresence 는 경로 하나를 서버에서 lstat 한다.
//
// ★ lstat 인 이유: 그 이름에 무엇이든(끊어진 심볼릭 링크라도) 있으면 "있다"다 — 닫는 쪽으로
// 해석할 여지를 안 남긴다. ErrNotExist 만 Absent 다. 권한·ENOTDIR·I/O 는 Unknown 이다
// (observeOne 과 같은 규율 — "못 쟀다"는 절대 "없다"가 아니다).
func lstatPresence(p string) judge.PathPresence {
	if strings.TrimSpace(p) == "" {
		return judge.PathUnknown
	}
	if _, err := os.Lstat(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return judge.PathAbsent
		}
		return judge.PathUnknown
	}
	return judge.PathPresent
}

// dirPresence 는 경로가 서버에서 **디렉토리로** 보이는지 stat 한다.
// 디렉토리가 아니면 Unknown 이다 — 담는 워크트리가 파일로 보이는 것은 관측이 이상하다는 뜻이다.
func dirPresence(p string) judge.PathPresence {
	if strings.TrimSpace(p) == "" {
		return judge.PathUnknown
	}
	st, err := os.Stat(p)
	switch {
	case err == nil && st.IsDir():
		return judge.PathPresent
	case err != nil && errors.Is(err, fs.ErrNotExist):
		return judge.PathAbsent
	default:
		return judge.PathUnknown
	}
}
