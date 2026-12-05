package board

import (
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 사람 동작의 이름이다. POST /api/v1/items/{id}/act 의 action 이고, 사람 노트가 무슨 동작의 자취인가(HumanNoteAct)의 답이다.
const (
	ActChoose = "choose" // 결정 카드의 보기 하나를 고른다
	ActDone   = "done"   // 사람 차례의 일을 했다(「했어」)
	ActMove   = "move"   // 카드를 다른 열로 옮긴다
	ActNote   = "note"   // 조정자에게 댓글을 남긴다
)

// 사람 노트의 글 머리다. 보드(board.py)와 서버(service.HumanAct)가 같은 꼴로 쓰고, 이 꾸러미가 같은 꼴로 다시 읽는다. 제목은
// NoteTitle 로 NoteMark 를 붙인 꼴이다.
const (
	DoneText     = "소유자: 했어"
	MovePrefix   = "소유자: 옮김 -> "
	CommentTitle = "소유자 댓글"
	// choiceTitleRunes 는 고르기 노트 제목에 싣는 보기 글자의 상한이다(board.py 의 choice[:80] 과 같은 코드 포인트 수).
	choiceTitleRunes = 80
)

// ColumnNames 는 옮기기 노트가 적는 열 이름이다(끝남은 사람이 옮기지 않아 없다).
var ColumnNames = map[string]string{ColumnWaiting: "대기", ColumnHuman: "사람 차례", ColumnRunning: "진행 중"}

// NoteTitle 은 사람 노트의 제목이다: NoteMark 와 빈칸 하나 뒤의 글.
func NoteTitle(rest string) string { return NoteMark + " " + rest }

// ChoiceTitle 은 고르기 노트의 제목이다(보기 글은 80 코드 포인트까지).
func ChoiceTitle(choice string) string {
	r := []rune(choice)
	if len(r) > choiceTitleRunes {
		r = r[:choiceTitleRunes]
	}
	return NoteTitle(ChoicePrefix + string(r))
}

// HumanNoteAct 는 사람 노트가 무슨 동작의 자취인가다(ActChoose · ActDone · ActMove · ActNote, 사람 노트가 아니거나 모르는 꼴이면
// 빈 글). 순수 함수다.
//
// ★ 제목과 본문을 **둘 다** 본다. 댓글 본문은 자유 입력이라 「소유자 선택: …」 으로 시작할 수 있다 - 본문만 보면 담당자 아닌 사람의
// 인용 댓글이 고른 보기를 바꾸거나 차례를 넘긴다. 제목은 보드 · 서버가 동작마다 정해 쓰는 글이고(/act 는 제목을 받지 않는다), 댓글
// 제목은 CommentTitle 하나다. 옛 길(/judgments 로 제목까지 손으로 쓴 노트)도 이 꼴로 가린다 - 계정 주체면 새 길과 같은 인가를
// 거치고(service.authorizeTurnNote), 남은 동작은 그 차례의 기록이 된다(store.EventItemHumanAct). 다만 옛 길은 세대를 안 보고 쓰므로
// 그 길이 열려 있는 동안 「원장 전체에 고르기 하나」는 보장이 아니다(README 「사람 동작」).
func HumanNoteAct(j model.Judgment) string {
	if !IsHumanNote(j) {
		return ""
	}
	t, b := j.Title, j.Body
	switch {
	case strings.HasPrefix(t, NoteTitle(ChoicePrefix)) && strings.HasPrefix(b, ChoicePrefix):
		return ActChoose
	case t == NoteTitle(DoneText) && b == DoneText:
		return ActDone
	case strings.HasPrefix(t, NoteTitle(MovePrefix)) && strings.HasPrefix(b, MovePrefix):
		return ActMove
	case t == NoteTitle(CommentTitle):
		return ActNote
	}
	return ""
}

// TurnAct 는 노트가 사람 차례를 끝내는 동작(고르기 · 했어)의 자취면 그 이름(ActChoose · ActDone), 아니면 빈 글이다. 순수 함수다.
// 서버가 이 꼴의 노트를 쓰는 자리(새 길 /act · 옛 길 /judgments)가 둘 다 이것으로 가린다 - 사람 동작 기록(store 의
// EventItemHumanAct)을 남길지, 옛 길에서 사람 동작의 인가(CanHumanAct)를 잴지.
func TurnAct(j model.Judgment) string {
	switch a := HumanNoteAct(j); a {
	case ActChoose, ActDone:
		return a
	}
	return ""
}

// TurnResponse 는 노트가 사람 차례에 대한 사람의 응답(지표 V1 의 끝)인가다: 사람 노트(IsHumanNote - 고르기 · 했어 · 댓글 · 옮기기, 옛 길의
// 모르는 꼴도)이되 「사람 차례로 옮김」은 아니다. 그 노트는 사람이 카드를 사람 차례에 **넣은** 자취다 - 진입 기록과 같은 동작이라 응답으로
// 세면 그 차례의 응답 시간이 0 이 된다. 순수 함수다.
func TurnResponse(j model.Judgment) bool {
	if !IsHumanNote(j) {
		return false
	}
	return HumanNoteAct(j) != ActMove || j.Body != MovePrefix+ColumnNames[ColumnHuman]
}

// later 는 a 가 b 보다 늦은 노트인가다: 때가 늦거나, 때가 같으면 id 가 크다(원장 정렬 at DESC, id DESC 의 앞).
func later(a, b model.Judgment) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return a.ID > b.ID
}

