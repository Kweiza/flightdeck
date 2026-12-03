package mcpsrv

import (
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
)

// RenderAmend 는 본문 수정의 응답이다.
//
// ★ **이 동사의 규율은 전부 여기 있다.** 도구 설명(90자)에도 스킬에도 안 넣는다 —
// 세션 시작 컨텍스트는 이름 하나만 받고, 규율은 필요할 때 그 자리에서만 실린다.
// 여기 실리는 것 셋: ⓐ 실제 변화분(요청이 아니라) ⓑ 되돌릴 좌표(rev) ⓒ 경로를
// 고쳤을 때의 겹침 파급.
//
// 이 파일이 render.go 와 따로 있는 이유는 RenderLabel 과 같다 — 렌더 하나가 자기
// 파일을 갖는 것은 followups_arrival.go·drift.go 가 이미 하는 방식이다.
func RenderAmend(res service.AmendResult) string {
	var b strings.Builder

	if len(res.Changed) == 0 {
		fmt.Fprintf(&b, "amend · %s — **아무것도 안 바뀌었다**(준 값이 지금 값과 같다)\n",
			res.Item.ID)
	} else {
		fmt.Fprintf(&b, "amend · %s 의 %s 를 고쳤다\n",
			res.Item.ID, strings.Join(res.Changed, "·"))
	}
	fmt.Fprintf(&b, "개정 %d — 옛 값은 그대로 남는다(item_revision 은 추가 전용이다)\n", res.Rev)

	if containsAxis(res.Changed, "title") {
		fmt.Fprintf(&b, "제목: %s\n", res.Item.Title)
	}
	if containsAxis(res.Changed, "paths") {
		if len(res.Item.Paths) == 0 {
			// ★ RenderAdd(render.go) 와 같은 문구, 같은 이유 — 같은 상태(경로 없음)는
			// 같은 진실을 말해야 한다(리뷰 I-4). 여기서 "겹침: 지금 이 경로를 만지는
			// 다른 세션이 없다"를 내면 겹침을 실제로 세어 0건이 나온 것과 구분되지
			// 않는다 — 진짜 이유는 이 항목이 **겹침 축 자체에서 빠졌다**는 것이다.
			b.WriteString("경로 0 — 경로가 없으면 이 항목은 겹침 축에 안 잡힌다.\n")
		} else {
			fmt.Fprintf(&b, "경로 %d: %s\n", len(res.Item.Paths), strings.Join(res.Item.Paths, ", "))
			// ★ 이 축은 **남의 화면을 움직인다.** 고친 사람이 그 사실을 알 다른 경로가 없다.
			switch {
			case hasFailureAxis(res.Derived, "overlaps"):
				b.WriteString("겹침: 이 수정으로 겹치게 된 세션을 **못 셌다** — 0이라는 뜻이 아니다. " +
					"`board` 가 그 축을 다시 읽는다\n")
			case hasFailureAxis(res.Derived, "workspace"):
				// ★ 셋째 상태 — **덜 쟀다.** "못 셌다"(overlaps 축 실패)와는 다른 사실이다:
				// 이 프로젝트 안의 겹침 계산 자체는 성공했다(res.Overlaps 가 그 값이다).
				// 다만 형제 프로젝트 명부(workspace 축)를 못 읽어 형제 세션이 판정에
				// 못 들어갔다 — 0 도 못 셈도 아닌 제3의 사실이라 "없음"을 내면 형제
				// 쪽에서 실제로 부딪히는 세션이 있어도 화면은 "안전하다"고 말한다.
				fmt.Fprintf(&b, "겹침: 이 프로젝트 안에서 찾은 겹침은 %d건이다 — %s\n",
					len(res.Overlaps), overlapsPartialNote)
			case len(res.Overlaps) == 0:
				b.WriteString("겹침: 지금 이 경로를 만지는 다른 세션은 없다\n")
			default:
				fmt.Fprintf(&b, "겹침: 이 수정으로 **세션 %d개와 경로가 겹친다** — "+
					"경로는 겹침 판정의 입력이라 남의 화면도 함께 움직였다\n", len(res.Overlaps))
			}
			if m := countSameWork(res.Overlaps); m > 0 {
				fmt.Fprintf(&b, "겹침 중 같은 일의 갈래 %d건(%s) - 쌍과 표지는 꼬리에 있다\n", m, sameWorkGloss)
			}
		}
	}

	return b.String()
}
