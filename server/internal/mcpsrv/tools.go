package mcpsrv

import "github.com/kweiza/flightdeck/internal/board"

// 도구 10개 — 설계 §6 표에 랜딩 순서 큐 설계(2026-08-05-landing-order-queue-design.md)가
// land 를, 항목 꼬리표 표면(2026-08-12-item-label-surface-design.md)이 label 을,
// 항목 본문 수정 표면(2026-09-16-item-amend-surface)이 amend 를, 항목 이력 읽기 표면
// (2026-09-17)이 show 를 더했다. 더는 늘리지 않는다.
//
// ★ show 를 더한 근거는 **도달 불가**다(실측, 운영 원장 2026-09-17): 닫힌 항목에 걸린
// 판단 1,985건을 읽는 경로가 pick 하나뿐인데 pick 은 state='open' 만 준다. 그중 ask 가
// 5건이다. 늘어난 고정비는 이름 하나이고, 설명도 90자 상한 안이다.
//
// ★ 설명 문구를 짧게 유지하는 것이 이 파일의 규율이다. 세션 시작에 실리는 것은
// 도구 이름과 설명, 그리고 서버 instructions 뿐이고 그 예산이 도구 수를 눌러 잡는
// 이유다(설계 §6). **규율 산문은 여기 없다** — 응답 꼬리에 있다.

// Tool 은 tools/list 가 내는 항목 하나다.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	// 추가 필드를 막는다. 열어 두면 오타 난 인자가 조용히 무시되고,
	// 그러면 "안 줬다"와 "잘못 줬다"가 구분되지 않는다.
	m["additionalProperties"] = false
	return m
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func strArr(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

func enumStr(desc string, values ...string) map[string]any {
	vs := make([]any, 0, len(values))
	for _, v := range values {
		vs = append(vs, v)
	}
	return map[string]any{"type": "string", "enum": vs, "description": desc}
}

// afterSchema 는 선행 조건 하나다. **브랜치 이름을 담을 자리가 없다** —
// 랜딩이 끝나면 브랜치가 지워져 조건이 충족되는 바로 그 순간 해석 불가가 되기 때문이다(설계 §3).
func afterSchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "선행 조건. 항목 하나에 item·sha·job 중 정확히 하나만 채운다(브랜치 이름은 못 쓴다)",
		"items": obj(map[string]any{
			"item":    str("미랜딩 선행 항목 id"),
			"sha":     str("이미 랜딩된 커밋 sha"),
			"job":     str("선행 잡 id (Tier B)"),
			"project": str("선행 항목이 **다른 프로젝트**의 것일 때만 쓴다(워크스페이스 멤버). 비면 이 항목과 같은 프로젝트다"),
		}),
	}
}

// parentSchema 는 add 의 부모 하나다 - after 원소와 같은 낱말(item · project). 문자열 하나(「프로젝트/id」)로 두지 않는다: 항목 id 에
// `/` 가 들어간다. 규율(펴기 · 거절 사유)은 응답(RenderAdd)이 낸다.
func parentSchema() map[string]any {
	return obj(map[string]any{
		"item":    str("부모 카드 id(원장에 있어야 한다). 그 카드에 부모가 있으면 그 뿌리 밑으로 편다"),
		"project": str("부모가 **다른 프로젝트**의 것일 때만 쓴다(워크스페이스 멤버). 비면 이 항목과 같은 프로젝트다"),
	}, "item")
}

