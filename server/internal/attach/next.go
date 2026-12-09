package attach

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Next 는 못 올린 사유 하나의 다음 할 일이다. fd 의 첨부 꼬리(「다시:」 · 고칠 길)와 fd attach --backfill 의 결과 줄 · 종료 코드가 모두
// 이 한 표(nextOf)를 읽는다 - 사유를 더하면 여기 한 줄을 같이 더한다(표에 없는 사유는 KnownReason 도 거짓이다).
//
// 가르는 기준: 파일은 그대로 두고 같은 입력으로 다시 해 볼 만한가.
//   - Retry: 일시 사정(시간 · 사본 · 올리는 사이 바뀜 · 서버 바쁨 · 서버 오류 5xx · 닿지 않음)이거나, 파일이 아닌 이 기기 · 서버 쪽 사정
//     (인증 · 용량 · 서버가 첨부를 모름)이라 그것을 풀면 같은 파일이 올라간다. Fix 는 다시 하기 전에 할 일이다(없으면 빈 글).
//   - 아니면: 파일 · 그 자리 · 그 쓰기의 성질이라 다시 해도 같은 답이다(정책 거절 · 파일 없음 · 손으로 적은 줄 · 상한). Fix 는 고칠 길이다(늘 있다).
//     ThenCmd 면 고친 뒤 **같은 경로**로 올리는 길이라(파일을 만들기 · 권한 · 허가 · 따로 올리기) 꼬리가 그 명령을 싣는다 - 자동 첨부 줄은
//     원경로를 잃으니 꼬리가 유일한 복구 단서다. 옮기거나 사본을 떠야 하는 고칠 길은 경로가 바뀌어 명령을 싣지 않는다.
type Next struct {
	Retry   bool
	Fix     string
	ThenCmd bool
}

// Cmd 는 그 파일의 올리기 명령을 보일 사유인가다(다시 하거나, 고친 뒤 같은 경로로 올리거나).
func (n Next) Cmd() bool { return n.Retry || n.ThenCmd }

// fixPlace 는 자리 · 꼴 거절의 공통 고칠 길이다.
const fixPlace = "이 세션 스크래치나 fd attach --allow <폴더> 로 허가한 폴더에 일반 파일로 옮긴 뒤 fd attach 로 올려라"

// nextOf 는 고정 사유마다의 다음 할 일이다(숫자가 붙는 두 꼴은 NextOf 가 가른다).
var nextOf = map[string]Next{
	// 자리 · 꼴 거절 - 파일을 옮기거나 허가해야 한다
	ReasonNotAbsolute:     {Fix: "절대 경로(/ 나 ~/ 로 시작)로 고쳐 적어라"},
	ReasonOutside:         {Fix: "그 폴더를 fd attach --allow <폴더> 로 허가하거나 이 세션 스크래치로 옮긴 뒤 fd attach 로 올려라", ThenCmd: true},
	ReasonRepo:            {Fix: fixPlace},
	ReasonNoSession:       {Fix: "Claude 세션 안에서 쓰거나, fd attach --allow <폴더> 로 허가한 폴더에 옮긴 뒤 fd attach 로 올려라"},
	ReasonOtherSession:    {Fix: fixPlace},
	ReasonScratchUnproven: {Fix: fixPlace},
	ReasonSymlink:         {Fix: fixPlace},
	ReasonNotRegular:      {Fix: fixPlace},
	ReasonHardLink:        {Fix: fixPlace},
	ReasonHidden:          {Fix: "점(.)으로 시작하는 조각이 없는 경로로, " + fixPlace},
	ReasonSecret:          {Fix: "비밀 꼴이 아닌 이름으로, " + fixPlace},
	ReasonSecretContent:   {Fix: "파일 앞부분이 개인 키 · 비밀 값 꼴이라 어디로 옮겨도 못 올린다 - 그 값을 뺀 사본만 올려라"},
	ReasonExtension:       {Fix: "보여 줄 수 있는 꼴(그림 · 영상 · 글)로 내보낸 사본을 fd attach 로 올려라"},
	ReasonIgnored:         {Fix: "git 이 무시하는 파일은 스크래치에서 안 올린다 - fd attach --allow <폴더> 로 허가한 폴더에 옮긴 뒤 fd attach 로 올려라"},
	ReasonIgnoreUnsure:    {Fix: "그 저장소에서 git 이 도는지 확인하거나, fd attach --allow <폴더> 로 허가한 폴더에 옮긴 뒤 fd attach 로 올려라", ThenCmd: true},
	ReasonOS:              {Fix: "macOS · Linux 기기에서 fd attach 로 올려라"},
	// 파일 자체 - 다시 해도 같은 파일이 같은 답을 낸다
	ReasonMissing:     {Fix: "경로를 확인하고, 파일이 생긴 뒤 fd attach 로 올려라", ThenCmd: true},
	ReasonUnreadable:  {Fix: "이 사용자가 읽을 수 있게 권한을 고친 뒤 fd attach 로 올려라", ThenCmd: true},
	ReasonNoRealPath:  {Fix: "파일이 그 자리에 그대로 있는지 확인한 뒤 fd attach 로 올려라", ThenCmd: true},
	ReasonEmpty:       {Fix: "내용을 채운 뒤 fd attach 로 올려라", ThenCmd: true},
	ReasonOverCount:   {Fix: "한 쓰기는 첨부 64개까지다 - 넘친 파일은 fd attach 로 따로 올려라", ThenCmd: true},
	ReasonHandWritten: {Fix: "올릴 파일의 절대 경로를 그 줄에 적어라"},
	// 일시 사정 - 그대로 다시 한다
	ReasonChanged:     {Retry: true},
	ReasonTimeout:     {Retry: true},
	ReasonNoCopy:      {Retry: true},
	ReasonCopyBudget:  {Retry: true}, // 한 쓰기 복사 예산은 쓰기마다 새로 센다 - 「다시:」가 곧 따로 올리기다
	ReasonUnreachable: {Retry: true},
	ReasonBusy:        {Retry: true},
	ReasonRateLimited: {Retry: true},
	ReasonServerOff:   {Retry: true},
	// 이 기기 · 서버 쪽 사정 - 그것을 푼 뒤 같은 파일로 다시 한다
	ReasonOldServer:   {Retry: true, Fix: "서버를 첨부를 아는 판으로 갱신한 뒤"},
	ReasonAuth:        {Retry: true, Fix: "fd login 으로 다시 로그인한 뒤"},
	ReasonAccountOnly: {Retry: true, Fix: "fd login 으로 계정 기기 토큰을 받은 뒤"},
	ReasonQuota:       {Retry: true, Fix: "서버 첨부 용량을 비운 뒤"},
	ReasonRefused:     {Retry: true, Fix: "서버 주소(https · 리다이렉트 없음)를 고친 뒤"},
}

