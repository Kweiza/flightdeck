package judge

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 묶음 판정 — pick 이 함께 갈 항목을 고르는 자리.
//
// 이 파일의 함수는 전부 순수 함수다. 원장·git·시계를 여기서 읽지 않는다 —
// 필요한 사실은 호출부가 EligibleInput 에 찍어 넣고(Now · CloseDeclarations)
// 판정은 그 값만 본다. 그래야 시험이 판정 규칙을 직접 부를 수 있다.
//
// 그리고 **rejectionsFor·PathsOverlap·lessCandidate 는 하나도 안 고친다** — 셋은 다른
// 질문에 답하고 있고, 같은 함수를 두 질문에 쓰면 한쪽을 고칠 때 다른 쪽이 조용히
// 바뀐다. lessBundle 은 이 파일의 것이라 여기서 자란다(기아 축과 종료 선언 축이
// 그렇게 붙었다). "하나도 안 고친다"를 lessBundle 까지로 읽으면 그 문장이 거짓이 된다.

// SamePaths 는 두 경로 집합에서 **정확히 같은** 토큰을 낸다. 순수 함수다.
//
// ★ PathsOverlap 을 안 쓰는 것이 이 함수의 존재 이유 전부다.
// PathsOverlap 은 조상 디렉토리도 겹침으로 센다(paths.go:27). 그 규칙은 그 함수의
// 소비자("남의 세션과 부딪히나")에게는 옳지만 여기서는 무너진다 —
// 실측에서 `plugins/flightdeck/server/cmd/fd` 를 디렉토리 통째로 선언한 항목 하나가
// 열린 16건 중 10건을 한 묶음으로 끌어왔다.
// ★ 이 줄은 §0 의 **하위번호**를 근거로 달고 있었다. DESIGN 에 그런 번호가 없다 —
// 거기 번호가 붙은 것은 병목 일곱(1=대시보드 … 7=게시판 조회)이고 이 실측과 무관하다.
// 이 수치는 이 함수를 쓰면서 이 저장소에서 직접 잰 것이라 인용할 상위 문서가 없다.
//
// 돌려주는 표기는 **a 쪽 원문**이다. 정규화된 문자열을 돌려주면 화면에 뜨는 경로가
// 항목이 선언한 것과 달라져, 사람이 "내가 적은 그 줄"을 못 찾는다.
func SamePaths(a, b []string) []string {
	norm := make(map[string]bool, len(b))
	for _, y := range b {
		if n := normPath(y); n != "" {
			norm[n] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, x := range a {
		n := normPath(x)
		if n == "" || seen[n] || !norm[n] {
			continue
		}
		seen[n] = true
		out = append(out, x)
	}
	return out
}

// normPath 는 경로를 비교용 정규형으로 만든다.
// components 를 그대로 쓴다 — 성분 규칙이 두 벌이 되면 두 축이 조용히 표류한다.
func normPath(p string) string { return strings.Join(components(p), "/") }

// BundleAxis 는 두 항목이 왜 함께 갈 만한가다.
type BundleAxis string

const (
	AxisSibling BundleAxis = "sibling" // 같은 판단에 함께 매달렸다
	AxisAfter   BundleAxis = "after"   // 같은 선행을 기다렸다 / 선행이 선두다
	AxisPaths   BundleAxis = "paths"   // 선언 경로가 정확히 같다 — 보강 전용
)

// Link 는 선두와 이웃 하나 사이의 관계 **전부**다.
//
// ★ 축을 뭉개지 않는다. 뭉개면 "셋 다 맞는 쌍"과 "형제이기만 한 쌍"이 화면에서 같아지고,
// 그러면 사람이 추천을 신뢰할지 판단할 근거를 잃는다.
type Link struct {
	Item   string       // 이웃 항목 id
	Axes   []BundleAxis // 고정 순서: sibling → after → paths
	Detail string       // 무엇이 근거인가 — 판단 id · 선행 좌표 · 겹친 경로
}

// SiblingIndex 는 항목 id → 그 항목에 걸린 판단 id 목록이다.
//
// ★ 슬라이스이고 **사전순으로 정렬돼 있어야 한다**(조립은 service 가 한다).
// 맵으로 두면 공유 판단이 여럿일 때 어느 것이 근거로 찍힐지가 순회 순서에 달리고,
// 그러면 같은 입력에 다른 응답이 나온다 — 재개가 재출력이 아니게 되는 그 결함이다.
//
// ★★ **이 축은 `finish` 가 만든 후속과 이은 항목을 구별하지 않는다 — 그것이 판정이다**
// (2026-08-11). 이 색인의 원천은 `judgment_link`(target_kind='item') 한 표이고, 후속을
// **새로 만들 때**와 이미 있는 항목을 **이을 때** 그 표에 같은 모양의 행이 들어간다.
// 그래서 잇기가 생긴 뒤 이 축의 입력이 넓어졌고, 그 사실이 어디에도 안 적혀 있었다.
//
// 원하는 동작인가 — **그렇다.** 근거 셋이고 앞의 둘이 결정적이다:
//
//	① **이을 수 있는 것의 자격이 이미 좁다.** service.sessionSpawnedOpen 은 "이 항목의
//	   선점 시각 이후 · 이 세션의 item.add 이벤트 · 아직 열린 항목"만 낸다. 즉 이어지는
//	   것은 **그 세션이 그 작업에서 스스로 만든 항목**뿐이다. 남의 항목도, 오래 묵은 큐
//	   항목도 자격 밖이다 — 이 축을 걱정한 항목의 전제("이미 큐에 있던 항목이 섞여
//	   들어온다")는 그 검사가 막는다.
//	② **그래서 이은 항목은 새로 만든 후속과 성질이 같다** — 같은 세션 · 같은 작업 ·
//	   같은 판단에서 나왔고, 다른 것은 **만들어진 시점**뿐이다(finish 호출 때 vs 그 전에
//	   add 로). 형제 축의 뜻이 "한 사람이 한 자리에서 둘을 함께 생각했다"이므로 둘 다
//	   부합한다. 시점으로 그것을 가르면 같은 사실이 도구 호출 순서에 따라 달라진다.
//	③ **묶음이 커진다는 우려는 실측이 반박한다**(2026-08-11, 이 저장소 원장): 열린 항목을
//	   가리키는 판단 12개 중 둘 이상을 가리키는 것은 **2개**이고 각각 정확히 2건이다.
//	   ①의 자격 때문에 구조적으로도 못 커진다 — 한 세션이 한 선점 동안 만든 것이 상한이다.
//
// **잇기를 이 축에서 빼지 않았다**(그 항목의 선택지 ⓓ). 뺄 수는 있다 —
// `item.followup_linked` 이벤트가 잇기를 원장에서 구별하므로 축이 존재한다. 안 뺀 이유는
// 그것이 **세션이 명시적으로 선언한 관련을 추천기만 모르게** 만들기 때문이다. 잇기는 우연이
// 아니라 세션이 자기 판단에 그 항목을 매단 행위다.
//
// 한계 — 정직하게: **이 판정은 표본 0에서 내렸다.** 실측 시점까지 `item.followup_linked` ·
// `item.followup_skipped` 가 **전 역사 0건**이다(기능은 랜딩돼 있다). 그래서 위 ③의 수치는
// 잇기가 **없는** 상태의 형제 분포다. 잇기가 실제로 쓰이기 시작하면 그 수를 다시 재라 —
// 묶음 크기 분포가 이 판정을 뒤집는 유일한 축이고, 뒤집히면 ⓓ 가 준비돼 있다.
type SiblingIndex map[string][]string

// shared 는 두 항목이 함께 매달린 판단 중 **사전순 첫째**를 낸다.
func (x SiblingIndex) shared(a, b string) (string, bool) {
	bs := make(map[string]bool, len(x[b]))
	for _, j := range x[b] {
		bs[j] = true
	}
	for _, j := range x[a] { // a 의 목록이 사전순이므로 결과가 고정된다
		if bs[j] {
			return j, true
		}
	}
	return "", false
}

// afterKey 는 선행 집합의 정규형이다. 순서에 안 흔들린다.
// 빈 문자열은 "선행이 없다"이고, 그것끼리는 같다고 세지 않는다 —
// 선행 없는 항목이 큐의 다수라 그걸 축으로 세면 전부가 서로 묶인다.
func afterKey(as []model.After) string {
	parts := make([]string, 0, len(as))
	for _, a := range as {
		switch {
		case a.Item != "":
			parts = append(parts, "item:"+a.Item)
		case a.SHA != "":
			parts = append(parts, "sha:"+a.SHA)
		case a.Job != "":
			parts = append(parts, "job:"+a.Job)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// LinkOf 는 선두와 이웃 하나의 관계를 낸다. 무관하면 nil 이다.
//
// ★ 결합 규칙: **링크는 (형제 ∨ 같은 선행) 일 때만 선다.**
// 경로 일치는 이미 선 링크의 근거에 덧붙을 뿐 링크를 만들지 못한다.
// 경로 단독을 허용하면 DESIGN.md 처럼 모두가 만지는 파일 하나가 큐를 통째로 묶는다
// (실측: 그 파일 하나로 4건이 서로 묶였다 — 이 저장소에서 직접 잰 값이다).
func LinkOf(lead, other Candidate, sib SiblingIndex) *Link {
	l := Link{Item: other.Item.ID}
	var why []string

	if j, ok := sib.shared(lead.Item.ID, other.Item.ID); ok {
		l.Axes = append(l.Axes, AxisSibling)
		why = append(why, "판단 "+j+" 가 둘을 함께 가리킨다")
	}
	if k := afterKey(lead.Item.After); k != "" && k == afterKey(other.Item.After) {
		l.Axes = append(l.Axes, AxisAfter)
		why = append(why, "선행이 같다("+k+")")
	}
	if len(l.Axes) == 0 {
		return nil // 경로는 보강 전용이다 — 여기서 끝낸다
	}
	if same := SamePaths(lead.Item.Paths, other.Item.Paths); len(same) > 0 {
		l.Axes = append(l.Axes, AxisPaths)
		why = append(why, "같은 경로 "+strings.Join(same, ", "))
	}
	l.Detail = strings.Join(why, " · ")
	return &l
}

// Bundle 은 pick 한 번이 제안하는 집합이다. **저장되지 않는다** —
// 테이블도 id 도 상태도 없다. 저장하면 개념이 하나 늘고,
// 그 순간 "묶음이 깨졌다"·"묶음을 해체한다" 같은 상태 전이가 따라온다.
type Bundle struct {
	Lead    Candidate
	Members []Candidate // 선두 제외. lessCandidate 로 정렬
	Links   []Link      // Members 와 같은 순서·같은 길이
	// Dependents 는 구성원 전부의 합이다. 이걸 풀어야 남이 움직이는 정도.
	Dependents int
	// Oldest 는 가장 오래된 구성원의 생성 시각이다.
	Oldest time.Time
	// StarveOldest 는 **굶김 판정에 쓰는** 나이다 — **선두의 생성 시각**이고,
	// 선두가 티클러(TicklerLabel)면 zero 다. **구성원은 안 본다.**
	//
	// 티클러는 기한까지 늙는 것이 정상이라, 그 나이로 묶음을 기아 승격시키면
	// 상시 점등이 된다(§4).
	//
	// ★ 앞선 판은 이 값을 "구성원 전체에서 티클러를 걸러낸 최고령"으로 계산했고,
	// 그래서 선두에 단 티클러가 구성원 하나 때문에 **무효가 됐다**(실측 2026-08-12).
	// 그 판정은 bundleAround 로 옮겨 갔다 — 아래 CloseDeclared 와 같은 논법이다
	// ("주어는 브랜치를 받는 선두다"). 이 주석이 그때 안 따라와서 Task 1 리뷰가
	// 잡았다: 옛 문장은 **"전원이 티클러가 아니면 non-zero"** 라는 역방향 오독을
	// 부르는데, 그 오독이 정확히 고쳐진 그 결함이다.
	//
	// Oldest 와 갈라 둔 이유: Oldest 는 순서 동률 해소와 표시에 쓰이고 **전체를 본다** —
	// 여기서 티클러나 구성원을 빼면 "가장 오래된 구성원"이라는 이름이 거짓이 된다.
	StarveOldest time.Time
	// Starved 는 이 묶음의 최고령이 StarvationAge 를 넘겼다는 사실이다.
	//
	// EligibleInput.Now 가 zero 면 **언제나 false** 다 — 판정을 안 돌린 것과
	// "안 굶었다"가 같은 값으로 접히지만, 여기서는 그 접힘이 안전한 쪽이다
	// (안 굶은 것으로 보면 기존 순서가 그대로 산다).
	Starved bool
	// AfterCleared 는 **이 묶음의 선두가 선행을 걸고 기다렸다가 풀린** 항목이라는 사실이다.
	//
	// 선두가 fit 에 들었다는 것이 곧 "그 선행이 전부 충족됐다"는 뜻이다 —
	// 미충족이면 eligible.go 의 축 ④가 후보 집합에서 뺐다. 그래서 판정이 `len(After) > 0`
	// 하나로 끝나고, AfterFacts 사본이 여기 하나 더 생기지 않는다.
	//
	// **구성원은 안 본다** — StarveOldest·CloseDeclared 와 같은 논법이다("주어는 브랜치를
	// 받는 선두다"). 흡수된 구성원은 blockedOnlyBy 로 들어온 **미충족** 선행 보유자라,
	// 구성원까지 세면 이 필드의 뜻이 정확히 뒤집힌다.
	//
	// zero(false)가 "선행을 안 기다렸다"이다. 이 필드를 안 찍는 호출부가 큐 순서를
	// 뒤집지 않는 쪽이다(Starved·CloseDeclared 와 같은 방향).
	AfterCleared bool
	// Reason 은 네 키의 **실제 값**이다. 감추면 "왜 하필 이 브랜치 이름인가"에
	// 답할 수 없고, 답 못 하는 자동 선택은 두 번째 세션부터 무시된다.
	Reason string
	// CloseDeclared 는 **이 묶음의 선두**를 닫으려다 롤백된 선언이 원장에 있다는 사실이다.
	//
	// zero(false)가 "강등 안 함"이다. 이 필드를 안 찍는 호출부(judge 를 직접 부르는
	// 시험·아직 안 배선된 경로)가 큐 순서를 뒤집지 않게 하는 것이 그 방향의 이유다.
	//
	// EligibleInput.CloseDeclarationsRead 가 false 면 **언제나 false** 다 —
	// "축을 안 읽었다"와 "선언이 없다"가 여기서 한 값으로 접히지만, 그 접힘은
	// 안전한 쪽이다(기존 순서가 그대로 산다). 둘을 갈라 보여줘야 하는 표면은
	// service 가 (값, bool) 두 반환값으로 따로 나른다.
	CloseDeclared bool
	// CloseDeclaredDetail 은 그 사실을 사람이 읽는 한 조각이다.
	// Reason 과 RejectNotTop 의 Detail 이 **같은 문자열**을 싣는다 — 화면이 말하는
	// 이유와 원장이 남기는 이유가 갈리면 어느 쪽이 참인지 되짚을 길이 없다.
	CloseDeclaredDetail string
}

// StarvationAge 는 묶음 크기를 이기기 시작하는 나이다.
//
// ★ 임의의 값이 아니다. 리드타임 실측(kweiza-cc-plugins · created→closed)이 정한다.
// **두 시점을 나란히 적는다 — 날짜 없는 실측은 언제 거짓이 됐는지 아무도 못 본다**(첫
// 실측에는 날짜가 없어서 사흘 뒤 결론이 거짓이 되는 것을 아무도 못 봤다):
//
//	2026-08-06  done  81건 — 중앙값 3.4h · 평균  6.7h · p90 16.3h · 최대 42.2h
//	2026-08-09  done 127건 — 중앙값 6.1h · 평균 12.0h · p90 33.8h · 최대 80.1h
//
// ★★ **첫 실측의 결론은 지금 거짓이다.** 그 실측은 "24h 는 p90(16.3h) 바깥이라
// 평시 작업이 안 걸린다"였다. 둘째 실측에서 p90 이 33.8h 로 올라 24h 를 이미 넘었고,
// 잔량은 더 심하다 — 2026-08-09 실측으로 **열린 30건 중 26건**(티클러 1건을 빼면
// 25건)이 24h 를 넘겼고 열린 항목 나이의 중앙값이 67.4h · 최대 79.9h 다. 앞 표가 재는
// 것은 이미 끝난 일의 리드타임이고 큐에 남은 것은 정의상 그 분포에서 빠진 꼬리다 —
// 둘을 같은 것으로 읽은 것이 "평시 작업이 안 걸린다"가 한동안 거짓인 채 남아 있던
// 이유다. **기아는 예외가 아니라 현재 기본값이다.**
//
// **그런데도 값을 안 올린다.** 임계를 리드타임 p90 에 자동 추종시키면 큐가 나빠질수록
// 경고가 사라진다 — 설계 §4 가 고발한 상시 점등의 정확한 거울상(상시 소등)이다.
// 올라간 p90 은 임계를 따라 올릴 근거가 아니라 **소화가 안 된다는 관측 그 자체**다.
//
// 그래서 이 상수를 얼마로 두느냐보다 중요한 것이 기아 영역 **안에서**의 순서다.
// lessBundle 의 굶김 전용 갈래는 무조건 return 하므로, 그 뒤에 놓인 축은 큐의
// 26/30 에 대해 무동작이 된다 — 축을 더할 때마다 그 자리를 먼저 정해야 한다.
//
// **이 값을 다시 정할 근거는 리드타임이 아니라 잔량이다** — 열린 항목 나이의
// 중앙값이 24h 아래로 내려오면 그때 이 상수가 다시 "예외를 고르는" 일을 하게 된다.
// 그 시점에 위 표에 셋째 줄을 더해 판정한다.
//
// 재측 방법: `python3` stdlib `sqlite3` 로 `file:/home/<사용자>/.flightdeck/fd.db?mode=ro`
// 를 **직접** 연다(WAL 은 열린 커넥션끼리 공유돼 값이 그대로 보인다). db 파일 하나만
// `cp` 로 뜨면 아직 체크포인트 안 된 WAL 분량이 빠져 조용히 낮은 수가 나온다.
//
// "하루가 지나도 아무도 안 집었다"가 사람에게 설명 가능한 문장이라는 것도 값의
// 일부다. 원장이 낸 순위를 사람이 못 읽으면 두 번째 세션부터 무시된다.
const StarvationAge = 24 * time.Hour

// EligibleBundle 은 추천의 **유일한** 진입점이다.
//
// 적격 후보 **각각을 선두로** 놓고 방사형으로 이웃을 붙인 뒤 §2.4 의 키 넷으로 정렬해
// 1순위를 낸다. **전이하지 않는다** — 이웃의 이웃은 안 들어온다.
//
// ★ 하위 판정(rejectionsFor·lessCandidate·OverlapsWithLive)을 **직접** 부른다.
// 감싸는 껍데기를 하나 두고 그 위에 얹는 모양이 앞선 판이었는데(judge.Eligible),
// 제품이 그것을 안 불러 호출부가 0으로 남았고 결국 지웠다 — 큐 항목
// fd-eligible-dead-function-disposal. 사본을 안 만든다는 원칙은 그대로다:
// 묶음 판정이 저 셋의 사본을 뜨면 두 규칙이 조용히 표류한다. 다만 그 원칙을 지키는
// 방법은 껍데기를 남기는 것이 아니라 **같은 함수를 부르는 것**이다.
func EligibleBundle(in EligibleInput, sib SiblingIndex) (*Bundle, []model.Rejection) {
	var fit []Candidate
	byID := make(map[string]Candidate, len(in.Candidates))
	rejByItem := make(map[string][]model.Rejection, len(in.Candidates))
	order := make([]string, 0, len(in.Candidates))

	// ★ 이 아래 세 맵·슬라이스는 in.Candidates 안에서 Item.ID 가 유일하다고 가정한다
	// (store 의 item.id 는 기본키다). 어겨지면 조용히 죽지 않고 뚜렷하게 어긋난다 —
	// order 에는 그 id 가 두 번 남지만 rejByItem[id] 는 마지막에 쓴 값으로 **덮인다**
	// (append 가 아니라 대입). flatten 은 order 를 그대로 두 번 훑으므로 나중 후보의
	// 사유를 두 번 내고 먼저 후보의 사유는 아예 안 낸다 — 사라지진 않지만(뭔가는
	// 원장에 남는다) 누구 것인지 틀린다. id 아닌 별도 키(예: 입력 인덱스)로 바꾸면
	// 이 가정이 필요 없어지지만, byID·picked·absorbable 이 전부 id 로 서로를 찾는
	// 지금 구조를 바꾸는 비용이 이 가정 하나를 문서화하는 비용보다 크다.
	for _, c := range in.Candidates {
		byID[c.Item.ID] = c
		order = append(order, c.Item.ID)
		rs := rejectionsFor(c, in)
		if len(rs) == 0 {
			fit = append(fit, c)
			continue
		}
		rejByItem[c.Item.ID] = rs
	}
	if len(fit) == 0 {
		return nil, flatten(order, rejByItem)
	}
	sort.SliceStable(fit, func(i, j int) bool { return lessCandidate(fit[i], fit[j]) })

	// 흡수 후보: 탈락 사유가 **전부** after-unmet-item 인 항목만.
	// 하나라도 다른 코드(폐기·미조회·오타·sha·job 등)가 섞이면 흡수하지 않는다 —
	// "기다리면 풀린다" 가 아닌 것을 충족으로 접는 순간 이 판정의 존재 이유가 무너진다.
	absorbable := map[string]Candidate{}
	for id, rs := range rejByItem {
		all := true
		for _, r := range rs {
			if r.Reason != AfterUnmetItem {
				all = false
				break
			}
		}
		if all && len(rs) > 0 {
			absorbable[id] = byID[id]
		}
	}

	bundles := make([]Bundle, 0, len(fit))
	for _, lead := range fit {
		b := bundleAround(lead, fit, absorbable, sib)
		// 기아 판정은 여기서만 한다 — bundleAround 는 시각을 안 받는 순수 조립이다.
		// Now 가 zero 면 안 돌린다(EligibleInput.Now 주석 참고). 나이는 StarveOldest 로
		// 잰다 — 티클러의 나이로 승격하면 기한을 기다리는 항목이 매번 1순위가 된다.
		if !in.Now.IsZero() && !b.StarveOldest.IsZero() {
			if age := in.Now.Sub(b.StarveOldest); age >= StarvationAge {
				b.Starved = true
				b.Reason += fmt.Sprintf(" · ★기아 %s 경과(임계 %s) — 묶음 크기보다 먼저 본다",
					age.Round(time.Minute), StarvationAge)
			}
		}
		// 종료 선언 판정도 여기서만 한다 — bundleAround 는 원장을 안 받는 순수 조립이다.
		// CloseDeclarationsRead 가 false 면 블록을 통째로 건너뛴다(Now.IsZero() 가 기아를
		// 건너뛰는 것과 같은 모양). 보는 것은 **선두 하나**다: 이 축은 "이 항목을 지금
		// 새로 집어도 되나"에 답하고, 그 질문의 주어는 브랜치를 받는 선두다.
		if d, ok := closeDeclarationOf(in, lead.Item.ID); ok {
			b.CloseDeclared = true
			b.CloseDeclaredDetail = closeDeclaredDetail(d)
			b.Reason += " · ★" + b.CloseDeclaredDetail
		}
		bundles = append(bundles, b)
	}
	sort.SliceStable(bundles, func(i, j int) bool { return lessBundle(bundles[i], bundles[j]) })

	best := bundles[0]
	best.Lead.Overlaps = OverlapsWithLive(bundlePaths(best), in.Live, in.Self, in.SelfCC, bundleItems(best))

	// 적격이었으나 이 묶음에 못 든 것도 원장에 남긴다. 안 남기면
	// pick_eval 어디에도 없어 "왜 저것이 아니라 이것인가"에 답할 수 없다.
	picked := map[string]bool{best.Lead.Item.ID: true}
	for _, m := range best.Members {
		picked[m.Item.ID] = true
		delete(rejByItem, m.Item.ID) // 흡수됐으면 원장에서 뺀다 — picked 이므로. 두 번 세면 불변식이 깨진다.
	}
	for _, c := range fit {
		if picked[c.Item.ID] {
			continue
		}
		detail := fmt.Sprintf("적격이지만 추천 묶음에 없다(추천 선두는 %s, 묶음 %d건)",
			best.Lead.Item.ID, len(best.Members)+1)
		// ★ 이 축이 무엇을 몇 번 밀어냈는지는 여기에만 남는다. 안 남기면 pick_eval 의
		// not-top 줄이 "밀렸다"만 말하고 "왜"를 안 말해, 강등이 실제로 발화했는지를
		// 사후에 셀 방법이 하나도 없다 — 그러면 "조용히 버리는 것이 하나도 없다"가
		// 형식만 지켜지고 목적은 안 지켜진다.
		//
		// 싣는 것은 **이 후보 자신**의 선언이다(승자의 것이 아니다). fit 의 모든
		// 원소는 각자 묶음의 선두였으므로, 그것이 곧 이 축이 밀어낸 항목이다.
		if d, ok := closeDeclarationOf(in, c.Item.ID); ok {
			detail += " · " + closeDeclaredDetail(d)
		}
		rejByItem[c.Item.ID] = append(rejByItem[c.Item.ID],
			model.Rejection{Item: c.Item.ID, Reason: RejectNotTop, Detail: detail})
	}
	return &best, flatten(order, rejByItem)
}

// flatten 은 항목별 사유를 **입력 순서대로** 편다.
// 맵을 그대로 순회하면 같은 입력에 사유 순서가 흔들리고,
// 그러면 pick_eval 로 쌓인 분포를 시점 간에 비교할 수 없다.
func flatten(order []string, byItem map[string][]model.Rejection) []model.Rejection {
	var out []model.Rejection
	for _, id := range order {
		out = append(out, byItem[id]...)
	}
	return out
}

// closeDeclarationOf 는 이 항목의 종료 선언을 낸다.
// 두 번째 반환값이 false 면 **강등하지 않는다** — 축을 안 읽었거나
// (CloseDeclarationsRead=false), 이 항목에 선언이 없거나, 키는 있는데 수가 0인
// 세 경우가 전부 여기로 접힌다. 세 경우의 처분이 같으므로 접는 것이 맞다.
func closeDeclarationOf(in EligibleInput, id string) (model.CloseDeclaration, bool) {
	if !in.CloseDeclarationsRead {
		return model.CloseDeclaration{}, false
	}
	d, ok := in.CloseDeclarations[id]
	if !ok || d.Count() == 0 {
		return model.CloseDeclaration{}, false
	}
	return d, true
}

// closeDeclaredDetail 은 강등 근거 한 조각이다. Bundle.Reason 과 RejectNotTop 의
// Detail 이 이 **한 문자열**을 함께 쓴다 — 두 자리에서 따로 조립하면 화면이 말하는
// 이유와 원장이 남기는 이유가 조용히 갈린다.
//
// ★ 수는 **하한이다.** LogEvent 는 쓰기 실패를 WARN 으로만 삼키고, BeginTx 가 실패한
// 트랜잭션은 이벤트를 예약조차 안 하므로, 원장에 안 남은 마무리가 있을 수 있다.
// 문구가 "이상"이라고 말하는 이유가 그것이다 — 정확한 수로 읽히면 "0건이니 안전하다"가
// 관측이 아니라 추측이 된다.
// (2026-08-09 에 사유 하나가 빠졌다: "클라이언트가 끊긴 마무리는 안 남는다"였는데
// store.flushCtx 가 흘리기 ctx 에서 취소를 떼면서 그 갈래가 닫혔다.)
//
// ★ mode 를 안 합친다. done 은 "이미 랜딩됐을 수 있다"이고 dropped 는 "이미 버리기로
// 판정됐을 수 있다"라 **처방이 갈린다**(실측 383건 중 dropped 76건, 20%).
// 합치면 사람이 무엇을 확인해야 하는지가 문장에서 사라진다.
//
// Last·LastSession·LastMode 는 store 가 실제 행에서 읽은 값이다 — 못 읽은 행은
// 애초에 안 센다(CloseDeclarationsByItem 의 계약). 그래서 여기서 zero 를 따로
// 방어하지 않는다. 방어하면 "관측했는데 비었다"와 "안 셌다"가 다시 한 값으로 접힌다.
func closeDeclaredDetail(d model.CloseDeclaration) string {
	verdict := "이미 끝난 일일 수 있다"
	switch d.LastMode {
	case "done":
		verdict = "이미 랜딩됐을 수 있다"
	case "dropped":
		verdict = "이미 버리기로 판정됐을 수 있다"
	}
	return fmt.Sprintf("종료 선언 %d건 이상(done %d · dropped %d · 마지막 %s 세션 %s mode=%s) — %s. 연결된 판단부터 읽어라",
		d.Count(), d.Done, d.Dropped,
		d.Last.UTC().Format("2006-01-02 15:04:05"), d.LastSession, d.LastMode, verdict)
}

// bundleAround 는 선두 하나를 중심으로 직접 이웃만 모은다.
// absorbable 은 EligibleBundle 이 미리 걸러 둔 "흡수 대상"이다 —
// 사유가 전부 after-unmet-item 인 탈락 항목만 여기 들어온다.
func bundleAround(lead Candidate, fit []Candidate, absorbable map[string]Candidate, sib SiblingIndex) Bundle {
	b := Bundle{Lead: lead, Dependents: lead.Dependents, Oldest: lead.Item.CreatedAt}
	// ★ 굶김 축은 **선두만** 본다. 구성원은 안 본다.
	//
	// 아래 CloseDeclared 판정과 같은 논법이다("보는 것은 선두 하나다 — 이 축은
	// '지금 새로 집어도 되나'에 답하고 그 질문의 주어는 브랜치를 받는 선두다").
	// 앞선 판은 이 축만 구성원까지 봤고, 그 비대칭이 결함이었다: 선두에 티클러를
	// 달아도 구성원이 티클러가 아니면 기아 값이 거기서 다시 채워져 **사용자 판정이
	// 조용히 무효가 됐다**(실측 2026-08-12 — created_at 이 글자까지 같은 두 항목).
	//
	// 오래된 구성원이 감춰지지 않는 이유: EligibleBundle 은 fit 전원을 **각각 선두로
	// 세워** 묶음을 만드므로, 굶은 항목은 자기가 선두인 묶음에서 제 나이로 판정된다.
	// 자기 묶음이 없는 것은 흡수분뿐인데 그들은 선행이 선두 하나뿐이라(blockedOnlyBy)
	// 선두 없이 못 간다 — 굶김이 선두에 종속되는 것은 감춤이 아니라 사실이다.
	if !IsTickler(lead.Item.Labels) {
		b.StarveOldest = lead.Item.CreatedAt
	}
	// ★ 선두가 fit 에 들었다는 것이 곧 "그 선행이 전부 충족됐다"는 뜻이다 —
	// 미충족이면 eligible.go 의 축 ④가 이미 후보에서 뺐다. 그래서 판정이 이 한 줄이고,
	// AfterSatisfied 의 사본이 여기 하나 더 생기지 않는다(흡수 판정이 같은 이유로
	// AfterFacts 를 안 받는다 — 아래 blockedOnlyBy 주석).
	b.AfterCleared = len(lead.Item.After) > 0
	add := func(c Candidate, l Link) {
		b.Members = append(b.Members, c)
		b.Links = append(b.Links, l)
		b.Dependents += c.Dependents
		if c.Item.CreatedAt.Before(b.Oldest) {
			b.Oldest = c.Item.CreatedAt
		}
	}
	for _, c := range fit {
		if c.Item.ID == lead.Item.ID {
			continue
		}
		if l := LinkOf(lead, c, sib); l != nil {
			add(c, *l)
		}
	}
	// 흡수 — 이 항목의 **선행 전체**(충족 여부와 무관하게)가 선두 하나만 가리켜야 한다.
	//
	// ★ 이것은 "미충족 선행만 전부 선두면 된다"보다 **좁다.** 이미 충족된 sha:cafe
	// 하나와 미충족 item:B-lead 하나를 같이 가진 항목은, 미충족분만 보면 흡수
	// 대상이지만 여기서는 흡수하지 않는다(TestEligibleBundleDoesNotAbsorbWhenA
	// SatisfiedPrerequisiteIsAlsoPresent 가 못박는다). 충족 여부를 다시 매기려면
	// 이 함수가 AfterFacts 를 받아야 하는데, 그러면 AfterSatisfied 의 사본이 여기
	// 하나 더 생기고 순수 판정 표면이 넓어진다. 실측(2026-08-05, 열린 큐)에서 sha
	// 선행과 item 선행을 동시에 가진 open 항목이 **0건**이라 이 좁힘의 비용은 지금
	// 0이다 — 넓히는 건 그 실측이 바뀌었을 때 다시 잴 결정이지, 조용히 넓힐 일이 아니다.
	for _, c := range sortedCands(absorbable) {
		if blockedOnlyBy(c, lead.Item.ID) {
			add(c, Link{Item: c.Item.ID, Axes: []BundleAxis{AxisAfter},
				Detail: fmt.Sprintf("선행 %s 를 같은 묶음이 함께 한다 — 랜딩을 안 기다린다", lead.Item.ID)})
		}
	}
	// fit 이 이미 lessCandidate 로 정렬돼 있어 Members·Links 도 그 순서를 물려받는다.
	// 흡수된 구성원은 sortedCands(=id 사전순)로 뒤에 덧붙는다.
	//
	// ★ 시각은 마이크로초까지 찍는다. 분 단위로 자르면 실측의 형제들처럼
	// 생성 시각이 초 단위로만 다른 두 묶음이 ③으로 갈렸는데도 Reason 문자열은
	// 똑같이 나온다 — Reason 은 "왜 이것이고 저것이 아닌가"에 답하는 원장인데,
	// 정작 갈림의 근거였던 값이 텍스트에서 안 보이면 그 답을 못 한다.
	b.Reason = fmt.Sprintf("의존자 합 %d · 묶음 %d건 · 최고령 %s · 선두 %s",
		b.Dependents, len(b.Members)+1, b.Oldest.UTC().Format("2006-01-02 15:04:05.000000"), lead.Item.ID)
	return b
}

// blockedOnlyBy 는 이 항목의 선행 **전체**가 정확히 그 항목 하나뿐인지 본다
// (충족된 선행이 섞여 있어도 마찬가지다 — 충족 여부는 안 본다. 위 bundleAround 의
// 흡수 주석 참고). 항목 선행이 여럿이면 전부 묶음 안이어야 하는데, 방사형 묶음의
// 구성원은 선두와만 직접 이어지므로 "전부"가 성립하는 경우가 곧 "하나뿐"이다.
func blockedOnlyBy(c Candidate, leadID string) bool {
	n := 0
	for _, a := range c.Item.After {
		if a.Item == "" {
			return false // sha·job 선행이 섞여 있으면 흡수하지 않는다
		}
		if a.Item != leadID {
			return false
		}
		n++
	}
	return n > 0
}

// sortedCands 는 맵을 id 사전순으로 편다. 맵 순회는 순서가 흔들린다.
func sortedCands(m map[string]Candidate) []Candidate {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, m[id])
	}
	return out
}

// lessBundle 은 추천 순서다. **이 함수 안에는** 조정할 상수가 없다 — 비교자는 필드만 읽는다.
//
// ★ ①‴(선행 해소, 2026-08-21)의 자리가 왜 여기인가. **기아를 안 덮는다** — 굶은 쪽이
// 먼저라는 축(①′)은 그대로 위에 있다. 그런데 굶김 전용 갈래 **앞**이어야 한다:
// 그 갈래는 무조건 return 하므로 뒤에 두면 굶은 묶음끼리는 이 축이 영영 안 읽힌다.
// 실측(원장, 창 2026-08-11~08-20)이 그 배치를 정했다 — 해소됐는데 안 집힌 열린 항목 20건 중
// **15건이 이미 기아 영역**이었고, 그 15건은 해소 뒤 pick_eval 에 12~103회 오르고도 전부
// not-top 이었다. 즉 이 축이 겨냥한 인구의 다수가 정확히 그 갈래 안에 있다.
// 종료 선언(①″) 뒤인 이유: 강등 축이 승격 축보다 먼저다 — 닫히다 만 항목을 승격시키면 안 된다.
//
// ★ 그러나 순서 전체가 무상수인 것은 아니다. 축 하나(Starved)는 바깥의 실측 상수
// StarvationAge 가 정하고, 또 하나(CloseDeclared)는 원장 관측이 정한다. 이 문장을
// "상수가 0"으로 읽으면 안 된다 — 앞선 판이 그렇게 적혀 있었고, 그 사이 상수가
// 하나 생겼는데 아무도 못 봤다(sort_axis_doc_test.go 가 그래서 섰다).
//
//	①  의존자 수 합 ↓ — 이걸 풀어야 남이 움직이는 정도
//	①′ 기아          — 굶은 쪽이 먼저(임계는 StarvationAge 하나)
//	①″ 종료 선언     — 닫히려다 롤백된 항목은 **뒤로**. 거르지는 않는다
//	①‴ 선행 해소     — 선행을 걸고 기다렸다가 풀린 쪽이 **앞으로**(AfterCleared)
//	②  묶음 크기   ↓ — 한 번에 더 많이 푸는 쪽이 이긴다
//	③  최고령      ↑ — 오래 방치된 것을 먼저
//	④  선두 id     사전순 — 동점 처리. 없으면 같은 입력에 다른 답이 나온다
//
// ★ ②가 없으면 이 기능이 **발화하지 않는다.** 실측에서 열린 16건 전부 의존자 0이라
// ①이 상수이고, 그 상태에서 ③이 실질 1차 키가 되는데 최고령이 단독이었다.
// ★ 이 줄도 §0 의 하위번호를 달고 있었고 같은 이유로 뺐다 — 위 주석 참조.
// ★★ ①과 ② 사이에 **기아**가 들어간다. 그 이유는 위 ②의 근거가 그대로 뒤집힌
// 자리이기 때문이다 — ①이 상수라 ②가 실질 1차 키가 되는데, 묶음은
// (형제 판단 ∨ 같은 선행)으로만 서므로(LinkOf) **형제가 없는 항목은 묶음 크기가
// 영구히 1**이다. ③(최고령)은 ②가 동점일 때만 발화하니 구제가 안 된다.
//
// 실측(kweiza-cc-plugins · 판단 01KZAW342JAC6EAW8C31RCXXK0):
//
//	열린 26건의 의존자 = {0: 26}
//	7.5h 이상 묵은 17건 — 전부 형제 0(단독)
//	6.5h 이하 8건       — 전부 형제 있음      ← 경계가 하나뿐이다
//
// 그리고 followups 로 만든 항목은 같은 판단의 링크에 걸려 **자동으로 서로 형제**라,
// 새 유입이 들어올 때마다 기존 단독 전부를 추월한다. 큐가 FIFO 로 보이면서 실제로는
// LIFO 로 돈다(store/item.go 가 ORDER BY created_at 으로 정확히 주는데도 그렇다 —
// 그 순서를 이 함수가 덮는다).
//
// ★ **"만든" 만이 아니다 — `followups` 로 이은 항목도 같다**(2026-08-11). 잇기는 같은
// 판단에 그 항목을 매달므로 형제 축에서 창설과 구별되지 않고, 그것은 의도다(SiblingIndex
// 주석의 판정 셋). 여기서 중요한 것은 **굶김과의 맞물림**이다: 이은 항목은 창설과 달리
// 이미 나이를 먹은 것이라 묶음의 Oldest 를 뒤로 밀고, 이 함수의 ③(최고령)에서 유리해진다.
// 즉 잇기는 위 LIFO 편향을 **완화하는** 쪽으로 작용한다.
//
//	★ 이 완화는 **①′(기아) 갈래에는 안 닿는다.** 굶김 축(StarveOldest)은 묶음의 선두 하나만
//	본다(위 StarveOldest 필드 주석) — 구성원으로 흡수되든 잇기로 들어오든, 선두가 아니면
//	그 항목의 나이는 StarveOldest 를 한 자리도 못 민다. 그래서 잇기의 완화는 ③(최고령)
//	동점 해소에만 걸리고, 묶음이 기아로 승격되는지 여부는 여전히 선두 하나로만 정해진다.
//
//	★ 그 완화 폭에는 **상한이 있다.** 이을 수 있는 것은 그 항목의 **선점 시각 이후**에
//	만들어진 것뿐이므로(sessionSpawnedOpen), 이은 항목의 나이는 길어도 그 세션이 한
//	선점을 쥔 시간만큼이다 — 며칠 묵은 큐 항목이 이 경로로 끌려 올라오는 일은 없다.
//	위 실측의 "7.5h 이상 묵은 17건"이 구제되는 축이 **아니다**. 그쪽은 여전히 기아 갈래가
//	담당한다.
//
// 그리고 그 완화 폭은 아직 관측되지 않았다 — 잇기 실물 0건이다. 쓰이기 시작하면 여기가
// 재측정 대상이다.
//
// ★ 기아 영역 **안에서는 ②를 안 본다.** 다시 넣으면 굶은 단독이 굶은 묶음에 밀리는,
// 똑같은 함정이 그 안에서 재현된다. 예외 상태에서 방어 가능한 규칙은
// "가장 오래 굶은 것부터" 하나뿐이다.
//
// ★★★ ①″(종료 선언)의 자리는 **①′ 바로 아래, 굶김 전용 갈래보다 위**다. 둘 다
// 근거가 있다.
//
//	· 왜 ①′ 아래인가. 이 강등에는 유효기간이 없다(설계 §3 — 항목을 위험하게 만든
//	  조건은 시간이 지난다고 낫지 않는다. 기한 만료는 곧 사고 재현이다). 그러면
//	  강등된 항목이 영영 안 나오는 루프가 걱정인데, 기아를 위에 두는 것이 그것을
//	  구조적으로 끊는다 — 강등된 항목도 굶는 순간 안 굶은 묶음 전부를 이긴다.
//	  조정 상수를 하나도 안 들이고 끊는다.
//	· 왜 굶김 전용 갈래보다 위인가. 그 갈래는 **무조건 return** 하므로 뒤에 놓인
//	  축은 굶은 묶음끼리 영영 안 읽힌다. 지금 큐는 열린 30건 중 26건이 굶었고
//	  사고 항목도 회수 시점에 42시간이었다(StarvationAge 주석의 ★★ 참고) —
//	  뒤에 두면 이 축이 겨냥한 인구 **전체**에 대해 무동작이 된다.
//	  TestLessBundleCloseDeclaredSinksAmongStarvedToo 가 그 배치를 못박는다.
//
// lessCandidate 에는 **안 넣는다.** 추천의 진입점은 EligibleBundle 하나뿐이고,
// 거기서 lessCandidate 가 정한 순서가 흘러가는 곳은 묶음 구성원의 **표시 순서**뿐이다
// (설계 §4-②).
func lessBundle(a, b Bundle) bool {
	if a.Dependents != b.Dependents {
		return a.Dependents > b.Dependents
	}
	if a.Starved != b.Starved {
		return a.Starved
	}
	if a.CloseDeclared != b.CloseDeclared {
		return !a.CloseDeclared
	}
	if a.AfterCleared != b.AfterCleared {
		return a.AfterCleared
	}
	if a.Starved { // 둘 다 굶었다 — 묶음 크기를 건너뛰고 최고령순으로만 푼다
		if !a.Oldest.Equal(b.Oldest) {
			return a.Oldest.Before(b.Oldest)
		}
		return a.Lead.Item.ID < b.Lead.Item.ID
	}
	if len(a.Members) != len(b.Members) {
		return len(a.Members) > len(b.Members)
	}
	if !a.Oldest.Equal(b.Oldest) {
		return a.Oldest.Before(b.Oldest)
	}
	return a.Lead.Item.ID < b.Lead.Item.ID
}

// bundleItems 는 묶음의 항목(선두 · 구성원 순)이다 - 이 추천을 통째로 집었을 때 쥘 항목이라 같은 일의 갈래 표지의 내 쪽 재료가 된다.
func bundleItems(b Bundle) []model.Item {
	out := []model.Item{b.Lead.Item}
	for _, m := range b.Members {
		out = append(out, m.Item)
	}
	return out
}

// bundlePaths 는 묶음 전체가 만지는 경로다.
// 겹침("남과 부딪히나")은 묶음 단위 질문이므로 합집합으로 본다.
func bundlePaths(b Bundle) []string {
	seen := map[string]bool{}
	var out []string
	add := func(ps []string) {
		for _, p := range ps {
			if n := normPath(p); n != "" && !seen[n] {
				seen[n] = true
				out = append(out, p)
			}
		}
	}
	add(b.Lead.Item.Paths)
	for _, m := range b.Members {
		add(m.Item.Paths)
	}
	return out
}

// UnaccountedIDs 는 **요청한 id 중 응답이 설명하지 못한 것**이다. 순수 함수다.
//
// ★ 이 함수가 없으면 무엇이 깨지나. 서버는 독립 컨테이너인데 플러그인은 자동
// 갱신된다 — item_ids 를 **모르는 서버**(cae53bd 판)에 신 클라이언트가 묶음을 보내면
// 그 서버는 경로의 선두 하나만 집고 나머지 필드를 조용히 무시한 채 200 을 낸다.
// api_version 은 양쪽 다 "1" 이라 SkewBanner 도 안 뜬다. 그러면 `fd pick a b c` 가
// 종료코드 0 으로 a 만 찍고 끝나고, b·c 는 **선점되지도, 이름이 불리지도 않는다.**
// 선점이 존재하는 이유가 정확히 그 상황을 막는 것이다 — 세션 서른이 도는 판에서
// "쥐었다고 믿는데 안 쥔" 항목은 두 세션이 같은 파일을 동시에 고치는 사고가 된다.
//
// 판정은 한 줄이다: 요청 집합 − 응답이 설명한 집합. 비교는 공백을 다듬은 문자열
// 동등성이다(항목 id 는 ValidateItemID 가 [A-Za-z0-9._/-] 로 좁혀 둔 값이라
// 대소문자 접기 같은 추가 규칙을 넣으면 서로 다른 두 id 가 같은 것으로 접힌다).
//
// 순서는 **요청 순서**를 지킨다 — 사람이 명령줄에 적은 순서 그대로 불러야
// 어느 인자가 빠졌는지를 눈으로 짚을 수 있다.
func UnaccountedIDs(requested, accounted []string) []string {
	seen := make(map[string]bool, len(accounted))
	for _, id := range accounted {
		if id = strings.TrimSpace(id); id != "" {
			seen[id] = true
		}
	}
	var out []string
	dup := map[string]bool{}
	for _, id := range requested {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] || dup[id] {
			continue
		}
		dup[id] = true
		out = append(out, id)
	}
	return out
}