// projectArg 는 «다른 프로젝트에 쓴다»는 선택 인자다.
//
// ★ **여섯 도구가 같은 문장을 쓴다.** 도구마다 다르게 적으면 세션이 그 차이를 뜻으로
// 읽고(「board 의 project 는 다른 건가?」) 실제로는 같은 해석 함수 하나가 답한다.
// 문장이 한 자리에 있으면 규칙이 바뀔 때 여섯이 함께 움직인다.
//
// ★ note 의 `item_project` 와 **낱말을 안 합친다.** 그쪽은 「그 항목이 어디 있나」를
// 서버가 찾아 주는 축이고 이쪽은 「어디에 쓸까」를 지목하는 축이라, 못 찾았을 때의
// 행동이 정반대다(탐색 vs 거절). 같은 이름을 주면 그 비대칭이 화면에서 사라진다.
func projectArg() map[string]any {
	return str("**워크스페이스 멤버 프로젝트**에 이 호출을 건다. 비면 이 세션의 프로젝트다. " +
		"멤버 명부(루트 레포의 .flightdeck.yaml)에 없는 이름은 거절한다 — " +
		"오타가 조용히 새 프로젝트를 만드는 것을 막는다")
}

// decisionSchema 는 결정 카드 칸이다 - 서버가 머리 · (추천) · 선택: 줄을 짓는다(손으로 결정 꼴을 쓰면 거절). 꼴은 board/README 「카드 본문 규약」의 「쓰는 법」.
func decisionSchema() map[string]any {
	return obj(map[string]any{
		"question":   str("무엇을 고르나"),
		"background": str("고를 때 알아야 할 것"),
		"options": map[string]any{"type": "array", "description": "보기 2~9. 이름은 한 줄 · `|` 없음",
			"items": obj(map[string]any{"name": str("보기 이름"), "body": str("좋은 점 · 나쁜 점 · 되돌림")}, "name", "body")},
		"recommend": obj(map[string]any{"name": str("추천 보기 이름(보기 하나와 같게)"), "why": str("까닭")}, "name", "why"),
		"judges": map[string]any{"type": "array", "description": "판정자 의견(선택, 6까지)",
			"items": obj(map[string]any{"judge": str("Claude · Codex · Fable · Opus · astra"), "pick": str("고른 보기 이름"),
				"why": str("한 줄 까닭")}, "judge", "pick", "why")},
	}, "question", "background", "options", "recommend")
}

// linesSchema 는 규약 줄 칸이다. 키를 빼면 그대로 두고, [] 면 그 키 줄을 지운다.
func linesSchema() map[string]any {
	return obj(map[string]any{
		"preview": strArr("미리보기 주소(절대 http(s) 또는 ? · / · # 로 시작)"),
		"link": map[string]any{"type": "array", "description": "링크(이름 · 절대 http(s) 주소)",
			"items": obj(map[string]any{"name": str("이름"), "url": str("주소")}, "name", "url")},
		"commit": strArr("커밋 sha"),
		"human":  strArr("사람이 할 일 한 줄씩"),
	})
}

func followupSchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "이번에 나온 후속. 같은 호출에 넣으면 판단에 이어진다",
		"items": obj(map[string]any{
			"id":       str("항목 id — 브랜치 이름이 된다. **이미 있는 id 면 만들지 않고 잇는다**(이 세션이 이 선점 뒤 만든 열린 항목만 — 없는 id 면 새로 만드니 제목과 본문 · decision · lines 가운데 하나가 필요하다)"),
			"title":    str("한 줄 제목. 새로 만들 때만 쓴다 — 이미 있는 id 면 안 읽는다"),
			"body":     str("무엇을 해야 하는가. 새로 만들 때만 쓴다 — 이미 있는 id 면 안 읽는다"),
			"paths":    strArr("이 항목이 건드릴 경로"),
			"labels":   strArr("표시 전용 꼬리표. 'tickler' 만 굶김 축에서 빠진다"),
			"after":    afterSchema(),
			"project":  str("후속을 **다른 프로젝트**에 만든다(워크스페이스 멤버). 비면 이 항목과 같은 프로젝트다 — 판단과의 링크는 프로젝트를 넘어 이어진다"),
			"decision": decisionSchema(),
			"lines":    linesSchema(),
		}, "id"),
	}
}

