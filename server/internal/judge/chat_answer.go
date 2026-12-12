package judge

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// 채팅 답 - 사람이 대화에 친 글 한 줄이 그 대화가 물은 결정 카드의 어느 보기를 고른 것인가를 가르는 순수 규칙이다. 네트워크 · 파일 0:
// 재료는 notices 의 이 대화 몫 물음 스냅숏(ChatAsks)과 직전 응답이 사람에게 내놓은 것(Presented, 로컬 제시 기록)뿐이다.
//
// ★ 「사람이 본 물음」에만 자동 확정한다. 번호 · 글자 · 「추천」 · 「응」 같은 일반 지시어는 제시 기록이 그 물음을 내놓았을 때만 exact 이고,
//   카드 id · 이 대화 물음 안에서 하나뿐인 서술형 보기 이름(자기 식별 지시어)만 제시 기록 없이 exact 가 될 수 있다.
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
// 그대로 나온 카드, Tokens 는 응답 글에 글자 그대로 나온 확인 줄 토큰, OtherAsk 는 결정 덩이 밖 응답의 묻기 꼴(AskShape)이다.
type Presented struct {
	Known    bool            `json:"known"`
	Cards    []PresentedCard `json:"cards"`
	Tokens   []string        `json:"tokens"`
	OtherAsk AskShapeKind    `json:"other_ask"`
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
	ReasonSame      = "same"      // 이미 같은 보기로 고른 카드다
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

// ChatMatch 는 채팅 답 판정 결과다. Token 은 후보이고 모든 대상의 보기가 정해졌을 때만 있다(확인 줄 · 서버 후보 표지의 열쇠). Span 은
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

// ─── 정규화 ───────────────────────────────────────────────────────────────

// answerTailPunct 는 정규화가 끝에서 걷는 문장부호다.
const answerTailPunct = ".!?~。！？…,·"

// normalizeAnswer 는 NFC → 공백 접기 → 끝 문장부호 걷기다. 둘째 값은 원문에서 앞뒤 공백을 뺀 범위다.
func normalizeAnswer(text string) (string, Span) {
	start := len(text) - len(strings.TrimLeftFunc(text, unicode.IsSpace))
	end := len(strings.TrimRightFunc(text, unicode.IsSpace))
	if end < start {
		end = start
	}
	s := foldSpaces(norm.NFC.String(text))
	for {
		t := strings.TrimRightFunc(strings.TrimRight(s, answerTailPunct), unicode.IsSpace)
		if t == s {
			break
		}
		s = t
	}
	return s, Span{Start: start, End: end}
}

// foldSpaces 는 공백 덩이를 공백 하나로 접고 앞뒤를 걷는다.
func foldSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

// nameKey 는 보기 이름을 프롬프트와 같은 꼴(NFC · 공백 접기)로 만든다.
func nameKey(s string) string { return foldSpaces(norm.NFC.String(s)) }

// intactText 는 원문이 온전한 UTF-8 이고 치환 문자를 품지 않았나다 - 치환 문자는 정체성 증거가 아니다.
func intactText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, utf8.RuneError)
}

// ─── 지시 꼴 ───────────────────────────────────────────────────────────────

// answerEndings 는 지시어 뒤 어미다(긴 것 먼저). answerParticles 는 지시어 뒤 조사다. 어미를 먼저 걷고 조사를 걷는다 - 「A로 해」에서
// 「해」를 떼야 「A로」의 「로」가 조사로 남는다.
var (
	answerEndings = []string{"대로 해", "해 주세요", "해주세요", "해 줘", "해줘", "해요", "하자", "할게", "할래", "합시다", "하죠",
		"진행해", "진행", "갑시다", "가자", "해", "가", "요"}
	answerParticles = []string{"으로", "대로", "로", "가", "이", "를", "을"}
)