// lastNote 는 match 가 참인 노트 중 가장 늦은 것이다(없으면 nil). 입력 순서와 무관하다.
func lastNote(js []model.Judgment, match func(model.Judgment) bool) *model.Judgment {
	var pick *model.Judgment
	for i := range js {
		if match(js[i]) && (pick == nil || later(js[i], *pick)) {
			pick = &js[i]
		}
	}
	return pick
}

// LastChoiceNote 는 가장 늦은 고르기 노트다(없으면 nil). 순수 함수다. Chosen 이 이 위에 선다.
func LastChoiceNote(js []model.Judgment) *model.Judgment {
	return lastNote(js, func(j model.Judgment) bool { return HumanNoteAct(j) == ActChoose })
}

// LabelMove 는 열 옮기기 하나의 꼬리표 계획이다(새 이름).
type LabelMove struct {
	Add []string `json:"add"`
	Rm  []string `json:"rm"`
}

// MoveLabels 는 사람이 카드를 열 to 로 옮길 때의 꼬리표 계획이다. 끝남(닫기는 조정자가 커밋과 함께)이나 모르는 열은 nil 이다. 순수
// 함수다. board.py 의 move_labels 와 같은 답이다(cards.json 표가 맞댄다).
func MoveLabels(to string) *LabelMove {
	others := func(keep string) []string {
		return slices.DeleteFunc(slices.Clone(statusLabels), func(l string) bool { return l == keep })
	}
	switch to {
	case ColumnRunning:
		return &LabelMove{Add: []string{judge.StatusRunning}, Rm: others(judge.StatusRunning)}
	case ColumnHuman:
		return &LabelMove{Add: []string{judge.StatusHuman}, Rm: others(judge.StatusHuman)}
	case ColumnWaiting:
		return &LabelMove{Add: []string{}, Rm: slices.Clone(statusLabels)}
	}
	return nil
}

// Delta 는 지금 꼬리표 labels(두 철자) 위에서 실제로 바뀌는 몫이다: 이미 붙은 더하기와 안 붙은 빼기를 뺀다. 순수 함수다. 둘 다 비면
// 옮겨도 바뀔 것이 없다(쓰기 0). 같은 열로 옮기는 것이 옛 철자를 새 철자로 고쳐 쓰는 쓰기가 되지 않게 붙은 것은 철자와 무관하게
// 「있다」로 잰다(board.py 의 act_move 와 같은 답).
func (m LabelMove) Delta(labels []string) LabelMove {
	set := canonSet(labels)
	out := LabelMove{Add: []string{}, Rm: []string{}}
	for _, l := range m.Add {
		if !set[l] {
			out.Add = append(out.Add, l)
		}
	}
	for _, l := range m.Rm {
		if set[l] {
			out.Rm = append(out.Rm, l)
		}
	}
	return out
}

// Mark 는 목록 카드 하나의 표지다: 화면이 그 카드를 본 시점의 개정 번호와 열. 끌어 옮기기가 이것을 그대로 기대값으로 보낸다.
type Mark struct {
	Rev    int64  `json:"rev"`
	Column string `json:"column"`
}

// MarkOf 는 항목 · 살아 있는 선점 · 개정 번호(같은 스냅숏에서 읽은 것)의 표지다. 순수 함수다.
func MarkOf(it model.Item, claimed bool, rev int64) Mark {
	return Mark{Rev: rev, Column: Column(it, claimed)}
}

// View 는 상세 화면이 본 카드의 표지다. 사람 동작(/act)이 기대값으로 그대로 돌려보내고, 서버는 쓰기 잠금 아래에서 같은 함수로 다시 재
// 맞댄다. 거절(409)의 current 도 이 꼴이다.
type View struct {
	Mark
	HumanState string `json:"human_state"`
	// Turn 은 사람 차례의 세대다(model.HumanTurn.Turn - 사람 차례에 들어갈 때마다 바뀐다). 화면이 본 세대와 지금 세대가 다르면 그
	// 사이 다시 묻기 · 옮기기가 있었다.
	Turn int64 `json:"turn"`
	// Acted 는 이 세대에 고르기 · 했어가 이미 남았다는 것이다(model.HumanTurn.Acted 가 비지 않음). 참이면 같은 세대의 고르기 · 했어는
	// 받지 않는다 - 꼬리표가 아직 사람 차례여도(옛 길이 노트만 쓰고 꼬리표에서 실패한 반쪽).
	Acted  bool   `json:"acted"`
	Chosen string `json:"chosen"`
}

// ViewOf 는 항목 · 살아 있는 선점 · 개정 번호 · 사람 차례 세대(모두 한 스냅숏에서 읽은 것)의 표지다. 순수 함수다.
func ViewOf(it model.Item, claimed bool, rev int64, turn model.HumanTurn) View {
	return View{Mark: MarkOf(it, claimed, rev), HumanState: HumanState(it.Labels), Turn: turn.Turn, Acted: turn.Acted != "",
		Chosen: turnChoice(turn)}
}

// turnChoice 는 이 세대의 고른 보기다: 이 세대에 남은 동작이 고르기면 그 동작이 남긴 노트(turn.Note)의 보기, 아니면 빈 글이다.
// 지난 세대의 고르기 노트는 보지 않는다 - 노트의 때(at)는 잠금 밖에서 잰 값이라 시계가 되돌아가면 지난 세대의 노트가 더 늦을 수
// 있고, 그러면 이 세대의 이긴 보기와 어긋난다.
func turnChoice(turn model.HumanTurn) string {
	if turn.Acted != ActChoose || turn.Note == nil || HumanNoteAct(*turn.Note) != ActChoose {
		return ""
	}
	return choiceOf(turn.Note)
}
