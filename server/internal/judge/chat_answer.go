package judge

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
)

// 채팅 답 - 사람이 대화에 친 글 한 줄이 그 대화가 물은 결정 카드의 어느 보기를 고른 것인가를 가르는 순수 규칙이다. 네트워크 · 파일 0:
// 재료는 notices 의 이 대화 몫 물음 스냅숏(ChatAsks)과 직전 응답이 사람에게 내놓은 것(Presented, 로컬 제시 기록)뿐이다.
//
// ★ 「사람이 본 물음」에만 자동 확정한다. 번호 · 글자 · 「추천」 · 「응」 같은 일반 지시어는 제시 기록이 그 물음을 내놓았을 때만 exact 이고,
//   카드 id · 이 대화 물음 안에서 하나뿐인 서술형 보기 이름(자기 식별 지시어, selfName - 짧은 이름 · 일반 답 낱말 뺌)만 제시 기록 없이
//   exact 가 될 수 있고, 응답에 다른 질문이 있으면 그것도 제시 기록이 있어야 한다. 일반 지시어를 맞춘 카드가 둘 이상이면 맞은 카드가
//   하나여도 multi 다. 물음표로 끝난 글은 되물음이라 none 이다.
// ★ exact 조건은 여섯이고(exactBlock), 하나라도 빠지면 후보(사람이 확인 줄 · 보드에서 확정) 또는 none 이다. 잘린 원문 · 잘린 · 모르는 ·
//   캐시 스냅숏은 「안 보인 것이 없다」를 말하지 못하므로 확정하지 않는다.
// ★ 대상의 보기 값은 스냅숏의 선택 원문이다(프롬프트 글이 아니다). 차례 · 넘기기 세대 · 보기 지문은 스냅숏 값을 실어 서버가 쓰기 Tx 에서
//   다시 대조한다.

// ChatOption 은 물음 카드의 보기 하나다: Name 은 「(추천)」을 뗀 이름, Choice 는 선택 원문(/act 가 받는 값), Recommended 는 추천 보기다.
type ChatOption struct {
	Name        string `json:"name"`
	Choice      string `json:"choice"`
	Recommended bool   `json:"recommended"`
}

// ChatCard 는 스냅숏의 물음 카드 하나다(notices asks 의 한 장). AskedTurn · AskedMark 는 물은 차례 값, OptsHash 는 보기 지문(OptsHash),
// Candidate 는 서버에 적힌 이 카드의 지금 후보 토큰이다(없으면 빈 글).
type ChatCard struct {
	Project   string       `json:"project"`
	Item      string       `json:"item"`
	AskedTurn int64        `json:"asked_turn"`
	AskedMark int64        `json:"asked_mark"`
	OptsHash  string       `json:"opts_hash"`
	Options   []ChatOption `json:"options"`
	Candidate string       `json:"candidate,omitempty"`
}

// ChatChosen 은 이 대화가 최근 고른 물음 카드다(정정 대상). Chosen 은 고른 선택 원문, Via · ViaCC 는 고른 출처와 그 대화다.
type ChatChosen struct {
	ChatCard
	Chosen string `json:"chosen"`
	Via    string `json:"via"`
	ViaCC  string `json:"via_cc,omitempty"`
}

// ChatAsks 는 이 대화 몫 물음 스냅숏이다. 목록마다 잘림 표지가 있고, Unknown 은 몫을 못 읽음, Cached 는 지금 원장이 아닌 응답(캐시 ·
// asks 칸이 없는 옛 서버)이다.
type ChatAsks struct {
	Open            []ChatCard   `json:"open"`
	Queue           []ChatCard   `json:"queue_takeable"`
	Recent          []ChatChosen `json:"recent_chosen"`
	OpenTruncated   bool         `json:"open_truncated"`
	QueueTruncated  bool         `json:"queue_takeable_truncated"`
	RecentTruncated bool         `json:"recent_chosen_truncated"`
	Unknown         bool         `json:"asks_unknown"`
	Cached          bool         `json:"asks_cached"`
}

// PresentedCard 는 직전 응답이 내놓은 카드 하나와 그때의 물은 차례 값 · 보기 지문이다.
type PresentedCard struct {
	Project   string `json:"project"`
	Item      string `json:"item"`
	AskedTurn int64  `json:"asked_turn"`
	AskedMark int64  `json:"asked_mark"`
	OptsHash  string `json:"opts_hash"`
}