// answerStems 는 지시 꼴 글 s 에서 어미 · 조사를 뗀 줄기 후보다(안 뗀 것 포함, 빈 줄기 뺌). 어미 → 조사 순서다.
func answerStems(s string) []string {
	var out []string
	add := func(v string) {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	for _, e := range append([]string{""}, answerEndings...) {
		s1, ok := strings.CutSuffix(s, e)
		if !ok {
			continue
		}
		s1 = strings.TrimSpace(s1)
		for _, p := range append([]string{""}, answerParticles...) {
			if s2, ok := strings.CutSuffix(s1, p); ok {
				add(s2)
			}
		}
	}
	return out
}

var (
	yesWords     = []string{"예", "응", "ㅇㅇ", "그래", "네", "넵", "좋아", "ㅇㅋ", "오케이", "ok", "okay", "yes", "응응", "그래요", "좋아요", "네네"}
	deferWords   = []string{"나중에", "보류", "이따가", "다음에", "나중에 하자", "보류해", "보류하자", "나중에 봐", "일단 보류"}
	declineWords = []string{"버려", "버려줘", "버려 줘", "버리자", "버려요"}
	// correctPrefixes · correctSuffixes 는 정정 꼴이다(「아니 B」 · 「B로 바꿔」).
	correctPrefixes = []string{"아니 ", "아니야 ", "아니다 ", "아냐 ", "아니요 "}
	correctSuffixes = []string{"바꿔 주세요", "바꿔주세요", "바꿔 줘", "바꿔줘", "바꿔", "바꾸자", "정정해", "정정", "변경해", "변경", "고쳐 줘", "고쳐줘", "고쳐"}
	// condMarkers 는 지시 꼴 뒤에 조건 · 덧붙임을 잇는 말이다.
	condMarkers = []string{" 하되 ", "하되 ", " 하고 ", "하고 ", ",", " 그리고 ", " 근데 ", " 다만 ", " 단 ", " but ", " and ", "인데 ", "는데 ", "지만 "}
	echoRE      = regexp.MustCompile(`^결정 기록 ?[:：] ?(\S+) ?= ?(.+)$`)
	// quantityRE 는 묶음 꼴의 수량 머리다: 「넷 다」 · 「4장 다」 · 「전부」 · 「다」.
	quantityRE = regexp.MustCompile(`^(?:(둘|셋|넷|다섯|여섯|일곱|여덟|[2-8] ?(?:장|개)) ?(?:다|모두)|(전부 다|모두 다|전부|모두|다)) (.+)$`)
	quantityKo = map[string]int{"둘": 2, "셋": 3, "넷": 4, "다섯": 5, "여섯": 6, "일곱": 7, "여덟": 8}
)

func oneOf(s string, words []string) bool {
	for _, w := range words {
		if strings.EqualFold(s, w) {
			return true
		}
	}
	return false
}

// ordinal 은 일반 지시어 번호 · 글자 순번이다. idx 는 순서(0부터), head 는 보기 이름 머리로 맞출 글자(없으면 빈 글).
type ordinal struct {
	idx  int
	head string
}

var (
	numOrdRE   = regexp.MustCompile(`^(\d{1,2}) ?(?:번째|번|안)?$`)
	latinOrdRE = regexp.MustCompile(`^([A-Za-z])안?$`)
	koLetters  = []rune("가나다라마바사아자차카타파하")
	koOrdinals = map[string]int{"첫째": 0, "첫번째": 0, "첫 번째": 0, "하나": 0, "둘째": 1, "두번째": 1, "두 번째": 1, "셋째": 2, "세번째": 2,
		"세 번째": 2, "넷째": 3, "네번째": 3, "네 번째": 3, "다섯째": 4, "다섯번째": 4, "다섯 번째": 4}
)

// ordinalOf 는 s 가 번호 · 글자 순번이면 그 값이다.
func ordinalOf(s string) (ordinal, bool) {
	if m := numOrdRE.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n >= 1 {
			return ordinal{idx: n - 1, head: m[1]}, true
		}
		return ordinal{}, false
	}
	if m := latinOrdRE.FindStringSubmatch(s); m != nil {
		u := strings.ToUpper(m[1])
		return ordinal{idx: int(u[0] - 'A'), head: u}, true
	}
	if i, ok := koOrdinals[s]; ok {
		return ordinal{idx: i}, true
	}
	rs := []rune(s)
	if len(rs) == 1 && rs[0] >= '①' && rs[0] <= '⑳' {
		return ordinal{idx: int(rs[0] - '①'), head: s}, true
	}
	if len(rs) == 1 || len(rs) == 2 && rs[1] == '안' {
		if i := slices.Index(koLetters, rs[0]); i >= 0 {
			return ordinal{idx: i, head: string(rs[0])}, true
		}
	}
	return ordinal{}, false
}

// recommendWord 는 「추천」 지시어다.
const recommendWord = "추천"

// generalToken 은 s 가 일반 지시어 꼴인가다(번호 · 글자 · 추천 · 응 류). 서술형 보기 이름은 이 꼴이 아닌 이름이다.
func generalToken(s string) bool {
	_, ord := ordinalOf(s)
	return ord || s == recommendWord || oneOf(s, yesWords)
}

// headMatch 는 보기 이름 name 이 글자 head 로 시작하고 그 뒤가 끝 · 공백 · 문장부호 · 「안」 · 「번」인가다(「A안: …」 · 「가. …」).
func headMatch(name, head string) bool {
	if head == "" || len(name) < len(head) || !strings.EqualFold(name[:len(head)], head) {
		return false
	}
	rest := name[len(head):]
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return r == '안' || r == '번' || unicode.IsSpace(r) || unicode.IsPunct(r)
}