// 숫자가 붙는 꼴(dynReasonRE)의 머리와 다음 할 일.
const (
	overPrefix   = "상한 초과("
	serverPrefix = "서버 오류 "
)

var (
	nextOver       = Next{Fix: "상한 안으로 줄인 사본을 fd attach 로 올려라"}
	nextServer5xx  = Next{Retry: true}
	nextServer413  = Next{Fix: "서버 앞 프록시의 본문 상한을 늘리거나, 상한 안으로 줄인 사본을 fd attach 로 올려라", ThenCmd: true} // 대개 리버스 프록시 본문 상한
	nextServerElse = Next{Fix: "서버가 이 올리기를 받지 않는다 - fd 와 서버 판을 맞춘 뒤 fd attach 로 올려라", ThenCmd: true}
)

// NextOf 는 사유 r 의 다음 할 일이다. 순수 함수다. 표에 없는 글이면 ok=false(빈 Next - 다시 하지도, 고칠 길을 내지도 않는다).
func NextOf(r string) (Next, bool) {
	if n, ok := nextOf[r]; ok {
		return n, true
	}
	if !dynReasonRE.MatchString(r) {
		return Next{}, false
	}
	if strings.HasPrefix(r, overPrefix) {
		return nextOver, true
	}
	switch code, _ := strconv.Atoi(strings.TrimPrefix(r, serverPrefix)); {
	case code >= 500:
		return nextServer5xx, true
	case code == http.StatusRequestEntityTooLarge:
		return nextServer413, true
	}
	return nextServerElse, true
}

// Retryable 은 못 올린 사유 r 을 같은 파일 그대로 다시 할 만한가다(NextOf(r).Retry). 순수 함수다. fd attach --backfill 이 이것으로 예상한
// 건너뜀과 다시 할 실패(비영 종료)를 가르고, fd 의 첨부 꼬리가 「다시:」 명령을 낸다.
func Retryable(r string) bool { n, _ := NextOf(r); return n.Retry }

// Reasons 는 고정 사유 표의 글 전부다(정렬). 표를 도는 시험 · 화면이 쓴다.
func Reasons() []string {
	out := make([]string, 0, len(nextOf))
	for r := range nextOf {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// FixLines 는 못 올린 사유들의 고칠 길 줄이다: 같은 (다시 할지, 글) 이면 사유를 모아 한 줄 - 처음 나온 차례대로. fd 의 첨부 꼬리와
// fd attach --backfill 의 결과 줄이 같이 쓴다. 영값을 그대로 쓴다.
type FixLines struct {
	keys    []Next
	reasons map[Next][]string
}

// Add 는 사유 r 을 더하고 그 다음 할 일을 돌려준다.
func (f *FixLines) Add(r string) Next {
	n, _ := NextOf(r)
	if n.Fix == "" {
		return n
	}
	if f.reasons == nil {
		f.reasons = map[Next][]string{}
	}
	rs, seen := f.reasons[n]
	if !seen {
		f.keys = append(f.keys, n)
	}
	if !slices.Contains(rs, r) {
		f.reasons[n] = append(rs, r)
	}
	return n
}

// Lines 는 indent 를 앞에 단 「고칠 길(사유 · …): 글」(다시 해도 같은 답) · 「다시 하기 전(사유 · …): 글」(다시 할 실패의 앞일) 줄들이다.
// 실리는 사유는 표의 글뿐이다(Fix 가 있는 사유만 모인다).
func (f *FixLines) Lines(indent string) []string {
	var out []string
	for _, n := range f.keys {
		label := "고칠 길"
		if n.Retry {
			label = "다시 하기 전"
		}
		out = append(out, indent+label+"("+strings.Join(f.reasons[n], " · ")+"): "+n.Fix)
	}
	return out
}