// Presented 는 직전 응답의 제시 기록이다. Known 이 거짓이면 기록이 없다(직전 Stop 이 안 돎). Cards 는 그 Stop 이 연 카드와 응답 글에 글자
// 그대로 나온 카드, Tokens 는 응답 글에 보인 확인 줄의 토큰(ConfirmShown - 표지 · (카드, 보기) · 「적을까요?」까지의 핵심 부분), OtherAsk 는 결정 덩이 밖 응답의 묻기 꼴(AskShape)이다. OtherList 는
// 결정 덩이 밖 응답에 번호 머리 목록(보고 · 할 일 - board.ChatAsk.OtherList)이 있었다는 것이다 - 그러면 맨 번호 지시어(「1번」 · 「2」)는 어느
// 목록의 번호인지 몰라 후보까지만이다. 칸이 없는 옛 기록은 거짓(지금 판정 그대로)이다.
type Presented struct {
	Known     bool            `json:"known"`
	Cards     []PresentedCard `json:"cards"`
	Tokens    []string        `json:"tokens"`
	OtherAsk  AskShapeKind    `json:"other_ask"`
	OtherList bool            `json:"other_list,omitempty"`
}

// PendingCandidate 는 이 대화에 확인 줄로 내놓은 후보 하나다(로컬 기록).
type PendingCandidate struct {
	Token   string       `json:"token"`
	Targets []ChatTarget `json:"targets"`
}

// ChatPrompt 는 사람 프롬프트 하나다. Truncated 는 로컬 접수가 원문 앞부분만 남겼다, Origin · Human 은 출처와 세션 사람 손, CC · Seq 는
// 대화와 접수 번호(후보 토큰 재료), Pending 은 아직 확정 안 된 확인 줄 후보다.
type ChatPrompt struct {
	Text      string
	Truncated bool
	Origin    Origin
	Human     HumanVerdict
	CC, Seq   string
	Pending   []PendingCandidate
}

// MatchKind 는 채팅 답 판정의 갈래다.
type MatchKind string

const (
	MatchExact     MatchKind = "exact"     // 확정(/act choose)
	MatchCorrect   MatchKind = "correct"   // 이 대화가 고른 카드를 다른 보기로 바꿈
	MatchCandidate MatchKind = "candidate" // 후보 - 확인 줄 · 보드에서 사람이 확정
	MatchNone      MatchKind = "none"      // 이 글은 물음의 답이 아니다(쓰기 0)
	MatchDefer     MatchKind = "defer"     // 나중에 · 보류(쓰기 0)
)

// 확정의 해석(Interp)이다.
const (
	InterpExact     = "exact"
	InterpBatch     = "batch"
	InterpConfirmed = "confirmed"
	InterpTool      = "tool" // 질문 도구의 구조화된 답(보기 이름 - 제시 근거 불필요)
)

// 후보 · none 의 까닭(Reason)이다.
const (
	ReasonTruncated = "truncated" // 원문이 잘렸거나 온전한 글이 아니다
	ReasonCond      = "cond"      // 지시 꼴 뒤에 조건 · 덧붙임이 남는다
	ReasonNoPrez    = "noprez"    // 일반 지시어인데 제시 근거가 없다
	ReasonMulti     = "multi"     // 카드 · 보기가 하나로 안 정해진다(동률 포함)
	ReasonStale     = "stale"     // 사람이 본 물음(제시 기록)과 스냅숏의 차례 · 세대 · 보기가 다르다
	ReasonAsks      = "asks"      // 스냅숏이 잘렸거나 모르거나 캐시다
	ReasonHand      = "hand"      // 세션 사람 손이 「예」가 아니다
	ReasonBatch     = "batch"     // 묶음인데 수 · 추천이 안 맞는다
	ReasonYes       = "yes"       // 「응」 류 - 승격이 아니다
	ReasonDecline   = "decline"   // 버림(1차는 원장에 안 씀)
	ReasonEcho      = "echo"      // 모델 메아리 꼴
	ReasonOther     = "other"     // 응답에 다른 질문이 있었다 - 그 질문의 답이다
	ReasonOrigin    = "origin"    // 사람 출처가 아니다
	ReasonNoMatch   = "nomatch"   // 지시 꼴이 아니거나 가리킨 것이 없다
	ReasonAsk       = "ask"       // 프롬프트가 물음표로 끝난다 - 되물음이다
	ReasonBare      = "bare"      // 맨 한 글자 한글(「가」 · 「나」)이다 - 일상어와 겹쳐 확정하지 않는다
	ReasonList      = "list"      // 응답에 결정 밖 번호 목록이 있는데 맨 번호 지시어(「1번」)로 가리켰다 - 어느 목록의 번호인지 모른다
)