// 보기 고르기 결과의 특수 값이다.
const (
	optTie  = -1 // 두 해석 이상이 다른 보기를 가리킨다
	optNone = -2 // 가리킨 보기가 없다
)

// pickOrdinal 은 카드 c 에서 순번 o 의 보기다. 보기 이름이 그 글자로 시작하면 이름 머리로, 아니면 적힌 순서로 맞춘다. 두 해석이 다른
// 보기를 가리키면 동률이다.
func pickOrdinal(c ChatCard, o ordinal) int {
	order := optNone
	if o.idx >= 0 && o.idx < len(c.Options) {
		order = o.idx
	}
	heads := []int{}
	for i, op := range c.Options {
		if headMatch(op.Name, o.head) {
			heads = append(heads, i)
		}
	}
	switch {
	case len(heads) > 1:
		return optTie
	case len(heads) == 1 && order >= 0 && order != heads[0]:
		return optTie
	case len(heads) == 1:
		return heads[0]
	}
	return order
}

// pickRecommend 는 카드 c 의 추천 보기다(둘 이상이면 동률, 없으면 없음).
func pickRecommend(c ChatCard) int {
	at := optNone
	for i, op := range c.Options {
		if op.Recommended {
			if at != optNone {
				return optTie
			}
			at = i
		}
	}
	return at
}

// pickGeneral 은 카드 c 에서 일반 지시어 sub(추천 · 순번)의 보기다.
func pickGeneral(c ChatCard, sub string) int {
	if sub == recommendWord {
		return pickRecommend(c)
	}
	if o, ok := ordinalOf(sub); ok {
		return pickOrdinal(c, o)
	}
	return optNone
}