// tools 는 이 서버가 내는 전부다. 순서 고정 — tools/list 가 같은 입력에 같은 답이어야 한다.
var tools = []Tool{
	{
		Name:        "board",
		Description: "살아 있는 세션·신호 나이·만지는 경로·선점·큐 요약. detail 로 확대한다.",
		InputSchema: obj(map[string]any{
			"detail": map[string]any{"type": "boolean",
				"description": "전 세션·전 경로·큐 목록·막힘/요청 판단까지 낸다(기본 false)"},
			"project": projectArg(),
			"workspace": map[string]any{"type": "boolean",
				"description": "워크스페이스 멤버들의 한 줄 요약(세션·선점·큐·자원)을 함께 낸다(기본 false). " +
					"저장소 파생은 안 읽는다 — 브랜치가 필요하면 그 멤버를 project 로 따로 열어라"},
		}),
	},
	{
		Name: "pick",
		Description: "인자 없으면 함께 갈 항목까지 묶어 추천하고 탈락 사유 전부. " +
			"item_id 를 주면 선점하고 맥락을 낸다. item_ids 는 묶음, leave 는 반납이다.",
		InputSchema: obj(map[string]any{
			"item_id":  str("집을 항목 id. 없으면 추천만 하고 선점하지 않는다"),
			"item_ids": strArr("함께 집을 항목 id 들. **첫째가 선두**이고 그 id 가 브랜치가 된다. item_id 와 동시에 못 준다"),
			"steal_reason": str("남의 선점을 회수하는 사유. **이 서버는 회수하지 않는다** — " +
				"주면 사유와 함께 거절한다"),
			// ★ 이름이 land 의 leave 와 같다. 같은 뜻이기 때문이다 — **자기가 빠진다**.
			//   회수(land 의 release · pick 의 steal_reason)는 둘 다 거절되는 3자 축이고,
			//   반납은 둘 다 leave 다. 이름을 갈라 두면 같은 판정이 두 이름으로 읽힌다.
			"leave": str("내 선점을 놓는 사유(필수). 항목은 open 으로 돌아가고 id·이력이 산다. " +
				"item_id 를 함께 주면 그 하나만, 안 주면 내가 쥔 전부를 놓는다"),
			"take": map[string]any{"type": "boolean",
				"description": "true 면 item_id 의 선점을 이 창의 앞 대화(/clear · 재개 전)에서 넘겨받는다 - 같은 창 · 같은 기기 토큰에서 그 대화가 " +
					"그 뒤 다시 열리지도 신호 · 대화를 밝힌 쓰기를 내지도 않았고 다른 창에 아직 열려 있지도 않을 때만 서버가 받는다(거절되면 그 " +
					"처방을 따른다). item_id 하나와만 쓴다(item_ids · leave · steal_reason · workspace 와 섞으면 거절)"},
			"project": projectArg(),
			"workspace": map[string]any{"type": "boolean",
				"description": "추천 후보를 워크스페이스 전체에서 뽑는다(기본 false — 자기 프로젝트만). " +
					"선점에는 안 쓴다: 집을 때는 project 로 어느 멤버인지 못박아라"},
		}),
	},
	{
		Name:        "note",
		Description: "판단을 남긴다. 파생 불가한 유일한 자산이다.",
		InputSchema: obj(map[string]any{
			"kind": enumStr("판단 종류",
				// ★ 'now' 가 여기 없다. 저장은 되지만 보드가 안 읽어서(service/board.go 는
				// ask·blocked 만 읽는다) 쓴 세션에게만 보이고 남에게는 안 보인다 —
				// 쓸 수 있는데 안 보이는 것은 거짓 초록이다(설계 §11).
				// model.JudgmentNow 상수와 검증 목록은 남는다: 레거시 임포터가 생산하고
				// DB 에 이미 행이 있어, 지우면 그 행을 못 읽게 된다.
				"handoff", "decision", "blocked", "ask", "rejected", "not-done", "verified", "draft"),
			"body":    str("본문. 비면 거절한다"),
			"title":   str("한 줄 제목"),
			"item_id": str("이 판단이 걸리는 큐 항목 id"),
			"item_project": str("그 항목이 **다른 프로젝트**의 것일 때만 쓴다. " +
				"평소엔 비워라 — 서버가 내 프로젝트를 먼저 보고, 없으면 그 id 를 가진 프로젝트를 찾는다. " +
				"여러 곳에 있으면 거절하며 이 인자를 가리킨다"),
			"supersedes": str("정정 대상 판단 id. 덮어쓰기는 없다 — 새 행이 옛 행을 가리킨다"),
		}, "kind", "body"),
	},
	{
		Name:        "add",
		Description: "큐 항목을 만든다. id 가 그대로 브랜치 이름이 된다.",
		InputSchema: obj(map[string]any{
			"id":       str("항목 id — [A-Za-z0-9._/-] 만. 브랜치·워크트리 이름으로 그대로 나간다"),
			"title":    str("한 줄 제목"),
			"body":     str("무엇을 해야 하는가. body · decision · lines 가운데 하나는 있어야 한다(지은 본문이 비면 거절)"),
			"paths":    strArr("이 항목이 건드릴 경로(겹침 판정의 축)"),
			"labels":   strArr("표시 전용 꼬리표. 배제 판정에 안 쓴다 — 'tickler' 하나만 굶김 축(집계·기아 가중)에서 빠진다"),
			"after":    afterSchema(),
			"project":  projectArg(),
			"parent":   parentSchema(),
			"decision": decisionSchema(),
			"lines":    linesSchema(),
		}, "id", "title"),
	},
	{
		Name:        "finish",
		Description: "항목을 끝낸다 — 판단 저장·후속 등록·종료·자원 반납이 한 호출, 한 트랜잭션이다.",
		InputSchema: obj(map[string]any{
			"item_id":      str("끝낼 항목 id"),
			"outcome":      enumStr("종료 상태", "done", "dropped"),
			"body":         str("판단 본문. 비면 무엇을 적어야 하는지를 응답으로 낸다"),
			"title":        str("한 줄 제목"),
			"close_reason": str("outcome=dropped 면 필수"),
			"followups":    followupSchema(),
			"project":      projectArg(),
		}, "item_id", "outcome", "body"),
	},
	{
		Name:        "alloc",
		Description: "논리 카운터의 다음 정수를 원자적으로 발급한다(개정 차수 등).",
		InputSchema: obj(map[string]any{
			"counter_name": str("카운터 이름"),
		}, "counter_name"),
	},
	{
		Name: "land",
		Description: "공유 자원 줄에 서거나 내 차례를 본다(자원을 안 주면 랜딩 레인). " +
			"result 로 보고+반납, leave 로 이탈한다.",
		InputSchema: obj(map[string]any{
			"result": enumStr("보고 종류. 채우면 레인을 반납한다", "ok", "fail"),
			"detail": str("보고 사유. result=fail 이면 필수"),
			"leave":  str("채우면 이 값을 사유로 줄에서 빠진다"),
			"release": str("레인을 회수하는 사유. **이 서버는 회수하지 않는다** — " +
				"주면 사유와 함께 거절한다"),
			"resources": strArr("줄을 설 자원들. 비면 landing. **자유 문자열이라 열거가 아니다** — " +
				"파일을 안 고쳐서 경로 겹침이 못 보는 배타(스테이징·배포 대상·전용기)가 " +
				"이 축의 자리다. fd 가 아는 이름은 landing 과 path:<경로> 둘뿐이고 " +
				"나머지 <종류>:<이름> 은 프로젝트가 정한다(예: env:db)"),
			"project": projectArg(),
		}),
	},
	{
		Name:        "label",
		Description: "항목의 꼬리표를 더하거나 뺀다. 'tickler' 만 굶김 축에서 빠진다.",
		InputSchema: obj(map[string]any{
			"item_id": str("꼬리표를 고칠 항목 id"),
			"add":     strArr("더할 꼬리표. 'tickler' 는 기한까지 늙는 항목을 굶김 축에서 뺀다"),
			"rm":      strArr("뺄 꼬리표"),
			"project": projectArg(),
		}, "item_id"),
	},
	{
		Name:        "amend",
		Description: "항목의 제목·본문·경로를 고친다. 옛 값은 개정 이력에 남는다.",
		InputSchema: obj(map[string]any{
			"item_id":  str("고칠 항목 id"),
			"title":    str("새 제목(안 주면 안 고친다)"),
			"body":     str("새 본문(안 주면 안 고친다)"),
			"paths":    strArr("새 경로 목록 — **통째로 교체한다**. 겹침 판정의 입력이라 남의 화면도 움직인다"),
			"reason":   str("왜 고치나. 개정 이력에 남는다"),
			"project":  projectArg(),
			"decision": decisionSchema(),
			"lines":    linesSchema(),
		}, "item_id", "reason"),
	},
	{
		Name:        "show",
		Description: "항목 하나의 지금 본문·개정 이력·걸린 판단 전문. **닫힌 항목도 읽는다.**",
		InputSchema: obj(map[string]any{
			"item_id": str("읽을 항목 id. **닫힌 항목도 된다** — 선점이 아니라 읽기다"),
			"project": projectArg(),
		}, "item_id"),
	},
}