// ChatTarget 은 판정이 가리킨 카드 하나와 보기다. Choice 가 비면 보기가 안 정해졌다(동률 · 버림). Queue 는 대기열 인수 후보 카드(쓰기에
// take_queue), Prior 는 이 대화가 이미 고른 보기(정정 대상이면)다.
type ChatTarget struct {
	Project   string `json:"project"`
	Item      string `json:"item"`
	Choice    string `json:"choice"`
	AskedTurn int64  `json:"asked_turn"`
	AskedMark int64  `json:"asked_mark"`
	OptsHash  string `json:"opts_hash"`
	Queue     bool   `json:"queue,omitempty"`
	Prior     string `json:"prior,omitempty"`
}

// ChatMatch 는 채팅 답 판정 결과다. Token 은 후보이고 모든 대상의 보기가 정해졌을 때(확인 줄 · 서버 후보 표지의 열쇠), 또는 「예」 승격
// (InterpConfirmed)일 때 승격한 확인 줄의 토큰이다(쓰기가 카드의 지금 후보와 다시 대조한다). Span 은
// 판정에 쓴 원문 범위다(인용 자리).
type ChatMatch struct {
	Kind    MatchKind    `json:"kind"`
	Interp  string       `json:"interp,omitempty"`
	Reason  string       `json:"reason,omitempty"`
	Targets []ChatTarget `json:"targets,omitempty"`
	Token   string       `json:"token,omitempty"`
	Span    Span         `json:"span"`
}

// MatchChatAnswer 는 사람 프롬프트 p 를 스냅숏 s · 제시 기록 pr 에 맞대 판정한다. 순수 함수다.
func MatchChatAnswer(p ChatPrompt, s ChatAsks, pr Presented) ChatMatch {
	n, span := normalizeAnswer(p.Text)
	m := matcher{p: p, s: s, pr: pr, refs: s.refs()}
	var out ChatMatch
	switch {
	case p.Origin != OriginHuman: // 하네스 · 모르는 출처는 매칭하지 않는다(원문 접수만)
		out = ChatMatch{Kind: MatchNone, Reason: ReasonOrigin}
	case n == "":
		out = ChatMatch{Kind: MatchNone, Reason: ReasonNoMatch}
	default:
		out = m.match(n)
	}
	if out.Kind != MatchNone {
		out.Span = span
	}
	if out.Kind == MatchCandidate {
		out.Token = CandidateToken(p.CC, p.Seq, out.Targets)
	}
	return out
}

// CandidateToken 은 후보 토큰 `c<hex8>` 이다: hash(대화, 접수 번호, 대상 카드마다 (프로젝트, 카드, 물은 차례, 보기 지문)). 순수 · 결정적이다.
// 대상은 (프로젝트, 카드) 순으로 정렬해 넣는다. 보기가 안 정해진 대상이 하나라도 있거나 대상이 없으면 빈 글이다(확정할 보기가 없다).
func CandidateToken(cc, seq string, targets []ChatTarget) string {
	if len(targets) == 0 {
		return ""
	}
	ts := slices.Clone(targets)
	for _, t := range ts {
		if t.Choice == "" {
			return ""
		}
	}
	slices.SortFunc(ts, func(a, b ChatTarget) int {
		return strings.Compare(a.Project+"\x00"+a.Item, b.Project+"\x00"+b.Item)
	})
	h := sha256.New()
	field := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	field(cc)
	field(seq)
	for _, t := range ts {
		field(t.Project)
		field(t.Item)
		field(strconv.FormatInt(t.AskedTurn, 10))
		field(t.OptsHash)
	}
	return "c" + hex.EncodeToString(h.Sum(nil))[:8]
}

// ─── 판정 ─────────────────────────────────────────────────────────────────

// 스냅숏 목록 갈래다.
const (
	listOpen = iota
	listQueue
	listRecent
)

// cardRef 는 스냅숏 카드 하나와 그 목록 · 고른 기록이다.
type cardRef struct {
	c     ChatCard
	list  int
	prior ChatChosen
}

// refs 는 스냅숏의 카드를 open → queue → recent 순으로 낸다. open 에 있는 카드는 recent 에서 빼고(지금 차례가 이긴다) 같은 카드를
// 두 번 싣지 않는다.
func (s ChatAsks) refs() []cardRef {
	var out []cardRef
	seen := map[string]bool{}
	add := func(r cardRef) {
		k := r.c.Project + "\x00" + r.c.Item
		if !seen[k] {
			seen[k] = true
			out = append(out, r)
		}
	}
	for _, c := range s.Open {
		add(cardRef{c: c, list: listOpen})
	}
	for _, c := range s.Queue {
		add(cardRef{c: c, list: listQueue})
	}
	for _, c := range s.Recent {
		add(cardRef{c: c.ChatCard, list: listRecent, prior: c})
	}
	return out
}