// pickName 은 카드 c 에서 이름이 sub 인 보기다.
func pickName(c ChatCard, sub string) int {
	at := optNone
	for i, op := range c.Options {
		if strings.EqualFold(nameKey(op.Name), sub) {
			if at != optNone {
				return optTie
			}
			at = i
		}
	}
	return at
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

// hit 은 지시어가 가리킨 (카드, 보기) 하나다. self 는 자기 식별 지시어(카드 id · 하나뿐인 서술형 이름)로 가리켰다.
type hit struct {
	ref, opt int
	self     bool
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

// resolve 는 지시 꼴 글 s 의 줄기마다 가리킨 것을 모은다. 카드마다 보기가 둘 이상으로 갈리면 그 카드는 동률이다.
func (m matcher) resolve(s string, withRecent bool) []hit {
	general := m.generalRefs(withRecent)
	var hits []hit
	for _, stem := range answerStems(s) {
		hits = append(hits, m.resolveStem(stem, general)...)
	}
	return mergeHits(hits)
}

// idSeps 는 카드 id 와 그 뒤 지시어 사이에 오는 구분이다.
var idSeps = []string{" ", ":", "=", ",", "은 ", "는 ", "의 "}

// resolveStem 은 줄기 하나가 가리킨 것이다: 카드 id + 보기(자기 식별), 서술형 보기 이름(이 대화 물음 안에서 하나뿐이면 자기 식별), 일반
// 지시어(general 카드에서).
func (m matcher) resolveStem(stem string, general []int) []hit {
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
					return []hit{{ref: i, opt: opt, self: true}}
				}
			}
		}
	}
	if generalToken(stem) {
		var hits []hit
		for _, i := range general {
			if opt := pickGeneral(m.refs[i].c, stem); opt != optNone {
				hits = append(hits, hit{ref: i, opt: opt})
			}
		}
		return hits
	}
	var named []hit
	for i, r := range m.refs {
		if opt := pickName(r.c, stem); opt != optNone {
			named = append(named, hit{ref: i, opt: opt})
		}
	}
	if len(named) == 1 && named[0].opt != optTie {
		named[0].self = true
		return named
	}
	var out []hit // 이름이 여러 카드에 있으면 일반 지시어처럼 general 카드에서만
	for _, h := range named {
		if slices.Contains(general, h.ref) {
			out = append(out, h)
		}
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
//  1. 프롬프트 전체가 한 지시 꼴(leftover 없음)이고 원문이 잘리지 않고 온전하다
//  2. 자기 식별 지시어이거나, 일반 지시어이고 「제시」 근거가 선다
//  3. 가리킨 카드 하나 · 보기 하나(동률 없음) - 묶음이면 말한 수 = 제시 카드 수 = 대상 수, 카드마다 보기 하나
//  4. 사람이 본 물음과 스냅숏의 차례 · 세대 · 보기 지문이 같다
//  5. 스냅숏이 잘리지 · 모르지 · 캐시이지 않다
//  6. 출처가 사람이고(앞에서 거름) 세션 사람 손이 「예」다
func (m matcher) exactBlock(hits []hit, leftover bool, count string) string {
	refs := make([]int, len(hits))
	self := len(hits) > 0
	for i, h := range hits {
		refs[i] = h.ref
		self = self && h.self
	}
	switch {
	case leftover:
		return ReasonCond
	case m.p.Truncated || !intactText(m.p.Text):
		return ReasonTruncated
	case !self && !m.presentedAll(refs):
		return ReasonNoPrez
	case count != "":
		return count
	case !m.sameQuestion(refs):
		return ReasonStale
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

// singleCount 는 한 카드 꼴의 조건 3 이다: 가리킨 카드가 하나이고 보기가 정해졌다(동률 아님).
func singleCount(hits []hit) string {
	if len(hits) != 1 || hits[0].opt < 0 {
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
	switch {
	case r.prior.Chosen == t.Choice:
		return ChatMatch{Kind: MatchNone, Reason: ReasonSame}
	case correct || r.prior.Via == "chat" && r.prior.ViaCC == m.p.CC: // 명시 정정 · 같은 대화 채팅의 나중 말
		return ChatMatch{Kind: MatchCorrect, Interp: InterpExact, Targets: targets}
	}
	return ChatMatch{Kind: MatchExact, Interp: InterpExact, Targets: targets} // 보드 · 다른 대화가 고른 카드 - 서버가 엇갈림을 적는다
}

// batch 는 묶음 꼴(「넷 다 추천대로」)이다. count 0 은 「전부 · 다」(제시 카드 전부).
func (m matcher) batch(count int, sub string) ChatMatch {
	if m.otherAsk() {
		return ChatMatch{Kind: MatchNone, Reason: ReasonOther}
	}
	var hits []hit
	for _, stem := range answerStems(sub) {
		if !generalToken(stem) {
			continue
		}
		for _, i := range m.generalRefs(false) {
			hits = append(hits, hit{ref: i, opt: pickGeneral(m.refs[i].c, stem)})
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
		ok = ok && h.opt >= 0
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

// promote 는 「예」 승격이다 - 전부 맞아야: (1) 직전 응답에 그 확인 줄 토큰이 글자 그대로 있다 (2) 그 응답에 다른 질문이 없다 (3) 프롬프트
// 전체가 「예」 류(부른 쪽이 잼) (4) 서버의 지금 후보 토큰 · 물은 차례 · 보기 지문이 같다. 그리고 exact 조건 1 · 5 · 6.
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
	if hit == nil || len(hit.Targets) == 0 || m.p.Truncated || !intactText(m.p.Text) || !asksComplete(m.s) || m.p.Human != HumanYes {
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
	return ChatMatch{Kind: MatchExact, Interp: InterpConfirmed, Targets: slices.Clone(hit.Targets)}, true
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

// correctionOf 는 정정 꼴이면 그 지시어 부분이다(「아니 B」 · 「B로 바꿔」).
func correctionOf(n string) (string, bool) {
	for _, p := range correctPrefixes {
		if sub, ok := strings.CutPrefix(n, p); ok && strings.TrimSpace(sub) != "" {
			return strings.TrimSpace(sub), true
		}
	}
	for _, s := range correctSuffixes {
		if sub, ok := strings.CutSuffix(n, s); ok && strings.TrimSpace(sub) != "" {
			return strings.TrimSpace(sub), true
		}
	}
	return "", false
}

// declineOf 는 버림 꼴인가다(수량 머리는 있어도 된다 - 「둘 다 버려」).
func declineOf(n string) bool {
	if q := quantityRE.FindStringSubmatch(n); q != nil {
		n = q[3]
	}
	return oneOf(n, declineWords)
}

// quantityOf 는 수량 머리의 수다(「전부 · 다」는 0).
func quantityOf(q []string) int {
	if q[1] == "" {
		return 0
	}
	if v, ok := quantityKo[q[1]]; ok {
		return v
	}
	v, _ := strconv.Atoi(q[1][:1])
	return v
}

// condHead 는 지시 꼴 뒤에 조건 · 덧붙임이 이어지면 그 앞부분이다(뒤가 비면 아니다).
func condHead(n string) (string, bool) {
	at := -1
	for _, mk := range condMarkers {
		if i := strings.Index(n, mk); i > 0 && (at < 0 || i < at) {
			if rest := strings.TrimSpace(n[i+len(mk):]); rest != "" {
				at = i
			}
		}
	}
	if at < 0 {
		return "", false
	}
	return strings.TrimSpace(n[:at]), true
}