// Tools 는 tools/list 가 내는 목록의 사본이다.
func Tools() []Tool { return append([]Tool(nil), tools...) }

// ToolNames 는 도구 이름 목록이다(오류 메시지가 "무엇이 있나"에 답할 수 있게).
func ToolNames() []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

// KnownTool 은 이름이 이 서버의 도구인지 본다. 순수 함수다.
func KnownTool(name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────────────────────
// 인자 — 파생값이 하나도 없다
// ─────────────────────────────────────────────────────────────────────────────
//
// ★ session·branch·head·sha 인자가 어디에도 없다. 세션은 환경에서 오고(설계 §13)
// 나머지는 서버가 git 에서 읽는다. 인자로 두면 틀린 값이 들어오고, 그것이
// "메인 트리의 지금 HEAD"가 남의 랜딩 sha 로 박히던 결함이었다.

type boardArgs struct {
	Detail    bool   `json:"detail"`
	Project   string `json:"project"`
	Workspace bool   `json:"workspace"`
}

type pickArgs struct {
	ItemID      string   `json:"item_id"`
	ItemIDs     []string `json:"item_ids"`
	StealReason string   `json:"steal_reason"`
	Leave       string   `json:"leave"`
	Take        bool     `json:"take"`
	Project     string   `json:"project"`
	Workspace   bool     `json:"workspace"`
}

type noteArgs struct {
	Kind        string `json:"kind"`
	Body        string `json:"body"`
	Title       string `json:"title"`
	ItemID      string `json:"item_id"`
	ItemProject string `json:"item_project"`
	Supersedes  string `json:"supersedes"`
}

type afterArgs struct {
	Item    string `json:"item"`
	SHA     string `json:"sha"`
	Job     string `json:"job"`
	Project string `json:"project"`
}

type addArgs struct {
	ID      string      `json:"id"`
	Title   string      `json:"title"`
	Body    string      `json:"body"`
	Paths   []string    `json:"paths"`
	Labels  []string    `json:"labels"`
	After   []afterArgs `json:"after"`
	Project string      `json:"project"`
	Parent  *parentArgs `json:"parent"`
	// Decision · Lines 는 카드 칸이다(서버가 정본 본문을 짓는다). lines 안 칸은 포인터 - 생략과 [] 가 갈린다.
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

// parentArgs 는 add 의 parent 다. 원문 그대로 넘긴다(다듬지 않는다 - 공백 품은 id 는 서버가 꼴로 거절한다).
type parentArgs struct {
	Item    string `json:"item"`
	Project string `json:"project"`
}

type followupArgs struct {
	ID      string      `json:"id"`
	Title   string      `json:"title"`
	Body    string      `json:"body"`
	Paths   []string    `json:"paths"`
	Labels  []string    `json:"labels"`
	After   []afterArgs `json:"after"`
	Project string      `json:"project"`
	// Decision · Lines 는 새로 만드는 후속의 카드 칸이다(잇는 후속에는 못 싣는다).
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

type finishArgs struct {
	ItemID      string         `json:"item_id"`
	Outcome     string         `json:"outcome"`
	Body        string         `json:"body"`
	Title       string         `json:"title"`
	CloseReason string         `json:"close_reason"`
	Followups   []followupArgs `json:"followups"`
	Project     string         `json:"project"`
}

type allocArgs struct {
	CounterName string `json:"counter_name"`
}

// landArgs 는 land 세 동작(줄 서기·보고·이탈)과 거절 한 동작(회수)을 한 인자로 받는다.
//
// ★ 동작을 고르는 것은 도구 이름이 아니라 **채운 필드**다: 전부 비면 줄을 서거나 내 자리를
// 다시 묻고, Result 를 채우면 보고+반납, Leave 를 채우면 이탈이다. Release 는 채워도 되는 동작이
// 아니라 **거절 사유를 만드는 미끼**다 — pick 의 steal_reason 과 같은 자리(mcpsrv.go 참조).
//
// ★ Resources 는 **줄 서기에만** 성립한다(Task 3 의 all-or-nothing 자원 집합). 비면 서비스가
// 기존 단일 레인("landing")으로 정규화한다(service.normalizeResources) — 자원 축을 아직 안
// 보내는 옛 호출자와 이 개편 이전이 같은 동작을 그대로 받는다. Result·Leave 와 함께 오면
// mcpsrv.go 의 toolLand 가 거절한다 — 보고·이탈은 줄 행 전체에 걸리는 동작이라 자원 인자가
// 무의미하다(조용히 버리면 "r2 만 반납했다" 같은 거짓 믿음이 생긴다).
type landArgs struct {
	Result    string   `json:"result"`
	Detail    string   `json:"detail"`
	Leave     string   `json:"leave"`
	Release   string   `json:"release"`
	Resources []string `json:"resources"`
	Project   string   `json:"project"`
}

type labelArgs struct {
	ItemID  string   `json:"item_id"`
	Add     []string `json:"add"`
	Rm      []string `json:"rm"`
	Project string   `json:"project"`
}

type amendArgs struct {
	ItemID  string    `json:"item_id"`
	Title   *string   `json:"title"`
	Body    *string   `json:"body"`
	Paths   *[]string `json:"paths"`
	Reason  string    `json:"reason"`
	Project string    `json:"project"`
	// Decision · Lines 는 카드 칸이다. body 와 함께면 body 는 자유 본문, 없으면 지금 본문 위에 칸만 갈아 끼운다.
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

// showArgs 는 읽기 하나의 인자다. **고칠 축이 없다** — 그것이 이 동사가 닫힌 항목을
// 줄 수 있는 근거다(state·close_reason 을 안 건드린다).
type showArgs struct {
	ItemID  string `json:"item_id"`
	Project string `json:"project"`
}

// cardOf 는 도구 인자의 두 칸을 묶는다(둘 다 없으면 nil - 칸 없는 쓰기). 결정의 출처 꼴(origin)은 버린다: 질문 도구 꼴(추천 없음)은
// 질문 도구 훅 몫이라 도구 스키마에 없고, 모델이 그 칸을 실어도 보통 결정(추천 필수)으로 판정된다.
func cardOf(d *board.DecisionInput, l *board.LinesInput) *board.CardFields {
	if d == nil && l == nil {
		return nil
	}
	if d != nil && d.Origin != "" {
		c := *d
		c.Origin = ""
		d = &c
	}
	return &board.CardFields{Decision: d, Lines: l}
}