// asksComplete 는 스냅숏이 「안 보인 것이 없다」를 말하나다: 목록마다 잘림 없음, 모름 아님, 캐시 아님.
func asksComplete(s ChatAsks) bool {
	return !s.Unknown && !s.Cached && !s.OpenTruncated && !s.QueueTruncated && !s.RecentTruncated
}

// hit 은 지시어가 가리킨 (카드, 보기) 하나다. self 는 자기 식별 지시어(카드 id · 하나뿐인 서술형 이름)로 가리켰다. wide 는 일반 지시어를
// 맞춘 카드가 둘 이상이었다 - 맞은 카드가 하나여도 사람이 어느 카드를 말했는지 모른다(multi). bare 는 맨 한 글자 한글 줄기로 가리켰다
// (koBareStem - 후보까지만). num 은 줄기 전체가 번호 지시어(numberStem - 「1번」 · 「2」 · 「첫째」)였다 - 카드 id 를 붙인 꼴(「q1 2번」)은
// 줄기가 번호가 아니라 들지 않는다(응답에 다른 번호 목록이 있으면 후보까지만 - otherList).
type hit struct {
	ref, opt              int
	self, wide, bare, num bool
}

// matcher 는 한 번의 판정 재료다.
type matcher struct {
	p    ChatPrompt
	s    ChatAsks
	pr   Presented
	refs []cardRef
}

// otherAsk 는 직전 응답에 결정 밖 다른 질문이 있었나다(제시 기록이 없으면 모른다 - 거짓).
func (m matcher) otherAsk() bool { return m.pr.Known && m.pr.OtherAsk != ShapeNone }

// otherList 는 직전 응답에 결정 밖 번호 목록이 있었나다(제시 기록이 없으면 모른다 - 거짓).
func (m matcher) otherList() bool { return m.pr.Known && m.pr.OtherList }

// presentedCard 는 제시 기록에서 카드 r 의 줄이다.
func (m matcher) presentedCard(r cardRef) (PresentedCard, bool) {
	for _, pc := range m.pr.Cards {
		if pc.Project == r.c.Project && pc.Item == r.c.Item {
			return pc, true
		}
	}
	return PresentedCard{}, false
}

// presentedAll 은 「제시」 근거다: 제시 기록이 있고 카드가 하나 이상이며, 가리킨 카드가 모두 그 기록에 있다. 근거의 다른 반쪽(응답에 다른
// 질문이 없음)은 일반 지시어 판정 머리(single · batch 의 otherAsk)가 먼저 none 으로 거른다 - 그 답은 다른 질문의 몫이다.
func (m matcher) presentedAll(refs []int) bool {
	if !m.pr.Known || len(m.pr.Cards) == 0 || len(refs) == 0 {
		return false
	}
	for _, i := range refs {
		if _, ok := m.presentedCard(m.refs[i]); !ok {
			return false
		}
	}
	return true
}

// generalRefs 는 일반 지시어가 맞출 카드다: 제시 기록에 카드가 있으면 그 카드들(스냅숏에 있는 것), 없으면 열린 · 대기열 카드(정정 꼴이면
// 최근 고름도). 후자로 맞춘 것은 제시 근거가 없어 exact 가 될 수 없다.
func (m matcher) generalRefs(withRecent bool) []int {
	var out []int
	if m.pr.Known && len(m.pr.Cards) > 0 {
		for i, r := range m.refs {
			if _, ok := m.presentedCard(r); ok {
				out = append(out, i)
			}
		}
		return out
	}
	for i, r := range m.refs {
		if r.list != listRecent || withRecent {
			out = append(out, i)
		}
	}
	return out
}

// generalWide 는 일반 지시어가 어느 카드를 말했는지 하나로 안 정해지나다: 맞출 카드(general)가 둘 이상이거나, 사람이 본 제시 기록의 카드가
// 둘 이상이었다. 단일성은 사람이 답을 칠 때 본 카드 수로 잰다 - X · Y 를 함께 제시한 뒤 Y 가 스냅숏에서 빠져(다른 대화로 넘어감 · 닫힘)
// 지금 목록에 X 만 남아도 「A로 해」는 어느 카드의 답인지 모른다.
func (m matcher) generalWide(general []int) bool {
	return len(general) > 1 || m.pr.Known && len(m.pr.Cards) > 1
}

// presentedGone 은 사람이 본 제시 기록의 카드 가운데 지금 스냅숏에 없는 것이 있나다 - 그 카드의 보기 이름은 맞댈 수 없다.
func (m matcher) presentedGone() bool {
	if !m.pr.Known {
		return false
	}
	for _, pc := range m.pr.Cards {
		if !slices.ContainsFunc(m.refs, func(r cardRef) bool { return r.c.Project == pc.Project && r.c.Item == pc.Item }) {
			return true
		}
	}
	return false
}

// resolve 는 지시 꼴 글 s 의 줄기마다 가리킨 것을 모은다. 카드마다 보기가 둘 이상으로 갈리면 그 카드는 동률이다.
func (m matcher) resolve(s string, withRecent bool) []hit {
	general := m.generalRefs(withRecent)
	var hits []hit
	for _, st := range answerStems(s) {
		if !koOrdinalStem(st) {
			continue
		}
		for _, h := range m.resolveStem(st.text, general) {
			h.bare, h.num = koBareStem(st), numberStem(st.text)
			hits = append(hits, h)
		}
	}
	return mergeHits(hits)
}

// idSeps 는 카드 id 와 그 뒤 지시어 사이에 오는 구분이다.
var idSeps = []string{" ", ":", "=", ",", "은 ", "는 ", "의 "}

// resolveStem 은 줄기 하나가 가리킨 것이다: 카드 id + 보기(그 id 의 카드가 프로젝트까지 하나뿐이면 자기 식별), 서술형 보기 이름(이 대화
// 물음 안에서 하나뿐이고 selfName 이면 자기 식별), 일반 지시어(general 카드에서). 이름의 단일성도 generalWide 처럼 사람이 본 카드로 잰다 -
// 제시 기록의 카드가 스냅숏에서 빠졌으면(presentedGone) 그 카드에도 같은 이름이 있었을 수 있어 자기 식별이 아니다.
func (m matcher) resolveStem(stem string, general []int) []hit {
	if ids := m.idHits(stem); len(ids) > 0 {
		return ids
	}
	var named []hit
	for i, r := range m.refs {
		opt := optNone
		if generalToken(stem) {
			opt = pickGeneral(r.c, stem)
		} else {
			opt = pickName(r.c, stem)
		}
		if opt != optNone {
			named = append(named, hit{ref: i, opt: opt})
		}
	}
	if len(named) == 1 && named[0].opt >= 0 && !generalToken(stem) && selfName(m.refs[named[0].ref].c.Options[named[0].opt].Name) &&
		!m.presentedGone() {
		named[0].self = true
		return named
	}
	var out []hit // 일반 지시어 · 짧은 이름 · 여러 카드에 있는 이름은 general 카드에서만
	for _, h := range named {
		if slices.Contains(general, h.ref) {
			h.wide = m.generalWide(general)
			out = append(out, h)
		}
	}
	return out
}

// idHits 는 「<카드 id><구분><보기>」 꼴 줄기 stem 이 가리킨 것이다. 같은 id 의 카드가 여러 프로젝트에 있으면 모두 내고 자기 식별로 보지
// 않는다 - id 만으로는 어느 프로젝트 카드인지 모른다(맞은 카드가 둘이라 exact 조건 3 에서도 막힌다).
func (m matcher) idHits(stem string) []hit {
	var out []hit
	for i, r := range m.refs {
		rest, ok := strings.CutPrefix(stem, r.c.Item)
		if !ok || rest == "" {
			continue
		}
		for _, sep := range idSeps {
			if sub, ok := strings.CutPrefix(rest, sep); ok {
				sub = strings.TrimSpace(sub)
				opt := pickName(r.c, sub)
				if opt == optNone {
					opt = pickGeneral(r.c, sub)
				}
				if opt != optNone {
					out = append(out, hit{ref: i, opt: opt})
					break
				}
			}
		}
	}
	if len(out) == 1 {
		out[0].self = true
	}
	return out
}

// mergeHits 는 카드마다 하나로 접는다: 보기가 갈리면 동률, 자기 식별은 모든 줄기가 자기 식별일 때만. 순서는 스냅숏 순서다.
func mergeHits(hits []hit) []hit {
	var out []hit
	for _, h := range hits {
		j := slices.IndexFunc(out, func(o hit) bool { return o.ref == h.ref })
		if j < 0 {
			out = append(out, h)
			continue
		}
		if out[j].opt != h.opt {
			out[j].opt = optTie
		}
		out[j].self = out[j].self && h.self
		out[j].wide = out[j].wide || h.wide
		out[j].bare = out[j].bare || h.bare
		out[j].num = out[j].num || h.num
	}
	slices.SortFunc(out, func(a, b hit) int { return a.ref - b.ref })
	return out
}

// target 은 hit 의 대상이다.
func (m matcher) target(h hit) ChatTarget {
	r := m.refs[h.ref]
	t := ChatTarget{Project: r.c.Project, Item: r.c.Item, AskedTurn: r.c.AskedTurn, AskedMark: r.c.AskedMark, OptsHash: r.c.OptsHash,
		Queue: r.list == listQueue}
	if h.opt >= 0 {
		t.Choice = r.c.Options[h.opt].Choice
	}
	if r.list == listRecent {
		t.Prior = r.prior.Chosen
	}
	return t
}

// sameQuestion 은 사람이 본 물음(제시 기록의 차례 · 세대 · 보기 지문)이 스냅숏 카드와 같은가다. 제시 기록에 없는 카드(자기 식별로 가리킴)는
// 맞댈 것이 없어 서버 대조에 맡긴다.
func (m matcher) sameQuestion(refs []int) bool {
	for _, i := range refs {
		r := m.refs[i]
		if pc, ok := m.presentedCard(r); ok &&
			(pc.AskedTurn != r.c.AskedTurn || pc.AskedMark != r.c.AskedMark || pc.OptsHash != r.c.OptsHash) {
			return false
		}
	}
	return true
}

// exactBlock 은 exact 조건 여섯 가운데 처음 어긋난 것의 까닭이다(다 맞으면 빈 글). 조건 3(개수)은 꼴마다 달라 부른 쪽이 잰 까닭
// count 로 받는다(한 카드 꼴은 singleCount, 묶음은 batch 가 잰 것).
//  1. 프롬프트 전체가 한 지시 꼴(leftover 없음)이고 맨 한 글자 한글이 아니며, 응답에 결정 밖 번호 목록이 있으면 번호 지시어가 아니고,
//     원문이 잘리지 않고 온전하다
//  2. 자기 식별 지시어이거나, 일반 지시어이고 「제시」 근거가 선다(응답에 다른 질문이 있으면 자기 식별도 제시 근거가 있어야 한다)
//  3. 가리킨 카드 하나 · 보기 하나(동률 없음) - 묶음이면 말한 수 = 제시 카드 수 = 대상 수, 카드마다 보기 하나
//  4. 사람이 본 물음과 스냅숏의 차례 · 세대 · 보기 지문이 같다
//  5. 스냅숏이 잘리지 · 모르지 · 캐시이지 않다
//  6. 출처가 사람이고(앞에서 거름) 세션 사람 손이 「예」다
func (m matcher) exactBlock(hits []hit, leftover bool, count string) string {
	refs := make([]int, len(hits))
	self, bare, num := len(hits) > 0, false, false
	for i, h := range hits {
		refs[i] = h.ref
		self, bare, num = self && h.self, bare || h.bare, num || h.num
	}
	presented := m.presentedAll(refs)
	switch {
	case leftover:
		return ReasonCond
	case bare:
		return ReasonBare
	case num && m.otherList():
		return ReasonList
	case m.promptBlock() != "":
		return m.promptBlock()
	case !presented && !self:
		return ReasonNoPrez
	case !presented && m.otherAsk():
		return ReasonOther
	case count != "":
		return count
	case !m.sameQuestion(refs):
		return ReasonStale
	}
	return m.stateBlock()
}

// promptBlock 은 exact 조건 1 의 원문 반쪽이다: 원문이 잘리지 않고 온전하다.
func (m matcher) promptBlock() string {
	if m.p.Truncated || !intactText(m.p.Text) {
		return ReasonTruncated
	}
	return ""
}

// stateBlock 은 exact 조건 5 · 6 이다: 스냅숏이 잘리지 · 모르지 · 캐시이지 않고, 세션 사람 손이 「예」다(출처는 MatchChatAnswer 머리가 거름).
func (m matcher) stateBlock() string {
	switch {
	case !asksComplete(m.s):
		return ReasonAsks
	case m.p.Human != HumanYes:
		return ReasonHand
	}
	return ""
}

// match 는 정규화한 글 n 의 판정이다(사람 출처).
func (m matcher) match(n string) ChatMatch {
	switch {
	case asksBack(n):
		return ChatMatch{Kind: MatchNone, Reason: ReasonAsk}
	case numListRE.MatchString(n): // 여러 질문에 한꺼번에 한 답
		return ChatMatch{Kind: MatchNone, Reason: ReasonMulti}
	case oneOf(n, yesWords):
		if out, ok := m.promote(); ok {
			return out
		}
		return m.yes()
	case oneOf(n, deferWords):
		return ChatMatch{Kind: MatchDefer}
	}
	if e := echoRE.FindStringSubmatch(n); e != nil {
		return m.echo(e[1], e[2])
	}
	if sub, ok := correctionOf(n); ok {
		return m.single(m.resolve(sub, true), false, true)
	}
	if declineOf(n) {
		return m.decline()
	}
	if q := quantityRE.FindStringSubmatch(n); q != nil {
		return m.batch(quantityOf(q), q[3])
	}
	if hits := m.resolve(n, false); len(hits) > 0 {
		return m.single(hits, false, false)
	}
	if head, ok := condHead(n); ok {
		return m.single(m.resolve(head, false), true, false)
	}
	return ChatMatch{Kind: MatchNone, Reason: ReasonNoMatch}
}

// singleCount 는 한 카드 꼴의 조건 3 이다: 가리킨 카드가 하나이고 보기가 정해졌고(동률 아님), 맞춘 카드 후보가 하나뿐이었다(wide 아님).
func singleCount(hits []hit) string {
	if len(hits) != 1 || hits[0].opt < 0 || hits[0].wide {
		return ReasonMulti
	}
	return ""
}

// single 은 한 카드 판정이다. leftover 는 조건 · 덧붙임이 남았다, correct 는 정정 꼴이다.
func (m matcher) single(hits []hit, leftover, correct bool) ChatMatch {
	if len(hits) == 0 {
		return ChatMatch{Kind: MatchNone, Reason: ReasonNoMatch}
	}
	self := true
	for _, h := range hits {
		self = self && h.self
	}
	if !self && m.otherAsk() { // 일반 지시어는 응답의 다른 질문 몫이다
		return ChatMatch{Kind: MatchNone, Reason: ReasonOther}
	}
	targets := make([]ChatTarget, len(hits))
	for i, h := range hits {
		targets[i] = m.target(h)
	}
	if reason := m.exactBlock(hits, leftover, singleCount(hits)); reason != "" {
		return ChatMatch{Kind: MatchCandidate, Reason: reason, Targets: targets}
	}
	t, r := targets[0], m.refs[hits[0].ref]
	if r.list != listRecent {
		return ChatMatch{Kind: MatchExact, Interp: InterpExact, Targets: targets}
	}
	if correct || r.prior.Chosen == t.Choice || r.prior.Via == "chat" && r.prior.ViaCC == m.p.CC {
		// 명시 정정 · 이미 고른 그 보기(재확인 - 고른 출처 무관) · 같은 대화 채팅의 나중 말. 같은 값이면 서버가 same 으로 받고 이 말의 순번만
		// 적어, 늦게 닿은 앞선 말(「B로 바꿔」)이 나중 말(「A안」 · 「아니 A로 바꿔」)을 뒤집지 않는다(나중 말이 이긴다).
		return ChatMatch{Kind: MatchCorrect, Interp: InterpExact, Targets: targets}
	}
	return ChatMatch{Kind: MatchExact, Interp: InterpExact, Targets: targets} // 보드 · 다른 대화가 다른 보기로 고른 카드 - 서버가 엇갈림을 적는다
}

// batch 는 묶음 꼴(「넷 다 추천대로」)이다. count 0 은 「전부 · 다」(제시 카드 전부). 대상에 최근 고른 카드가 끼면 묶음 exact 가 아니다
// (같은 보기 다시 · 정정은 한 카드 꼴이 가른다).
func (m matcher) batch(count int, sub string) ChatMatch {
	if m.otherAsk() {
		return ChatMatch{Kind: MatchNone, Reason: ReasonOther}
	}
	var hits []hit
	for _, st := range answerStems(sub) {
		if !generalToken(st.text) || !koOrdinalStem(st) {
			continue
		}
		for _, i := range m.generalRefs(false) {
			hits = append(hits, hit{ref: i, opt: pickGeneral(m.refs[i].c, st.text), bare: koBareStem(st), num: numberStem(st.text)})
		}
	}
	hits = mergeHits(hits)
	if len(hits) == 0 {
		return ChatMatch{Kind: MatchNone, Reason: ReasonNoMatch}
	}
	if count == 0 {
		count = len(m.pr.Cards)
	}
	ok := count == len(m.pr.Cards) && count == len(hits)
	targets := make([]ChatTarget, 0, len(hits))
	for _, h := range hits {
		ok = ok && h.opt >= 0 && m.refs[h.ref].list != listRecent // 이미 고른 카드는 정정 · 같음 판정이 한 카드 꼴의 몫이다
		if h.opt == optNone {
			continue // 추천 없는 카드 - 후보에도 안 싣는다
		}
		targets = append(targets, m.target(h))
	}
	size := ""
	if !ok {
		size = ReasonBatch
	}
	if reason := m.exactBlock(hits, false, size); reason != "" {
		return ChatMatch{Kind: MatchCandidate, Reason: reason, Targets: targets}
	}
	return ChatMatch{Kind: MatchExact, Interp: InterpBatch, Targets: targets}
}

// promote 는 「예」 승격이다 - 전부 맞아야: (1) 직전 응답에 그 확인 줄이 보였다(Tokens - ConfirmShown) (2) 그 응답에 다른 질문이 없다 (3) 프롬프트
// 전체가 「예」 류(부른 쪽이 잼) (4) 서버의 지금 후보 토큰 · 물은 차례 · 세대 · 보기 지문이 같다. 그리고 exact 조건 1 · 5 · 6(exactBlock 과
// 같은 promptBlock · stateBlock).
func (m matcher) promote() (ChatMatch, bool) {
	if !m.pr.Known || m.pr.OtherAsk != ShapeNone {
		return ChatMatch{}, false
	}
	var hit *PendingCandidate
	for i, pc := range m.p.Pending {
		if pc.Token != "" && slices.Contains(m.pr.Tokens, pc.Token) {
			if hit != nil {
				return ChatMatch{}, false // 둘 이상이 보였다 - 어느 것인지 모른다
			}
			hit = &m.p.Pending[i]
		}
	}
	if hit == nil || len(hit.Targets) == 0 || m.promptBlock() != "" || m.stateBlock() != "" {
		return ChatMatch{}, false
	}
	for _, t := range hit.Targets {
		j := slices.IndexFunc(m.refs, func(r cardRef) bool { return r.c.Project == t.Project && r.c.Item == t.Item })
		if j < 0 || t.Choice == "" {
			return ChatMatch{}, false
		}
		c := m.refs[j].c
		if c.Candidate != hit.Token || c.AskedTurn != t.AskedTurn || c.AskedMark != t.AskedMark || c.OptsHash != t.OptsHash {
			return ChatMatch{}, false
		}
	}
	return ChatMatch{Kind: MatchExact, Interp: InterpConfirmed, Targets: slices.Clone(hit.Targets), Token: hit.Token}, true
}

// yes 는 승격이 아닌 「응」 류다: 응답에 다른 질문이 있었으면 none, 제시 카드가 하나이고 추천이 하나면 그 추천의 후보, 아니면 none.
func (m matcher) yes() ChatMatch {
	if m.otherAsk() {
		return ChatMatch{Kind: MatchNone, Reason: ReasonOther}
	}
	if refs := m.generalRefs(false); m.pr.Known && len(m.pr.Cards) == 1 && len(refs) == 1 {
		if opt := pickRecommend(m.refs[refs[0]].c); opt >= 0 {
			return ChatMatch{Kind: MatchCandidate, Reason: ReasonYes, Targets: []ChatTarget{m.target(hit{ref: refs[0], opt: opt})}}
		}
	}
	return ChatMatch{Kind: MatchNone, Reason: ReasonYes}
}

// echo 는 모델 메아리 꼴(「결정 기록: <id> = <보기>」)이다 - 메아리만으로 확정하지 않는다.
func (m matcher) echo(id, name string) ChatMatch {
	for i, r := range m.refs {
		if r.c.Item != id {
			continue
		}
		if opt := pickName(r.c, nameKey(name)); opt >= 0 {
			return ChatMatch{Kind: MatchCandidate, Reason: ReasonEcho, Targets: []ChatTarget{m.target(hit{ref: i, opt: opt})}}
		}
	}
	return ChatMatch{Kind: MatchNone, Reason: ReasonEcho}
}

// decline 은 버림 꼴이다 - 1차는 원장에 버림을 쓰지 않고, 제시 카드에 보기 없는 후보로 보드의 사람 동작을 부른다.
func (m matcher) decline() ChatMatch {
	if m.otherAsk() || !m.pr.Known {
		return ChatMatch{Kind: MatchNone, Reason: ReasonDecline}
	}
	var targets []ChatTarget
	for _, i := range m.generalRefs(false) {
		targets = append(targets, m.target(hit{ref: i, opt: optNone}))
	}
	if len(targets) == 0 {
		return ChatMatch{Kind: MatchNone, Reason: ReasonDecline}
	}
	return ChatMatch{Kind: MatchCandidate, Reason: ReasonDecline, Targets: targets}
}
